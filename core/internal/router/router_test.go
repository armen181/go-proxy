package router

import (
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// buildRegistry creates a registry with the given ids and per-account quotas.
func buildRegistry(t *testing.T, ids []string, quotaByID map[string]quota.Usage) *accounts.Registry {
	t.Helper()
	reg := accounts.NewRegistry(upstream.New(upstream.DefaultBaseURL), nil)
	cfg := config.New()
	for _, id := range ids {
		cfg.Accounts = append(cfg.Accounts, config.Account{ID: id, Name: id, Key: "sk-" + id, Enabled: true})
	}
	reg.ApplyConfig(cfg)
	for id, u := range quotaByID {
		reg.ApplyUsage(id, u)
	}
	return reg
}

func okUsage(percent float64) quota.Usage {
	return quota.Usage{
		Rolling: quota.Window{Status: "ok", Percent: percent, ResetsAt: time.Now().Add(2 * time.Hour)},
		Weekly:  quota.Window{Status: "ok", Percent: percent, ResetsAt: time.Now().Add(30 * time.Hour)},
		Monthly: quota.Window{Status: "ok", Percent: percent, ResetsAt: time.Now().Add(9 * 24 * time.Hour)},
	}
}

func limitedUsage() quota.Usage {
	return quota.Usage{Monthly: quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: time.Now().Add(9 * 24 * time.Hour)}}
}

func TestPickGlobalOrder(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b"}, map[string]quota.Usage{
		"a": okUsage(10),
		"b": okUsage(5),
	})
	r := New()
	r.Rebuild(reg, nil, 0.98)
	pr := r.Pick("any-model")
	if pr.AccountID != "a" {
		t.Fatalf("Pick = %q, want a (first in global order)", pr.AccountID)
	}
}

func TestPickThresholdSkip(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b"}, map[string]quota.Usage{
		"a": okUsage(99), // over 98% threshold
		"b": okUsage(5),
	})
	r := New()
	r.Rebuild(reg, nil, 0.98)
	pr := r.Pick("m")
	if pr.AccountID != "b" {
		t.Fatalf("Pick = %q, want b (a over threshold)", pr.AccountID)
	}
	if pr.BestEffort {
		t.Fatalf("b should be fully eligible")
	}
}

func TestPickBestEffortOverThreshold(t *testing.T) {
	reg := buildRegistry(t, []string{"a"}, map[string]quota.Usage{"a": okUsage(99)})
	r := New()
	r.Rebuild(reg, nil, 0.98)
	pr := r.Pick("m")
	if pr.AccountID != "a" {
		t.Fatalf("Pick = %q, want a best-effort", pr.AccountID)
	}
	if !pr.BestEffort {
		t.Fatalf("expected BestEffort=true")
	}
	if pr.Error != nil {
		t.Fatalf("unexpected error: %v", pr.Error)
	}
}

func TestPickSynthesizedLimit(t *testing.T) {
	reg := buildRegistry(t, []string{"a"}, map[string]quota.Usage{"a": limitedUsage()})
	r := New()
	r.Rebuild(reg, nil, 0.98)
	pr := r.Pick("m")
	if pr.AccountID != "" {
		t.Fatalf("Pick = %q, want none", pr.AccountID)
	}
	if pr.Error == nil || !pr.Error.IsUsageLimit() {
		t.Fatalf("expected synthesized GoUsageLimitError, got %+v", pr.Error)
	}
	if pr.Error.StatusCode != 429 {
		t.Fatalf("status = %d", pr.Error.StatusCode)
	}
	if pr.Error.RetryAfterSecs < 60 {
		t.Fatalf("retry-after too small: %d", pr.Error.RetryAfterSecs)
	}
}

func TestPickPinningExactAndWildcard(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b", "c"}, map[string]quota.Usage{
		"a": okUsage(10),
		"b": okUsage(10),
		"c": okUsage(10),
	})
	rules := []config.RoutingRule{
		{Model: "kimi-k3", Chain: []string{"b", "a"}},
		{Model: "*", Chain: []string{"c"}},
	}
	r := New()
	r.Rebuild(reg, rules, 0.98)

	if pr := r.Pick("kimi-k3"); pr.AccountID != "b" {
		t.Fatalf("exact pin: got %q, want b", pr.AccountID)
	}
	if pr := r.Pick("other"); pr.AccountID != "c" {
		t.Fatalf("wildcard pin: got %q, want c", pr.AccountID)
	}
}

