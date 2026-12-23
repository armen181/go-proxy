package upstream

import (
	"context"
	"testing"
)

// TestGenerateRequestParityHeaders pins the Command Code CLI header set: the
// gateway requires the version/environment pair, and parity with the CLI means
// proxied traffic must explicitly disable taste learning and co-flags.
func TestGenerateRequestParityHeaders(t *testing.T) {
	c := NewCommandClient("")
	req, err := c.NewGenerateRequest(
		context.Background(),
		[]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true}`),
		"key-1",
	)
	if err != nil {
		t.Fatalf("NewGenerateRequest: %v", err)
	}
	want := map[string]string{
		"User-Agent":             "cli",
		"x-command-code-version": CommandVersion,
		"x-cli-environment":      "prod",
		"x-taste-learning":       "false",
		"x-co-flag":              "false",
		"Authorization":          "Bearer key-1",
	}
	for k, w := range want {
		if got := req.Header.Get(k); got != w {
			t.Errorf("%s = %q, want %q", k, got, w)
		}
	}
	if req.Header.Get("x-session-id") == "" {
		t.Error("x-session-id missing (stable thread id must be sent)")
	}
	// The name Command Code documents since 2026-12-23; without an id its
	// Provider API answers 400 session_id_required.
	if id := req.Header.Get("CommandCode-Session-Id"); id == "" || id != req.Header.Get("x-session-id") {
		t.Errorf("CommandCode-Session-Id = %q, want the thread id", id)
	}
}

// TestGenerateRequestToolNameRestore: a request with an over-limit tool name
// carries the restore map on the built request so the response converter can
// surface the client's original name.
func TestGenerateRequestToolNameRestore(t *testing.T) {
	long := "mcp__codex_apps__codex_document_control___get_document_tool_schemas"
	c := NewCommandClient("")
	req, err := c.NewGenerateRequest(
		context.Background(),
		[]byte(`{"model":"m","messages":[{"role":"user","content":"go"}],
		  "tools":[{"type":"function","function":{"name":"`+long+`","parameters":{"type":"object"}}}],
		  "stream":true}`),
		"key-1",
	)
	if err != nil {
		t.Fatalf("NewGenerateRequest: %v", err)
	}
	restore := ToolNameRestore(req)
	if len(restore) != 1 {
		t.Fatalf("restore = %v, want exactly one alias", restore)
	}
	for wire, original := range restore {
		if original != long {
			t.Fatalf("restore[%q] = %q, want the original name", wire, original)
		}
	}
	if ToolNameRestore(nil) != nil {
		t.Fatal("ToolNameRestore(nil) must be nil")
	}
}
