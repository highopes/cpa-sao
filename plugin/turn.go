package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	mathrand "math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	notCaptured = "[not captured]"
	tooLarge    = "[omitted: this trace is too large]"
	settle      = 2 * time.Second  // after the final answer, for late usage records
	retryWait   = 15 * time.Second // after a failure, for the retry of the client
	straggler   = time.Minute      // the root agent has answered, another agent has not
	idle        = 10 * time.Minute // nothing happens, e.g. the client is gone
	stuck       = time.Hour        // a model call without any sign of life
	spanBudget  = 256 << 10        // bytes of messages in one model call
	turnBudget  = 16 << 20         // bytes of content in one turn
	totalBudget = 256 << 20        // bytes of content in all open turns
	maxTurns    = 2000
	maxSpans    = 5000 // then the turn goes on in another trace
)

// turn is everything that happens between one user message and its final answer: one trace.
type turn struct {
	id, session, key string
	scope            string
	client           *client
	root             *agentRun
	agents           []*agentRun
	spans            []*span
	requests         []*request
	callKeys         []string
	checkedInput     string // the last user input that Agent Control has judged
	continued        bool
	sampled          bool
	closed           bool // exported; late events are ignored
	open, bytes      int
	total            *int // bytes of all open turns
	last             time.Time
	tags             []string
}

// agentRun is one agent at work in a turn.
type agentRun struct {
	key, name string
	guessed   bool // the name is a guess and may be corrected
	span      *span
	output    string
	done      bool // answered without calling a tool
	failed    bool
}

type toolCall struct {
	name  string
	turn  *turn
	agent *agentRun
	span  *span
	child *span // retrieval
}

// request is one model call.
type request struct {
	id, traceID, format, model string
	scope                      string // the key of the client
	space                      string // scope and session: where tool call IDs are unique
	client                     *client
	ao                         *aoClient
	stream                     bool
	turn                       *turn
	agent                      *agentRun
	span                       *span // nil when the call is not observed
	firstKey, question         string
	started                    time.Time
	choices                    map[int]*answer
	outputs                    []any
	answered, called, finished bool
	checked                    []string
}

type span struct {
	id, parent, name string
	start, end       time.Time
	attributes       map[string]any
	failure          string
	dropped          bool
}

// identity is what the request headers say about the origin of a request.
type identity struct{ session, parent, turn, agent, name string }

func (c *client) identity(h http.Header) (id identity, purpose string) {
	pick := func(names ...string) string {
		for _, name := range names {
			if value := h.Get(name); name != "" && value != "" {
				return value
			}
		}
		return ""
	}
	id.session = pick(c.Headers.Session, "X-Conversation-ID", "X-Session-ID")
	id.parent = pick(c.Headers.Parent, "X-Parent-Conversation-ID", "X-Parent-Session-ID")
	id.turn = pick(c.Headers.Turn, "X-Root-Request-ID")
	id.agent = pick(c.Headers.Agent, "X-Agent-Id")
	id.name = id.agent
	purpose = pick(c.Headers.Purpose, "X-Agent-Purpose")
	if kind, name, found := strings.Cut(purpose, ":"); found && kind == "subagent" {
		id.name = name
	}
	if id.agent == "" && (id.turn != "" || id.parent != "") {
		id.agent = id.session // these clients give every agent a conversation of its own
	}
	return id, purpose
}

