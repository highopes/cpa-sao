package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// config is plugins.configs.splunk-ao of the CPA configuration. The management API of CPA can
// read it, so it holds the paths of secrets, never the secrets.
type config struct {
	Enabled  bool `yaml:"enabled"`  // read by CPA
	Priority int  `yaml:"priority"` // read by CPA
	AO       struct {
		OTLPEndpoint    string `yaml:"otlp_endpoint"`
		AgentControlURL string `yaml:"agent_control_url"`
		APIKeyFile      string `yaml:"api_key_file"`
		CAFile          string `yaml:"ca_file"`
		Project         string `yaml:"project"`
	} `yaml:"ao"`
	Observe       observeConfig `yaml:"observe"`
	Control       controlConfig `yaml:"control"`
	Clients       []yaml.Node   `yaml:"clients"`
	UnknownClient yaml.Node     `yaml:"unknown_client"`

	clients []*client
	unknown *client
}

type observeConfig struct {
	Enabled         bool          `yaml:"enabled"`
	SampleRate      float64       `yaml:"sample_rate"`
	Capture         captureConfig `yaml:"capture"`
	MaxFieldBytes   int           `yaml:"max_field_bytes"`
	Redact          []string      `yaml:"redact"`
	ExcludeModels   []string      `yaml:"exclude_models"`
	ExcludePurposes []string      `yaml:"exclude_purposes"`
}

type captureConfig struct {
	UserInput       bool `yaml:"user_input"`
	ModelOutput     bool `yaml:"model_output"`
	SystemPrompt    bool `yaml:"system_prompt"`
	ToolDefinitions bool `yaml:"tool_definitions"`
	ToolArguments   bool `yaml:"tool_arguments"`
	ToolResults     bool `yaml:"tool_results"`
	Reasoning       bool `yaml:"reasoning"`
}

type controlConfig struct {
	Enabled     bool        `yaml:"enabled"`
	FailMode    string      `yaml:"fail_mode"` // open | closed
	TimeoutMS   int         `yaml:"timeout_ms"`
	DenyStatus  int         `yaml:"deny_status"`
	Checkpoints checkpoints `yaml:"checkpoints"`
}

type checkpoints struct {
	Access       bool `yaml:"access"`
	UserInput    bool `yaml:"user_input"`
	ToolCall     bool `yaml:"tool_call"`
	ToolResult   bool `yaml:"tool_result"`
	Output       bool `yaml:"output"`
	StreamOutput bool `yaml:"stream_output"`
}

const (
	coverFull  = "full"
	coverUsage = "usage_only"
	coverNone  = "none"
)

// client is one application behind the gateway, with the global settings already merged in.
type client struct {
	Name              string        `yaml:"name"`
	Coverage          string        `yaml:"coverage"`
	CallerScope       string        `yaml:"caller_scope"`
	UserAgentPrefixes []string      `yaml:"user_agent_prefixes"`
	AgentStream       string        `yaml:"agent_stream"` // for people; AO is addressed by the ID
	AgentStreamID     string        `yaml:"agent_stream_id"`
	AgentName         string        `yaml:"agent_name"` // in Agent Control
	DefaultAgent      string        `yaml:"default_agent"`
	RetrieverTools    []string      `yaml:"retriever_tools"`
	UserInputTag      string        `yaml:"user_input_tag"`
	Headers           headerNames   `yaml:"headers"`
	Observe           observeConfig `yaml:"observe"`
	Control           controlConfig `yaml:"control"`

	redact []*regexp.Regexp
}

// headerNames are the request headers that identify a request, besides the built-in ones.
type headerNames struct {
	Session string `yaml:"session"`
	Parent  string `yaml:"parent_session"`
	Turn    string `yaml:"turn"`
	Agent   string `yaml:"agent"`
	Purpose string `yaml:"purpose"`
}

