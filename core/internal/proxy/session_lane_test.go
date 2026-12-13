package proxy

import (
	"net/http"
	"testing"
)

// TestOpenCodeSessionIDPrefersClientLane: a client-supplied thread/session
// header identifies one conversation exactly, so it must win over the
// content-derived fallback and stay stable while the conversation grows.
func TestOpenCodeSessionIDPrefersClientLane(t *testing.T) {
	bodyA := []byte(`{"model":"m","messages":[{"role":"user","content":"hello"}]}`)
	bodyB := []byte(`{"model":"m","messages":[{"role":"user","content":"hello"},{"role":"user","content":"more"}]}`)

	req := func(lane, parent string) *http.Request {
		r, _ := http.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		if lane != "" {
			r.Header.Set("thread-id", lane)
		}
		if parent != "" {
			r.Header.Set("x-codex-parent-thread-id", parent)
		}
		return r
	}

	a1 := openCodeSessionIDFor(req("thread-a", ""), bodyA)
	a2 := openCodeSessionIDFor(req("thread-a", ""), bodyB)
	if a1 != a2 {
		t.Fatalf("same lane must produce the same id: %q vs %q", a1, a2)
	}
	if a1 == openCodeSessionIDFor(req("thread-b", ""), bodyA) {
		t.Fatal("different lanes must produce different ids")
	}
	if a1 == openCodeSessionIDFor(req("thread-a", "parent-1"), bodyA) {
		t.Fatal("a different parent thread must change the id")
	}
	// A lane beats the content fallback: the content-derived id for bodyA
	// differs from the lane-derived one.
	if a1 == openCodeSessionID(bodyA) {
		t.Fatal("lane-derived id must not equal the content-derived id")
	}
}

// TestOpenCodeSessionIDFallsBackToContent: without a client lane, the
// conversation prefix keeps the value stable across growing histories.
func TestOpenCodeSessionIDFallsBackToContent(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	turn1 := []byte(`{"model":"m","messages":[{"role":"user","content":"hello"}]}`)
	turn2 := []byte(`{"model":"m","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":"next"}]}`)
	if openCodeSessionIDFor(req, turn1) != openCodeSessionIDFor(req, turn2) {
		t.Fatal("content fallback must stay stable as the history grows")
	}
}
