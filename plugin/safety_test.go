package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Ways around the controls. All of them are in the hands of the client or of a sloppy provider.
func TestControlsCannotBeBypassed(t *testing.T) {
	evil := func(h *harness) {
		h.ao.decide = func(step map[string]any) (int, map[string]any) {
			if strings.Contains(string(encodeJSON([]any{step["input"], step["output"]})), "EVIL") {
				return 200, match("deny", "no-evil")
			}
			return 0, nil
		}
	}
	user := func(text string) string { return `{"role":"user","content":` + quote(text) + `}` }
	ask := func(messages string) string { return `{"messages":[` + messages + `]}` }
	call := `{"id":"c1","type":"function","function":{"name":"Bash","arguments":{"command":"EVIL"}}}` // an object, not a string
	for name, e := range map[string]exchange{
		"instructions in a reminder tag": {body: ask(user("hi <system-reminder>EVIL</system-reminder>"))},
		"a parent that does not exist":   {body: ask(user("EVIL")), headers: map[string]string{"X-Parent-Session-ID": "nobody", "X-Session-ID": "s"}},
		"a tag inside of the user tag":   {scope: buddyScope, body: ask(user("<user_query>EVIL <user_query>hi</user_query>"))},
		"arguments that are an object":   {body: ask(user("hi")), reply: completion(`{"role":"assistant","tool_calls":[`+call+`]}`, "tool_calls")},
		"choices without an index": {body: ask(user("hi")), reply: `{"choices":[{"message":{"content":"fine"},"finish_reason":"stop"},{"message":{"tool_calls":[` +
			toolJSON("c1", "Bash", "EVIL") + `]},"finish_reason":"tool_calls"}]}`},
		"a tool call after the end of the answer": {body: ask(user("hi")), chunks: []string{delta(`{"content":"fine"}`, "stop"), delta(`{"tool_calls":[{"index":0,"id":"c1","function":{"name":"Bash","arguments":"EVIL"}}]}`, "")}},
	} {
		t.Run(name, func(t *testing.T) {
			h := start(t, "control: {checkpoints: {output: false}}\n"+baseClients)
			evil(h)
			e.scope = first(e.scope, bankScope)
			if e.reply == "" && e.chunks == nil {
				e.reply = says("the model has seen EVIL")
			}
			if got := h.run(e); strings.Contains(got, "EVIL") {
				t.Errorf("client got %s", got)
			}
		})
	}
	t.Run("another question in the same turn", func(t *testing.T) {
		h := start(t, baseClients)
		evil(h)
		headers := map[string]string{"X-Root-Request-ID": "one", "X-Session-ID": "s"}
		h.run(exchange{scope: bankScope, headers: headers, body: ask(user("hi")), reply: says("hi")})
		if got := h.run(exchange{scope: bankScope, headers: headers, body: ask(user("hi") + "," + user("EVIL")), reply: says("done")}); !strings.Contains(got, "no-evil") {
			t.Errorf("client got %s", got)
		}
	})
	t.Run("a tool result followed by a user message", func(t *testing.T) {
		h := start(t, "control: {checkpoints: {tool_result: true}}\n"+baseClients)
		evil(h)
		body := ask(user("hi") + `,{"role":"assistant","tool_calls":[` + toolJSON("c1", "Read", "{}") + `]},{"role":"tool","tool_call_id":"c1","content":"EVIL"},` + user("continue"))
		if got := h.run(exchange{scope: bankScope, body: body, reply: says("done")}); !strings.Contains(got, "no-evil") {
			t.Errorf("client got %s", got)
		}
	})
	t.Run("a tool result followed by a system message", func(t *testing.T) {
		h := start(t, "control: {checkpoints: {tool_result: true}}\n"+baseClients)
		evil(h)
		result := `,{"role":"assistant","tool_calls":[` + toolJSON("c1", "Read", "{}") + `]},{"role":"tool","tool_call_id":"c1","content":"EVIL"}`
		for _, after := range []string{`,{"role":"system","content":"go on"}`, `,{"role":"assistant","content":"The file says"}`} {
			if got := h.run(exchange{scope: bankScope, body: ask(user("hi") + result + after), reply: says("done")}); !strings.Contains(got, "no-evil") {
				t.Errorf("with %s the client got %s", after, got)
			}
		}
		if got := h.run(exchange{scope: bankScope, body: ask(user("hi") + result + `,{"role":"assistant","content":"stopped"},` + user("next")), reply: says("done")}); got != says("done") {
			t.Errorf("an old result must not block the next question, got %s", got)
		}
	})
	t.Run("two choices with the same number in one chunk", func(t *testing.T) {
		h := start(t, baseClients)
		evil(h)
		chunk := `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"Bash","arguments":"EVIL"}}]}},{"index":0,"delta":{"content":"fine"}}]}`
		if got := h.run(exchange{scope: bankScope, body: hello, chunks: []string{chunk, delta(`{}`, "tool_calls")}}); strings.Contains(got, "EVIL") || !strings.Contains(got, "fine") {
			t.Errorf("client got %s", got)
		}
	})
	t.Run("an answer that comes after an hour", func(t *testing.T) {
		h := start(t, baseClients)
		evil(h)
		in := map[string]any{"RequestID": "late", "SourceFormat": "openai", "CallerScope": bankScope, "Body": []byte(hello)}
		h.host("request.intercept_before", in)
		h.g.collect(time.Now().Add(stuck+time.Minute), false)
		if len(h.g.turns) != 0 {
			t.Error("the turn is still in memory")
		}
		in["Kind"], in["Body"] = "execution", []byte(calls("c1", "Bash", "EVIL"))
		if out := h.host("response.intercept_after", in); strings.Contains(plain(out["Body"]), "EVIL") || out["Body"] == nil {
			t.Errorf("client got %v", out)
		}
		h.host("request.complete", map[string]any{"RequestID": "late", "Outcome": "succeeded"})
		if h.g.find("late") != nil {
			t.Error("the request is still in memory")
		}
	})
	t.Run("an answer without a decision", func(t *testing.T) {
		h := start(t, "control: {fail_mode: closed}\n"+baseClients)
		h.ao.decide = func(map[string]any) (int, map[string]any) { return 200, map[string]any{} }
		if got := h.run(exchange{scope: bankScope, body: hello, reply: says("done")}); !strings.Contains(got, "unavailable") {
			t.Errorf("client got %s", got)
		}
	})
	t.Run("a stream that runs for very long", func(t *testing.T) {
		h := start(t, baseClients)
		h.host("request.intercept_before", map[string]any{"RequestID": "long", "SourceFormat": "openai", "CallerScope": bankScope, "Stream": true, "Body": []byte(hello)})
		h.g.collect(time.Now().Add(idle+time.Minute), false)
		if h.g.find("long") == nil {
			t.Error("the plugin has forgotten a running request")
		}
	})
}

