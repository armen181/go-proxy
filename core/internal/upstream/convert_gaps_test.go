package upstream

import (
	"encoding/json"
	"strings"
	"testing"
)

// gatewayEnvelope is the subset of the gateway body the conversion tests
// inspect.
type gatewayEnvelope struct {
	Params struct {
		System    string `json:"system"`
		MaxTokens int    `json:"max_tokens"`
		Messages  []struct {
			Role    string `json:"role"`
			Content []struct {
				Type       string          `json:"type"`
				Text       string          `json:"text"`
				Image      string          `json:"image"`
				MimeType   string          `json:"mimeType"`
				ToolCallID string          `json:"toolCallId"`
				ToolName   string          `json:"toolName"`
				Output     json.RawMessage `json:"output"`
				Input      json.RawMessage `json:"input"`
			} `json:"content"`
		} `json:"messages"`
	} `json:"params"`
}

func convertForTest(t *testing.T, body string) gatewayEnvelope {
	t.Helper()
	out, _, err := ConvertOpenAIRequest([]byte(body))
	if err != nil {
		t.Fatalf("ConvertOpenAIRequest: %v", err)
	}
	var gb gatewayEnvelope
	if err := json.Unmarshal(out, &gb); err != nil {
		t.Fatalf("unmarshal gateway body: %v", err)
	}
	return gb
}

// TestNeutralSystemPrompt: a request with no system message must send the
// neutral prompt instead of an empty system (an empty system makes the
// gateway splice in its own CLI preamble).
func TestNeutralSystemPrompt(t *testing.T) {
	gb := convertForTest(t, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	if gb.Params.System != "You are a helpful assistant." {
		t.Fatalf("system = %q, want the neutral prompt", gb.Params.System)
	}
}

// TestSystemPromptPreserved: a request with a system message keeps it (and
// does not add the neutral prompt).
func TestSystemPromptPreserved(t *testing.T) {
	gb := convertForTest(t, `{"model":"deepseek-v4-flash","messages":[{"role":"system","content":"Be terse"},{"role":"user","content":"hi"}],"stream":true}`)
	if gb.Params.System != "" {
		t.Fatalf("system = %q, want empty (system folds into the first user turn)", gb.Params.System)
	}
	first := gb.Params.Messages[0]
	if first.Role != "user" || len(first.Content) == 0 || !strings.Contains(first.Content[0].Text, "Be terse") {
		t.Fatalf("folded system missing: %+v", first)
	}
}

// TestImageMediaType: the media type is derived from the data: URL prefix and
// from the file extension, not hardcoded to image/png.
func TestImageMediaType(t *testing.T) {
	cases := []struct {
		url  string
		want string
	}{
		{"data:image/png;base64,iVBORw0KGgo=", "image/png"},
		{"data:image/jpeg;base64,/9j/4AAQ", "image/jpeg"},
		{"data:image/webp;base64,UklGR", "image/webp"},
		{"https://example.com/photo.jpg", "image/jpeg"},
		{"https://example.com/photo.png?size=1", "image/png"},
		{"https://example.com/gif.gif", "image/gif"},
	}
	for _, c := range cases {
		body := `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"see"},{"type":"image_url","image_url":{"url":"` + c.url + `"}}]}],"stream":true}`
		gb := convertForTest(t, body)
		parts := gb.Params.Messages[0].Content
		var mime string
		for _, p := range parts {
			if p.Type == "image" {
				mime = p.MimeType
			}
		}
		if mime != c.want {
			t.Errorf("url %q: mimeType = %q, want %q", c.url, mime, c.want)
		}
	}
}

// TestToolResultErrorText: a failed tool (opencode prefixes failed tool
// results with "Error:") is sent as {type:"error-text"} instead of
// {type:"text"}.
func TestToolResultErrorText(t *testing.T) {
	body := `{"model":"m","messages":[
	  {"role":"user","content":"run calc"},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"calc","arguments":"{}"}}]},
	  {"role":"tool","tool_call_id":"call_1","content":"Error: division by zero"}
	],"stream":true}`
	gb := convertForTest(t, body)
	toolMsg := gb.Params.Messages[len(gb.Params.Messages)-1]
	if toolMsg.Role != "tool" || len(toolMsg.Content) != 1 {
		t.Fatalf("tool msg = %+v", toolMsg)
	}
	var out struct {
		Type  string `json:"type"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(toolMsg.Content[0].Output, &out); err != nil {
		t.Fatalf("output: %v", err)
	}
	if out.Type != "error-text" {
		t.Fatalf("output.type = %q, want error-text", out.Type)
	}
	if out.Value != "Error: division by zero" {
		t.Fatalf("output.value = %q", out.Value)
	}
}

// TestToolResultTextShape: a successful tool stays {type:"text"}.
func TestToolResultTextShape(t *testing.T) {
	body := `{"model":"m","messages":[
	  {"role":"user","content":"run calc"},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"calc","arguments":"{}"}}]},
	  {"role":"tool","tool_call_id":"call_1","content":"42"}
	],"stream":true}`
	gb := convertForTest(t, body)
	toolMsg := gb.Params.Messages[len(gb.Params.Messages)-1]
	var out struct {
		Type  string `json:"type"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(toolMsg.Content[0].Output, &out); err != nil {
		t.Fatalf("output: %v", err)
	}
	if out.Type != "text" {
		t.Fatalf("output.type = %q, want text", out.Type)
	}
}

