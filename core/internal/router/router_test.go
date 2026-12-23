package router

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/upstream/upstreamtest"
)

// errPoll stands in for an upstream poll failure.
var errPoll = errors.New("poll failed")

// buildRegistry creates a registry with the given ids and per-account quotas.
func buildRegistry(t *testing.T, ids []string, quotaByID map[string]quota.Usage) *accounts.Registry {
	t.Helper()
	reg := accounts.NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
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

// buildProviderRegistry builds a registry whose accounts carry explicit
// providers (buildRegistry leaves Provider empty).
func buildProviderRegistry(t *testing.T, accts []config.Account, quotaByID map[string]quota.Usage) *accounts.Registry {
	t.Helper()
	reg := accounts.NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	cfg := config.New()
	cfg.Accounts = accts
	reg.ApplyConfig(cfg)
	for id, u := range quotaByID {
		reg.ApplyUsage(id, u)
	}
	return reg
}

func ocAcct(id string) config.Account {
	return config.Account{ID: id, Name: id, Key: "sk-" + id, Enabled: true, Provider: config.ProviderOpenCode}
}

func ccAcct(id string) config.Account {
	return config.Account{ID: id, Name: id, Key: "sk-" + id, Enabled: true, Provider: config.ProviderCommandCode}
}

func odAcct(id string) config.Account {
	return config.Account{ID: id, Name: id, Key: "sk-" + id, Enabled: true, Provider: config.ProviderOpenDesign}
}

// TestCandidatesOpenDesignPin: an open-design/<model> scoped id restricts
// routing to the Open-Design accounts only.
func TestCandidatesOpenDesignPin(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{
		ocAcct("oc1"),
		odAcct("od1"),
		odAcct("od2"),
	}, map[string]quota.Usage{"oc1": okUsage(10), "od1": okUsage(10), "od2": okUsage(10)})

	r := New()
	r.SetCrossProviderFailover(false) // this test covers the pinned tier alone
	r.Rebuild(reg, nil, 0.98)

	od := r.Candidates("open-design/deepseek-v4.1-flash")
	if len(od) != 2 || od[0] != "od1" || od[1] != "od2" {
		t.Fatalf("open-design candidates = %v, want [od1 od2]", od)
	}
	for _, id := range od {
		if id == "oc1" {
			t.Fatalf("opencode account leaked into an open-design-pinned chain: %v", od)
		}
	}
}

// TestCandidatesProviderPin: a provider-scoped model id restricts routing to
// that provider. Before this, the prefix was normalized away, so a
// commandcode/… model fell through to whichever account was ungrouped (usually
// the OpenCode one) and had no failover partner.
func TestCandidatesProviderPin(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{
		ocAcct("oc1"),
		ccAcct("cc1"),
		ccAcct("cc2"),
	}, map[string]quota.Usage{"oc1": okUsage(10), "cc1": okUsage(10), "cc2": okUsage(10)})

	r := New()
	r.SetCrossProviderFailover(false) // this test covers the pinned tier alone
	r.Rebuild(reg, nil, 0.98)

	// Bare id, flat routing: the global order (both providers).
	if c := r.Candidates("deepseek-v4-flash"); len(c) != 3 {
		t.Fatalf("bare candidates = %v, want all 3", c)
	}
	// commandcode/ pins the Command Code accounts only.
	cc := r.Candidates("commandcode/deepseek/deepseek-v4-flash")
	if len(cc) != 2 || cc[0] != "cc1" || cc[1] != "cc2" {
		t.Fatalf("commandcode candidates = %v, want [cc1 cc2]", cc)
	}
	// opencode-go/ pins the OpenCode account only.
	oc := r.Candidates("opencode-go/deepseek-v4-flash")
	if len(oc) != 1 || oc[0] != "oc1" {
		t.Fatalf("opencode-go candidates = %v, want [oc1]", oc)
	}
}

