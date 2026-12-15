package upstream

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// gatewayParamsRaw decodes the params object of a converted gateway body.
func gatewayParamsRaw(t *testing.T, body string) map[string]json.RawMessage {
	t.Helper()
	out, _, err := ConvertOpenAIRequest([]byte(body))
	if err != nil {
		t.Fatalf("ConvertOpenAIRequest: %v", err)
	}
	var gb struct {
		Params map[string]json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(out, &gb); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return gb.Params
}

const oneTool = `[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}]`

func TestConvertMaxCompletionTokens(t *testing.T) {
	p := gatewayParamsRaw(t, `{"model":"m","max_completion_tokens":500,"messages":[{"role":"user","content":"hi"}]}`)
	if string(p["max_tokens"]) != "500" {
		t.Fatalf("max_tokens = %s, want 500 (from max_completion_tokens)", p["max_tokens"])
	}
	// max_tokens wins when both are sent.
	p = gatewayParamsRaw(t, `{"model":"m","max_tokens":300,"max_completion_tokens":500,"messages":[{"role":"user","content":"hi"}]}`)
	if string(p["max_tokens"]) != "300" {
		t.Fatalf("max_tokens = %s, want 300", p["max_tokens"])
	}
}

func TestConvertToolChoiceNone(t *testing.T) {
	p := gatewayParamsRaw(t, `{"model":"m","tool_choice":"none","tools":`+oneTool+`,"messages":[{"role":"user","content":"hi"}]}`)
	if _, ok := p["tools"]; ok {
		t.Fatalf("tool_choice none must drop tools, got %s", p["tools"])
	}
	p = gatewayParamsRaw(t, `{"model":"m","tool_choice":"required","tools":`+oneTool+`,"messages":[{"role":"user","content":"hi"}]}`)
	if string(p["tool_choice"]) != `"required"` || p["tools"] == nil {
		t.Fatalf("tool_choice required must pass through with tools: tool_choice=%s tools=%s", p["tool_choice"], p["tools"])
	}
}

func TestConvertSamplingAndStopFields(t *testing.T) {
	p := gatewayParamsRaw(t, `{"model":"m","top_p":0.9,"stop":["\n\n"],"response_format":{"type":"json_object"},"messages":[{"role":"user","content":"hi"}]}`)
	if string(p["top_p"]) != "0.9" {
		t.Fatalf("top_p = %s", p["top_p"])
	}
	if string(p["stop"]) != `["\n\n"]` {
		t.Fatalf("stop = %s", p["stop"])
	}
	if string(p["response_format"]) != `{"type":"json_object"}` {
		t.Fatalf("response_format = %s", p["response_format"])
	}
}

// TestConvertDropsUnknownField: a field the gateway cannot take is dropped
// (and logged once), never a 400 — an extra client field must not take a
// Command Code account out of service.
func TestConvertDropsUnknownField(t *testing.T) {
	out, _, err := ConvertOpenAIRequest([]byte(`{"model":"m","bogus_knob":3,"seed":7,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("unknown fields rejected: %v", err)
	}
	if strings.Contains(string(out), "bogus_knob") || strings.Contains(string(out), "seed") {
		t.Fatalf("unknown fields forwarded: %s", out)
	}
	// Malformed JSON is still a 400.
	if _, _, err := ConvertOpenAIRequest([]byte(`{"model":`)); !errors.Is(err, ErrMalformedBody) {
		t.Fatalf("malformed body err = %v, want ErrMalformedBody", err)
	}
	// Bookkeeping fields clients send routinely are accepted.
	if _, _, err := ConvertOpenAIRequest([]byte(`{"model":"m","user":"u1","store":false,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`)); err != nil {
		t.Fatalf("bookkeeping fields rejected: %v", err)
	}
}

// TestStableThreadIDDiffersAcrossConversations: two conversations with the same
// system prompt and first user turn get different thread ids once they diverge
// (second user turn), and a conversation keeps one id across its own turns
// that carry the same leading history.
func TestStableThreadIDDiffersAcrossConversations(t *testing.T) {
	a := `{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"},{"role":"assistant","content":"yo"},{"role":"user","content":"alpha"}]}`
	b := `{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"},{"role":"assistant","content":"yo"},{"role":"user","content":"beta"}]}`
	ida, err := StableThreadID([]byte(a))
	if err != nil {
		t.Fatal(err)
	}
	idb, _ := StableThreadID([]byte(b))
	if ida == idb {
		t.Fatalf("different conversations share thread id %s", ida)
	}
	// Same conversation, later turn, same assistant id → same thread id.
	a2 := `{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"},{"role":"assistant","id":"msg_1","content":"yo"},{"role":"user","content":"alpha"},{"role":"assistant","id":"msg_2","content":"ok"},{"role":"user","content":"more"}]}`
	a3 := `{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"},{"role":"assistant","id":"msg_1","content":"yo"},{"role":"user","content":"alpha"},{"role":"assistant","id":"msg_2","content":"ok"},{"role":"user","content":"again"}]}`
	x, _ := StableThreadID([]byte(a2))
	y, _ := StableThreadID([]byte(a3))
	if x != y {
		t.Fatalf("same conversation changed thread id across turns: %s vs %s", x, y)
	}
}
