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

// --- Provider group tests ---

func groupUsage(byID map[string]float64) map[string]quota.Usage {
	out := make(map[string]quota.Usage, len(byID))
	for id, pct := range byID {
		out[id] = okUsage(pct)
	}
	return out
}

func TestGroupCandidatesWalkGroupOrder(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b", "c", "d"}, map[string]quota.Usage{
		"a": okUsage(10),
		"b": okUsage(10),
		"c": okUsage(10),
		"d": okUsage(10),
	})
	groups := []config.ProviderGroup{
		{ID: "grp-1", Name: "Primary", Accounts: []string{"a", "b"}, Enabled: true},
		{ID: "grp-2", Name: "Backup", Accounts: []string{"c", "d"}, Enabled: true},
	}
	r := New()
	r.RebuildFull(reg, nil, 0.98, groups)

	// Group order (config order) supplies the candidate chain.
	cands := r.Candidates("deepseek-v4-flash")
	want := []string{"a", "b", "c", "d"}
	if len(cands) != len(want) {
		t.Fatalf("candidates = %v, want %v", cands, want)
	}
	for i := range want {
		if cands[i] != want[i] {
			t.Fatalf("candidates = %v, want %v", cands, want)
		}
	}

	// Pick returns the first eligible account with its owning group.
	pr := r.Pick("deepseek-v4-flash")
	if pr.AccountID != "a" || pr.GroupID != "grp-1" {
		t.Fatalf("Pick = %+v, want a/grp-1", pr)
	}
}

func TestGroupAllowListGatesAccounts(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b", "c"}, map[string]quota.Usage{
		"a": okUsage(10),
		"b": okUsage(10),
		"c": okUsage(10),
	})
	// grp-1 only serves deepseek-v4-flash; grp-2 only glm-5.2.
	groups := []config.ProviderGroup{
		{ID: "g1", Name: "DS", Accounts: []string{"a"}, Models: []string{"deepseek-v4-flash"}, Enabled: true},
		{ID: "g2", Name: "GLM", Accounts: []string{"b", "c"}, Models: []string{"glm-5.2"}, Enabled: true},
	}
	r := New()
	r.RebuildFull(reg, nil, 0.98, groups)

	// deepseek-v4-flash → only grp-1's account.
	if cands := r.Candidates("deepseek-v4-flash"); len(cands) != 1 || cands[0] != "a" {
		t.Fatalf("deepseek candidates = %v, want [a]", cands)
	}
	// Provider-scoped id normalizes to the same bare name (R2.1).
	if cands := r.Candidates("commandcode/deepseek/deepseek-v4-flash"); len(cands) != 1 || cands[0] != "a" {
		t.Fatalf("scoped deepseek candidates = %v, want [a]", cands)
	}
	// glm-5.2 → grp-2's accounts in order.
	if cands := r.Candidates("glm-5.2"); len(cands) != 2 || cands[0] != "b" || cands[1] != "c" {
		t.Fatalf("glm candidates = %v, want [b c]", cands)
	}
	// A model allowed by no group falls through to the UNGROUPED accounts
	// only (redirection semantics). Here every account is grouped, so an
	// unhandled model has no candidates → the synthesized 429 path applies.
	if cands := r.Candidates("kimi-k3"); len(cands) != 0 {
		t.Fatalf("unhandled model candidates = %v, want empty (all accounts grouped)", cands)
	}
	pr := r.Pick("kimi-k3")
	if pr.AccountID != "" || pr.Error == nil || !pr.Error.IsUsageLimit() {
		t.Fatalf("Pick = %+v, want synthesized 429 for unhandled model", pr)
	}
}

