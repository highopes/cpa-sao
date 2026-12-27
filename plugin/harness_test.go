package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	bankScope  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	buddyScope = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	codexScope = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	otherScope = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
)

const baseClients = `
clients:
  - {name: bank-app, caller_scope: ` + bankScope + `, agent_stream_id: stream-bank, default_agent: supervisor, retriever_tools: [pinecone_retrieval]}
  - {name: codebuddy, caller_scope: ` + buddyScope + `, agent_stream_id: stream-buddy, user_input_tag: user_query}
unknown_client: {agent_stream_id: stream-unknown}
`

// fakeAO stands for both AO services.
type fakeAO struct {
	*httptest.Server
	mu          sync.Mutex
	evaluations []map[string]any
	traces      []fakeTrace
	registered  int
	tokens      int
	decide      func(step map[string]any) (status int, reply map[string]any)
	ingest      func(attempt int) int
	attempts    int
	busy, most  atomic.Int32 // requests at the same time
}

type fakeTrace struct {
	stream string
	raw    string
	spans  []fakeSpan
}

type fakeSpan struct {
	ID, Parent, Name, TraceID string
	Start, End                string
	Failure                   string
	Attributes                map[string]any
}

func (f *fakeAO) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.most.Store(max(f.most.Load(), f.busy.Add(1)))
	defer f.busy.Add(-1)
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	answer := func(status int, reply any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(reply)
	}
	if r.URL.Path != "/api/v1/evaluation" && r.Header.Get("Splunk-AO-API-Key") != "test-key" {
		answer(403, nil)
		return
	}
	switch r.URL.Path {
	case "/api/v1/agents/initAgent":
		f.registered++
		answer(200, map[string]any{})
	case "/api/v1/auth/runtime-token-exchange":
		f.tokens++
		answer(200, map[string]any{"token": fmt.Sprint("token-", f.tokens), "expires_at": time.Now().Add(5 * time.Minute)})
	case "/api/v1/evaluation":
		var in map[string]any
		_ = json.Unmarshal(body, &in)
		f.evaluations = append(f.evaluations, in)
		status, reply := 200, map[string]any{"is_safe": true, "confidence": 1.0, "matches": nil}
		if f.decide != nil {
			step := in["step"].(map[string]any)
			step["token"] = r.Header.Get("Authorization")
			if s, custom := f.decide(step); s != 0 {
				status, reply = s, custom
			}
		}
		answer(status, reply)
	case "/otel/v1/traces":
		f.attempts++
		if f.ingest != nil {
			if status := f.ingest(f.attempts); status != 200 {
				answer(status, nil)
				return
			}
		}
		reader, _ := gzip.NewReader(bytes.NewReader(body))
		plain, _ := io.ReadAll(reader)
		f.traces = append(f.traces, parseTrace(r.Header.Get("logstreamid"), plain))
		answer(200, map[string]any{})
	}
}

func parseTrace(stream string, raw []byte) fakeTrace {
	var in struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []struct {
					TraceID, SpanID, ParentSpanID, Name string
					StartTimeUnixNano, EndTimeUnixNano  string
					Status                              struct{ Message string }
					Attributes                          []struct {
						Key   string
						Value map[string]any
					}
				}
			}
		}
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		panic(err)
	}
	trace := fakeTrace{stream: stream, raw: string(raw)}
	for _, s := range in.ResourceSpans[0].ScopeSpans[0].Spans {
		span := fakeSpan{ID: s.SpanID, Parent: s.ParentSpanID, Name: s.Name, TraceID: s.TraceID, Start: s.StartTimeUnixNano,
			End: s.EndTimeUnixNano, Failure: s.Status.Message, Attributes: map[string]any{}}
		for _, a := range s.Attributes {
			for _, value := range a.Value {
				span.Attributes[a.Key] = value
			}
		}
		trace.spans = append(trace.spans, span)
	}
	return trace
}