// TestProviderPinOrdersGroupMembersFirst: within the pinned provider the group
// allow-list still expresses preference, and the provider's other accounts form
// the failover tier — including models no group lists (which used to yield an
// empty chain).
func TestProviderPinOrdersGroupMembersFirst(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{
		ccAcct("cc-ungrouped"),
		ccAcct("cc-grouped"),
		ocAcct("oc1"),
	}, map[string]quota.Usage{"cc-ungrouped": okUsage(10), "cc-grouped": okUsage(10), "oc1": okUsage(10)})

	groups := []config.ProviderGroup{{
		ID: "g1", Name: "g", Enabled: true,
		Accounts: []string{"cc-grouped"},
		Models:   []string{"glm-5.3-flash"},
	}}
	r := New()
	r.SetCrossProviderFailover(false) // this test covers the pinned tier alone
	r.RebuildFull(reg, nil, 0.98, groups)

	// Listed model: the group member leads, the rest of the provider follows.
	got := r.Candidates("commandcode/glm-5.3-flash")
	if len(got) != 2 || got[0] != "cc-grouped" || got[1] != "cc-ungrouped" {
		t.Fatalf("listed model candidates = %v, want [cc-grouped cc-ungrouped]", got)
	}
	// Unlisted model: STILL the whole provider (no more empty chain → 429).
	got = r.Candidates("commandcode/some-other-model")
	if len(got) != 2 || got[0] != "cc-ungrouped" || got[1] != "cc-grouped" {
		t.Fatalf("unlisted model candidates = %v, want [cc-ungrouped cc-grouped]", got)
	}
	// The pinned provider never leaks an account from the other provider.
	for _, id := range got {
		if id == "oc1" {
			t.Fatalf("opencode account leaked into a commandcode-pinned chain: %v", got)
		}
	}
}

// TestProviderPinDefersToRoutingRule: an explicit rule is the operator's word
// and outranks the model-id prefix.
func TestProviderPinDefersToRoutingRule(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{
		ocAcct("oc1"), ccAcct("cc1"),
	}, map[string]quota.Usage{"oc1": okUsage(10), "cc1": okUsage(10)})

	rules := []config.RoutingRule{{Model: "commandcode/pinned", Chain: []string{"oc1"}}}
	r := New()
	r.Rebuild(reg, rules, 0.98)

	if c := r.Candidates("commandcode/pinned"); len(c) != 1 || c[0] != "oc1" {
		t.Fatalf("rule-pinned candidates = %v, want [oc1]", c)
	}
}

// TestProviderPinWithNoAccounts: a pinned provider with no accounts yields an
// empty chain and a message naming the model, instead of silently landing on
// the other provider.
func TestProviderPinWithNoAccounts(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{ocAcct("oc1")},
		map[string]quota.Usage{"oc1": okUsage(10)})
	r := New()
	r.SetCrossProviderFailover(false) // this test covers the pinned tier alone
	r.Rebuild(reg, nil, 0.98)

	if c := r.Candidates("commandcode/anything"); len(c) != 0 {
		t.Fatalf("candidates = %v, want none", c)
	}
	pr := r.Pick("commandcode/anything")
	if pr.AccountID != "" || pr.Error == nil {
		t.Fatalf("Pick = %+v, want synthesized error", pr)
	}
	if !strings.Contains(pr.Error.Message, "commandcode/anything") {
		t.Fatalf("message %q does not name the model", pr.Error.Message)
	}
}

// TestStaleAccountIsLastResort: an account whose usage poll keeps failing stops
// counting as healthy, but remains usable when nothing fresh is available.
func TestStaleAccountIsLastResort(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{ocAcct("a"), ocAcct("b")},
		map[string]quota.Usage{"a": okUsage(10), "b": okUsage(10)})

	// Three consecutive poll failures mark b stale.
	for i := 0; i < 3; i++ {
		reg.ApplyPollFailure("b", errPoll)
	}
	if a, _ := reg.Get("b"); !a.Stale || a.PollFailures != 3 {
		t.Fatalf("b = stale:%v failures:%d, want stale after 3", a.Stale, a.PollFailures)
	}

	r := New()
	r.Rebuild(reg, nil, 0.98)
	// a is fresh → strict pick.
	if pr := r.Pick("m"); pr.AccountID != "a" || pr.BestEffort {
		t.Fatalf("Pick = %+v, want strict pick of a", pr)
	}

	// With only the stale account available it is still reachable — as a
	// last-resort (best-effort) pick, never as a healthy one.
	if err := reg.Delete("a"); err != nil {
		t.Fatal(err)
	}
	r.Rebuild(reg, nil, 0.98)
	pr := r.Pick("m")
	if pr.AccountID != "b" || !pr.BestEffort {
		t.Fatalf("Pick = %+v, want best-effort b", pr)
	}

	// A successful poll clears staleness again.
	reg.ApplyUsage("b", okUsage(10))
	if a, _ := reg.Get("b"); a.Stale || a.PollFailures != 0 {
		t.Fatalf("b = stale:%v failures:%d, want cleared", a.Stale, a.PollFailures)
	}
	r.Rebuild(reg, nil, 0.98)
	if pr := r.Pick("m"); pr.BestEffort {
		t.Fatalf("Pick = %+v, want a healthy pick after recovery", pr)
	}
}

