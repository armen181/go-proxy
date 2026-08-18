package vision

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// bodyWithImage builds a chat.completions body with one image part (and an
// optional leading text part in the same message).
func bodyWithImage(leadingText string) []byte {
	var content []any
	if leadingText != "" {
		content = append(content, map[string]any{"type": "text", "text": leadingText})
	}
	content = append(content, map[string]any{
		"type":      "image_url",
		"image_url": map[string]any{"url": "data:image/png;base64,AAAA"},
	})
	body, _ := json.Marshal(map[string]any{
		"model":    "deepseek-v4-flash",
		"messages": []any{map[string]any{"role": "user", "content": content}},
	})
	return body
}

func TestHasImage(t *testing.T) {
	if got := hasImage([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)); got != 0 {
		t.Fatalf("string content counted as image: %d", got)
	}
	if got := hasImage(bodyWithImage("")); got != 1 {
		t.Fatalf("single image body: got %d, want 1", got)
	}
	// Multiple images across messages.
	body := []byte(`{"model":"m","messages":[
		{"role":"user","content":[{"type":"image_url","image_url":{"url":"a"}}]},
		{"role":"user","content":[{"type":"text","text":"t"},{"type":"image_url","image_url":{"url":"b"}}]}
	]}`)
	if got := hasImage(body); got != 2 {
		t.Fatalf("two-image body: got %d, want 2", got)
	}
	// Non-JSON body → 0 (no panics).
	if got := hasImage([]byte("not json")); got != 0 {
		t.Fatalf("garbage body counted: %d", got)
	}
}