// TestToolNameAttached: the tool-result part carries the tool name remembered
// from the assistant tool_call (and the caller-provided name when present).
func TestToolNameAttached(t *testing.T) {
	body := `{"model":"m","messages":[
	  {"role":"user","content":"run calc"},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"calc","arguments":"{}"}}]},
	  {"role":"tool","tool_call_id":"call_1","content":"42"}
	],"stream":true}`
	gb := convertForTest(t, body)
	toolMsg := gb.Params.Messages[len(gb.Params.Messages)-1]
	if toolMsg.Content[0].ToolName != "calc" {
		t.Fatalf("toolName = %q, want calc (remembered from assistant tool_call)", toolMsg.Content[0].ToolName)
	}

	// A caller that carries the name on the tool message wins.
	body2 := `{"model":"m","messages":[
	  {"role":"tool","tool_call_id":"call_9","name":"calc","content":"42"}
	],"stream":true}`
	gb2 := convertForTest(t, body2)
	if gb2.Params.Messages[0].Content[0].ToolName != "calc" {
		t.Fatalf("toolName = %q, want calc (from message name)", gb2.Params.Messages[0].Content[0].ToolName)
	}
}

// TestConsecutiveToolResultsCoalesced: consecutive tool results become ONE
// gateway tool message with multiple parts.
func TestConsecutiveToolResultsCoalesced(t *testing.T) {
	body := `{"model":"m","messages":[
	  {"role":"user","content":"run both"},
	  {"role":"assistant","content":null,"tool_calls":[
	    {"id":"call_1","type":"function","function":{"name":"a","arguments":"{}"}},
	    {"id":"call_2","type":"function","function":{"name":"b","arguments":"{}"}}
	  ]},
	  {"role":"tool","tool_call_id":"call_1","content":"1"},
	  {"role":"tool","tool_call_id":"call_2","content":"2"}
	],"stream":true}`
	gb := convertForTest(t, body)
	last := gb.Params.Messages[len(gb.Params.Messages)-1]
	if last.Role != "tool" {
		t.Fatalf("last role = %q, want tool", last.Role)
	}
	if len(last.Content) != 2 {
		t.Fatalf("tool message parts = %d, want 2 (coalesced)", len(last.Content))
	}
	if last.Content[0].ToolCallID != "call_1" || last.Content[1].ToolCallID != "call_2" {
		t.Fatalf("parts = %+v", last.Content)
	}
}

