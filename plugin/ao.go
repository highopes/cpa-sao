package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// aoClient talks to the two AO services: Agent Control (before something happens) and the
// OTLP ingest (afterwards).
type aoClient struct {
	cfg        *config
	http       *http.Client
	mu         sync.Mutex
	tokens     map[string]grant   // by Agent Stream
	registered map[string]bool    // by agent name
	health     map[string]*health // by agent name: a short timeout of one client must not stop the checks of others
	slots      chan struct{}      // limits the evaluations at the same time
}

type health struct {
	failures   int // checks in a row without an answer
	pauseUntil time.Time
}

type grant struct {
	token   string
	expires time.Time
}

// step is one thing to evaluate. Its type and name can be used in the scope of a Control.
type step struct {
	Type   string `json:"type"` // trace | llm | tool
	Name   string `json:"name"`
	Input  any    `json:"input,omitempty"`
	Output any    `json:"output,omitempty"`
	stage  string
}

var (
	stepAccess     = step{Type: "llm", Name: "model-access", stage: "pre"}
	stepUserInput  = step{Type: "trace", Name: "user-input", stage: "pre"}
	stepToolCall   = step{Type: "tool", Name: "tool-call", stage: "pre"}
	stepToolResult = step{Type: "trace", Name: "tool-result", stage: "pre"}
	stepOutput     = step{Type: "trace", Name: "output", stage: "post"}
)

type evaluation struct {
	IsSafe     *bool           `json:"is_safe"`
	Matches    []controlResult `json:"matches"`
	NonMatches []controlResult `json:"non_matches"`
	Errors     []controlResult `json:"errors"`
}

type controlResult struct {
	Action      string `json:"action"`
	ControlID   int64  `json:"control_id"`
	ControlName string `json:"control_name"`
	Result      struct {
		Matched    bool     `json:"matched"`
		Confidence *float64 `json:"confidence"`
		Message    string   `json:"message"`
		Error      string   `json:"error"`
	} `json:"result"`
	SteeringContext *struct {
		Message string `json:"message"`
	} `json:"steering_context"`
}

// statusError is an answer of AO other than 2xx.
type statusError struct {
	status     int
	retryAfter time.Duration
}

func (e *statusError) Error() string { return "HTTP " + strconv.Itoa(e.status) }

func newAOClient(cfg *config) (*aoClient, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // AO is inside the cluster
	transport.MaxIdleConnsPerHost = 16
	if cfg.AO.CAFile != "" {
		pem, err := os.ReadFile(cfg.AO.CAFile)
		if err != nil {
			return nil, err
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("ca_file holds no certificate")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots}
	}
	return &aoClient{cfg: cfg, http: &http.Client{Transport: transport, Timeout: 30 * time.Second},
		tokens: map[string]grant{}, registered: map[string]bool{}, health: map[string]*health{}, slots: make(chan struct{}, 32)}, nil
}

func (a *aoClient) post(ctx context.Context, url string, headers map[string]string, body []byte, into any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := a.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	reply, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if response.StatusCode < 200 || response.StatusCode > 299 {
		seconds, _ := strconv.Atoi(response.Header.Get("Retry-After"))
		return &statusError{response.StatusCode, time.Duration(seconds) * time.Second}
	}
	if err != nil || into == nil {
		return err
	}
	return json.Unmarshal(reply, into)
}