func TestMaybeBridgeNoImagePassthrough(t *testing.T) {
	b := &Bridge{Enabled: true, Engine: "eng", Capability: func(string) bool { return false }}
	body := []byte(`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	out, stats := b.MaybeBridge(context.Background(), "deepseek-v4-flash", body)
	if !bytes.Equal(out, body) {
		t.Fatalf("no-image body changed:\n got %q\nwant %q", out, body)
	}
	if stats.Stripped || stats.Bridged || stats.Images != 0 {
		t.Fatalf("no-image stats wrong: %+v", stats)
	}
}

func TestMaybeBridgeVisionCapablePassthrough(t *testing.T) {
	b := &Bridge{Enabled: true, Engine: "eng", Capability: func(m string) bool { return m == "gpt-5.6-luna" }}
	body := bodyWithImage("")
	out, stats := b.MaybeBridge(context.Background(), "gpt-5.6-luna", body)
	if !bytes.Equal(out, body) {
		t.Fatalf("vision-capable model body changed")
	}
	if stats.Stripped || stats.Bridged || stats.Images != 1 {
		t.Fatalf("vision-capable stats wrong: %+v", stats)
	}
	// The capability receives the bare (normalized) model id.
	b2 := &Bridge{Enabled: true, Capability: func(m string) bool {
		if m != "deepseek-v4-flash" {
			t.Fatalf("capability called with %q, want bare model id", m)
		}
		return false
	}}
	if _, stats := b2.MaybeBridge(context.Background(), "commandcode/deepseek-v4-flash", bodyWithImage("")); !stats.Stripped {
		t.Fatalf("commandcode-scoped model not stripped: %+v", stats)
	}
}

func TestMaybeBridgeStripOff(t *testing.T) {
	// Bridge absent (nil) → strip with the "off" message.
	b := &Bridge{Capability: func(string) bool { return false }}
	body := bodyWithImage("see this")
	out, stats := b.MaybeBridge(context.Background(), "deepseek-v4-flash", body)
	if !stats.Stripped || stats.Bridged || stats.Images != 1 || stats.EvidenceReplaced != 0 {
		t.Fatalf("strip stats wrong: %+v", stats)
	}
	if bytes.Equal(out, body) {
		t.Fatalf("strip returned the same body")
	}
	// The forwarded body must contain the placeholder and NO image_url part.
	if !strings.Contains(string(out), "[Image 1 could not be read: vision bridge is off]") {
		t.Fatalf("placeholder missing from stripped body: %s", out)
	}
	if strings.Contains(string(out), "image_url") {
		t.Fatalf("stripped body still carries image_url: %s", out)
	}
	// The leading text part must be preserved.
	if !strings.Contains(string(out), "see this") {
		t.Fatalf("leading text part lost: %s", out)
	}
}

func TestMaybeBridgeStripNoEngine(t *testing.T) {
	// Bridge enabled but no engine → the engine-unavailable variant.
	b := &Bridge{Enabled: true, Capability: func(string) bool { return false }}
	body := bodyWithImage("")
	out, stats := b.MaybeBridge(context.Background(), "deepseek-v4-flash", body)
	if !stats.Stripped {
		t.Fatalf("enabled-no-engine must strip: %+v", stats)
	}
	if !strings.Contains(string(out), "no vision engine is available") {
		t.Fatalf("engine-unavailable placeholder missing: %s", out)
	}
}

func TestStripPreservesStructure(t *testing.T) {
	body := []byte(`{
		"model": "deepseek-v4-flash",
		"stream": true,
		"tools": [{"type": "function", "function": {"name": "f"}}],
		"messages": [
			{"role": "system", "content": "be nice"},
			{"role": "user", "content": [
				{"type": "text", "text": "what is this?"},
				{"type": "image_url", "image_url": {"url": "data:image/png;base64,AAAA"}},
				{"type": "text", "text": "and this"}
			]},
			{"role": "assistant", "content": "ok", "tool_calls": [{"id": "c1", "type": "function", "function": {"name": "f", "arguments": "{}"}}]}
		]
	}`)
	b := &Bridge{Capability: func(string) bool { return false }}
	out, stats := b.MaybeBridge(context.Background(), "deepseek-v4-flash", body)
	if !stats.Stripped || stats.Images != 1 {
		t.Fatalf("stats wrong: %+v", stats)
	}
	var doc struct {
		Model    string          `json:"model"`
		Stream   bool            `json:"stream"`
		Tools    json.RawMessage `json:"tools"`
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("stripped body not valid JSON: %v", err)
	}
	if doc.Model != "deepseek-v4-flash" || !doc.Stream {
		t.Fatalf("top-level fields lost: model=%q stream=%v", doc.Model, doc.Stream)
	}
	if len(doc.Tools) == 0 {
		t.Fatalf("tools lost from stripped body")
	}
	if len(doc.Messages) != 3 {
		t.Fatalf("messages count = %d, want 3", len(doc.Messages))
	}
	parts, ok := doc.Messages[1].Content.([]any)
	if !ok {
		t.Fatalf("user content not a parts list: %T", doc.Messages[1].Content)
	}
	if len(parts) != 3 {
		t.Fatalf("user parts count = %d, want 3 (text + placeholder + text)", len(parts))
	}
	if p, ok := parts[0].(map[string]any); !ok || p["type"] != "text" || p["text"] != "what is this?" {
		t.Fatalf("first part lost: %v", parts[0])
	}
	mid, ok := parts[1].(map[string]any)
	if !ok || mid["type"] != "text" || !strings.Contains(mid["text"].(string), "Image 1 could not be read") {
		t.Fatalf("middle part not the placeholder: %v", parts[1])
	}
	if p, ok := parts[2].(map[string]any); !ok || p["type"] != "text" || p["text"] != "and this" {
		t.Fatalf("third part lost: %v", parts[2])
	}
	// The assistant tool_calls survive untouched.
	if tc, ok := doc.Messages[2].Content.(string); !ok || tc != "ok" {
		t.Fatalf("assistant content lost: %v", doc.Messages[2].Content)
	}
}

func TestStripNumbersImages(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":[
		{"type":"image_url","image_url":{"url":"a"}},
		{"type":"image_url","image_url":{"url":"b"}}
	]}]}`)
	b := &Bridge{Capability: func(string) bool { return false }}
	out, stats := b.MaybeBridge(context.Background(), "m", body)
	if !stats.Stripped || stats.Images != 2 {
		t.Fatalf("stats wrong: %+v", stats)
	}
	s := string(out)
	if !strings.Contains(s, "[Image 1 could not be read") || !strings.Contains(s, "[Image 2 could not be read") {
		t.Fatalf("image numbering wrong: %s", s)
	}
	if strings.Contains(s, "image_url") {
		t.Fatalf("image_url survived strip: %s", s)
	}
}

func TestStripUnparseableBodyPassthrough(t *testing.T) {
	b := &Bridge{Capability: func(string) bool { return false }}
	body := []byte(`{"model":"m","messages":"not-a-list"}`)
	out, stats := b.MaybeBridge(context.Background(), "m", body)
	if !bytes.Equal(out, body) {
		t.Fatalf("unparseable body modified: %q", out)
	}
	if stats.Stripped {
		t.Fatalf("unparseable body marked stripped")
	}
}
