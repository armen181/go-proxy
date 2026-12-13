package proxy

import (
	"encoding/json"
	"testing"
)

// TestTranslateCCResponsesBody: a responses-protocol model routed to a Command
// Code account gets its body translated to chat before the gateway envelope
// conversion (a responses body has no `messages`, so converting it directly
// sent an empty history).
func TestTranslateCCResponsesBody(t *testing.T) {
	body := []byte(`{"model":"gpt-5.6-luna","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}],"stream":true,"max_output_tokens":100}`)
	out, err := translateCCResponsesBody("/v1/responses", body)
	if err != nil {
		t.Fatalf("translateCCResponsesBody: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("translated body is not JSON: %v", err)
	}
	if _, hasInput := doc["input"]; hasInput {
		t.Fatalf("translated body still carries `input`: %s", out)
	}
	msgs, ok := doc["messages"].([]any)
	if !ok || len(msgs) == 0 {
		t.Fatalf("translated body has no messages: %s", out)
	}
}

// TestTranslateCCResponsesBodyChatPassthrough: chat-shaped input (any other
// path) passes through byte-identical.
func TestTranslateCCResponsesBodyChatPassthrough(t *testing.T) {
	chat := []byte(`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	out, err := translateCCResponsesBody("/v1/chat/completions", chat)
	if err != nil {
		t.Fatalf("translateCCResponsesBody: %v", err)
	}
	if string(out) != string(chat) {
		t.Fatalf("chat body changed: %s", out)
	}
}

// TestTranslateCCResponsesBodyInvalid: an untranslatable responses body fails
// loudly instead of reaching the gateway with an empty history.
func TestTranslateCCResponsesBodyInvalid(t *testing.T) {
	if _, err := translateCCResponsesBody("/v1/responses", []byte("not json")); err == nil {
		t.Fatal("invalid responses body must return an error")
	}
}