// TestSynthesizedLimitScopedToCandidates: retry-after must come from the
// model's candidates, not from an unrelated account with a far-off reset.
func TestSynthesizedLimitScopedToCandidates(t *testing.T) {
	soon := quota.Usage{Monthly: quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: time.Now().Add(2 * time.Hour)}}
	far := quota.Usage{Monthly: quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: time.Now().Add(9 * 24 * time.Hour)}}

	reg := buildProviderRegistry(t, []config.Account{ccAcct("cc1"), ocAcct("oc1")},
		map[string]quota.Usage{"cc1": soon, "oc1": far})
	r := New()
	r.Rebuild(reg, nil, 0.98)

	pr := r.Pick("commandcode/x")
	if pr.Error == nil {
		t.Fatalf("Pick = %+v, want error", pr)
	}
	// ~2h (7200s), NOT the OpenCode account's ~9 days.
	if pr.Error.RetryAfterSecs < 7000 || pr.Error.RetryAfterSecs > 7300 {
		t.Fatalf("retry-after = %d, want ~7200 (candidate-scoped)", pr.Error.RetryAfterSecs)
	}
	if !strings.Contains(pr.Error.Message, "commandcode/x") {
		t.Fatalf("message %q does not name the model", pr.Error.Message)
	}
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
	if err := r.SetPreferred("b"); err != nil {
		t.Fatal(err)
	}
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
	// A provider-scoped id pins its provider: the group still LEADS the chain
	// (a first), but the rest of the provider follows as the failover tier
	// instead of the model being stuck with a single account.
	// buildRegistry leaves Provider empty, which ApplyConfig defaults to
	// opencode, so the opencode-go prefix reaches them and the commandcode
	// prefix has no account to reach.
	if cands := r.Candidates("opencode-go/deepseek-v4-flash"); len(cands) != 3 ||
		cands[0] != "a" || cands[1] != "b" || cands[2] != "c" {
		t.Fatalf("opencode-scoped deepseek candidates = %v, want [a b c]", cands)
	}
	// No commandcode account: the other-provider fallback tier serves the same
	// model, still gated by the group allow-lists (only grp-1's "a" may serve
	// deepseek-v4-flash).
	if cands := r.Candidates("commandcode/deepseek/deepseek-v4-flash"); len(cands) != 1 || cands[0] != "a" {
		t.Fatalf("commandcode-scoped deepseek candidates = %v, want [a] (fallback tier, group-gated)", cands)
	}
	// glm-5.2 → grp-2's accounts in order.
	if cands := r.Candidates("glm-5.2"); len(cands) != 2 || cands[0] != "b" || cands[1] != "c" {
		t.Fatalf("glm candidates = %v, want [b c]", cands)
	}
	// A model allowed by no group falls through to the UNGROUPED accounts
	// only (redirection semantics). Here every account is grouped, so an
	// unhandled model has no candidates, and waiting would not change that.
	if cands := r.Candidates("kimi-k3"); len(cands) != 0 {
		t.Fatalf("unhandled model candidates = %v, want empty (all accounts grouped)", cands)
	}
	pr := r.Pick("kimi-k3")
	if pr.AccountID != "" || pr.Error == nil || pr.Error.IsUsageLimit() || pr.Error.StatusCode != http.StatusServiceUnavailable ||
		!strings.Contains(pr.Error.Message, "a: its group does not serve this model") {
		t.Fatalf("Pick = %+v, want a 503 that says why", pr)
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
	if err := r.SetPreferred("b"); err != nil {
		t.Fatal(err)
	}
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

// TestSynthesizedLimitFallbacks: the paused kill-switch and a candidate set
// with no known reset both fall back to a one-hour retry-after.
func TestSynthesizedLimitFallbacks(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{ocAcct("a")},
		map[string]quota.Usage{"a": okUsage(10)})
	r := New()
	r.Rebuild(reg, nil, 0.98)

	r.SetPaused(true)
	pr := r.Pick("m")
	if pr.Error == nil || !strings.Contains(pr.Error.Message, "kill-switch") {
		t.Fatalf("paused Pick = %+v, want the kill-switch error", pr)
	}
	if pr.Error.RetryAfterSecs != 3600 {
		t.Fatalf("paused retry-after = %d, want 3600", pr.Error.RetryAfterSecs)
	}
	r.SetPaused(false)

	// Hard-limited with NO reset time → the 3600s fallback, not a zero wait.
	reg.ApplyUsage("a", quota.Usage{Monthly: quota.Window{Status: "rate-limited", Percent: 100}})
	r.Rebuild(reg, nil, 0.98)
	pr = r.Pick("m")
	if pr.Error == nil {
		t.Fatalf("Pick = %+v, want error", pr)
	}
	if pr.Error.RetryAfterSecs != 3600 {
		t.Fatalf("retry-after = %d, want the 3600 fallback", pr.Error.RetryAfterSecs)
	}
}

