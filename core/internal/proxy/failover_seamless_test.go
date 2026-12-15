package proxy

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

const chatReq = `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`

// odInsufficientAt is the verbatim Open-Design 402 shape with a chosen reset.
func odInsufficientAt(reset time.Time) string {
	return `{"error":{"type":"insufficient_balance","code":"insufficient_balance","message":"[code=insufficient_balance] Coding Plan quota is exhausted and wallet balance is insufficient. Please top up your wallet to continue now. Coding Plan quota resets at ` +
		reset.UTC().Format(time.RFC3339) + `; this does not replenish your wallet."}}`
}

func odWire(srvURL string) func(o *Options) {
	return func(o *Options) {
		o.OpenDesign = upstream.NewOpenDesignClientWithClient(srvURL+"/v1", "", &http.Client{})
	}
}

func TestOpenDesign402FailsOverToNextAccount(t *testing.T) {
	reset := time.Now().Add(96 * time.Hour).UTC().Truncate(time.Second)
	fake, hits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-a": {Status: 402, Body: odInsufficientAt(reset)},
		"sk-test-b": {Status: 200, Body: okChat},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("a"), odAccount("b")}, odWire(fake.URL))

	status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 200 || strings.Contains(body, "insufficient") {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if hits("sk-test-a") != 1 || hits("sk-test-b") != 1 {
		t.Fatalf("hits a=%d b=%d", hits("sk-test-a"), hits("sk-test-b"))
	}
	a, _ := h.reg.Get("a")
	if d := a.CooldownUntil.Sub(reset); d < -time.Second || d > time.Second {
		t.Fatalf("bench until %v, want %v", a.CooldownUntil, reset)
	}
	if a.CooldownReason != "quota exhausted" {
		t.Fatalf("reason=%q", a.CooldownReason)
	}
}

func TestBenchedAccountNotRetriedUntilReset(t *testing.T) {
	fake, hits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-a": {Status: 402, Body: odInsufficientAt(time.Now().Add(96 * time.Hour))},
		"sk-test-b": {Status: 200, Body: okChat},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("a"), odAccount("b")}, odWire(fake.URL))
	for i := 0; i < 4; i++ {
		if status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq); status != 200 {
			t.Fatalf("request %d: status=%d body=%s", i, status, body)
		}
	}
	if hits("sk-test-a") != 1 || hits("sk-test-b") != 4 {
		t.Fatalf("hits a=%d (want 1) b=%d (want 4)", hits("sk-test-a"), hits("sk-test-b"))
	}
}

func TestBenchedAccountReturnsAfterReset(t *testing.T) {
	fake, hits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-a": {Status: 200, Body: okChat},
		"sk-test-b": {Status: 200, Body: okChat},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("a"), odAccount("b")}, odWire(fake.URL))
	h.reg.MarkBenched("a", time.Now().Add(-time.Second), "", "quota exhausted") // already expired
	if status, _, _ := h.post(t, "/open-design/v1/chat/completions", chatReq); status != 200 {
		t.Fatalf("status=%d", status)
	}
	if hits("sk-test-a") != 1 || hits("sk-test-b") != 0 {
		t.Fatalf("hits a=%d (want 1) b=%d (want 0)", hits("sk-test-a"), hits("sk-test-b"))
	}
}

func TestRateLimitWalksAllCandidates(t *testing.T) {
	limited := fakeReply{Status: 429, Body: `{"error":{"message":"Too many requests"}}`}
	fake, hits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-a": limited, "sk-test-b": limited, "sk-test-c": limited,
		"sk-test-d": {Status: 200, Body: okChat},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("a"), odAccount("b"), odAccount("c"), odAccount("d")}, odWire(fake.URL))
	status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if hits("sk-test-d") != 1 {
		t.Fatalf("d hits=%d", hits("sk-test-d"))
	}
	for _, id := range []string{"a", "b", "c"} {
		a, _ := h.reg.Get(id)
		left := time.Until(a.CooldownUntil)
		if a.CooldownReason != "rate limited" || left < 50*time.Second || left > 70*time.Second {
			t.Fatalf("%s: reason=%q left=%v", id, a.CooldownReason, left)
		}
	}
}

func TestStreamingRequestFailsOverOn402(t *testing.T) {
	fake, _, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-a": {Status: 402, Body: odInsufficientAt(time.Now().Add(time.Hour))},
		"sk-test-b": {Status: 200, Stream: true},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("a"), odAccount("b")}, odWire(fake.URL))
	status, body, hdr := h.post(t, "/open-design/v1/chat/completions",
		`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	if status != 200 || !strings.Contains(hdr.Get("Content-Type"), "text/event-stream") ||
		!strings.Contains(body, "data: [DONE]") || strings.Contains(body, "insufficient") {
		t.Fatalf("status=%d ct=%q body=%s", status, hdr.Get("Content-Type"), body)
	}
}

func TestAllExhaustedReturnsClearMessage(t *testing.T) {
	reset := time.Now().Add(96 * time.Hour)
	fake, _, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-a": {Status: 402, Body: odInsufficientAt(reset)},
		"sk-test-b": {Status: 402, Body: odInsufficientAt(reset.Add(time.Hour))},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("a"), odAccount("b")}, odWire(fake.URL))
	status, body, hdr := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 429 || hdr.Get("Retry-After") == "" {
		t.Fatalf("status=%d retry-after=%q body=%s", status, hdr.Get("Retry-After"), body)
	}
	if !strings.Contains(body, "Next available: a at ") || strings.Contains(body, "insufficient") {
		t.Fatalf("body=%s", body)
	}
	// A second request is answered from the bench without touching upstream.
	status2, body2, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status2 != 429 || !strings.Contains(body2, "Next available: a at ") {
		t.Fatalf("second: status=%d body=%s", status2, body2)
	}
}

func TestDisabledAccountNeverTriedOnFailover(t *testing.T) {
	fake, hits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-a": {Status: 402, Body: odInsufficientAt(time.Now().Add(time.Hour))},
		"sk-test-b": {Status: 200, Body: okChat},
		"sk-test-c": {Status: 200, Body: okChat},
	})
	b := odAccount("b")
	b.Enabled = false
	h := newFailoverHarness(t, []config.Account{odAccount("a"), b, odAccount("c")}, odWire(fake.URL))
	if status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq); status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if hits("sk-test-b") != 0 || hits("sk-test-c") != 1 {
		t.Fatalf("hits b=%d (want 0) c=%d (want 1)", hits("sk-test-b"), hits("sk-test-c"))
	}
}