// tree draws the hierarchy, which is what people see in AO.
func (f fakeTrace) tree() string {
	var out strings.Builder
	var draw func(parent, indent string)
	draw = func(parent, indent string) {
		for _, s := range f.spans {
			if s.Parent == parent {
				out.WriteString(indent + s.Name + "\n")
				draw(s.ID, indent+"  ")
			}
		}
	}
	draw("", "")
	return out.String()
}

func (f fakeTrace) find(t *testing.T, name string) fakeSpan {
	t.Helper()
	for _, s := range f.spans {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no span %q in\n%s", name, f.tree())
	return fakeSpan{}
}

type harness struct {
	t      *testing.T
	ao     *fakeAO
	g      *gateway
	number int
}

func start(t *testing.T, settings string) *harness {
	t.Helper()
	h := &harness{t: t, ao: &fakeAO{}, g: newGateway()}
	h.ao.Server = httptest.NewServer(h.ao)
	t.Cleanup(h.ao.Close)
	if err := h.configure(settings); err != nil {
		t.Fatal(err)
	}
	h.g.stop() // the tests decide when to export
	<-h.g.stopped
	return h
}

func (h *harness) configure(settings string) error {
	key := filepath.Join(h.t.TempDir(), "key")
	_ = os.WriteFile(key, []byte("test-key\n"), 0o600)
	text := fmt.Sprintf("enabled: true\npriority: 1\nao: {otlp_endpoint: %s/otel/v1/traces, agent_control_url: %s/api/v1, api_key_file: %q, project: p}\n%s",
		h.ao.URL, h.ao.URL, key, settings)
	raw, _ := json.Marshal(map[string]any{"config_yaml": []byte(text), "schema_version": 16})
	_, err := h.g.call("plugin.register", raw)
	return err
}

func (h *harness) host(method string, in map[string]any) map[string]any {
	h.t.Helper()
	raw, _ := json.Marshal(in)
	result, err := h.g.call(method, raw)
	if err != nil {
		h.t.Fatalf("%s: %v", method, err)
	}
	var out map[string]any
	raw, _ = json.Marshal(result)
	_ = json.Unmarshal(raw, &out)
	return out
}

// exchange is one request of a client and what the model answers.
type exchange struct {
	scope   string
	headers map[string]string
	format  string // default openai
	body    string
	reply   string   // complete answer
	chunks  []string // or a stream
	outcome string   // default succeeded
	status  int
}

// run plays an exchange the way CPA does. It returns what the client receives.
func (h *harness) run(e exchange) (got string) {
	h.t.Helper()
	h.number++
	id, trace := fmt.Sprint("request-", h.number), fmt.Sprintf("%08x", h.number)
	headers := http.Header{}
	for name, value := range e.headers {
		headers.Set(name, value)
	}
	if e.format == "" {
		e.format = "openai"
	}
	if e.outcome == "" {
		e.outcome, e.status = "succeeded", 200
	}
	common := map[string]any{"RequestID": id, "SourceFormat": e.format, "RequestedModel": "model-a", "Model": "model-a", "Stream": e.chunks != nil}
	with := func(extra map[string]any) map[string]any {
		for key, value := range common {
			extra[key] = value
		}
		return extra
	}
	before := h.host("request.intercept_before", with(map[string]any{"TraceID": trace, "Headers": headers, "CallerScope": e.scope, "Body": []byte(e.body)}))
	if before["Terminate"] == true {
		h.host("request.complete", with(map[string]any{"Outcome": "rejected", "StatusCode": before["StatusCode"]}))
		return plain(before["ResponseBody"])
	}
	h.host("request.intercept_after", with(map[string]any{}))
	h.host("usage.handle", map[string]any{"RequestID": "another-" + id, "TraceID": trace, "Provider": "bailian", "Model": "model-up",
		"TTFT": 150 * time.Millisecond, "Failed": e.outcome == "failed", "Detail": map[string]any{"InputTokens": 100, "OutputTokens": 7, "TotalTokens": 107, "CachedTokens": 60}})
	if e.reply != "" {
		got = e.reply
		if out := h.host("response.intercept_after", with(map[string]any{"Kind": "execution", "Body": []byte(e.reply), "StatusCode": 200})); out["Body"] != nil {
			got = plain(out["Body"])
		}
	}
	if e.chunks != nil {
		h.host("response.intercept_stream_chunk", with(map[string]any{"ChunkIndex": -1}))
	}
	for i, chunk := range e.chunks {
		out := h.host("response.intercept_stream_chunk", with(map[string]any{"ChunkIndex": i, "Body": []byte(chunk)}))
		if out["DropChunk"] == true {
			continue
		}
		if out["Body"] != nil {
			chunk = plain(out["Body"])
		}
		got += chunk + "\n"
	}
	h.host("request.complete", with(map[string]any{"Outcome": e.outcome, "StatusCode": e.status, "Error": "upstream said no"}))
	return got
}

func plain(encoded any) string {
	var out []byte
	raw, _ := json.Marshal(encoded)
	_ = json.Unmarshal(raw, &out)
	return string(out)
}

// export finishes all turns and returns the traces AO has received.
func (h *harness) export() []fakeTrace {
	h.t.Helper()
	h.g.collect(time.Now(), true)
	h.g.send(context.Background(), time.Now())
	slices.SortFunc(h.ao.traces, func(a, b fakeTrace) int { return strings.Compare(a.spans[0].Start, b.spans[0].Start) })
	return h.ao.traces
}

func (h *harness) one() fakeTrace {
	h.t.Helper()
	traces := h.export()
	if len(traces) != 1 {
		h.t.Fatalf("want one trace, got %d", len(traces))
	}
	return traces[0]
}

// steps lists the evaluations as "step name: input".
func (f *fakeAO) steps() (out []string) {
	for _, e := range f.evaluations {
		step := e["step"].(map[string]any)
		input, _ := json.Marshal(step["input"])
		out = append(out, step["name"].(string)+": "+string(input))
	}
	return out
}

func match(action, name string) map[string]any {
	return map[string]any{"is_safe": action == "observe", "confidence": 1.0, "matches": []any{map[string]any{"action": action, "control_id": 7, "control_name": name,
		"result": map[string]any{"matched": true, "confidence": 0.9, "message": "found"}, "steering_context": map[string]any{"message": "Ask first."}}}}
}

func completion(message, finish string) string {
	return `{"id":"x","object":"chat.completion","model":"model-real","choices":[{"index":0,"message":` + message + `,"finish_reason":"` + finish + `"}],"usage":{"total_tokens":2}}`
}

func says(text string) string {
	return completion(`{"role":"assistant","content":`+quote(text)+`}`, "stop")
}

func calls(id, name, arguments string) string {
	return completion(`{"role":"assistant","content":null,"tool_calls":[`+toolJSON(id, name, arguments)+`]}`, "tool_calls")
}

func toolJSON(id, name, arguments string) string {
	return fmt.Sprintf(`{"id":%q,"type":"function","function":{"name":%q,"arguments":%s}}`, id, name, quote(arguments))
}

func quote(text string) string { return string(encodeJSON(text)) }

func delta(content, finish string) string {
	if finish == "" {
		finish = "null"
	} else {
		finish = quote(finish)
	}
	return `{"id":"x","object":"chat.completion.chunk","model":"model-real","system_fingerprint":"fp","choices":[{"index":0,"delta":` + content + `,"finish_reason":` + finish + `}]}`
}

func wantTree(t *testing.T, got fakeTrace, want string) {
	t.Helper()
	want = strings.TrimPrefix(want, "\n")
	if got.tree() != want {
		t.Fatalf("got\n%s\nwant\n%s", got.tree(), want)
	}
}
