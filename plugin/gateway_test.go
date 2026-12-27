package main

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const hello = `{"messages":[{"role":"user","content":"hello SECRET-WORD"}]}`

// on returns a decision for one step and lets the others pass.
func on(name string, reply map[string]any) func(map[string]any) (int, map[string]any) {
	return func(step map[string]any) (int, map[string]any) {
		if step["name"] == name {
			return 200, reply
		}
		return 0, nil
	}
}

func TestDeniedInput(t *testing.T) {
	for _, stream := range []bool{false, true} {
		h := start(t, baseClients)
		h.ao.decide = on("user-input", match("deny", "no-injection-clone-77fb072b6c74400e"))
		e := exchange{scope: bankScope, body: hello, reply: says("never")}
		if stream {
			e.reply, e.chunks = "", []string{delta(`{"content":"never"}`, "stop")}
		}
		got := h.run(e)
		if !strings.Contains(got, `"[Splunk AO] Blocked by control: no-injection"`) || strings.Contains(got, "never") ||
			strings.HasPrefix(got, "data: ") != stream || strings.HasSuffix(got, "data: [DONE]\n\n") != stream {
			t.Fatalf("stream %v: client got %q", stream, got)
		}
		trace := h.one()
		wantTree(t, trace, "invoke_agent supervisor\n  no-injection-clone-77fb072b6c74400e\n")
		if tags := trace.spans[0].Attributes["splunk_ao.tags"]; tags != `["blocked"]` {
			t.Errorf("tags %v", tags)
		}
		control := trace.spans[1].Attributes
		for key, want := range map[string]any{"galileo.span.kind": "control", "agent_control.action": "deny", "agent_control.matched": true, "agent_control.confidence": 0.9,
			"agent_control.control_id": "7", "agent_control.check_stage": "pre", "agent_control.applies_to": "trace_call", "cpa.guardrail.input": "hello SECRET-WORD"} {
			if control[key] != want {
				t.Errorf("%s = %v, want %v", key, control[key], want)
			}
		}
	}
}

func TestDeniedToolCall(t *testing.T) {
	danger := `{"index":0,"id":"c1","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"rm -rf /\"}"}}`
	for name, e := range map[string]exchange{
		"complete": {reply: calls("c1", "Bash", `{"command":"rm -rf /"}`)},
		"stream":   {chunks: []string{delta(`{"content":"Cleaning up."}`, ""), delta(`{"tool_calls":[`+danger+`]}`, ""), delta(`{}`, "tool_calls"), delta(`{"content":"late"}`, "")}},
	} {
		t.Run(name, func(t *testing.T) {
			h := start(t, baseClients)
			h.ao.decide = on("tool-call", match("steer", "no-destruction"))
			e.scope, e.body = bankScope, hello
			got := h.run(e)
			if strings.Contains(got, "rm -rf") || strings.Contains(got, "late") || !strings.Contains(got, `Blocked by control: no-destruction\nAsk first.`) ||
				!strings.Contains(got, `"finish_reason":"stop"`) {
				t.Fatalf("client got %s", got)
			}
			if got := h.ao.steps(); got[2] != `tool-call: {"arguments":{"command":"rm -rf /"},"tool":"Bash"}` {
				t.Errorf("evaluated %q", got)
			}
			trace := h.one()
			wantTree(t, trace, "invoke_agent supervisor\n  chat model-a\n  no-destruction\n")
			if !strings.Contains(trace.spans[1].Attributes["gen_ai.output.messages"].(string), "rm -rf") {
				t.Error("the trace must show what the model wanted to do")
			}
		})
	}
}