func TestGroupUnhandledModelFallsBackToUngrouped(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b", "c", "d"}, map[string]quota.Usage{
		"a": okUsage(10),
		"b": okUsage(10),
		"c": okUsage(10),
		"d": okUsage(10),
	})
	// a+b are grouped (deepseek only); c+d are ungrouped.
	groups := []config.ProviderGroup{
		{ID: "g1", Name: "DS", Accounts: []string{"a", "b"}, Models: []string{"deepseek-v4-flash"}, Enabled: true},
	}
	r := New()
	r.RebuildFull(reg, nil, 0.98, groups)
	// deepseek → group members first (a b), ungrouped as the fallback tier.
	if cands := r.Candidates("deepseek-v4-flash"); len(cands) != 4 || cands[0] != "a" || cands[1] != "b" || cands[2] != "c" || cands[3] != "d" {
		t.Fatalf("deepseek candidates = %v, want [a b c d] (group primary + ungrouped fallback)", cands)
	}
	// Unhandled model → ungrouped accounts only (c, d) in global order.
	if cands := r.Candidates("kimi-k3"); len(cands) != 2 || cands[0] != "c" || cands[1] != "d" {
		t.Fatalf("unhandled candidates = %v, want [c d]", cands)
	}
}

// TestGroupPrimaryFallbackOnlyWhenExhausted verifies the primary/fallback
// semantics: the group serves its allowed model while ANY member is healthy;
// the ungrouped fallback accounts are only picked when ALL group members are
// hard-limited.
func TestGroupPrimaryFallbackOnlyWhenExhausted(t *testing.T) {
	// a+b grouped (deepseek only); c ungrouped (the fallback).
	reg := buildRegistry(t, []string{"a", "b", "c"}, map[string]quota.Usage{
		"a": okUsage(10),
		"b": okUsage(10),
		"c": okUsage(10),
	})
	groups := []config.ProviderGroup{
		{ID: "g1", Name: "DS", Accounts: []string{"a", "b"}, Models: []string{"deepseek-v4-flash"}, Enabled: true},
	}
	r := New()
	r.RebuildFull(reg, nil, 0.98, groups)

	// Both group members healthy → group member wins (not the ungrouped).
	if pr := r.Pick("deepseek-v4-flash"); pr.AccountID != "a" || pr.GroupID != "g1" {
		t.Fatalf("Pick = %+v, want a/g1 (group primary)", pr)
	}
	// Member a at limit → b serves (still the group).
	reg.ApplyUsage("a", limitedUsage())
	r.RebuildFull(reg, nil, 0.98, groups)
	if pr := r.Pick("deepseek-v4-flash"); pr.AccountID != "b" || pr.GroupID != "g1" {
		t.Fatalf("Pick = %+v, want b/g1 (failover within group)", pr)
	}
	// ALL group members at limit → ungrouped fallback serves.
	reg.ApplyUsage("b", limitedUsage())
	r.RebuildFull(reg, nil, 0.98, groups)
	if pr := r.Pick("deepseek-v4-flash"); pr.AccountID != "c" || pr.GroupID != "" {
		t.Fatalf("Pick = %+v, want c/no-group (fallback after all members exhausted)", pr)
	}
	// Fallback exhausted too → synthesized 429.
	reg.ApplyUsage("c", limitedUsage())
	r.RebuildFull(reg, nil, 0.98, groups)
	if pr := r.Pick("deepseek-v4-flash"); pr.AccountID != "" || pr.Error == nil {
		t.Fatalf("Pick = %+v, want synthesized 429", pr)
	}
}

func TestGroupDisabledAndPausedSkipped(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b", "c"}, map[string]quota.Usage{
		"a": okUsage(10),
		"b": okUsage(10),
		"c": okUsage(10),
	})
	groups := []config.ProviderGroup{
		{ID: "g1", Name: "Primary", Accounts: []string{"a"}, Enabled: true},
		{ID: "g2", Name: "Disabled", Accounts: []string{"b"}, Enabled: false},
		{ID: "g3", Name: "Paused", Accounts: []string{"c"}, Enabled: true, Paused: true},
	}
	r := New()
	r.RebuildFull(reg, nil, 0.98, groups)
	if cands := r.Candidates("m"); len(cands) != 1 || cands[0] != "a" {
		t.Fatalf("candidates = %v, want [a] (disabled/paused groups skipped)", cands)
	}
}