// TestSynthesizedLimitClampsShortReset: a reset that is already imminent is
// clamped to the 60s floor so clients are not told to retry instantly.
func TestSynthesizedLimitClampsShortReset(t *testing.T) {
	s := &snapshot{accounts: map[string]account{
		"a": {quota: quota.Usage{Monthly: quota.Window{Status: "rate-limited", Percent: 100,
			ResetsAt: time.Now().Add(5 * time.Second)}}},
	}}
	err := synthesizedLimit(s, []string{"a"}, "msg")
	if err.RetryAfterSecs != 60 {
		t.Fatalf("retry-after = %d, want the 60s floor", err.RetryAfterSecs)
	}
	// A far reset passes through unscaled.
	far := &snapshot{accounts: map[string]account{
		"a": {quota: quota.Usage{Monthly: quota.Window{Status: "rate-limited", Percent: 100,
			ResetsAt: time.Now().Add(3 * time.Hour)}}},
	}}
	if got := synthesizedLimit(far, []string{"a"}, "msg").RetryAfterSecs; got < 10700 || got > 10800 {
		t.Fatalf("retry-after = %d, want ~10800", got)
	}
}

// TestPreferredAccountLeadsChain: the manual override lifts its account to the
// front for un-pinned models in flat routing.
func TestPreferredAccountLeadsChain(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{ocAcct("a"), ocAcct("b")},
		map[string]quota.Usage{"a": okUsage(10), "b": okUsage(10)})
	r := New()
	r.Rebuild(reg, nil, 0.98)

	if err := r.SetPreferred("b"); err != nil {
		t.Fatalf("SetPreferred: %v", err)
	}
	cands := r.Candidates("m")
	if len(cands) != 2 || cands[0] != "b" || cands[1] != "a" {
		t.Fatalf("candidates = %v, want [b a]", cands)
	}
	if pr := r.Pick("m"); pr.AccountID != "b" {
		t.Fatalf("Pick = %+v, want the preferred account", pr)
	}
}

// TestSoftEligibleRejectsCooldown: a cooled-down account is not even a
// last-resort candidate, so Pick synthesizes the limit instead of routing to it.
func TestSoftEligibleRejectsCooldown(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{ocAcct("a")},
		map[string]quota.Usage{"a": okUsage(10)})
	reg.MarkCooldown("a", time.Now().Add(time.Hour), quota.WindowMonthly)

	r := New()
	r.Rebuild(reg, nil, 0.98)
	pr := r.Pick("m")
	if pr.AccountID != "" || pr.Error == nil {
		t.Fatalf("Pick = %+v, want a synthesized limit while cooled down", pr)
	}
}

// TestCandidatesEmptyRouter: an empty snapshot has no candidates at all.
func TestCandidatesEmptyRouter(t *testing.T) {
	r := New()
	if c := r.Candidates("m"); c != nil {
		t.Fatalf("candidates = %v, want nil on an empty router", c)
	}
	if pr := r.Pick("m"); pr.Error == nil {
		t.Fatalf("Pick = %+v, want a synthesized error", pr)
	}
}