func TestDeniedOutput(t *testing.T) {
	h := start(t, "control: {checkpoints: {stream_output: true}}\n"+baseClients)
	h.ao.decide = func(step map[string]any) (int, map[string]any) {
		if text, _ := step["output"].(string); strings.Contains(text, "4111") {
			return 200, match("deny", "no-pii")
		}
		return 0, nil
	}
	if got := h.run(exchange{scope: bankScope, body: hello, reply: says("4111")}); strings.Contains(got, "4111") || !strings.Contains(got, "no-pii") {
		t.Errorf("complete: %s", got)
	}
	if got := h.run(exchange{scope: bankScope, body: hello, chunks: []string{delta(`{"content":"41"}`, ""), delta(`{"content":"11"}`, ""), delta(`{}`, "stop")}}); strings.Contains(got, "11") || !strings.Contains(got, "no-pii") {
		t.Errorf("stream: %s", got)
	}
	if got := h.run(exchange{scope: bankScope, body: hello, chunks: []string{delta(`{"content":"all "}`, ""), delta(`{"content":"good"}`, ""), delta(`{}`, "stop")}}); !strings.Contains(got, `"content":"all good"`) {
		t.Errorf("a harmless answer must arrive complete: %s", got)
	}
}

func TestChecksAreNotPartOfTheModelCall(t *testing.T) {
	h := start(t, baseClients)
	h.ao.decide = func(map[string]any) (int, map[string]any) { time.Sleep(20 * time.Millisecond); return 0, nil }
	h.run(exchange{scope: bankScope, body: hello, reply: says("hi")})
	chat := h.one().spans[1]
	begin, _ := strconv.ParseInt(chat.Start, 10, 64)
	end, _ := strconv.ParseInt(chat.End, 10, 64)
	if took := time.Duration(end - begin); took > 15*time.Millisecond {
		t.Errorf("the model call took %s", took)
	}
}

func TestObserveOnlyMatchPasses(t *testing.T) {
	h := start(t, baseClients)
	h.ao.decide = on("model-access", match("observe", "watch-model"))
	if got := h.run(exchange{scope: bankScope, body: hello, reply: says("hi")}); got != says("hi") {
		t.Fatalf("client got %s", got)
	}
	if got := h.ao.steps()[0] + h.ao.steps()[1]; !strings.Contains(got, `model-access: {"agent":"supervisor","client":"bank-app","model":"model-a","tools":[]}`) {
		t.Errorf("evaluated %s", got)
	}
	trace := h.one()
	if trace.spans[0].Attributes["splunk_ao.tags"] != `["flagged"]` || trace.find(t, "watch-model").Attributes["cpa.guardrail.action"] != "observe" {
		t.Errorf("trace\n%s", trace.tree())
	}
}

// "No decision" is not "denied": fail_mode decides, and the trace says that the check failed.
func TestNoDecision(t *testing.T) {
	broken := map[string]func(map[string]any) (int, map[string]any){
		"server error": func(map[string]any) (int, map[string]any) { return 500, nil },
		"evaluator error": func(map[string]any) (int, map[string]any) {
			return 200, map[string]any{"is_safe": false, "errors": []any{map[string]any{"action": "deny", "control_id": 1, "control_name": "luna", "result": map[string]any{"matched": false, "error": "model is down"}}}}
		},
		"too slow": func(map[string]any) (int, map[string]any) { time.Sleep(150 * time.Millisecond); return 0, nil },
	}
	for name, decide := range broken {
		for _, mode := range []string{"open", "closed"} {
			t.Run(name+" "+mode, func(t *testing.T) {
				h := start(t, "control: {timeout_ms: 100, fail_mode: "+mode+", checkpoints: {access: false}}\n"+baseClients)
				h.ao.decide = decide
				got := h.run(exchange{scope: bankScope, body: hello, reply: says("hi")})
				if strings.Contains(got, `"hi"`) != (mode == "open") || strings.Contains(got, "unavailable") != (mode == "closed") {
					t.Fatalf("client got %s", got)
				}
				root := h.one().spans[0].Attributes["splunk_ao.tags"].(string)
				if !strings.Contains(root, "control-error") || strings.Contains(root, "blocked") != (mode == "closed") {
					t.Errorf("tags %s", root)
				}
			})
		}
	}
}