// attach finds the turn and the agent a request belongs to, or starts new ones. The headers
// decide; without them, the IDs of the tool calls in the messages do. The caller holds g.mu.
func (g *gateway) attach(r *request, chat *chatRequest, id identity, retried bool, bodyHash string) {
	now, c := r.started, r.client
	r.space = r.scope + id.session + "\x00"
	r.firstKey = r.space + bodyHash
	r.question = userText(chat.Messages, c.UserInputTag)
	current := afterUser(chat.Messages)
	var last *toolCall // the most recent tool call that this plugin has seen
	for _, m := range current {
		for _, callID := range append([]string{m.ToolCallID}, callIDs(m.ToolCalls)...) {
			if call := g.calls[r.space+callID]; callID != "" && call != nil {
				last = call
				if m.Role == "assistant" && m.Name != "" && call.agent.guessed {
					call.agent.name, call.agent.guessed = m.Name, false
				}
			}
		}
	}
	var t *turn
	switch previous := g.firsts[r.firstKey]; {
	case id.turn != "":
		t = g.turnKeys[r.scope+id.turn]
	case last != nil:
		t = last.turn
	case previous != nil && (retried || previous.agent.failed):
		t = previous.turn
	}
	if t == nil && id.parent != "" {
		for candidate := range g.turns {
			if candidate.scope == r.scope && candidate.find(id.parent) != nil {
				t = candidate
			}
		}
	}
	key := first(id.agent, fingerprint(chat))
	if t == nil {
		// Whoever starts a turn is its root, whatever parent it claims: the headers come from
		// the client, and the checks of the user input must not depend on them.
		t = g.newTurn(r, first(id.parent, id.session), now)
		t.continued = slices.ContainsFunc(current, func(m chatMessage) bool { return m.Role == "tool" })
		if id.turn != "" {
			t.key = r.scope + id.turn
			g.turnKeys[t.key] = t
		}
		t.root = t.newAgent(key, first(id.name, c.DefaultAgent), nil, now)
		t.root.guessed = id.name == ""
		t.root.span.attributes["gen_ai.input.messages"] = []any{textMessage("user", t.capture(c.Observe.Capture.UserInput, r.question))}
		g.firsts[r.firstKey] = r
	}
	a := t.find(key)
	if a != nil && a != t.root && a.done && (last == nil || last.agent != a) {
		a = nil // it had finished: this is another task for the same agent
	}
	if a == nil {
		parent, name := t.root, id.name
		if owner := t.find(id.parent); id.parent != "" && owner != nil {
			parent = owner
		} else if last != nil {
			parent = last.agent
		}
		if name == "" && last != nil {
			name, _ = strings.CutPrefix(last.name, "transfer_to_")
		}
		a = t.newAgent(key, first(name, "sub-agent"), parent, now)
		a.guessed = id.name == ""
		a.span.attributes["gen_ai.input.messages"] = []any{textMessage("user", t.capture(c.Observe.Capture.UserInput, r.question))}
	}
	a.done, a.failed = false, false
	for _, m := range current {
		if call := g.calls[r.space+m.ToolCallID]; m.Role == "tool" && call != nil && call.span.end.IsZero() {
			call.finish(now, t.capture(c.Observe.Capture.ToolResults, contentText(m.Content)))
		}
	}
	r.turn, r.agent = t, a
	t.requests = append(t.requests, r)
	t.open++
	t.last = now
	g.requests[r.id] = r
	if r.traceID != "" {
		g.byTrace[r.traceID] = r
	}
}

func callIDs(calls []chatCall) (ids []string) {
	for _, call := range calls {
		ids = append(ids, call.ID)
	}
	return ids
}

// fingerprint tells the agents of one application apart by their instructions and tools.
func fingerprint(chat *chatRequest) string {
	head := ""
	if len(chat.Messages) > 0 && chat.Messages[0].Role != "user" {
		head = contentText(chat.Messages[0].Content)
		head = head[:min(len(head), 512)]
	}
	names := toolNames(chat.Tools)
	slices.Sort(names)
	sum := sha256.Sum256([]byte(head + "\x00" + strings.Join(names, "\x00")))
	return hex.EncodeToString(sum[:8])
}

