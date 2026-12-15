package router

import (
	"reflect"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
)

func crossRegistry(t *testing.T, accts ...config.Account) *Router {
	t.Helper()
	q := map[string]quota.Usage{}
	for _, a := range accts {
		q[a.ID] = okUsage(10)
	}
	reg := buildProviderRegistry(t, accts, q)
	r := New()
	r.Rebuild(reg, nil, 0.98)
	return r
}

// A provider-pinned model tries the pinned provider's accounts first, then
// every other provider's accounts in global order (same model, other
// provider) — so a 402 on Open-Design can be served by OpenCode / Command Code.
func TestPinnedChainAppendsOtherProviders(t *testing.T) {
	r := crossRegistry(t, odAcct("od1"), ocAcct("oc1"), ccAcct("cc1"), odAcct("od2"))
	got := r.Candidates("open-design/deepseek-v4.1-flash")
	want := []string{"od1", "od2", "oc1", "cc1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
}

func TestCrossProviderOffKeepsPinnedOnly(t *testing.T) {
	r := crossRegistry(t, odAcct("od1"), ocAcct("oc1"), ccAcct("cc1"))
	r.SetCrossProviderFailover(false)
	if got := r.Candidates("open-design/deepseek-v4.1-flash"); !reflect.DeepEqual(got, []string{"od1"}) {
		t.Fatalf("candidates = %v, want [od1]", got)
	}
	r.SetCrossProviderFailover(true)
	if got := r.Candidates("open-design/deepseek-v4.1-flash"); len(got) != 3 {
		t.Fatalf("re-enabled candidates = %v", got)
	}
}

// The log showed 13 requests for opencode-go/… and commandcode/… models that
// failed with "No account can serve model": with no account of the pinned
// provider, the other providers serve the same model.
func TestPinnedProviderWithNoAccountsUsesOthers(t *testing.T) {
	r := crossRegistry(t, odAcct("od1"), ccAcct("cc1"))
	if got := r.Candidates("opencode-go/deepseek-v4.1-flash"); !reflect.DeepEqual(got, []string{"od1", "cc1"}) {
		t.Fatalf("candidates = %v, want [od1 cc1]", got)
	}
	if pr := r.Pick("opencode-go/deepseek-v4.1-flash"); pr.AccountID != "od1" || pr.Error != nil {
		t.Fatalf("Pick = %+v", pr)
	}
}

// An explicit routing rule is deliberate: it is not widened.
func TestRoutingRuleNotWidenedByCrossProvider(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{odAcct("od1"), ocAcct("oc1")},
		map[string]quota.Usage{"od1": okUsage(10), "oc1": okUsage(10)})
	r := New()
	r.Rebuild(reg, []config.RoutingRule{{Model: "open-design/m", Chain: []string{"od1"}}}, 0.98)
	if got := r.Candidates("open-design/m"); !reflect.DeepEqual(got, []string{"od1"}) {
		t.Fatalf("candidates = %v, want [od1]", got)
	}
}

// With provider groups, the fallback tier only includes accounts whose group
// permits the model (plus ungrouped accounts).
func TestCrossProviderRespectsGroupAllowList(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{odAcct("od1"), ocAcct("oc1"), ocAcct("oc2")},
		map[string]quota.Usage{"od1": okUsage(10), "oc1": okUsage(10), "oc2": okUsage(10)})
	groups := []config.ProviderGroup{
		{ID: "g1", Name: "DS", Accounts: []string{"od1", "oc1"}, Models: []string{"deepseek-v4.1-flash"}, Enabled: true},
		{ID: "g2", Name: "GLM", Accounts: []string{"oc2"}, Models: []string{"glm-5.3"}, Enabled: true},
	}
	r := New()
	r.RebuildFull(reg, nil, 0.98, groups)
	if got := r.Candidates("open-design/deepseek-v4.1-flash"); !reflect.DeepEqual(got, []string{"od1", "oc1"}) {
		t.Fatalf("candidates = %v, want [od1 oc1] (oc2's group does not allow deepseek)", got)
	}
}

// Review I1: the fallback tier is only for when the pinned provider cannot
// serve at all. A pinned account that is merely over the switch threshold
// (best effort) still wins over a strictly-eligible other-provider account.
func TestPickPrefersPinnedBestEffortOverFallback(t *testing.T) {
	reg := buildProviderRegistry(t, []config.Account{ocAcct("oc1"), odAcct("od1")},
		map[string]quota.Usage{"oc1": okUsage(99), "od1": okUsage(10)})
	r := New()
	r.Rebuild(reg, nil, 0.98)
	pr := r.Pick("opencode-go/deepseek-v4.1-flash")
	if pr.AccountID != "oc1" || !pr.BestEffort {
		t.Fatalf("Pick = %+v, want oc1 best-effort (pinned provider first)", pr)
	}
}