func TestGroupFailoverWhenMemberNearLimit(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b", "c"}, groupUsage(map[string]float64{
		"a": 99, // over threshold
		"b": 5,
		"c": 5,
	}))
	groups := []config.ProviderGroup{
		{ID: "g1", Name: "Pool", Accounts: []string{"a", "b", "c"}, Enabled: true},
	}
	r := New()
	r.RebuildFull(reg, nil, 0.98, groups)
	pr := r.Pick("m")
	// "a" is over the threshold (near-limit), so the group's next member wins.
	if pr.AccountID != "b" || pr.GroupID != "g1" || pr.BestEffort {
		t.Fatalf("Pick = %+v, want b/g1 (a over threshold)", pr)
	}
}

func TestGroupAllMembersLimitedSynthesizes429(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b"}, map[string]quota.Usage{
		"a": limitedUsage(),
		"b": limitedUsage(),
	})
	groups := []config.ProviderGroup{
		{ID: "g1", Name: "Pool", Accounts: []string{"a", "b"}, Enabled: true},
	}
	r := New()
	r.RebuildFull(reg, nil, 0.98, groups)
	pr := r.Pick("m")
	if pr.AccountID != "" || pr.Error == nil || !pr.Error.IsUsageLimit() {
		t.Fatalf("Pick = %+v, want synthesized 429", pr)
	}
}

func TestGroupBackwardCompatNoGroups(t *testing.T) {
	// No groups configured → byte-for-byte today's behavior.
	reg := buildRegistry(t, []string{"a", "b"}, map[string]quota.Usage{
		"a": okUsage(10),
		"b": okUsage(5),
	})
	rules := []config.RoutingRule{{Model: "pinned", Chain: []string{"b"}}}
	r := New()
	r.RebuildFull(reg, rules, 0.98, nil)
	r.SetPreferred("b")
	if pr := r.Pick("pinned"); pr.AccountID != "b" {
		t.Fatalf("pinned: got %q, want b", pr.AccountID)
	}
	if pr := r.Pick("unpinned"); pr.AccountID != "b" {
		t.Fatalf("unpinned: got %q, want b (preferred)", pr.AccountID)
	}
}

func TestGroupRulePinTakesPrecedence(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b", "c"}, map[string]quota.Usage{
		"a": okUsage(10),
		"b": okUsage(10),
		"c": okUsage(10),
	})
	groups := []config.ProviderGroup{
		{ID: "g1", Name: "Pool", Accounts: []string{"a", "b"}, Enabled: true},
	}
	rules := []config.RoutingRule{{Model: "pinned", Chain: []string{"c"}}}
	r := New()
	r.RebuildFull(reg, rules, 0.98, groups)
	// A rule pin beats the group chain.
	if pr := r.Pick("pinned"); pr.AccountID != "c" || pr.GroupID != "" {
		t.Fatalf("Pick = %+v, want c/no-group (rule pin wins)", pr)
	}
	// Un-pinned models resolve through the group.
	if pr := r.Pick("other"); pr.AccountID != "a" || pr.GroupID != "g1" {
		t.Fatalf("Pick = %+v, want a/g1", pr)
	}
}

func TestGroupOf(t *testing.T) {
	reg := buildRegistry(t, []string{"a", "b"}, map[string]quota.Usage{
		"a": okUsage(10),
		"b": okUsage(10),
	})
	groups := []config.ProviderGroup{
		{ID: "g1", Name: "Pool", Accounts: []string{"a", "b"}, Enabled: true},
	}
	r := New()
	r.RebuildFull(reg, nil, 0.98, groups)
	if got := r.GroupOf("a"); got != "g1" {
		t.Fatalf("GroupOf(a) = %q, want g1", got)
	}
	if got := r.GroupOf("ghost"); got != "" {
		t.Fatalf("GroupOf(ghost) = %q, want empty", got)
	}
}
