//go:build freewip

// WIP: exercises the opencode-free provider, whose implementation currently
// lives in stash@{0} ("wip-muse-spark") and conflicts with this branch. Run
// these tests with: go test -tags freewip ./...
package proxy

import (
	"encoding/json"
	"testing"
)

func TestNormalizeModelStripsFreePrefix(t *testing.T) {
	cases := map[string]string{
		"opencode-free/mimo-v2.5-free":           "mimo-v2.5-free",
		"opencode/mimo-v2.5-free":                "mimo-v2.5-free",
		"opencode-go/kimi-k3":                    "kimi-k3",
		"commandcode/deepseek/deepseek-v4-flash": "deepseek/deepseek-v4-flash",
		"kimi-k3":                                "kimi-k3",
	}
	for in, want := range cases {
		if got := normalizeModel(in); got != want {
			t.Errorf("normalizeModel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExtractModelKeepsScopedFreeIDForRouting(t *testing.T) {
	body, _ := json.Marshal(map[string]any{"model": "opencode-free/mimo-v2.5-free"})
	original, normalized, out := extractModel(body)
	if original != "opencode-free/mimo-v2.5-free" {
		t.Errorf("original = %q, want scoped id", original)
	}
	if normalized != "mimo-v2.5-free" {
		t.Errorf("normalized = %q, want bare id", normalized)
	}
	var doc struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(out, &doc); err != nil || doc.Model != "mimo-v2.5-free" {
		t.Errorf("forwarded body model = %q, want bare id", doc.Model)
	}
}

func TestChatToResponsesDropsReasoningEffort(t *testing.T) {
	body, _ := json.Marshal(map[string]any{
		"model":            "muse-spark-1.3-contributor-free",
		"messages":         []any{map[string]any{"role": "user", "content": "hi"}},
		"reasoning_effort": "high",
		"max_tokens":       100,
		"stream":           false,
	})
	out, ok := chatToResponses(body)
	if !ok {
		t.Fatal("chatToResponses failed")
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, has := doc["reasoning_effort"]; has {
		t.Error("reasoning_effort survived translation (upstream rejects it)")
	}
	r, ok := doc["reasoning"].(map[string]any)
	if !ok || r["effort"] != "high" {
		t.Errorf("reasoning.effort = %v, want high", doc["reasoning"])
	}
	if _, has := doc["input"]; !has {
		t.Error("translated body missing input")
	}
}

func TestChatToResponsesFreeMuseDefaultCap(t *testing.T) {
	body, _ := json.Marshal(map[string]any{
		"model":    "muse-spark-1.3-contributor-free",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	out, ok := chatToResponses(body)
	if !ok {
		t.Fatal("chatToResponses failed")
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got, want := doc["max_output_tokens"], float64(65536); got != want {
		t.Errorf("max_output_tokens = %v, want %v (free-tier cap, not 256k)", got, want)
	}
}

func TestResponsesReplyToChat(t *testing.T) {
	raw2 := []byte(`{"id":"resp_1","created_at":1788716627,"status":"completed","model":"muse-spark-1.3-contributor-free",` +
		`"output":[{"type":"message","content":[{"type":"output_text","text":"muse-ok"}]}],` +
		`"usage":{"input_tokens":13,"output_tokens":5,"total_tokens":18}}`)
	chat, tokens, ok := responsesReplyToChat(raw2, "muse-spark-1.3-contributor-free")
	if !ok {
		t.Fatal("responsesReplyToChat failed")
	}
	if tokens.Input != 13 || tokens.Output != 5 {
		t.Errorf("tokens = %+v, want in=13 out=5", tokens)
	}
	var doc map[string]any
	if err := json.Unmarshal(chat, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	choices, _ := doc["choices"].([]any)
	if len(choices) != 1 {
		t.Fatalf("choices = %d, want 1", len(choices))
	}
	msg, _ := choices[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "muse-ok" {
		t.Errorf("content = %v, want muse-ok", msg["content"])
	}
}

func TestResponsesReplyToChatToolCalls(t *testing.T) {
	raw := []byte(`{"id":"resp_2","created_at":1,"status":"completed","model":"m",` +
		`"output":[{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"path\":\"x\"}"}],` +
		`"usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14}}`)
	chat, _, ok := responsesReplyToChat(raw, "m")
	if !ok {
		t.Fatal("responsesReplyToChat failed")
	}
	var doc map[string]any
	if err := json.Unmarshal(chat, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	choices, _ := doc["choices"].([]any)
	msg, _ := choices[0].(map[string]any)["message"].(map[string]any)
	tcs, _ := msg["tool_calls"].([]any)
	if len(tcs) != 1 {
		t.Fatalf("tool_calls = %d, want 1", len(tcs))
	}
	fn, _ := tcs[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "read_file" {
		t.Errorf("tool name = %v", fn["name"])
	}
	if fr, _ := choices[0].(map[string]any)["finish_reason"].(string); fr != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", fr)
	}
}

func TestResponsesReplyToChatChunks(t *testing.T) {
	raw := []byte(`{"id":"resp_9","created_at":7,"status":"completed","model":"m",` +
		`"output":[{"type":"message","content":[{"type":"output_text","text":"hey"}]},` +
		`{"type":"function_call","call_id":"call_7","name":"do","arguments":"{}"}],` +
		`"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`)
	chunks := responsesReplyToChatChunks(raw, "m")
	if len(chunks) != 3 {
		t.Fatalf("chunks = %d, want 3 (content + tool + final)", len(chunks))
	}
	var first, last map[string]any
	if err := json.Unmarshal(chunks[0], &first); err != nil {
		t.Fatalf("chunk0 decode: %v", err)
	}
	if first["object"] != "chat.completion.chunk" {
		t.Errorf("chunk0 object = %v, want chat.completion.chunk", first["object"])
	}
	choices, _ := first["choices"].([]any)
	delta, _ := choices[0].(map[string]any)["delta"].(map[string]any)
	if delta["content"] != "hey" {
		t.Errorf("chunk0 delta = %v, want content hey", delta)
	}
	if err := json.Unmarshal(chunks[2], &last); err != nil {
		t.Fatalf("final decode: %v", err)
	}
	lc, _ := last["choices"].([]any)
	if fr := lc[0].(map[string]any)["finish_reason"]; fr != "tool_calls" {
		t.Errorf("final finish = %v, want tool_calls", fr)
	}
	if _, has := last["usage"]; !has {
		t.Error("final chunk missing usage")
	}
}

func TestChatToResponsesAddsReasoningSummary(t *testing.T) {
	body, _ := json.Marshal(map[string]any{
		"model":            "muse-spark-1.3-contributor-free",
		"messages":         []any{map[string]any{"role": "user", "content": "hi"}},
		"reasoning_effort": "high",
	})
	out, ok := chatToResponses(body)
	if !ok {
		t.Fatal("chatToResponses failed")
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	r, ok := doc["reasoning"].(map[string]any)
	if !ok || r["effort"] != "high" || r["summary"] != "auto" {
		t.Errorf("reasoning = %v, want {effort:high summary:auto}", doc["reasoning"])
	}
}

func TestResponsesReplyToChatReasoning(t *testing.T) {
	raw := []byte(`{"id":"resp_r","created_at":7,"status":"completed","model":"m",` +
		`"output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"thinking hard"}]},` +
		`{"type":"message","content":[{"type":"output_text","text":"done"}]}],` +
		`"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`)
	chat, _, ok := responsesReplyToChat(raw, "m")
	if !ok {
		t.Fatal("responsesReplyToChat failed")
	}
	var doc map[string]any
	if err := json.Unmarshal(chat, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	choices, _ := doc["choices"].([]any)
	msg, _ := choices[0].(map[string]any)["message"].(map[string]any)
	if msg["reasoning_content"] != "thinking hard" {
		t.Errorf("reasoning_content = %v", msg["reasoning_content"])
	}
	if msg["content"] != "done" {
		t.Errorf("content = %v, want done", msg["content"])
	}
	chunks := responsesReplyToChatChunks(raw, "m")
	if len(chunks) != 3 {
		t.Fatalf("chunks = %d, want 3 (reasoning + content + final)", len(chunks))
	}
	var first map[string]any
	if err := json.Unmarshal(chunks[0], &first); err != nil {
		t.Fatalf("chunk0 decode: %v", err)
	}
	fc, _ := first["choices"].([]any)
	delta, _ := fc[0].(map[string]any)["delta"].(map[string]any)
	if delta["reasoning_content"] != "thinking hard" {
		t.Errorf("chunk0 delta = %v, want reasoning_content", delta)
	}
}