// TestSoftEligibleRejectsDisabled: the best-effort pass still refuses a
// disabled account (and a hard-limited one), so Pick synthesizes the limit.
func TestSoftEligibleRejectsDisabled(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{ocAcct("off"), ocAcct("lim")},
		map[string]quota.Usage{"off": okUsage(10), "lim": limitedUsage()})
	no := false
	if _, err := reg.Update("off", accounts.UpdatePatch{Enabled: &no}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	r := New()
	r.Rebuild(reg, nil, 0.98)
	pr := r.Pick("m")
	if pr.AccountID != "" || pr.Error == nil {
		t.Fatalf("Pick = %+v, want a synthesized limit", pr)
	}
}

// An Open-Design control-plane reading (signed in for the same plan) counts:
// a full window excludes the account, and the answer names the time the last
// full window resets, not the soonest reset of any window.
func TestControlPlaneQuotaExcludesFullAccount(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{
		{ID: "od1", Name: "od1", Key: "sk-amr-runtime", Enabled: true, Provider: config.ProviderOpenDesign},
	}, nil)
	weekly := time.Now().Add(48 * time.Hour)
	reg.ApplyUsage("od1", quota.Usage{
		Rolling:  quota.Window{Status: "ok", Percent: 10, ResetsAt: time.Now().Add(time.Hour)},
		Weekly:   quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: weekly},
		Advisory: true,
	})
	r := New()
	r.Rebuild(reg, nil, 0.98)
	pr := r.Pick("open-design/deepseek-v4.1-flash")
	if pr.AccountID != "" || pr.Error == nil {
		t.Fatalf("Pick = %q, want no account: the weekly window is full", pr.AccountID)
	}
	if got := time.Duration(pr.Error.RetryAfterSecs) * time.Second; got < 47*time.Hour {
		t.Fatalf("Retry-After %v, want about 48h (the weekly reset, not the 5-hour one)", got)
	}
}

// Over the switch threshold but not full: only a best-effort pick. Without a
// control key (unreadable allowance) the account stays fully eligible.
func TestControlPlaneQuotaThresholdAndUnread(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{
		{ID: "od1", Name: "od1", Key: "sk-amr-a", Enabled: true, Provider: config.ProviderOpenDesign},
		{ID: "od2", Name: "od2", Key: "sk-amr-b", Enabled: true, Provider: config.ProviderOpenDesign},
	}, nil)
	reg.ApplyUsage("od1", quota.Usage{Weekly: quota.Window{Status: "ok", Percent: 99.5, ResetsAt: time.Now().Add(time.Hour)}, Advisory: true})
	reg.ApplyUsage("od2", quota.Usage{Unsupported: true})
	r := New()
	r.Rebuild(reg, nil, 0.98)
	if pr := r.Pick("open-design/deepseek-v4.1-flash"); pr.AccountID != "od2" || pr.BestEffort {
		t.Fatalf("Pick = %q best-effort %v, want od2 (od1 is over the threshold)", pr.AccountID, pr.BestEffort)
	}
	reg.ApplyUsage("od2", quota.Usage{Weekly: quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: time.Now().Add(time.Hour)}, Advisory: true})
	r.Rebuild(reg, nil, 0.98)
	if pr := r.Pick("open-design/deepseek-v4.1-flash"); pr.AccountID != "od1" || !pr.BestEffort {
		t.Fatalf("Pick = %q best-effort %v, want od1 as best effort", pr.AccountID, pr.BestEffort)
	}
}

// The same for every provider: a full weekly window is not cured by the
// 5-hour window's reset (the old answer said "back in 2h").
func TestExhaustedErrorWaitsForTheFullWindow(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{
		{ID: "oc1", Name: "oc1", Key: "sk-test-oc", Enabled: true, Provider: config.ProviderOpenCode},
	}, nil)
	reg.ApplyUsage("oc1", quota.Usage{
		Rolling: quota.Window{Status: "ok", Percent: 30, ResetsAt: time.Now().Add(2 * time.Hour)},
		Weekly:  quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: time.Now().Add(72 * time.Hour)},
		Monthly: quota.Window{Status: "ok", Percent: 40, ResetsAt: time.Now().Add(200 * time.Hour)},
	})
	r := New()
	r.Rebuild(reg, nil, 0.98)
	pr := r.Pick("opencode-go/glm-5.3")
	if pr.Error == nil || time.Duration(pr.Error.RetryAfterSecs)*time.Second < 71*time.Hour {
		t.Fatalf("error %v, want Retry-After of about 72h", pr.Error)
	}
}