func parseConfig(raw []byte) (*config, error) {
	cfg := &config{
		Observe: observeConfig{Enabled: true, SampleRate: 1, MaxFieldBytes: 32768, Capture: captureConfig{
			UserInput: true, ModelOutput: true, SystemPrompt: true, ToolDefinitions: true, ToolArguments: true, ToolResults: true}},
		Control: controlConfig{Enabled: true, FailMode: "open", TimeoutMS: 2000, DenyStatus: http.StatusOK,
			Checkpoints: checkpoints{Access: true, UserInput: true, ToolCall: true, Output: true}},
	}
	if err := decodeStrict(raw, cfg); err != nil {
		return nil, err
	}
	for name, value := range map[string]string{"otlp_endpoint": cfg.AO.OTLPEndpoint, "agent_control_url": cfg.AO.AgentControlURL,
		"api_key_file": cfg.AO.APIKeyFile, "project": cfg.AO.Project} {
		if value == "" {
			return nil, fmt.Errorf("ao.%s is missing", name)
		}
	}
	for i := range cfg.Clients {
		c, err := cfg.newClient(&cfg.Clients[i])
		if err != nil {
			return nil, err
		}
		if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(c.CallerScope) {
			return nil, fmt.Errorf("client %q: caller_scope must be 64 lower-case hexadecimal characters", c.Name)
		}
		cfg.clients = append(cfg.clients, c)
	}
	if cfg.UnknownClient.Kind == 0 {
		return nil, errors.New("unknown_client is missing")
	}
	var err error
	cfg.unknown, err = cfg.newClient(&cfg.UnknownClient)
	return cfg, err
}

// newClient lays the settings of one client over the global ones.
func (cfg *config) newClient(node *yaml.Node) (*client, error) {
	var peek struct {
		Name     string `yaml:"name"`
		Coverage string `yaml:"coverage"`
	}
	peek.Name, peek.Coverage = "unknown-client", coverFull
	if err := node.Decode(&peek); err != nil {
		return nil, err
	}
	c := &client{Name: peek.Name, AgentName: "cpa-gateway-" + peek.Name, DefaultAgent: peek.Name, Observe: cfg.Observe, Control: cfg.Control}
	switch peek.Coverage {
	case coverFull:
	case coverUsage, coverNone: // no evaluation, unless the client itself switches a checkpoint on
		c.Control.Checkpoints = checkpoints{}
		c.Observe.Enabled = c.Observe.Enabled && peek.Coverage == coverUsage
	default:
		return nil, fmt.Errorf("client %q: coverage must be full, usage_only or none", peek.Name)
	}
	raw, err := yaml.Marshal(node)
	if err == nil {
		err = decodeStrict(raw, c)
	}
	if err != nil {
		return nil, fmt.Errorf("client %q: %w", peek.Name, err)
	}
	c.Coverage = peek.Coverage
	if !c.Control.Enabled {
		c.Control.Checkpoints = checkpoints{}
	}
	switch {
	case c.Coverage == coverNone && c.Observe.Enabled:
		return nil, fmt.Errorf("client %q: coverage none cannot be observed, use usage_only", c.Name)
	case !(c.Observe.SampleRate >= 0 && c.Observe.SampleRate <= 1):
		return nil, fmt.Errorf("client %q: sample_rate must be between 0 and 1", c.Name)
	case c.active() && c.AgentStreamID == "":
		return nil, fmt.Errorf("client %q: agent_stream_id is missing", c.Name)
	case c.checks() && len(c.AgentName) < 10:
		return nil, fmt.Errorf("client %q: agent_name must have at least 10 characters", c.Name)
	case c.Control.FailMode != "open" && c.Control.FailMode != "closed":
		return nil, fmt.Errorf("client %q: fail_mode must be open or closed", c.Name)
	case c.Control.TimeoutMS <= 0 || c.Observe.MaxFieldBytes <= 0:
		return nil, fmt.Errorf("client %q: timeout_ms and max_field_bytes must be positive", c.Name)
	}
	for _, pattern := range c.Observe.Redact {
		compiled, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("client %q: redact: %w", c.Name, err)
		}
		c.redact = append(c.redact, compiled)
	}
	return c, nil
}

func decodeStrict(raw []byte, into any) error {
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true) // a misspelled setting must not be ignored silently
	if err := decoder.Decode(into); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func (c *client) checks() bool { return c.Control.Checkpoints != checkpoints{} }
func (c *client) active() bool { return c.Observe.Enabled || c.checks() }
func (c *client) closed() bool { return c.Control.FailMode == "closed" }

// identify finds the client by its CPA key. A User-Agent can be forged, so it can only narrow
// the match: a request whose key and User-Agent do not agree is an unknown client.
func (cfg *config) identify(scope, userAgent string) *client {
	for _, c := range cfg.clients {
		if c.CallerScope == scope && (len(c.UserAgentPrefixes) == 0 ||
			slices.ContainsFunc(c.UserAgentPrefixes, func(p string) bool { return strings.HasPrefix(userAgent, p) })) {
			return c
		}
	}
	return cfg.unknown
}

func (cfg *config) apiKey() (string, error) {
	raw, err := os.ReadFile(cfg.AO.APIKeyFile) // read every time: a rotated key needs no restart
	if err != nil {
		return "", err
	}
	if key := strings.TrimSpace(string(raw)); key != "" {
		return key, nil
	}
	return "", errors.New("the API key file is empty")
}