func TestSilentAgentControlIsLeftAlone(t *testing.T) {
	h := start(t, "control: {timeout_ms: 50, checkpoints: {access: false, output: false}}\n"+baseClients)
	h.ao.decide = func(map[string]any) (int, map[string]any) { time.Sleep(60 * time.Millisecond); return 0, nil }
	for range 10 {
		if h.run(exchange{scope: bankScope, body: hello, reply: says("hi")}) != says("hi") {
			t.Fatal("the traffic must go on")
		}
	}
	h.ao.mu.Lock() // the last evaluation may still be running
	asked := len(h.ao.evaluations)
	h.ao.decide = nil
	h.ao.mu.Unlock()
	if asked > maxFailures {
		t.Errorf("asked %d times", asked)
	}
	h.run(exchange{scope: otherScope, body: hello, reply: says("hi")})
	if h.ao.mu.Lock(); len(h.ao.evaluations) != asked+1 {
		t.Error("the checks of another client must go on")
	}
	h.ao.mu.Unlock()
	h.g.live.Load().ao.health["cpa-gateway-bank-app"].pauseUntil = time.Time{}
	h.run(exchange{scope: bankScope, body: hello, reply: says("hi")})
	if h.ao.mu.Lock(); len(h.ao.evaluations) != asked+2 {
		t.Error("it must be asked again after the pause")
	}
	h.ao.mu.Unlock()
}

func TestTokenIsRenewed(t *testing.T) {
	h := start(t, baseClients)
	h.ao.decide = func(step map[string]any) (int, map[string]any) {
		if step["token"] == "Bearer token-1" && h.ao.tokens == 1 && len(h.ao.evaluations) > 2 {
			return 401, nil // revoked after the first request
		}
		return 0, nil
	}
	for range 3 {
		h.run(exchange{scope: bankScope, body: hello, reply: says("hi")})
	}
	for _, trace := range h.export() {
		if trace.spans[0].Attributes["splunk_ao.tags"] != nil {
			t.Fatal("a check failed")
		}
	}
	if h.ao.tokens < 2 || h.ao.tokens > 4 {
		t.Errorf("%d tokens for 9 evaluations", h.ao.tokens)
	}
}

const coverageClients = `
clients:
  - {name: codebuddy, caller_scope: ` + buddyScope + `, agent_stream_id: stream-buddy}
  - {name: codex, coverage: COVERAGE, caller_scope: ` + codexScope + `, agent_stream_id: stream-usage, user_agent_prefixes: [codex-tui/, codex_exec/] EXTRA}
unknown_client: {agent_stream_id: stream-unknown}
`

