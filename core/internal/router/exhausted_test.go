package router

import (
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
)

// Two benched accounts: A back in ~60s (rate limited), B back in 4 days
// (quota exhausted). The message must name the earliest return — A — and
// never leak upstream wording like "insufficient_balance".
func TestExhaustedErrorNamesEarliestReturn(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{odAcct("A"), ocAcct("B")},
		map[string]quota.Usage{"B": okUsage(10)})
	reg.MarkBenched("A", time.Now().Add(60*time.Second), "", "rate limited")
	reg.MarkBenched("B", time.Now().Add(96*time.Hour), "", "quota exhausted")
	r := New()
	r.Rebuild(reg, nil, 0.98)

	e := r.ExhaustedError("deepseek-v4.1-flash", []string{"B", "A"})
	if e.StatusCode != 429 || e.Type != "GoUsageLimitError" {
		t.Fatalf("status/type = %d %q", e.StatusCode, e.Type)
	}
	if !strings.Contains(e.Message, `All accounts for "deepseek-v4.1-flash" are out of quota or rate-limited`) {
		t.Fatalf("message = %q", e.Message)
	}
	if !strings.Contains(e.Message, "Next available: A at ") {
		t.Fatalf("message does not name A: %q", e.Message)
	}
	if e.RetryAfterSecs < 60 || e.RetryAfterSecs > 120 {
		t.Fatalf("retry-after = %d", e.RetryAfterSecs)
	}
	if strings.Contains(strings.ToLower(e.Message), "insufficient") {
		t.Fatalf("leaks upstream wording: %q", e.Message)
	}
}

func TestExhaustedErrorWithoutKnownTime(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{odAcct("A")}, nil)
	r := New()
	r.Rebuild(reg, nil, 0.98)
	e := r.ExhaustedError("m", []string{"A"})
	if e.Message != `All accounts for "m" are out of quota or rate-limited.` || e.RetryAfterSecs != 3600 {
		t.Fatalf("got %q retry=%d", e.Message, e.RetryAfterSecs)
	}
}

func TestPickUsesExhaustedMessage(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{odAcct("A"), odAcct("B")}, nil)
	reg.MarkBenched("A", time.Now().Add(2*time.Hour), "", "quota exhausted")
	reg.MarkBenched("B", time.Now().Add(3*time.Hour), "", "quota exhausted")
	r := New()
	r.Rebuild(reg, nil, 0.98)
	pr := r.Pick("open-design/deepseek-v4.1-flash")
	if pr.Error == nil || !strings.Contains(pr.Error.Message, "Next available: A at ") {
		t.Fatalf("Pick = %+v", pr)
	}
}

// Review I6: Retry-After tells the real wait (a short upstream Retry-After is
// not inflated to 60s).
func TestExhaustedErrorShortRetryAfter(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{odAcct("A")}, nil)
	reg.MarkBenched("A", time.Now().Add(3*time.Second), "", "rate limited")
	r := New()
	r.Rebuild(reg, nil, 0.98)
	if e := r.ExhaustedError("m", []string{"A"}); e.RetryAfterSecs < 1 || e.RetryAfterSecs > 4 {
		t.Fatalf("retry-after = %d, want ~3", e.RetryAfterSecs)
	}
}
