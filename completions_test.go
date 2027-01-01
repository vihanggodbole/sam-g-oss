package sam

import (
	"encoding/json"
	"strings"
	"testing"
)

const testOpaque = "synthetic-private-opaque"

func completionsWire(chunks ...string) string {
	return "data: " + strings.Join(chunks, "\n\ndata: ") + "\n\n"
}

// An answer with reasoning and parallel calls, as Copilot streams Gemini, goes
// back as the one message it was, its opaque value included.
func TestCompletionsAnswerAndReplay(t *testing.T) {
	wire := completionsWire(
		`{"choices":[{"delta":{"role":"assistant","content":null,"reasoning_text":"Look "},"finish_reason":null}]}`,
		`{"choices":[{"delta":{"reasoning_text":"first.","reasoning":"first."}}]}`,
		`{"choices":[{"delta":{"content":"Rea"}}]}`, `{"choices":[{"delta":{"content":"ding."}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"read","arguments":"{\"path\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"x\"}"}}]}}]}`,
		// A second call under the index of the first, and without arguments.
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"b","function":{"name":"list","arguments":""}}],"reasoning_opaque":"`+testOpaque+`"},"finish_reason":"tool_calls"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":150,"reasoning_tokens":40,"prompt_tokens_details":{"cached_tokens":60}}}`,
	)
	for _, end := range []string{"data: [DONE]\n\n", ""} { // some servers leave it out
		var text, reasoning string
		res, err := decodeCompletions(strings.NewReader(wire+end), DefaultMaxProviderEventBytes, func(kind, s string) {
			if kind == "text" {
				text += s
			} else {
				reasoning += s
			}
		})
		if err != nil || text != "Reading." || reasoning != "Look first." || len(res.output) != 4 {
			t.Fatal(text, reasoning, res, err)
		}
		if u := res.usage; *u.InputTokens != 100 || *u.OutputTokens != 50 || *u.ReasoningTokens != 40 || *u.CacheReadTokens != 60 {
			t.Fatal(mustJSON(u))
		}
		input := append(rawInput(userMessage("go")), res.output...)
		req := modelRequest{model: resolvedModel{Model: Model{ModelID: "gemini", API: APIChatCompletions, MaxOutputTokens: 500, ReasoningEfforts: []string{"high"}}, auth: AuthGitHubCopilot}, instructions: "trusted", effort: "high", maxTokens: 900}
		req.input = append(input, json.RawMessage(`{"type":"function_call_output","call_id":"a","output":"one"}`))
		if _, err := completionsBody(req); ErrorCodeOf(err) != CodeHistoryIncompatible {
			t.Fatal("a call without its result was sent", err)
		}
		req.input = append(req.input, json.RawMessage(`{"type":"function_call_output","call_id":"b","output":[{"type":"input_text","text":"two"},{"type":"input_image","image_url":"data:image/png;base64,AA=="}]}`))
		body, err := completionsBody(req)
		if err != nil {
			t.Fatal(err)
		}
		var sent struct {
			Max      int    `json:"max_tokens"`
			Effort   string `json:"reasoning_effort"`
			Messages json.RawMessage
		}
		_ = json.Unmarshal(body, &sent)
		want := `[{"role":"system","content":"trusted"},{"role":"user","content":"go"},` +
			`{"role":"assistant","content":"Reading.","tool_calls":[{"id":"a","type":"function","function":{"name":"read","arguments":"{\"path\":\"x\"}"}},{"id":"b","type":"function","function":{"name":"list","arguments":"{}"}}],"reasoning_opaque":"` + testOpaque + `","reasoning_text":"Look first."},` +
			`{"role":"tool","content":"one","tool_call_id":"a"},{"role":"tool","content":"two [image]","tool_call_id":"b"},` +
			`{"role":"user","content":[{"text":"[Pictures attached by the tool results above]","type":"text"},{"image_url":{"url":"data:image/png;base64,AA=="},"type":"image_url"}]}]`
		if string(sent.Messages) != want || sent.Max != 500 || sent.Effort != "high" {
			t.Fatalf("%s\nwant %s", body, want)
		}
		if _, err := responsesInput(res.output); ErrorCodeOf(err) != CodeHistoryIncompatible {
			t.Fatal("private context sent to Responses", err)
		}
	}
}

func TestCompletionsFailuresNeverAuthorizeOutput(t *testing.T) {
	call := `{"choices":[{"delta":{"reasoning_opaque":"` + testOpaque + `","tool_calls":[{"index":0,"id":"a","function":{"name":"bash","arguments":"{\"command\":"}}]}}]}`
	for name, wire := range map[string]string{
		"cut off":   completionsWire(call),
		"unended":   completionsWire(call, "[DONE]"),
		"bad call":  completionsWire(call, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`, "[DONE]"),
		"length":    completionsWire(call, `{"choices":[{"delta":{},"finish_reason":"length"}],"usage":{"prompt_tokens":5,"completion_tokens":7}}`, "[DONE]"),
		"filter":    completionsWire(`{"choices":[{"delta":{"content":"x"},"finish_reason":"content_filter"}]}`, "[DONE]"),
		"empty":     completionsWire(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`, "[DONE]"),
		"error":     completionsWire(call, `{"error":{"code":"server_error","message":"failed near `+testOpaque+`"}}`),
		"malformed": completionsWire(call, `{"choices":[{"delta":{"content":{}}}]}`),
	} {
		res, err := decodeCompletions(strings.NewReader(wire), DefaultMaxProviderEventBytes, func(string, string) {})
		me, ok := err.(*modelError)
		if res != nil || !ok {
			t.Fatal(name, res, err)
		}
		if name == "length" && (me.usage == nil || *me.usage.OutputTokens != 7) {
			t.Fatal("known usage lost")
		}
		if retry := name == "cut off" || name == "error"; me.retryable != retry {
			t.Fatal(name, "retryable", me.retryable)
		}
		if strings.Contains(sanitizeModelError(me).Error(), testOpaque) {
			t.Fatal("private value in an error")
		}
	}
}

// A workspace's skills come first in the input, in every protocol.
func TestSkillCatalogFitsEveryProtocol(t *testing.T) {
	input := append(catalogInput("skills"), rawInput(userMessage("go"))...)
	claude, gemini := messagesTestModel(), Model{ModelID: "gemini", API: APIChatCompletions}
	for _, m := range []Model{{ModelID: "gpt"}, claude, gemini} {
		c := modelClient{}
		body, err := c.body(modelRequest{model: resolvedModel{Model: m, auth: AuthGitHubCopilot}, input: input, maxTokens: 100})
		if err != nil || !strings.Contains(string(body), "skills") {
			t.Fatal(m.ModelID, string(body), err)
		}
	}
}
