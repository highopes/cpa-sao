package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// The OpenAI Chat Completions format. This is the only format with full support; to add another
// one, translate its requests, answers and stream events into these types.

type chatRequest struct {
	Messages    []chatMessage `json:"messages"`
	Tools       []chatTool    `json:"tools"`
	Temperature *float64      `json:"temperature"`
}

type chatMessage struct {
	Role             string          `json:"role"`
	Name             string          `json:"name"`
	Content          json.RawMessage `json:"content"`
	ReasoningContent string          `json:"reasoning_content"`
	ToolCalls        []chatCall      `json:"tool_calls"`
	ToolCallID       string          `json:"tool_call_id"`
}

type chatTool struct {
	Name     string `json:"name"` // Responses and Anthropic formats
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type chatCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string    `json:"name"`
		Arguments arguments `json:"arguments"`
	} `json:"function"`
}

// arguments is a string that holds JSON. Some models send the JSON itself.
type arguments string

func (a *arguments) UnmarshalJSON(raw []byte) error {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		text = string(raw)
	}
	*a = arguments(text)
	return nil
}

// chatResponse is a complete answer (Message) or one chunk of a stream (Delta).
type chatResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Index        *int        `json:"index"`
		Message      chatMessage `json:"message"`
		Delta        chatMessage `json:"delta"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
}

// choiceIndex is the number of a choice: its index field, or its position when that is missing.
func choiceIndex(index *int, position int) int {
	if index != nil {
		return *index
	}
	return position
}

// answer collects one choice of a response.
type answer struct {
	text, reasoning strings.Builder
	calls           []*chatCall
	finish          string
	blocked         bool
}

func (a *answer) add(m *chatMessage) {
	a.text.WriteString(contentText(m.Content))
	a.reasoning.WriteString(m.ReasoningContent)
	for _, part := range m.ToolCalls {
		at := slices.IndexFunc(a.calls, func(c *chatCall) bool {
			return c.Index == part.Index && (part.ID == "" || c.ID == "" || c.ID == part.ID)
		})
		if at < 0 {
			call := part
			a.calls = append(a.calls, &call)
			continue
		}
		call := a.calls[at]
		if call.ID == "" {
			call.ID = part.ID
		}
		if call.Function.Name == "" {
			call.Function.Name = part.Function.Name
		}
		call.Function.Arguments += part.Function.Arguments
	}
}

// contentText returns the text of a message content: a string, or a list of parts.
func contentText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return string(raw)
	}
	var out []string
	for _, part := range parts {
		if part.Type != "text" {
			part.Text = "[" + part.Type + "]"
		}
		out = append(out, part.Text)
	}
	return strings.Join(out, "\n")
}

// userText returns what the user wrote last. Coding agents put it in a tag and add their own
// instructions around it, which evaluators would misjudge. Text in other tags is not removed:
// it reaches the model too, so it has to be evaluated.
func userText(messages []chatMessage, tag string) (last string) {
	for _, m := range slices.Backward(messages) {
		if m.Role != "user" {
			continue
		}
		text := contentText(m.Content)
		if tag == "" {
			return strings.TrimSpace(text)
		}
		start, end := strings.Index(text, "<"+tag+">"), strings.LastIndex(text, "</"+tag+">")
		if start >= 0 && end > start {
			return strings.TrimSpace(text[start+len(tag)+2 : end])
		}
		last = first(last, strings.TrimSpace(text))
	}
	return last
}

// afterUser returns the messages of the current turn: those after the last user message.
func afterUser(messages []chatMessage) []chatMessage {
	for i, m := range slices.Backward(messages) {
		if m.Role == "user" {
			return messages[i+1:]
		}
	}
	return messages
}

func toolNames(tools []chatTool) []string {
	names := []string{}
	for _, tool := range tools {
		names = append(names, first(tool.Function.Name, tool.Name, tool.Type))
	}
	return names
}

func first(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// denyBody is a valid answer of the model that says why nothing was done, so that any client
// shows the reason instead of a protocol error.
func denyBody(format, model, text string, stream bool) (body []byte, contentType string) {
	if format != "openai" {
		return encodeJSON(map[string]any{"error": map[string]any{"type": "permission_error", "code": "blocked_by_control", "message": text}}), "application/json"
	}
	reply := map[string]any{"id": "chatcmpl-splunk-ao", "object": "chat.completion", "created": time.Now().Unix(), "model": model,
		"usage": map[string]int{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}}
	message, part := map[string]any{"role": "assistant", "content": text}, "message"
	if stream {
		reply["object"], part = "chat.completion.chunk", "delta"
	}
	reply["choices"] = []any{map[string]any{"index": 0, part: message, "finish_reason": "stop"}}
	if stream {
		return fmt.Appendf(nil, "data: %s\n\ndata: [DONE]\n\n", encodeJSON(reply)), "text/event-stream"
	}
	return encodeJSON(reply), "application/json"
}

type editChoice func(choice, message map[string]any)

// editChoices rewrites single choices of a response and leaves everything else as it came.
func editChoices(body []byte, part string, edits map[int]editChoice) []byte {
	var whole map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if decoder.Decode(&whole) != nil {
		return nil
	}
	choices, _ := whole["choices"].([]any)
	for i, item := range choices {
		choice, _ := item.(map[string]any)
		if number, ok := choice["index"].(json.Number); ok {
			if index, err := number.Int64(); err == nil {
				i = int(index)
			}
		}
		if edit := edits[i]; edit != nil && choice != nil {
			message, ok := choice[part].(map[string]any)
			if !ok {
				message = map[string]any{}
				choice[part] = message
			}
			edit(choice, message)
		}
	}
	return encodeJSON(whole)
}

func replaceWith(text string) editChoice {
	return func(choice, message map[string]any) {
		clear(message)
		message["role"], message["content"], choice["finish_reason"] = "assistant", text, "stop"
	}
}

func encodeJSON(value any) []byte {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil
	}
	return bytes.TrimRight(out.Bytes(), "\n")
}