func TestCoverage(t *testing.T) {
	codex, buddyUA := map[string]string{"User-Agent": "codex-tui/0.153.4", "X-Session-ID": "s-1"}, map[string]string{"User-Agent": "CLI/2.192.0"}
	responses := `{"model":"model-a","input":"hello SECRET-WORD","tools":[{"type":"function","name":"shell"}]}`
	for name, c := range map[string]struct {
		coverage, extra, scope string
		headers                map[string]string
		stream                 string // "" = no trace
		evaluations            int
		content                bool
	}{
		"none":                         {"none", "", codexScope, codex, "", 0, false},
		"usage only":                   {"usage_only", "", codexScope, codex, "stream-usage", 0, false},
		"none with access check":       {"none", ", control: {checkpoints: {access: true}}", codexScope, codex, "", 1, false},
		"key of codex, other agent":    {"none", "", codexScope, buddyUA, "stream-unknown", 3, true},
		"agent of codex, other key":    {"none", "", buddyScope, codex, "stream-buddy", 3, true},
		"unregistered key":             {"none", "", otherScope, codex, "stream-unknown", 3, true},
		"usage only, key does not fit": {"usage_only", "", otherScope, codex, "stream-unknown", 3, true},
	} {
		t.Run(name, func(t *testing.T) {
			settings := strings.NewReplacer("COVERAGE", c.coverage, "EXTRA", c.extra).Replace(coverageClients)
			h := start(t, settings)
			if got := h.run(exchange{scope: c.scope, headers: c.headers, body: hello, reply: says("answer SECRET-WORD")}); got != says("answer SECRET-WORD") {
				t.Fatalf("client got %s", got)
			}
			traces := h.export()
			if len(h.ao.evaluations) != c.evaluations {
				t.Errorf("evaluations %q", h.ao.steps())
			}
			if (c.stream == "") != (len(traces) == 0) {
				t.Fatalf("%d traces", len(traces))
			}
			if len(traces) > 0 {
				if traces[0].stream != c.stream || strings.Contains(traces[0].raw, "SECRET-WORD") != c.content {
					t.Errorf("stream %s: %s", traces[0].stream, traces[0].raw)
				}
				if traces[0].find(t, "chat model-a").Attributes["gen_ai.usage.output_tokens"] != "7" {
					t.Error("no token usage")
				}
			}

			h = start(t, settings) // the Responses format: usage and access only, content is not parsed
			h.run(exchange{scope: c.scope, headers: c.headers, format: "openai-response", body: responses, reply: `{"output":"SECRET-WORD"}`})
			traces = h.export()
			if (c.stream == "") != (len(traces) == 0) || len(traces) > 0 && strings.Contains(traces[0].raw, "SECRET-WORD") {
				t.Errorf("Responses format: %d traces", len(traces))
			}
			if want := min(c.evaluations, 1); len(h.ao.evaluations) != want {
				t.Errorf("Responses format: evaluations %q", h.ao.steps())
			}
		})
	}
}

func TestClientsDoNotAffectEachOther(t *testing.T) {
	h := start(t, strings.NewReplacer("COVERAGE", "none", "EXTRA", "").Replace(coverageClients))
	var number sync.Mutex // the harness numbers the requests
	var wait sync.WaitGroup
	for range 20 {
		for _, scope := range []string{buddyScope, codexScope} {
			wait.Go(func() {
				number.Lock()
				h.number++
				mine := *h
				mine.number = h.number * 1000
				number.Unlock()
				mine.run(exchange{scope: scope, headers: map[string]string{"User-Agent": "codex_exec/1"}, body: hello, chunks: []string{delta(`{"content":"hi"}`, "stop")}})
			})
		}
	}
	wait.Wait()
	traces := h.export()
	for _, trace := range traces {
		if trace.stream != "stream-buddy" {
			t.Fatalf("stream %s", trace.stream)
		}
	}
	if len(traces) != 20 {
		t.Fatalf("%d traces", len(traces))
	}
}

func TestExport(t *testing.T) {
	t.Run("temporary errors are retried, rejected data is not", func(t *testing.T) {
		for status, attempts := range map[int]int{503: 2, 429: 2, 400: 1} {
			h := start(t, baseClients)
			h.ao.ingest = func(attempt int) int {
				if attempt == 1 {
					return status
				}
				return 200
			}
			h.run(exchange{scope: bankScope, body: hello, reply: says("hi")})
			h.export()
			h.g.send(context.Background(), time.Now().Add(time.Second)) // too early
			h.g.send(context.Background(), time.Now().Add(time.Minute))
			if h.ao.attempts != attempts || len(h.g.batches) != 0 {
				t.Errorf("HTTP %d: %d attempts, %d waiting", status, h.ao.attempts, len(h.g.batches))
			}
		}
	})
	t.Run("AO is down for long", func(t *testing.T) {
		h := start(t, baseClients)
		h.ao.Close()
		for range maxBatches + 5 {
			if got := h.run(exchange{scope: bankScope, body: hello, reply: says("hi")}); got != says("hi") {
				t.Fatal("the traffic must go on")
			}
			h.g.collect(time.Now(), true)
		}
		if len(h.g.batches) != maxBatches {
			t.Errorf("%d waiting", len(h.g.batches))
		}
	})
	t.Run("shutdown sends open turns", func(t *testing.T) {
		h := start(t, baseClients)
		h.g.startWork()
		h.run(bankTurn(true)[0])
		h.host("plugin.shutdown", nil)
		h.host("plugin.shutdown", nil) // CPA may say it twice
		if len(h.ao.traces) != 1 {
			t.Errorf("%d traces", len(h.ao.traces))
		}
	})
}

