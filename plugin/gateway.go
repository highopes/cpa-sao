package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var version = "dev" // set by the build

var logger = log.New(os.Stderr, "splunk-ao: ", log.LstdFlags|log.Lmsgprefix)

// logf never gets prompts, answers, tool data or keys.
func logf(format string, args ...any) { logger.Printf(format, args...) }

// gateway is the state of the plugin. CPA calls it from many goroutines.
type gateway struct {
	live     atomic.Pointer[live]
	mu       sync.Mutex
	turns    map[*turn]bool
	turnKeys map[string]*turn     // by the turn header of the client
	calls    map[string]*toolCall // by tool call ID
	firsts   map[string]*request  // by the body of the first request of a turn, to recognise retries
	requests map[string]*request  // by CPA request ID
	byTrace  map[string]*request  // by CPA trace ID; usage records carry no other common ID
	bytes    int                  // of content in all open turns
	batches  []*batch
	retryAt  time.Time // AO is not available before
	stop     context.CancelFunc
	stopped  chan struct{}
}

// live is what a new configuration replaces.
type live struct {
	raw []byte
	cfg *config
	ao  *aoClient
}

// batch is one finished trace on its way to AO.
type batch struct {
	client   *client
	body     []byte
	spans    int
	attempts int
}

const (
	maxChecks   = 16 // evaluations at the same time in one request
	maxBatches  = 200
	maxWaiting  = 64 << 20 // bytes of traces waiting for AO
	maxAttempts = 6
	flushTime   = 8 * time.Second
)

var plugin = newGateway()

func newGateway() *gateway {
	return &gateway{turns: map[*turn]bool{}, turnKeys: map[string]*turn{}, calls: map[string]*toolCall{},
		firsts: map[string]*request{}, requests: map[string]*request{}, byTrace: map[string]*request{}}
}

func call(method string, raw []byte) (any, error) { return plugin.call(method, raw) }

// call is the only entry from CPA. A panic must not leave it: it would end the CPA process.
func (g *gateway) call(method string, raw []byte) (result any, err error) {
	defer func() {
		if problem := recover(); problem != nil {
			logf("panic in %s: %v\n%s", method, problem, debug.Stack())
			result, err = g.afterPanic(method, raw), nil
		}
	}()
	switch method {
	case "plugin.register", "plugin.reconfigure":
		return g.configure(raw)
	case "plugin.shutdown":
		g.shutdown()
	case "request.intercept_before":
		return g.beforeRequest(raw)
	case "response.intercept_after":
		return g.onResponse(raw)
	case "response.intercept_stream_chunk":
		return g.onChunk(raw)
	case "request.complete":
		return nil, g.onComplete(raw)
	case "usage.handle":
		return nil, g.onUsage(raw)
	}
	return nil, nil
}

// afterPanic applies fail_mode. CPA itself lets everything pass when a plugin fails.
func (g *gateway) afterPanic(method string, raw []byte) any {
	now := g.live.Load()
	if now == nil {
		return nil
	}
	var in hostRequest
	_ = json.Unmarshal(raw, &in)
	c := now.cfg.identify(in.CallerScope, in.Headers.Get("User-Agent"))
	if method != "request.intercept_before" {
		r := g.find(in.RequestID)
		if r == nil {
			return nil
		}
		c = r.client
	}
	if !c.checks() || !c.closed() {
		return nil
	}
	switch method {
	case "request.intercept_before":
		return terminate(c, in.SourceFormat, in.RequestedModel, unavailable, in.Stream)
	case "response.intercept_after":
		body, _ := denyBody(in.SourceFormat, in.RequestedModel, unavailable, false)
		return map[string]any{"Body": body}
	case "response.intercept_stream_chunk":
		return map[string]any{"DropChunk": true}
	}
	return nil
}

