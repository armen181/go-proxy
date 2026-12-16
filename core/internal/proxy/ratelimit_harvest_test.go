package proxy

import (
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// A per-minute request counter that hits zero is a transient rate limit: it
// benches the account until the header reset, but it must not mark the 5-hour
// quota window as exhausted (that is the poll's call, not the header's).
func TestHarvestRPMExhaustionDoesNotHardLimit(t *testing.T) {
	reset := time.Now().Add(45 * time.Second).UTC().Truncate(time.Second)
	fake, hits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-a": {Status: 200, Body: okChat, Header: map[string]string{
			"X-Ratelimit-Remaining-Requests": "0",
			"X-Ratelimit-Reset-Requests":     reset.Format(time.RFC3339),
		}},
		"sk-test-b": {Status: 200, Body: okChat},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("a"), odAccount("b")}, odWire(fake.URL))
	if status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq); status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if hits("sk-test-a") != 1 {
		t.Fatalf("a hits=%d, want 1", hits("sk-test-a"))
	}
	a, _ := h.reg.Get("a")
	if d := a.CooldownUntil.Sub(reset); d < -time.Second || d > time.Second {
		t.Fatalf("cooldown until %v, want header reset %v", a.CooldownUntil, reset)
	}
	if a.CooldownLimit != "" {
		t.Fatalf("CooldownLimit=%q, want none (transient cooldown)", a.CooldownLimit)
	}
	if a.Quota.Rolling.Status == "rate-limited" || a.Quota.Rolling.Percent >= 100 {
		t.Fatalf("rolling window hard-limited by a per-minute header: %+v", a.Quota.Rolling)
	}
	if a.State == quota.StateRateLimited {
		t.Fatalf("state=%s, want not rate-limited", a.State)
	}
}

// A usage-limit error that names the weekly window benches until the weekly
// reset, even when the rolling window resets sooner.
func TestUsageLimitBenchFollowsNamedWindow(t *testing.T) {
	now := time.Now()
	rolling := now.Add(2 * time.Hour)
	weekly := now.Add(72 * time.Hour)
	acct := accountsAccountForTest()
	acct.Quota = quota.Usage{
		Rolling: quota.Window{ResetsAt: rolling},
		Weekly:  quota.Window{ResetsAt: weekly},
	}
	e := &upstream.Error{StatusCode: 402, Type: "GoUsageLimitError", LimitName: "weekly"}
	got := benchUntil(e, acct, upstream.LimitQuota, now)
	if d := got.Sub(weekly); d < -time.Second || d > time.Second {
		t.Fatalf("bench until %v, want weekly reset %v (rolling %v)", got, weekly, rolling)
	}
}