func TestPickChainFallback(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b"}, map[string]quota.Usage{
		"a": limitedUsage(),
		"b": okUsage(5),
	})
	rules := []config.RoutingRule{{Model: "kimi-k3", Chain: []string{"a", "b"}}}
	r := New()
	r.Rebuild(reg, rules, 0.98)
	pr := r.Pick("kimi-k3")
	if pr.AccountID != "b" {
		t.Fatalf("chain fallback: got %q, want b", pr.AccountID)
	}
}

func TestPickCooldown(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b"}, map[string]quota.Usage{
		"a": okUsage(10),
		"b": okUsage(5),
	})
	reg.MarkCooldown("a", time.Now().Add(30*time.Minute), quota.WindowMonthly)
	r := New()
	r.Rebuild(reg, nil, 0.98)
	pr := r.Pick("m")
	if pr.AccountID != "b" {
		t.Fatalf("cooldown skip: got %q, want b", pr.AccountID)
	}
}

func TestPickPreferredOverride(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b"}, map[string]quota.Usage{
		"a": okUsage(10),
		"b": okUsage(5),
	})
	rules := []config.RoutingRule{{Model: "pinned", Chain: []string{"a"}}}
	r := New()
	r.Rebuild(reg, rules, 0.98)
	if err := r.SetPreferred("b"); err != nil {
		t.Fatalf("SetPreferred: %v", err)
	}
	// Un-pinned model → preferred account first.
	if pr := r.Pick("unpinned"); pr.AccountID != "b" {
		t.Fatalf("preferred: got %q, want b", pr.AccountID)
	}
	// Pinned model → chain wins, preferred ignored.
	if pr := r.Pick("pinned"); pr.AccountID != "a" {
		t.Fatalf("pinned ignores preferred: got %q, want a", pr.AccountID)
	}
}

func TestPickPaused(t *testing.T) {
	reg := buildRegistry(t, []string{"a"}, map[string]quota.Usage{"a": okUsage(10)})
	r := New()
	r.Rebuild(reg, nil, 0.98)
	r.SetPaused(true)
	pr := r.Pick("m")
	if pr.AccountID != "" || pr.Error == nil {
		t.Fatalf("paused pick should fail: %+v", pr)
	}
	r.SetPaused(false)
	if pr := r.Pick("m"); pr.AccountID != "a" {
		t.Fatalf("resume failed: %+v", pr)
	}
}

func TestPickInvalidAccountSkipped(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b"}, map[string]quota.Usage{
		"a": okUsage(10),
		"b": okUsage(5),
	})
	reg.MarkInvalid("a", "bad key")
	r := New()
	r.Rebuild(reg, nil, 0.98)
	pr := r.Pick("m")
	if pr.AccountID != "b" {
		t.Fatalf("invalid skip: got %q, want b", pr.AccountID)
	}
}

func TestCandidatesPreferredFirst(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b"}, map[string]quota.Usage{
		"a": okUsage(10),
		"b": okUsage(5),
	})
	r := New()
	r.Rebuild(reg, nil, 0.98)
	r.SetPreferred("b")
	cands := r.Candidates("m")
	if len(cands) != 2 || cands[0] != "b" {
		t.Fatalf("candidates = %v, want [b a]", cands)
	}
}

func TestHealthyCount(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b", "c"}, map[string]quota.Usage{
		"a": okUsage(10),
		"b": okUsage(99),
		"c": limitedUsage(),
	})
	r := New()
	r.Rebuild(reg, nil, 0.98)
	if n := r.HealthyCount(); n != 1 {
		t.Fatalf("HealthyCount = %d, want 1", n)
	}
}

func TestSynthesizedRetryAfterUsesEarliestReset(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b"}, map[string]quota.Usage{
		"a": limitedUsage(),
		"b": limitedUsage(),
	})
	r := New()
	r.Rebuild(reg, nil, 0.98)
	pr := r.Pick("m")
	if pr.Error == nil {
		t.Fatalf("expected synthesized error")
	}
	// resetsAt of both is ~9 days; retry-after should be ≥ 60s and ≫ 60s.
	if pr.Error.RetryAfterSecs < 3600 {
		t.Fatalf("retry-after = %d, expected large (earliest reset)", pr.Error.RetryAfterSecs)
	}
}
