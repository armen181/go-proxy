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
