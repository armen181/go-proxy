package router

import (
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/quota"
)

func usageReset(percent float64, reset time.Time) quota.Usage {
	return quota.Usage{
		Rolling: quota.Window{Status: "ok", Percent: percent, ResetsAt: reset},
		Weekly:  quota.Window{Status: "ok", Percent: percent, ResetsAt: reset.Add(24 * time.Hour)},
		Monthly: quota.Window{Status: "ok", Percent: percent, ResetsAt: reset.Add(9 * 24 * time.Hour)},
	}
}

func TestPickNewSessionPrefersSoonestReset(t *testing.T) {
	now := time.Now()
	reg := buildRegistry(t, []string{"a", "b"}, map[string]quota.Usage{
		"a": usageReset(10, now.Add(3*time.Hour)),
		"b": usageReset(10, now.Add(time.Hour)),
	})
	r := New()
	r.Rebuild(reg, nil, 0.98)
	if pr := r.PickForSession("m", "session-new"); pr.AccountID != "b" {
		t.Fatalf("new session pick = %q, want b (soonest reset)", pr.AccountID)
	}
}

func TestPickSessionStickyAcrossThreshold(t *testing.T) {
	now := time.Now()
	reg := buildRegistry(t, []string{"a", "b"}, map[string]quota.Usage{
		"a": usageReset(10, now.Add(3*time.Hour)),
		"b": usageReset(10, now.Add(time.Hour)),
	})
	r := New()
	r.Rebuild(reg, nil, 0.98)
	if pr := r.PickForSession("m", "s1"); pr.AccountID != "b" {
		t.Fatalf("initial pick = %q, want b", pr.AccountID)
	}
	// b is now over the threshold but not hard-limited: the existing session
	// stays on it (best effort); a new session uses the other account.
	reg.ApplyUsage("b", usageReset(99, now.Add(time.Hour)))
	r.Rebuild(reg, nil, 0.98)
	pr := r.PickForSession("m", "s1")
	if pr.AccountID != "b" || !pr.BestEffort {
		t.Fatalf("sticky over-threshold pick = %+v, want b best-effort", pr)
	}
	if pr := r.PickForSession("m", "s2"); pr.AccountID != "a" || pr.BestEffort {
		t.Fatalf("new session pick = %+v, want a strict", pr)
	}
	// Hard limit moves the existing session to another account.
	reg.ApplyUsage("b", limitedUsageWithReset(now.Add(time.Hour)))
	r.Rebuild(reg, nil, 0.98)
	if pr := r.PickForSession("m", "s1"); pr.AccountID != "a" {
		t.Fatalf("sticky after hard limit = %+v, want a", pr)
	}
}

func limitedUsageWithReset(reset time.Time) quota.Usage {
	u := usageReset(0, reset)
	u.Monthly = quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: reset}
	return u
}