func (a *aoClient) control(ctx context.Context, path string, headers map[string]string, body, into any) error {
	if headers == nil {
		key, err := a.cfg.apiKey()
		if err != nil {
			return err
		}
		headers = map[string]string{"Splunk-AO-API-Key": key}
	}
	if err := a.post(ctx, strings.TrimRight(a.cfg.AO.AgentControlURL, "/")+path, headers, encodeJSON(body), into); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// register makes the agent and its steps known: Agent Control evaluates known agents only.
func (a *aoClient) register(ctx context.Context, c *client) error {
	a.mu.Lock()
	known := a.registered[c.AgentName]
	a.mu.Unlock()
	if known {
		return nil
	}
	steps := []map[string]string{}
	for _, s := range []step{stepAccess, stepUserInput, stepToolCall, stepToolResult, stepOutput} {
		steps = append(steps, map[string]string{"type": s.Type, "name": s.Name})
	}
	err := a.control(ctx, "/agents/initAgent", nil, map[string]any{
		"agent": map[string]string{"agent_name": c.AgentName, "agent_description": "Traffic of " + c.Name + " through the CPA gateway"},
		"steps": steps, "conflict_mode": "overwrite"}, nil)
	if err == nil {
		a.mu.Lock()
		a.registered[c.AgentName] = true
		a.mu.Unlock()
	}
	return err
}

func (a *aoClient) token(ctx context.Context, c *client) (string, error) {
	a.mu.Lock()
	held := a.tokens[c.AgentStreamID]
	a.mu.Unlock()
	if time.Until(held.expires) > 30*time.Second {
		return held.token, nil
	}
	var reply struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	err := a.control(ctx, "/auth/runtime-token-exchange", nil,
		map[string]string{"target_type": "log_stream", "target_id": c.AgentStreamID}, &reply)
	if err == nil && reply.Token == "" {
		err = errors.New("runtime-token-exchange returned no token")
	}
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	a.tokens[c.AgentStreamID] = grant{reply.Token, reply.ExpiresAt}
	a.mu.Unlock()
	return reply.Token, nil
}

const (
	maxFailures = 3
	pause       = 15 * time.Second
)

var errBusy = errors.New("too many evaluations at the same time")

// evaluate asks Agent Control about one step. An error means "no decision", never "denied".
// When Agent Control does not answer several times in a row, it is left alone for a while:
// otherwise every request would wait for the timeout twice.
func (a *aoClient) evaluate(c *client, s step) (*evaluation, error) {
	a.mu.Lock()
	state := a.health[c.AgentName]
	if state == nil {
		state = &health{}
		a.health[c.AgentName] = state
	}
	paused := time.Now().Before(state.pauseUntil)
	a.mu.Unlock()
	if paused {
		return nil, errors.New("Agent Control did not answer, waiting before the next try")
	}
	result, err := a.ask(c, s)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err == nil {
		state.failures = 0
	} else if err == errBusy {
		// This says nothing about Agent Control.
	} else if state.failures++; state.failures >= maxFailures {
		state.pauseUntil = time.Now().Add(pause)
	}
	return result, err
}

func (a *aoClient) ask(c *client, s step) (*evaluation, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(c.Control.TimeoutMS)*time.Millisecond)
	defer cancel()
	select {
	case a.slots <- struct{}{}:
		defer func() { <-a.slots }()
	case <-ctx.Done():
		return nil, errBusy
	}
	for attempt := 0; ; attempt++ {
		if err := a.register(ctx, c); err != nil {
			return nil, err
		}
		token, err := a.token(ctx, c)
		if err != nil {
			return nil, err
		}
		var result evaluation
		err = a.control(ctx, "/evaluation", map[string]string{"Authorization": "Bearer " + token}, map[string]any{
			"agent_name": c.AgentName, "stage": s.stage, "step": s, "target_type": "log_stream", "target_id": c.AgentStreamID}, &result)
		var status *statusError
		if attempt == 0 && errors.As(err, &status) && (status.status == http.StatusUnauthorized || status.status == http.StatusNotFound) {
			a.mu.Lock() // the token was revoked, or Agent Control lost the registration
			delete(a.tokens, c.AgentStreamID)
			delete(a.registered, c.AgentName)
			a.mu.Unlock()
			continue
		}
		if err == nil && result.IsSafe == nil {
			err = errors.New("the answer of Agent Control holds no decision")
		}
		if err != nil {
			return nil, err
		}
		return &result, nil
	}
}

// export sends finished spans to the Agent Stream of the client.
func (a *aoClient) export(ctx context.Context, c *client, spans []byte) error {
	key, err := a.cfg.apiKey()
	if err != nil {
		return err
	}
	var packed bytes.Buffer
	writer := gzip.NewWriter(&packed)
	_, _ = writer.Write(spans)
	_ = writer.Close()
	return a.post(ctx, a.cfg.AO.OTLPEndpoint, map[string]string{"Splunk-AO-API-Key": key, "project": a.cfg.AO.Project,
		"logstreamid": c.AgentStreamID, "Content-Encoding": "gzip"}, packed.Bytes(), nil)
}