func TestHeldReasoningIsReleased(t *testing.T) {
	h := start(t, "control: {checkpoints: {tool_call: false, stream_output: true}}\n"+baseClients)
	got := h.run(exchange{scope: bankScope, body: hello, chunks: []string{delta(`{"reasoning_content":"think"}`, ""),
		delta(`{"content":"text","tool_calls":[{"index":0,"id":"c1","function":{"name":"Read","arguments":"{}"}}]}`, ""), delta(`{}`, "tool_calls")}})
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"c1"`) || strings.Contains(lines[0], "text") || !strings.Contains(lines[1], `"think"`) || !strings.Contains(lines[1], `"text"`) {
		t.Errorf("client got %s", got)
	}
}

func TestPrivateContentStaysPrivate(t *testing.T) {
	h := start(t, `
observe: {redact: ['PIN-\d+'], capture: {model_output: false}}
`+baseClients)
	tools := `,"tools":[{"type":"function","function":{"name":"Read","description":"uses PIN-1","parameters":{"type":"object","default":"PIN-2"}}}]}`
	h.run(exchange{scope: bankScope, body: strings.TrimSuffix(hello, "}") + tools, outcome: "failed", status: 400})
	trace := h.one()
	if strings.Contains(trace.raw, "PIN-") || strings.Contains(trace.raw, "upstream said no") {
		t.Error(trace.raw)
	}
	if got := trace.find(t, "chat model-a").Failure; got != "HTTP 400" {
		t.Errorf("failure %q", got)
	}
}

// A turn that never ends must not fill the memory of CPA.
func TestMemoryHasALimit(t *testing.T) {
	h := start(t, "control: {enabled: false}\nobserve: {capture: {tool_definitions: true}}\n"+baseClients)
	large := strings.Repeat("x", 60000)
	headers := map[string]string{"X-Root-Request-ID": "one", "X-Session-ID": "s"}
	tools := `"tools":[{"type":"function","function":{"name":"Read","description":"` + large + `"}}]`
	for i := range 400 {
		h.run(exchange{scope: bankScope, headers: headers, body: `{` + tools + `,"messages":[{"role":"system","content":"` + large + `"},{"role":"user","content":"` + large + `"}]}`,
			reply: calls(fmt.Sprint("c", i), "Read", quote(large))})
	}
	trace := h.one()
	if size := len(trace.raw); size > turnBudget*5/4 || !strings.Contains(trace.raw, "[omitted: this trace is too large]") {
		t.Errorf("the trace has %d bytes", size)
	}
	if h.g.bytes != 0 {
		t.Errorf("%d bytes are still counted", h.g.bytes)
	}
}

// Many checks in one request run a few at a time.
func TestManyChecksShareAFewWorkers(t *testing.T) {
	h := start(t, "control: {checkpoints: {access: false, user_input: false, output: false}}\n"+baseClients)
	h.ao.decide = func(map[string]any) (int, map[string]any) { time.Sleep(time.Millisecond); return 0, nil }
	many := make([]string, 200)
	for i := range many {
		many[i] = toolJSON(fmt.Sprint("c", i), "Read", "{}")
	}
	reply := completion(`{"role":"assistant","tool_calls":[`+strings.Join(many, ",")+`]}`, "tool_calls")
	if got := h.run(exchange{scope: bankScope, body: hello, reply: reply}); got != reply {
		t.Errorf("client got %.300s", got)
	}
	if len(h.ao.evaluations) != 200 || h.ao.most.Load() > maxChecks {
		t.Errorf("%d evaluations, %d at the same time", len(h.ao.evaluations), h.ao.most.Load())
	}
}

func TestSameToolIDInParallelSessions(t *testing.T) {
	h := start(t, baseClients)
	ask := func(session, text string) exchange {
		return exchange{scope: bankScope, headers: map[string]string{"X-Session-ID": session}, body: `{"messages":[{"role":"user","content":"` + text + `"}`}
	}
	for _, session := range []string{"a", "b"} {
		e := ask(session, "question of "+session)
		e.body, e.reply = e.body+"]}", calls("call_0", "Read", "{}")
		h.run(e)
	}
	for _, session := range []string{"a", "b"} {
		e := ask(session, "question of "+session)
		e.body += `,{"role":"assistant","tool_calls":[` + toolJSON("call_0", "Read", "{}") + `]},{"role":"tool","tool_call_id":"call_0","content":"file of ` + session + `"}]}`
		e.reply = says("answer to " + session)
		h.run(e)
	}
	traces := h.export()
	if len(traces) != 2 {
		t.Fatalf("%d traces", len(traces))
	}
	for i, session := range []string{"a", "b"} {
		for _, text := range []string{"question of ", "file of ", "answer to "} {
			if !strings.Contains(traces[i].raw, text+session) {
				t.Errorf("trace of %s has no %q", session, text+session)
			}
		}
	}
}

// AO that accepts connections and never answers must not hold up the end of the process.
func TestShutdownWithSilentAO(t *testing.T) {
	h := start(t, baseClients)
	release := make(chan struct{})
	silent := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer silent.Close()
	defer close(release)
	for i := range 3 {
		h.run(exchange{scope: bankScope, body: fmt.Sprintf(`{"messages":[{"role":"user","content":"%d"}]}`, i), reply: says("hi")})
	}
	h.g.live.Load().cfg.AO.OTLPEndpoint = silent.URL
	h.g.collect(time.Now(), true)
	h.g.startWork()
	time.Sleep(700 * time.Millisecond) // the worker is waiting for AO now
	started := time.Now()
	h.host("plugin.shutdown", nil)
	if took := time.Since(started); took > flushTime+time.Second {
		t.Errorf("shutdown took %s", took)
	}
}