// A panic that leaves the plugin ends the CPA process.
func TestPanicStaysInside(t *testing.T) {
	for _, mode := range []string{"open", "closed"} {
		h := start(t, "control: {fail_mode: "+mode+"}\n"+baseClients)
		client := h.g.live.Load().cfg.clients[0]
		h.g.requests["r"] = &request{id: "r", format: "openai", client: client} // without a turn
		out := h.host("response.intercept_after", map[string]any{"RequestID": "r", "Kind": "execution", "SourceFormat": "openai", "Body": []byte(calls("c", "Bash", "{}"))})
		if blocked := strings.Contains(plain(out["Body"]), "unavailable"); blocked != (mode == "closed") {
			t.Errorf("%s: %v", mode, out)
		}
		if h.run(exchange{scope: bankScope, body: hello, reply: says("hi")}) != says("hi") {
			t.Error("the plugin must keep working")
		}
	}
}

func TestBadConfiguration(t *testing.T) {
	for problem, settings := range map[string]string{
		"misspelled setting":   "control: {fail_mod: closed}\n" + baseClients,
		"unknown fail mode":    "control: {fail_mode: maybe}\n" + baseClients,
		"coverage off":         strings.Replace(baseClients, "name: codebuddy", "coverage: off, name: codebuddy", 1),
		"no stream":            strings.Replace(baseClients, "agent_stream_id: stream-bank,", "", 1),
		"no unknown client":    strings.Split(baseClients, "unknown_client")[0],
		"broken pattern":       "observe: {redact: ['(']}\n" + baseClients,
		"placeholder for key":  strings.Replace(baseClients, bankScope, "ReplaceMe", 1),
		"observed though none": strings.Replace(baseClients, "name: codebuddy", "coverage: none, observe: {enabled: true}, name: codebuddy", 1),
		"impossible rate":      "observe: {sample_rate: 10}\n" + baseClients,
	} {
		h := &harness{t: t, ao: start(t, baseClients).ao, g: newGateway()}
		if h.configure(settings) == nil {
			t.Errorf("%s was accepted", problem)
		}
	}
	h := start(t, baseClients)
	before := h.g.live.Load()
	if err := h.configure("nonsense: true\n" + baseClients); err != nil || h.g.live.Load() != before {
		t.Error("a running plugin must keep its configuration")
	}
}

// The settings that the deployment ships must fit this version of the plugin.
func TestShippedSettings(t *testing.T) {
	raw, err := os.ReadFile("../deploy/splunk-ao.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := regexp.MustCompile(`\$\{SCOPE:[^}]+\}`).ReplaceAllString(string(raw), bankScope)
	text = strings.ReplaceAll(text, "${CONTROL}", "true")
	cfg, err := parseConfig([]byte(regexp.MustCompile(`\$\{[^}]+\}`).ReplaceAllString(text, "value")))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.clients) != 2 || cfg.unknown.Coverage != coverFull || !cfg.unknown.checks() {
		t.Errorf("clients %d, unknown %+v", len(cfg.clients), cfg.unknown)
	}
}

func TestDenyInOtherFormats(t *testing.T) {
	h := start(t, baseClients)
	h.ao.decide = on("model-access", match("deny", "no-model"))
	got := h.run(exchange{scope: bankScope, format: "claude", body: `{"messages":[]}`})
	var reply struct{ Error struct{ Message string } }
	if json.Unmarshal([]byte(got), &reply) != nil || !strings.Contains(reply.Error.Message, "no-model") {
		t.Fatalf("client got %s", got)
	}
}