// TestMaxTokensDefault: no max_tokens on the request → 64000 on the wire.
func TestMaxTokensDefault(t *testing.T) {
	gb := convertForTest(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	if gb.Params.MaxTokens != 64000 {
		t.Fatalf("max_tokens = %d, want 64000", gb.Params.MaxTokens)
	}
	// An explicit value is preserved.
	gb2 := convertForTest(t, `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":100,"stream":true}`)
	if gb2.Params.MaxTokens != 100 {
		t.Fatalf("max_tokens = %d, want 100", gb2.Params.MaxTokens)
	}
}

// TestToolResultImagesRideUserCarrier: image parts inside a tool result cannot
// live in the text-only tool-result output; the text keeps an [image] marker
// and the bytes ride a follow-up user message.
func TestToolResultImagesRideUserCarrier(t *testing.T) {
	body := `{"model":"m","messages":[
	  {"role":"user","content":"view it"},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"view_image","arguments":"{}"}}]},
	  {"role":"tool","tool_call_id":"call_1","content":[
	    {"type":"text","text":"screenshot"},
	    {"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}
	  ]}
	],"stream":true}`
	gb := convertForTest(t, body)
	toolIdx, carrierIdx := -1, -1
	for i, m := range gb.Params.Messages {
		if m.Role == "tool" {
			toolIdx = i
		}
		if m.Role == "user" && len(m.Content) > 0 && m.Content[0].Type == "image" {
			carrierIdx = i
		}
	}
	if toolIdx < 0 {
		t.Fatal("tool message missing")
	}
	var out struct {
		Type  string `json:"type"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(gb.Params.Messages[toolIdx].Content[0].Output, &out); err != nil {
		t.Fatalf("output: %v", err)
	}
	if out.Value != "screenshot[image]" {
		t.Fatalf("tool text = %q, want %q", out.Value, "screenshot[image]")
	}
	if carrierIdx < 0 {
		t.Fatal("image carrier user message missing")
	}
	if carrierIdx != len(gb.Params.Messages)-1 {
		t.Fatalf("carrier must be last (after the tool results): %+v", gb.Params.Messages)
	}
	part := gb.Params.Messages[carrierIdx].Content[0]
	if part.Image == "" || part.MimeType != "image/png" {
		t.Fatalf("carrier part = %+v", part)
	}
}

// TestToolResultImageCarrierWaitsForParallelResults: with parallel tool calls
// the carrier must not split the results — it lands after both.
func TestToolResultImageCarrierWaitsForParallelResults(t *testing.T) {
	body := `{"model":"m","messages":[
	  {"role":"user","content":"run both"},
	  {"role":"assistant","content":null,"tool_calls":[
	    {"id":"call_1","type":"function","function":{"name":"shot","arguments":"{}"}},
	    {"id":"call_2","type":"function","function":{"name":"calc","arguments":"{}"}}
	  ]},
	  {"role":"tool","tool_call_id":"call_1","content":[{"type":"image_url","image_url":{"url":"https://x.test/a.png"}}]},
	  {"role":"tool","tool_call_id":"call_2","content":"2"}
	],"stream":true}`
	gb := convertForTest(t, body)
	roles := make([]string, 0, len(gb.Params.Messages))
	for _, m := range gb.Params.Messages {
		roles = append(roles, m.Role)
	}
	// user, assistant, tool, user(carrier)
	want := []string{"user", "assistant", "tool", "user"}
	if strings.Join(roles, ",") != strings.Join(want, ",") {
		t.Fatalf("roles = %v, want %v", roles, want)
	}
	tool := gb.Params.Messages[2]
	if len(tool.Content) != 2 {
		t.Fatalf("parallel results must coalesce into one tool message, got %d parts", len(tool.Content))
	}
	carrier := gb.Params.Messages[3]
	if carrier.Content[0].Type != "image" {
		t.Fatalf("carrier part = %+v", carrier.Content[0])
	}
}

// longToolName is one char over the gateway's 64-char function-name limit.
const longToolName = "mcp__codex_apps__codex_document_control___get_document_tool_schemas"

// TestAssistantReasoningReplayed: DeepSeek-style reasoning_content on an
// assistant history turn is sent as a reasoning part so thinking-mode replay
// survives the conversion.
func TestAssistantReasoningReplayed(t *testing.T) {
	body := `{"model":"m","messages":[
	  {"role":"user","content":"hi"},
	  {"role":"assistant","content":"answer","reasoning_content":"thinking hard"},
	  {"role":"user","content":"next"}
	],"stream":true}`
	gb := convertForTest(t, body)
	assistant := gb.Params.Messages[1]
	if assistant.Role != "assistant" || len(assistant.Content) < 2 {
		t.Fatalf("assistant = %+v", assistant)
	}
	if assistant.Content[0].Type != "reasoning" || assistant.Content[0].Text != "thinking hard" {
		t.Fatalf("first part = %+v, want reasoning", assistant.Content[0])
	}
	if assistant.Content[1].Type != "text" || assistant.Content[1].Text != "answer" {
		t.Fatalf("second part = %+v, want text", assistant.Content[1])
	}
}

// TestWireToolNameBoundAndRestore: names over 64 chars are aliased
// deterministically everywhere in the request, and the returned restore map
// maps the alias back for the response stream.
func TestWireToolNameBoundAndRestore(t *testing.T) {
	if len(longToolName) <= maxWireToolName {
		t.Fatalf("fixture name must exceed %d chars", maxWireToolName)
	}
	body := `{"model":"m","messages":[
	  {"role":"user","content":"go"},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"` + longToolName + `","arguments":"{}"}}]},
	  {"role":"tool","tool_call_id":"call_1","content":"ok"}
	],
	"tools":[{"type":"function","function":{"name":"` + longToolName + `","description":"d","parameters":{"type":"object","properties":{}}}}],
	"stream":true}`
	out, _, restore, err := ConvertOpenAIRequestMapped([]byte(body))
	if err != nil {
		t.Fatalf("ConvertOpenAIRequestMapped: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	params := doc["params"].(map[string]any)
	tools := params["tools"].([]any)
	wireFromDecl := tools[0].(map[string]any)["name"].(string)
	msgs := params["messages"].([]any)
	assistant := msgs[1].(map[string]any)
	wireFromCall := assistant["content"].([]any)[0].(map[string]any)["toolName"].(string)
	toolMsg := msgs[2].(map[string]any)
	wireFromResult := toolMsg["content"].([]any)[0].(map[string]any)["toolName"].(string)

	if len(wireFromDecl) > maxWireToolName {
		t.Fatalf("wire name length = %d, want <= %d", len(wireFromDecl), maxWireToolName)
	}
	if wireFromDecl != wireFromCall || wireFromDecl != wireFromResult {
		t.Fatalf("wire names disagree: decl=%q call=%q result=%q", wireFromDecl, wireFromCall, wireFromResult)
	}
	if restore[wireFromDecl] != longToolName {
		t.Fatalf("restore[%q] = %q, want the original name", wireFromDecl, restore[wireFromDecl])
	}

	// The response stream surfaces the client's original name.
	conv := &CommandStreamConverter{}
	conv.RestoreToolNames(restore)
	events := conv.FeedLine(`{"type":"tool-call","toolCallId":"call_1","toolName":"` + wireFromDecl + `","input":{}}`)
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	choices := events[0]["choices"].([]any)
	delta := choices[0].(map[string]any)["delta"].(map[string]any)
	tc := delta["tool_calls"].([]any)[0].(map[string]any)
	got := tc["function"].(map[string]any)["name"].(string)
	if got != longToolName {
		t.Fatalf("restored tool name = %q, want %q", got, longToolName)
	}
}

// TestWireToolNamesUnderLimitUnchanged: short names are not mapped at all.
func TestWireToolNamesUnderLimitUnchanged(t *testing.T) {
	_, _, restore, err := ConvertOpenAIRequestMapped([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],
	  "tools":[{"type":"function","function":{"name":"calc","parameters":{"type":"object"}}}],"stream":true}`))
	if err != nil {
		t.Fatalf("ConvertOpenAIRequestMapped: %v", err)
	}
	if len(restore) != 0 {
		t.Fatalf("restore = %v, want empty for short names", restore)
	}
}