func (g *gateway) configure(raw []byte) (any, error) {
	var in struct {
		ConfigYAML []byte `json:"config_yaml"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	registration := map[string]any{"schema_version": 16,
		"metadata": map[string]string{"Name": "splunk-ao", "Version": version, "Author": "highopes", "GitHubRepository": "https://github.com/highopes/cpa-sao"},
		"capabilities": map[string]bool{"request_interceptor": true, "request_interceptor_omit_body_after": true,
			"response_interceptor": true, "response_interceptor_omit_request_bodies": true, "response_stream_interceptor": true,
			"stream_chunk_omit_request_bodies_on_header_init": true, "request_lifecycle_plugin": true, "usage_plugin": true}}
	if now := g.live.Load(); now != nil && bytes.Equal(now.raw, in.ConfigYAML) {
		return registration, nil // CPA repeats the configuration several times when it starts
	}
	next := &live{raw: in.ConfigYAML}
	var err error
	if next.cfg, err = parseConfig(in.ConfigYAML); err == nil {
		if _, err = next.cfg.apiKey(); err == nil {
			next.ao, err = newAOClient(next.cfg)
		}
	}
	if err != nil {
		logf("configuration rejected: %v", err)
		if g.live.Load() != nil { // keep working with the previous configuration
			return registration, nil
		}
		return nil, err
	}
	starting := g.live.Swap(next) == nil
	for _, c := range append(slices.Clone(next.cfg.clients), next.cfg.unknown) {
		logf("client %s: coverage %s, checks %+v, fail %s", c.Name, c.Coverage, c.Control.Checkpoints, c.Control.FailMode)
		if c.checks() {
			go guard("registration", func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := next.ao.register(ctx, c); err != nil {
					logf("Agent Control does not know %s yet, will retry on the next check: %v", c.AgentName, err)
				}
			})
		}
	}
	if starting {
		g.startWork()
	}
	return registration, nil
}

// locked runs a step on the shared state. The lock is released even after a panic: a lock left
// behind would stop all traffic.
func (g *gateway) locked(do func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	do()
}

func (g *gateway) find(requestID string) (r *request) {
	g.locked(func() { r = g.requests[requestID] })
	return r
}

// guard runs one step of a background goroutine without letting a panic out.
func guard(what string, do func()) {
	defer func() {
		if problem := recover(); problem != nil {
			logf("panic in %s: %v\n%s", what, problem, debug.Stack())
		}
	}()
	do()
}

// --- requests --------------------------------------------------------------------------

// hostRequest holds the fields used from the calls of CPA. Other fields, above all the body,
// are read only when they are needed.
type hostRequest struct {
	RequestID, TraceID, SourceFormat, RequestedModel, CallerScope string
	Stream                                                        bool
	Headers                                                       http.Header
}

type hostBody struct {
	Body       []byte
	ChunkIndex int
	Kind       string
}

const unavailable = "[Splunk AO] Blocked: the control check is unavailable, please try again later."

func terminate(c *client, format, model, text string, stream bool) map[string]any {
	body, contentType := denyBody(format, model, text, stream)
	status := c.Control.DenyStatus
	if format != "openai" {
		status = http.StatusForbidden // no valid answer can be written in the other formats yet
	}
	return map[string]any{"Terminate": true, "StatusCode": status, "ResponseBody": body,
		"ResponseHeaders": http.Header{"Content-Type": {contentType}}}
}

func (g *gateway) beforeRequest(raw []byte) (any, error) {
	started := time.Now()
	now := g.live.Load()
	var in hostRequest
	if err := json.Unmarshal(raw, &in); err != nil || now == nil {
		return nil, err
	}
	c := now.cfg.identify(in.CallerScope, in.Headers.Get("User-Agent"))
	if !c.active() {
		return nil, nil
	}
	if g.find(in.RequestID) != nil {
		return nil, nil // CPA tries another credential
	}
	r := &request{ao: now.ao, id: in.RequestID, traceID: in.TraceID, scope: in.CallerScope + "\x00", format: in.SourceFormat, model: in.RequestedModel,
		client: c, stream: in.Stream, started: started, choices: map[int]*answer{}}
	var chat chatRequest
	var bodyHash string
	if c.Coverage == coverFull || c.checks() {
		var body hostBody
		if err := json.Unmarshal(raw, &body); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(body.Body, &chat) // a field of an unexpected type leaves the rest usable
		sum := sha256.Sum256(body.Body)
		bodyHash = hex.EncodeToString(sum[:])
	}
	id, purpose := c.identity(in.Headers)
	retried := in.Headers.Get("X-Stainless-Retry-Count")

	points, steps, checkUser := c.Control.Checkpoints, []step{}, false
	g.locked(func() {
		g.attach(r, &chat, id, retried != "" && retried != "0", bodyHash)
		g.describe(r, &chat, purpose, in.Headers.Get("User-Agent"))
		checkUser = points.UserInput && r.agent == r.turn.root && r.question != "" && r.question != r.turn.checkedInput
		if points.Access {
			s := stepAccess
			s.Input = map[string]any{"client": c.Name, "model": r.model, "agent": r.agent.name, "tools": toolNames(chat.Tools)}
			steps = append(steps, s)
		}
	})
	if checkUser {
		s := stepUserInput
		s.Input = r.question
		steps = append(steps, s)
	}
	for i, m := range slices.Backward(chat.Messages) { // the tool results since the last answer of the model
		if !points.ToolResult || m.Role == "assistant" && i < len(chat.Messages)-1 { // the last message can be the start of the next answer
			break
		}
		if m.Role == "tool" {
			s := stepToolResult
			s.Input = contentText(m.Content)
			steps = append(steps, s)
		}
	}
	blocked, failed := g.check(r, steps)
	g.mu.Lock()
	defer g.mu.Unlock()
	if checkUser && !failed {
		r.turn.checkedInput = r.question
	}
	if blocked == "" {
		r.span.start = time.Now() // the checks are not part of the model call
		return nil, nil
	}
	r.span.dropped = true // the model is never called
	r.answered, r.agent.done, r.agent.output = true, true, blocked
	return terminate(c, r.format, r.model, blocked, r.stream), nil
}

// describe starts the span of the model call. The caller holds g.mu.
func (g *gateway) describe(r *request, chat *chatRequest, purpose, userAgent string) {
	c, on := r.client, r.client.Observe
	r.span = r.turn.newSpan(r.agent.span, "chat", r.model, r.started)
	r.span.dropped = slices.Contains(on.ExcludeModels, r.model) || slices.Contains(on.ExcludePurposes, purpose)
	r.turn.root.span.attributes["cpa.user_agent"] = userAgent
	set := r.span.attributes
	set["gen_ai.request.model"], set["cpa.request_id"], set["cpa.stream"] = r.model, r.traceID, r.stream
	if chat.Temperature != nil {
		set["gen_ai.request.temperature"] = *chat.Temperature
	}
	if purpose != "" {
		set["cpa.agent.purpose"] = purpose
	}
	if c.Coverage != coverFull || r.span.dropped {
		return
	}
	if r.format != "openai" {
		set["gen_ai.input.messages"] = []any{textMessage("user", "["+r.format+" request, content not parsed]")}
	} else if r.turn.full() {
		set["gen_ai.input.messages"] = []any{textMessage("system", tooLarge)}
		return
	} else {
		set["gen_ai.input.messages"] = r.turn.messages(chat.Messages)
	}
	if len(chat.Tools) > 0 {
		set["gen_ai.tool.definitions"] = r.turn.toolDefinitions(chat.Tools)
	}
}

// --- control ---------------------------------------------------------------------------

type outcome struct {
	result     *evaluation
	err        error
	start, end time.Time
}

// check evaluates steps, several at the same time. It returns the text to answer with when one of them
// is denied, and whether a decision is missing.
func (g *gateway) check(r *request, steps []step) (blocked string, failed bool) {
	if len(steps) == 0 {
		return "", false
	}
	outcomes := make([]outcome, len(steps))
	var wait sync.WaitGroup
	var next atomic.Int64
	for range min(len(steps), maxChecks) {
		wait.Go(func() {
			for i := next.Add(1) - 1; i < int64(len(steps)); i = next.Add(1) - 1 {
				o := &outcomes[i]
				o.start, o.err = time.Now(), errors.New("the check crashed")
				guard("control check", func() { o.result, o.err = r.ao.evaluate(r.client, steps[i]) })
				o.end = time.Now()
			}
		})
	}
	wait.Wait()
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, o := range outcomes {
		text, missing := r.client.decide(o)
		failed = failed || missing
		blocked = first(blocked, text)
		g.recordCheck(r, steps[i], o, text != "")
	}
	return blocked, failed
}

// cloneSuffix is what the console adds to the name of a Control when it attaches it to a stream.
var cloneSuffix = regexp.MustCompile(`-clone-[0-9a-f]{8,}$`)

func blocks(c *controlResult) bool { return c.Action == "deny" || c.Action == "steer" }

// decide applies the result of one evaluation. An error is not a denial: fail_mode decides.
func (c *client) decide(o outcome) (blocked string, failed bool) {
	if o.err == nil {
		var names, guidance []string
		for i := range o.result.Matches {
			if match := &o.result.Matches[i]; blocks(match) {
				names = append(names, cloneSuffix.ReplaceAllString(match.ControlName, ""))
				if match.Action == "steer" && match.SteeringContext != nil {
					guidance = append(guidance, match.SteeringContext.Message)
				}
			}
		}
		if len(names) == 0 && len(o.result.Errors) == 0 && len(o.result.Matches) == 0 && o.result.IsSafe != nil && !*o.result.IsSafe {
			names = []string{"unnamed"}
		}
		if len(names) > 0 {
			return strings.Join(append([]string{"[Splunk AO] Blocked by control: " + strings.Join(names, ", ")}, guidance...), "\n"), false
		}
		if len(o.result.Errors) == 0 {
			return "", false
		}
	}
	if c.closed() {
		return unavailable, true
	}
	return "", true
}

// recordCheck adds one control span for every Control that was evaluated. The caller holds g.mu.
func (g *gateway) recordCheck(r *request, s step, o outcome, blocked bool) {
	c, on, t := r.client, r.client.Observe.Capture, r.turn
	if t.closed {
		return
	}
	r.checked = append(r.checked, fmt.Sprintf("%s %d ms", s.Name, o.end.Sub(o.start).Milliseconds()))
	r.span.attributes["cpa.guardrail.checks"] = strings.Join(r.checked, ", ")
	input, capture := s.Input, on.UserInput
	switch s.Name {
	case stepAccess.Name:
		capture = true
	case stepToolCall.Name:
		capture = on.ToolArguments
	case stepToolResult.Name:
		capture = on.ToolResults
	case stepOutput.Name:
		input, capture = s.Output, on.ModelOutput
	}
	text, isText := input.(string)
	if !isText {
		text = string(encodeJSON(input))
	}
	add := func(name, action string, match *controlResult) map[string]any {
		span := t.newSpan(r.agent.span, "control", "", o.start)
		span.name, span.end = name, o.end
		set := span.attributes
		set["galileo.span.kind"], set["agent_control.control_name"], set["agent_control.agent_name"] = "control", name, c.AgentName
		set["agent_control.check_stage"], set["agent_control.applies_to"] = s.stage, s.Type+"_call"
		set["agent_control.action"], set["agent_control.matched"] = action, match != nil && match.Result.Matched
		set["cpa.guardrail.checkpoint"], set["cpa.guardrail.action"] = s.Name, "allow"
		set["cpa.guardrail.input"] = t.capture(capture, text)
		if match == nil {
			return set
		}
		set["agent_control.control_id"] = match.ControlID
		if match.Result.Confidence != nil {
			set["agent_control.confidence"] = *match.Result.Confidence
		}
		if match.Result.Error != "" {
			set["agent_control.error_message"] = t.capture(capture, shorten(match.Result.Error, 500)) // it can quote the input
			set["cpa.guardrail.action"] = "error"
		} else if match.Result.Matched {
			set["cpa.guardrail.action"] = action
			set["cpa.guardrail.reason"] = t.capture(capture, match.Result.Message)
			if blocks(match) {
				set["splunk_ao.tags"] = []string{"blocked"}
			} else {
				t.tag("flagged")
			}
		}
		return set
	}
	if o.err != nil {
		logf("check %s for client %s failed: %v", s.Name, c.Name, o.err)
		set := add("agent-control-unavailable", "observe", nil)
		set["agent_control.error_message"], set["cpa.guardrail.action"] = shorten(o.err.Error(), 500), "error"
	} else {
		for _, group := range [][]controlResult{o.result.Matches, o.result.Errors, o.result.NonMatches} {
			for i := range group {
				add(first(group[i].ControlName, s.Name), group[i].Action, &group[i])
			}
		}
	}
	if o.err != nil || len(o.result.Errors) > 0 {
		t.tag("control-error")
	}
	if blocked {
		t.tag("blocked")
	}
}

// --- responses -------------------------------------------------------------------------

func (g *gateway) request(raw []byte) (*request, hostBody, error) {
	var in struct{ RequestID string }
	var body hostBody
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, body, err
	}
	r := g.find(in.RequestID)
	if r == nil {
		return nil, body, nil // not ours: excluded client, or a kind of request without a turn
	}
	return r, body, json.Unmarshal(raw, &body)
}

// readsContent tells whether the answer of a request has to be parsed at all.
func (r *request) readsContent() bool {
	return r.format == "openai" && (r.client.Coverage == coverFull || r.client.checks())
}

func (g *gateway) onResponse(raw []byte) (any, error) {
	r, in, err := g.request(raw)
	if r == nil || err != nil || in.Kind != "execution" || !r.readsContent() {
		return nil, err
	}
	var reply chatResponse
	if err := json.Unmarshal(in.Body, &reply); err != nil && len(reply.Choices) == 0 {
		return nil, nil // not a completion
	}
	edits := map[int]editChoice{}
	for i := range reply.Choices {
		choice := &answer{finish: reply.Choices[i].FinishReason}
		choice.add(&reply.Choices[i].Message)
		if blocked := g.conclude(r, choice, reply.Model); blocked != "" {
			edits[i] = replaceWith(blocked)
		}
	}
	if len(edits) == 0 {
		return nil, nil
	}
	return map[string]any{"Body": editChoices(in.Body, "message", edits)}, nil
}

// onChunk passes text through at once. The parts of a tool call are held back and leave as one
// piece after the check, in the chunk that carries the finish reason.
func (g *gateway) onChunk(raw []byte) (any, error) {
	r, in, err := g.request(raw)
	if r == nil || err != nil || in.ChunkIndex < 0 || len(in.Body) == 0 {
		return nil, err
	}
	g.locked(func() {
		if !r.turn.closed {
			r.turn.last = time.Now()
		}
	})
	var chunk chatResponse
	if !r.readsContent() || json.Unmarshal(in.Body, &chunk) != nil && len(chunk.Choices) == 0 || len(chunk.Choices) == 0 {
		return nil, nil
	}
	holdCalls := r.client.Control.Checkpoints.ToolCall
	holdText := r.client.Control.Checkpoints.StreamOutput && r.agent == r.turn.root
	without := func(text, calls bool) editChoice {
		return func(_, delta map[string]any) {
			if text {
				delete(delta, "content")
				delete(delta, "reasoning_content")
			}
			if calls {
				delete(delta, "tool_calls")
			}
		}
	}
	edits, visible := map[int]editChoice{}, false
	for i := range chunk.Choices {
		part := &chunk.Choices[i]
		index := choiceIndex(part.Index, i)
		hasText := contentText(part.Delta.Content) != "" || part.Delta.ReasoningContent != ""
		hasCalls := len(part.Delta.ToolCalls) > 0
		var a *answer
		g.locked(func() {
			if a = r.choices[index]; a == nil {
				a = &answer{}
				r.choices[index] = a
			}
			if a.finish == "" {
				a.add(&part.Delta)
			}
		})
		switch {
		case a.finish != "": // it was checked as complete: nothing may follow but e.g. the usage
			if a.blocked || r.client.checks() && (hasText || hasCalls) {
				edits[i] = without(true, true)
			} else {
				visible = true
			}
		case part.FinishReason == "":
			keepText, keepCalls := hasText && !holdText, hasCalls && !holdCalls
			visible = visible || keepText || keepCalls || !hasText && !hasCalls
			if keepText != hasText || keepCalls != hasCalls {
				edits[i] = without(holdText, holdCalls)
			}
		default:
			visible = true
			g.locked(func() { a.finish = part.FinishReason })
			blocked := g.conclude(r, a, chunk.Model)
			g.locked(func() { a.blocked = blocked != "" })
			if blocked != "" {
				edits[i] = replaceWith(blocked)
			} else if holdText || holdCalls && len(a.calls) > 0 {
				edits[i] = func(choice, delta map[string]any) {
					without(holdText, holdCalls)(choice, delta)
					delta["role"] = "assistant"
					if holdText && a.reasoning.Len() > 0 {
						delta["reasoning_content"] = a.reasoning.String()
					}
					if holdText && a.text.Len() > 0 {
						delta["content"] = a.text.String()
					}
					if holdCalls && len(a.calls) > 0 {
						delta["tool_calls"] = a.calls
					}
				}
			}
		}
	}
	if !visible {
		return map[string]any{"DropChunk": true}, nil
	}
	if len(edits) == 0 {
		return nil, nil
	}
	return map[string]any{"Body": editChoices(in.Body, "delta", edits)}, nil
}

// conclude checks and records one complete choice of an answer. It returns the text that must
// replace the choice, or "".
func (g *gateway) conclude(r *request, a *answer, model string) (blocked string) {
	arrived := time.Now()
	points, steps := r.client.Control.Checkpoints, []step{}
	for _, call := range a.calls {
		call.Type = first(call.Type, "function")
		if points.ToolCall {
			s := stepToolCall
			s.Input = map[string]any{"tool": call.Function.Name, "arguments": jsonOrText(string(call.Function.Arguments))}
			steps = append(steps, s)
		}
	}
	if len(a.calls) == 0 && r.agent == r.turn.root && a.text.Len() > 0 && (points.Output && !r.stream || points.StreamOutput && r.stream) {
		s := stepOutput
		s.Input, s.Output = r.question, a.text.String()
		steps = append(steps, s)
	}
	blocked, _ = g.check(r, steps)

	g.mu.Lock()
	defer g.mu.Unlock()
	if r.turn.closed {
		return blocked
	}
	r.answered = true
	g.recordAnswer(r, a, first(model, r.model), arrived)
	switch {
	case blocked != "":
		r.agent.output = blocked
	case len(a.calls) > 0:
		r.called = true
		for _, call := range a.calls {
			g.newCall(r, call, time.Now())
		}
	default:
		r.agent.output = r.turn.capture(r.client.Observe.Capture.ModelOutput, a.text.String())
	}
	r.agent.done = !r.called
	return blocked
}

// recordAnswer keeps what the model said, also when the client gets something else. The caller
// holds g.mu.
func (g *gateway) recordAnswer(r *request, a *answer, model string, end time.Time) {
	m := chatMessage{Role: "assistant", Content: encodeJSON(a.text.String()), ReasoningContent: a.reasoning.String()}
	for _, call := range a.calls {
		m.ToolCalls = append(m.ToolCalls, *call)
	}
	message := r.turn.message(&m)
	message["finish_reason"] = a.finish
	r.outputs = append(r.outputs, message)
	set := r.span.attributes
	set["gen_ai.output.messages"], set["gen_ai.response.model"] = r.outputs, model
	set["gen_ai.response.finish_reasons"] = []string{a.finish}
	r.span.end = end
}

// --- end of a request ------------------------------------------------------------------

func (g *gateway) onComplete(raw []byte) error {
	var in struct {
		RequestID, Outcome, Error string
		StatusCode                int
		CompletedAt               time.Time
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	r := g.requests[in.RequestID]
	if r == nil || r.finished {
		return nil
	}
	r.finished = true
	if r.turn.closed {
		delete(g.requests, r.id)
		return nil
	}
	now, set := time.Now(), r.span.attributes
	r.turn.open--
	r.turn.last = now
	if r.span.end.IsZero() {
		r.span.end = now
		if in.CompletedAt.After(r.started) && in.CompletedAt.Before(now) {
			r.span.end = in.CompletedAt // this call can be late
		}
	}
	if in.Outcome == "failed" || in.Outcome == "canceled" {
		for _, index := range slices.Sorted(maps.Keys(r.choices)) {
			if choice := r.choices[index]; !r.answered && choice.text.Len()+len(choice.calls) > 0 {
				g.recordAnswer(r, choice, r.model, r.span.end) // what arrived before the end
			}
		}
	}
	for index, a := range r.choices { // the text is no longer needed
		r.choices[index] = &answer{finish: a.finish, blocked: a.blocked}
	}
	switch in.Outcome {
	case "failed":
		r.span.failure = fmt.Sprintf("HTTP %d", in.StatusCode)
		// The error of a provider can quote the request, so it is content like an answer.
		if text := r.turn.capture(r.client.Observe.Capture.ModelOutput, shorten(in.Error, 500)); text != "" && text != notCaptured {
			r.span.failure += ": " + text
		}
		set["splunk_ao.status_code"] = in.StatusCode
	case "canceled":
		r.span.failure = "canceled by the client"
	default:
		r.agent.done = r.agent.done || !r.answered // an answer this plugin does not read
		return nil
	}
	if !r.answered {
		r.agent.failed, r.agent.output = true, "["+r.span.failure+"]"
		if r.agent == r.turn.root {
			r.turn.tag("failed")
		}
	}
	return nil
}

func (g *gateway) onUsage(raw []byte) error {
	var in struct {
		TraceID, Provider, Model, ReasoningEffort string
		TTFT                                      time.Duration
		Failed                                    bool
		Detail                                    struct {
			InputTokens, OutputTokens, ReasoningTokens, CachedTokens, CacheReadTokens, TotalTokens int64
		}
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	r := g.byTrace[in.TraceID]
	if r == nil || r.turn.closed {
		return nil
	}
	set := r.span.attributes
	set["gen_ai.provider.name"], set["cpa.upstream.model"] = in.Provider, in.Model
	if in.ReasoningEffort != "" {
		set["cpa.reasoning_effort"] = in.ReasoningEffort
	}
	if in.Failed {
		return nil
	}
	set["gen_ai.usage.input_tokens"], set["gen_ai.usage.output_tokens"] = in.Detail.InputTokens, in.Detail.OutputTokens
	set["gen_ai.usage.total_tokens"] = in.Detail.TotalTokens
	if cached := max(in.Detail.CacheReadTokens, in.Detail.CachedTokens); cached > 0 {
		set["gen_ai.usage.cache_read.input_tokens"] = cached
	}
	if in.Detail.ReasoningTokens > 0 {
		set["gen_ai.usage.reasoning.output_tokens"] = in.Detail.ReasoningTokens
	}
	if r.stream && in.TTFT > 0 {
		set["splunk_ao.llm.time_to_first_token_ns"] = in.TTFT.Nanoseconds()
	}
	return nil
}

// --- export ----------------------------------------------------------------------------

func (g *gateway) startWork() {
	var ctx context.Context
	ctx, g.stop = context.WithCancel(context.Background())
	g.stopped = make(chan struct{})
	go g.work(ctx)
}

// work is the only background goroutine that lives as long as the plugin.
func (g *gateway) work(ctx context.Context) {
	defer close(g.stopped)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			guard("export", func() {
				g.collect(time.Now(), false)
				g.send(ctx, time.Now())
			})
		}
	}
}

// collect takes the turns that are over and prepares them for AO.
func (g *gateway) collect(now time.Time, all bool) {
	var over []*turn
	g.locked(func() {
		for t := range g.turns {
			if all || t.ended(now) {
				g.forget(t)
				over = append(over, t)
			}
		}
	})
	for _, t := range over {
		if t.sampled {
			guard("encoding", func() {
				body, spans := t.encode()
				g.batches = append(g.batches, &batch{client: t.client, body: body, spans: spans})
			})
		}
		t.spans, t.agents, t.requests = nil, nil, nil // a request that still runs keeps the turn
	}
	waiting := 0
	for i, b := range slices.Backward(g.batches) { // the newest stay
		if waiting += len(b.body); waiting > maxWaiting || len(g.batches)-i > maxBatches {
			logf("AO is behind, dropped %d traces", i+1)
			g.batches = slices.Clone(g.batches[i+1:])
			break
		}
	}
}

// send exports in order. After an error that can pass, everything waits: the next trace would
// meet the same problem.
func (g *gateway) send(ctx context.Context, now time.Time) {
	for started := time.Now(); len(g.batches) > 0 && !now.Before(g.retryAt) && time.Since(started) < 10*time.Second; g.batches = g.batches[1:] {
		b := g.batches[0]
		limit, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := g.live.Load().ao.export(limit, b.client, b.body)
		cancel()
		if ctx.Err() != nil && err != nil {
			return // stopping; the last attempt is made by shutdown
		}
		b.attempts++
		var status *statusError
		isStatus := errors.As(err, &status)
		switch {
		case err == nil:
			logf("exported a trace of client %s: %d spans, %d bytes", b.client.Name, b.spans, len(b.body))
		case isStatus && !slices.Contains([]int{401, 403, 429, 502, 503, 504}, status.status) || b.attempts >= maxAttempts:
			logf("gave up a trace of client %s after %d attempts: %v", b.client.Name, b.attempts, err)
		default:
			delay := time.Second << b.attempts
			if isStatus && status.retryAfter > 0 {
				delay = min(status.retryAfter, 2*time.Minute)
			}
			g.retryAt = now.Add(delay)
			logf("cannot export, %d traces wait %s: %v", len(g.batches), delay, err)
			return
		}
	}
}

// shutdown sends what is there. CPA has already finished or cancelled all requests.
func (g *gateway) shutdown() {
	if g.stop == nil {
		return
	}
	g.stop()
	<-g.stopped
	g.stop = nil
	ctx, cancel := context.WithTimeout(context.Background(), flushTime)
	defer cancel()
	g.collect(time.Now(), true)
	g.retryAt = time.Time{}
	g.send(ctx, time.Now())
	g.live.Store(nil)
	logf("stopped, %d traces not exported", len(g.batches))
	g.batches = nil
}
