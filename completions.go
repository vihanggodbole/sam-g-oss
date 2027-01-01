package sam

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
)

// Chat Completions is how Copilot serves models without Responses or Messages,
// such as Gemini and Kimi. An answer is saved as Responses-shaped items. The
// reasoning item's private replay data holds the field its text came in and
// the provider's opaque value, which go back with the same message.

// completionsReasoning are the delta fields that carry readable reasoning.
var completionsReasoning = []string{"reasoning_text", "reasoning_content", "reasoning"}

type completionsMessage struct {
	Role       string            `json:"role"`
	Content    any               `json:"content"`
	ToolCalls  []completionsCall `json:"tool_calls,omitempty"`
	ToolCallID string            `json:"tool_call_id,omitempty"`
	Opaque     string            `json:"reasoning_opaque,omitempty"`
	Text       string            `json:"reasoning_text,omitempty"`
	ReasonedAs string            `json:"reasoning_content,omitempty"`
	Reasoning  string            `json:"reasoning,omitempty"`
}

type completionsCall struct {
	Index    *int   `json:"index,omitempty"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type completionsInput struct {
	messages []completionsMessage
	group    string
	pending  map[string]bool
	files    []any // pictures of the open tool results: a tool message holds only text
}

func completionsBody(req modelRequest) ([]byte, error) {
	if req.effort != "" && !slices.Contains(req.model.ReasoningEfforts, req.effort) {
		return nil, errorf(CodeUnsupported, "model %q does not declare reasoning effort %q", req.model.Alias, req.effort)
	}
	in := completionsInput{pending: map[string]bool{}}
	if req.instructions != "" {
		in.messages = append(in.messages, completionsMessage{Role: "system", Content: req.instructions})
	}
	for _, raw := range req.input {
		var item outputItem
		if json.Unmarshal(raw, &item) != nil {
			return nil, messagesHistoryError("malformed saved input")
		}
		if err := in.add(item); err != nil {
			return nil, err
		}
	}
	if len(in.pending) > 0 {
		return nil, messagesHistoryError("a tool call has no saved result")
	}
	b := map[string]any{
		"model": req.model.ModelID, "messages": in.messages, "stream": true,
		"stream_options": map[string]bool{"include_usage": true},
	}
	if req.model.MaxOutputTokens > 0 && req.maxTokens > 0 {
		b["max_tokens"] = min(req.maxTokens, req.model.MaxOutputTokens)
	}
	if req.effort != "" {
		b["reasoning_effort"] = req.effort
	}
	if len(req.tools) > 0 {
		tools := make([]map[string]any, 0, len(req.tools))
		for _, t := range req.tools {
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": t.Name, "description": t.Description, "parameters": t.Parameters}})
		}
		b["tools"] = tools
	}
	return json.Marshal(b)
}

func (in *completionsInput) add(item outputItem) error {
	if item.API == APIChatCompletions {
		return in.addNative(item)
	}
	if item.API.effective() != APIResponses {
		return messagesHistoryError("another protocol's private context cannot enter Chat Completions")
	}
	in.group = ""
	if item.Type == "function_call_output" {
		return in.addResult(item)
	}
	if len(in.pending) > 0 {
		return messagesHistoryError("instructions or messages interrupt the required tool-call/result adjacency; they cannot be reordered")
	}
	if item.Type != "message" {
		return messagesHistoryError("nonportable Responses reasoning or tool data cannot enter Chat Completions")
	}
	role := item.Role
	switch role {
	case "developer":
		role = "system" // application-owned instructions remain trusted instructions
	case "system", "user", "assistant":
	default:
		return errorf(CodeUnsupported, "Chat Completions cannot faithfully represent role %q; input was not sent", item.Role)
	}
	pictures := false
	parts := make([]any, 0, len(item.Content))
	for _, c := range item.Content {
		switch {
		case c.Type == "input_text", c.Type == "output_text":
			parts = append(parts, messagesText(c.Text))
		case c.Type == "refusal" && role == "assistant":
			parts = append(parts, messagesText(c.Refusal))
		case c.Type == "input_image" && role == "user":
			pictures = true
			parts = append(parts, completionsPicture(c.ImageURL))
		default:
			return errorf(CodeUnsupported, "Chat Completions does not support content type %q in a message of %s; input was not sent", c.Type, item.Role)
		}
	}
	m := completionsMessage{Role: role, Content: item.text()}
	if pictures {
		m.Content = parts
	}
	in.messages = append(in.messages, m)
	return nil
}

func completionsPicture(url string) map[string]any {
	return map[string]any{"type": "image_url", "image_url": map[string]string{"url": url}}
}

// addNative puts the items of one answer back into the one message they
// came from.
func (in *completionsInput) addNative(item outputItem) error {
	n := item.Native
	if n == nil || n.MessageID == "" {
		return messagesHistoryError("Chat Completions replay data is missing")
	}
	if in.group != n.MessageID {
		if len(in.pending) > 0 {
			return messagesHistoryError("another assistant message interrupts tool-result adjacency")
		}
		in.messages = append(in.messages, completionsMessage{Role: "assistant"})
		in.group = n.MessageID
	}
	m := &in.messages[len(in.messages)-1]
	switch item.Type {
	case "reasoning":
		m.Opaque = n.Signature
		text := ""
		for _, s := range item.Summary {
			text += s.Text
		}
		switch n.Type {
		case "reasoning_text":
			m.Text = text
		case "reasoning_content":
			m.ReasonedAs = text
		case "reasoning":
			m.Reasoning = text
		}
	case "message":
		m.Content = item.text()
	case "function_call":
		if in.pending[item.CallID] {
			return messagesHistoryError("duplicate tool-call ID")
		}
		in.pending[item.CallID] = true
		call := completionsCall{ID: item.CallID, Type: "function"}
		call.Function.Name, call.Function.Arguments = item.Name, item.Arguments
		m.ToolCalls = append(m.ToolCalls, call)
	default:
		return messagesHistoryError("unsupported Chat Completions replay item")
	}
	return nil
}

// addResult answers a call. Pictures a tool attached follow the last result
// of the answer, in a message of their own; other files stay the notes that
// String makes of them, as this protocol has no place for them.
func (in *completionsInput) addResult(item outputItem) error {
	if !in.pending[item.CallID] {
		return messagesHistoryError("tool result has no matching tool-call ID")
	}
	delete(in.pending, item.CallID)
	in.messages = append(in.messages, completionsMessage{Role: "tool", ToolCallID: item.CallID, Content: item.Output.String()})
	for _, p := range item.Output.parts {
		if p.Type == "input_image" {
			in.files = append(in.files, completionsPicture(p.ImageURL))
		}
	}
	if len(in.pending) == 0 && len(in.files) > 0 {
		content := append([]any{messagesText("[Pictures attached by the tool results above]")}, in.files...)
		in.messages = append(in.messages, completionsMessage{Role: "user", Content: content})
		in.files = nil
	}
	return nil
}

type completionsUsage struct {
	Prompt     *int64 `json:"prompt_tokens"`
	Completion *int64 `json:"completion_tokens"`
	Total      *int64 `json:"total_tokens"`
	Reasoning  *int64 `json:"reasoning_tokens"`
	In         *struct {
		Cached *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	Out *struct {
		Reasoning *int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

// counts makes reasoning a part of the output, as Usage has it. Copilot
// reports it beside the completion tokens for some models.
func (u *completionsUsage) counts() Usage {
	out := Usage{InputTokens: u.Prompt, OutputTokens: u.Completion, ReasoningTokens: u.Reasoning}
	if u.In != nil {
		out.CacheReadTokens = u.In.Cached
	}
	if u.Out != nil && u.Out.Reasoning != nil {
		out.ReasoningTokens = u.Out.Reasoning
	}
	if u.Prompt == nil || u.Completion == nil {
		return out
	}
	if u.Total != nil && *u.Total-*u.Prompt > *u.Completion {
		out.OutputTokens = new(*u.Total - *u.Prompt)
	} else if r := out.ReasoningTokens; r != nil && *r > *u.Completion {
		out.OutputTokens = new(*u.Completion + *r)
	}
	return out
}

type completionsChunk struct {
	Choices []struct {
		Delta        map[string]json.RawMessage `json:"delta"`
		FinishReason string                     `json:"finish_reason"`
	} `json:"choices"`
	Usage *completionsUsage `json:"usage"`
	Error *wireFailure      `json:"error"`
}

type completionsStream struct {
	field     string // of the readable reasoning
	reasoning strings.Builder
	opaque    string
	text      strings.Builder
	refusal   strings.Builder
	calls     []*completionsCall
	finish    string
	usage     *Usage
	delta     func(kind, text string)
}

func decodeCompletions(body io.Reader, maxEvent int, delta func(kind, text string)) (*modelResult, error) {
	s := completionsStream{delta: delta}
	br := bufio.NewReaderSize(body, 64<<10)
	for {
		raw, err := readProviderEvent(br, maxEvent)
		if err != nil {
			if s.finish != "" && errors.Is(err, io.EOF) { // some servers leave out [DONE]
				return s.complete()
			}
			return nil, s.failure(err)
		}
		if string(raw) == "[DONE]" {
			if s.finish == "" {
				return nil, s.failure(&modelError{msg: "Chat Completions ended without a finish reason; output and tool calls were discarded"})
			}
			return s.complete()
		}
		var chunk completionsChunk
		if json.Unmarshal(raw, &chunk) != nil {
			return nil, s.failure(&modelError{msg: "malformed Chat Completions event; output and tool calls were discarded"})
		}
		if err := s.add(chunk); err != nil {
			return nil, s.failure(err)
		}
	}
}

// failure keeps the usage known so far, and the private values to redact.
func (s *completionsStream) failure(err error) error {
	var me *modelError
	if !errors.As(err, &me) {
		me = &modelError{msg: "reading response stream: " + err.Error(), retryable: true, cause: err}
	}
	me.usage = s.usage
	me.secrets = append(me.secrets, s.opaque)
	return me
}

func (s *completionsStream) add(chunk completionsChunk) error {
	if e := chunk.Error; e != nil {
		code := e.Code
		if code == "" {
			code = e.Type
		}
		return providerModelError(&ProviderFailure{Code: code, Message: e.Message, Param: e.Param, Shape: "error"})
	}
	if chunk.Usage != nil {
		u := chunk.Usage.counts()
		if err := u.validate(); err != nil {
			return err
		}
		s.usage = &u
	}
	for _, c := range chunk.Choices {
		if err := s.addDelta(c.Delta); err != nil {
			return err
		}
		if c.FinishReason != "" {
			s.finish = c.FinishReason
		}
	}
	return nil
}

func (s *completionsStream) addDelta(delta map[string]json.RawMessage) error {
	var bad error
	text := func(field string) (v string) {
		if raw := delta[field]; len(raw) > 0 && json.Unmarshal(raw, &v) != nil { // null is none
			bad = &modelError{msg: "malformed Chat Completions " + field + "; output and tool calls were discarded"}
		}
		return v
	}
	for _, field := range completionsReasoning {
		if t := text(field); t != "" { // a server may repeat it under a second name
			s.field = field
			s.reasoning.WriteString(t)
			s.delta("reasoning", t)
			break
		}
	}
	if o := text("reasoning_opaque"); o != "" {
		s.opaque = o // the latest stands for the whole message, as in VS Code
	}
	if t := text("content"); t != "" {
		s.text.WriteString(t)
		s.delta("text", t)
	}
	if t := text("refusal"); t != "" {
		s.refusal.WriteString(t)
		s.delta("refusal", t)
	}
	var calls []completionsCall
	if raw := delta["tool_calls"]; len(raw) > 0 && json.Unmarshal(raw, &calls) != nil {
		bad = &modelError{msg: "malformed Chat Completions tool calls; output and tool calls were discarded"}
	}
	for _, c := range calls {
		s.addCall(c)
	}
	return bad
}

// addCall starts a call or goes on with one. A new ID is a new call, also
// at an index already used: Gemini may number parallel calls all alike.
func (s *completionsStream) addCall(c completionsCall) {
	at := -1
	for i, known := range slices.Backward(s.calls) {
		same := c.ID != "" && c.ID == known.ID
		if c.ID == "" || known.ID == "" {
			same = c.Index == nil || known.Index == nil || *c.Index == *known.Index
		}
		if same {
			at = i
			break
		}
	}
	if at < 0 {
		s.calls = append(s.calls, &c)
		return
	}
	known := s.calls[at]
	if known.ID == "" {
		known.ID = c.ID
	}
	if known.Function.Name == "" {
		known.Function.Name = c.Function.Name
	}
	known.Function.Arguments += c.Function.Arguments
}

func (s *completionsStream) complete() (*modelResult, error) {
	fail := func(msg string) (*modelResult, error) {
		return nil, s.failure(&modelError{msg: msg + "; output and tool calls were discarded"})
	}
	switch s.finish {
	case "stop", "tool_calls", "function_call":
	case "length":
		return fail("the model reached its output limit (max_tokens), including thinking. Increase compaction.output_reserve within its maximum output before continuing")
	default:
		return fail("Chat Completions stopped with " + s.finish)
	}
	group := newID("message")
	res := &modelResult{}
	if s.usage != nil {
		res.usage = *s.usage
	}
	put := func(native messagesReplay, item map[string]any) {
		native.MessageID = group
		item["api"], item["native"] = APIChatCompletions, native
		res.output = append(res.output, json.RawMessage(mustJSON(item)))
	}
	if s.reasoning.Len() > 0 || s.opaque != "" {
		summary := []any{}
		if s.reasoning.Len() > 0 {
			summary = append(summary, map[string]string{"type": "summary_text", "text": s.reasoning.String()})
		}
		put(messagesReplay{Type: s.field, Signature: s.opaque}, map[string]any{"type": "reasoning", "summary": summary})
	}
	content := []any{}
	if s.text.Len() > 0 {
		content = append(content, map[string]string{"type": "output_text", "text": s.text.String()})
	}
	if s.refusal.Len() > 0 {
		content = append(content, map[string]string{"type": "refusal", "refusal": s.refusal.String()})
	}
	if len(content) == 0 && len(s.calls) == 0 {
		return fail("the model finished without an answer")
	}
	if len(content) > 0 {
		put(messagesReplay{Type: "text"}, map[string]any{"type": "message", "role": "assistant", "content": content})
	}
	seen := map[string]bool{}
	for _, c := range s.calls {
		args := c.Function.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		if c.ID == "" || c.Function.Name == "" || seen[c.ID] || !messagesObjectInput(json.RawMessage(args)) {
			return fail("the answer contains a malformed or duplicate tool call")
		}
		seen[c.ID] = true
		put(messagesReplay{Type: "tool_call"}, map[string]any{"type": "function_call", "call_id": c.ID, "name": c.Function.Name, "arguments": args})
	}
	return res, nil
}