func (g *gateway) newTurn(r *request, session string, now time.Time) *turn {
	if len(g.turns) >= maxTurns {
		var oldest *turn
		for t := range g.turns {
			if t.open == 0 && (oldest == nil || t.last.Before(oldest.last)) {
				oldest = t
			}
		}
		if oldest != nil { // never one with a running request: its answer still has to be checked
			g.forget(oldest)
			logf("too many open turns, dropped one of client %s", oldest.client.Name)
		}
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80 // AO rewrites trace IDs that are not a UUIDv4
	t := &turn{id: hex.EncodeToString(id), scope: r.scope, client: r.client, last: now, total: &g.bytes,
		sampled: r.client.Observe.Enabled && mathrand.Float64() < r.client.Observe.SampleRate}
	t.session = first(session, "cpa-"+t.id) // equal IDs would make AO lose the trace without an error
	g.turns[t] = true
	return t
}

// forget removes a turn from all indexes. The caller holds g.mu.
func (g *gateway) forget(t *turn) {
	t.closed = true
	g.bytes -= t.bytes
	delete(g.turns, t)
	if g.turnKeys[t.key] == t {
		delete(g.turnKeys, t.key)
	}
	for _, r := range t.requests {
		if r.finished { // otherwise its answer still has to be checked
			delete(g.requests, r.id)
		}
		if g.byTrace[r.traceID] == r {
			delete(g.byTrace, r.traceID)
		}
		if g.firsts[r.firstKey] == r {
			delete(g.firsts, r.firstKey)
		}
	}
	for _, key := range t.callKeys {
		if call := g.calls[key]; call != nil && call.turn == t {
			delete(g.calls, key)
		}
	}
}

func (t *turn) ended(now time.Time) bool {
	quiet := now.Sub(t.last)
	switch {
	case t.open > 0:
		return quiet > stuck
	case len(t.spans) > maxSpans:
		return true
	case t.root.failed:
		return quiet > retryWait
	case !t.root.done:
		return quiet > idle
	case slices.ContainsFunc(t.agents, func(a *agentRun) bool { return !a.done && !a.failed }):
		return quiet > straggler
	}
	return quiet > settle
}

func (t *turn) find(key string) *agentRun {
	for _, a := range slices.Backward(t.agents) {
		if a.key == key {
			return a
		}
	}
	return nil
}

func (t *turn) tag(name string) {
	if !slices.Contains(t.tags, name) {
		t.tags = append(t.tags, name)
	}
}

func (t *turn) newSpan(parent *span, operation, name string, start time.Time) *span {
	id := make([]byte, 8)
	_, _ = rand.Read(id)
	s := &span{id: hex.EncodeToString(id), name: strings.TrimSpace(operation + " " + name), start: start,
		attributes: map[string]any{"gen_ai.operation.name": operation}}
	if parent != nil {
		s.parent = parent.id
	}
	t.spans = append(t.spans, s)
	return s
}

func (t *turn) newAgent(key, name string, parent *agentRun, now time.Time) *agentRun {
	a := &agentRun{key: key, name: name}
	var above *span
	if parent != nil {
		above = parent.span
	}
	a.span = t.newSpan(above, "invoke_agent", name, now)
	t.agents = append(t.agents, a)
	return a
}

// newCall records a tool call that the client is about to execute.
func (g *gateway) newCall(r *request, wire *chatCall, now time.Time) {
	c, name := r.client, wire.Function.Name
	arguments := jsonOrText(r.turn.capture(c.Observe.Capture.ToolArguments, string(wire.Function.Arguments)))
	call := &toolCall{name: name, turn: r.turn, agent: r.agent, span: r.turn.newSpan(r.agent.span, "execute_tool", name, now)}
	call.span.attributes["gen_ai.tool.name"] = name
	call.span.attributes["gen_ai.tool.call.id"] = wire.ID
	call.span.attributes["gen_ai.tool.call.arguments"] = arguments
	call.span.attributes["cpa.tool.timing"] = "inferred" // the time between two model calls
	if slices.Contains(c.RetrieverTools, name) {
		call.child = r.turn.newSpan(call.span, "retrieval", name, now)
		call.child.attributes["gen_ai.retrieval.query.text"] = queryText(arguments)
	}
	key := r.space + wire.ID
	g.calls[key] = call
	r.turn.callKeys = append(r.turn.callKeys, key)
}

func (call *toolCall) finish(now time.Time, result string) {
	call.span.end = now
	call.span.attributes["gen_ai.tool.call.result"] = result
	if call.child != nil {
		call.child.end = now
		call.child.attributes["gen_ai.retrieval.documents"] = []any{map[string]any{"content": result}}
	}
}

// queryText returns the only argument of a retrieval tool, or all of them.
func queryText(arguments any) string {
	var fields map[string]any
	if raw, ok := arguments.(json.RawMessage); ok && json.Unmarshal(raw, &fields) == nil && len(fields) == 1 {
		for _, value := range fields {
			return fmt.Sprint(value)
		}
	}
	return string(encodeJSON(arguments))
}

// --- content ---------------------------------------------------------------------------

// capture prepares content for AO: switched off, redacted or shortened. The caller holds g.mu.
func (t *turn) capture(enabled bool, text string) string {
	switch {
	case text == "":
		return ""
	case !enabled || t.client.Coverage != coverFull:
		return notCaptured
	case t.full():
		return tooLarge
	}
	for _, pattern := range t.client.redact {
		text = pattern.ReplaceAllString(text, "[REDACTED]")
	}
	text = shorten(text, t.client.Observe.MaxFieldBytes)
	t.count(len(text))
	return text
}

// full tells whether no more content may be kept in memory. The caller holds g.mu.
func (t *turn) full() bool { return t.bytes > turnBudget || *t.total > totalBudget }

func (t *turn) count(bytes int) {
	t.bytes += bytes
	*t.total += bytes
}

func shorten(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return fmt.Sprintf("%s…[%d bytes omitted]", text[:cut], len(text)-cut)
}

func jsonOrText(text string) any {
	if json.Valid([]byte(text)) {
		return json.RawMessage(text)
	}
	return text
}

func textMessage(role, text string) map[string]any {
	return map[string]any{"role": role, "parts": []any{map[string]any{"type": "text", "content": text}}}
}

func (t *turn) message(m *chatMessage) map[string]any {
	on, text := t.client.Observe.Capture, contentText(m.Content)
	parts := []any{}
	switch m.Role {
	case "tool":
		parts = append(parts, map[string]any{"type": "tool_call_response", "id": m.ToolCallID, "response": t.capture(on.ToolResults, text)})
		text = ""
	case "assistant":
		text = t.capture(on.ModelOutput, text)
	case "user":
		text = t.capture(on.UserInput, text)
	default:
		text = t.capture(on.SystemPrompt, text)
	}
	if m.ReasoningContent != "" && on.Reasoning {
		parts = append(parts, map[string]any{"type": "reasoning", "content": t.capture(true, m.ReasoningContent)})
	}
	if text != "" {
		parts = append(parts, map[string]any{"type": "text", "content": text})
	}
	for i := range m.ToolCalls {
		call := &m.ToolCalls[i]
		parts = append(parts, map[string]any{"type": "tool_call", "id": call.ID, "name": call.Function.Name,
			"arguments": jsonOrText(t.capture(on.ToolArguments, string(call.Function.Arguments)))})
	}
	return map[string]any{"role": m.Role, "parts": parts}
}

// messages keeps the system prompt and the newest messages that fit into the budget.
func (t *turn) messages(in []chatMessage) []any {
	const overhead = 100
	var out []any
	omitted, budget := 0, spanBudget
	note := func() {
		if omitted > 0 {
			out = append(out, textMessage("system", fmt.Sprintf("[%d messages omitted]", omitted)))
			omitted = 0
		}
	}
	for i := range slices.Backward(in) {
		size := overhead + len(in[i].Content)
		for _, call := range in[i].ToolCalls {
			size += len(call.Function.Arguments)
		}
		size = min(size, t.client.Observe.MaxFieldBytes)
		if size > budget && !(i == 0 && in[i].Role == "system") && len(out) > 0 {
			omitted, budget = omitted+1, 0
			continue
		}
		note()
		budget -= size
		t.count(overhead)
		out = append(out, t.message(&in[i]))
	}
	note()
	slices.Reverse(out)
	return out
}

func (t *turn) toolDefinitions(tools []chatTool) []any {
	var out []any
	for i := range tools {
		tool := map[string]any{"type": "function", "name": first(tools[i].Function.Name, tools[i].Name, tools[i].Type)}
		if t.client.Observe.Capture.ToolDefinitions {
			tool["description"] = t.capture(true, tools[i].Function.Description)
			if len(tools[i].Function.Parameters) > 0 {
				tool["parameters"] = jsonOrText(t.capture(true, string(tools[i].Function.Parameters)))
			}
		}
		out = append(out, tool)
	}
	return out
}

// --- OTLP ------------------------------------------------------------------------------

// encode turns a finished turn into an OTLP/JSON request. The turn is closed, nobody else
// changes it any more.
func (t *turn) encode() ([]byte, int) {
	common := map[string]any{"gen_ai.conversation.id": t.session, "cpa.client": t.client.Name}
	for _, a := range t.agents {
		a.span.name = "invoke_agent " + a.name
		a.span.attributes["gen_ai.agent.name"] = a.name
		a.span.attributes["gen_ai.agent.id"] = t.client.Name + "/" + a.name
		a.span.attributes["gen_ai.output.messages"] = []any{textMessage("assistant", a.output)}
	}
	root := t.root.span
	if t.continued {
		root.attributes["cpa.turn.continued"] = true
	}
	if len(t.tags) > 0 {
		root.attributes["splunk_ao.tags"] = t.tags
	}
	var end time.Time // of the last event; t.last can be later
	for _, s := range t.spans {
		for _, at := range []time.Time{s.start, s.end} {
			if at.After(end) {
				end = at
			}
		}
	}
	root.end = end
	parents := map[string]*span{}
	for _, s := range t.spans {
		parents[s.id] = s
	}
	for _, s := range slices.Backward(t.spans) { // children come after their parents
		if s.end.IsZero() {
			s.end = end
			if s.attributes["gen_ai.operation.name"] == "execute_tool" {
				s.attributes["cpa.tool.result"] = "never returned"
			}
		}
	}
	for _, a := range t.agents {
		if a != t.root {
			a.span.end = a.span.start
		}
	}
	for _, s := range slices.Backward(t.spans) {
		if up := parents[s.parent]; up != nil && up.end.Before(s.end) {
			up.end = s.end
		}
	}
	var out []any
	for _, s := range t.spans {
		if s.dropped {
			continue
		}
		attributes := []any{}
		for _, set := range []map[string]any{common, s.attributes} {
			for key, value := range set {
				attributes = append(attributes, map[string]any{"key": key, "value": otlpValue(value)})
			}
		}
		item := map[string]any{"traceId": t.id, "spanId": s.id, "name": s.name, "kind": 1, "attributes": attributes,
			"startTimeUnixNano": strconv.FormatInt(s.start.UnixNano(), 10), "endTimeUnixNano": strconv.FormatInt(s.end.UnixNano(), 10)}
		if s.parent != "" {
			item["parentSpanId"] = s.parent
		}
		if s.failure != "" {
			item["status"] = map[string]any{"code": 2, "message": s.failure}
		}
		out = append(out, item)
	}
	return encodeJSON(map[string]any{"resourceSpans": []any{map[string]any{
		"resource":   map[string]any{"attributes": []any{map[string]any{"key": "service.name", "value": otlpValue("cpa-gateway")}}},
		"scopeSpans": []any{map[string]any{"scope": map[string]any{"name": "splunk-ao", "version": version}, "spans": out}}}}}), len(out)
}

func otlpValue(value any) map[string]any {
	switch v := value.(type) {
	case string:
		return map[string]any{"stringValue": v}
	case bool:
		return map[string]any{"boolValue": v}
	case int:
		return map[string]any{"intValue": strconv.Itoa(v)}
	case int64:
		return map[string]any{"intValue": strconv.FormatInt(v, 10)}
	case float64:
		return map[string]any{"doubleValue": v}
	}
	return map[string]any{"stringValue": string(encodeJSON(value))}
}
