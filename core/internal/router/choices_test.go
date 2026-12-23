package router

import (
	"slices"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
)

func in(h float64) time.Time { return time.Now().Add(time.Duration(h * float64(time.Hour))) }

func provRouter(t *testing.T, rules []config.RoutingRule, groups []config.ProviderGroup, use map[string]quota.Usage, accts ...config.Account) (*Router, func(id string, u quota.Usage)) {
	t.Helper()
	reg := buildProviderRegistry(t, accts, use)
	r := New()
	r.RebuildFull(reg, rules, 0.98, groups)
	return r, func(id string, u quota.Usage) {
		reg.ApplyUsage(id, u)
		r.RebuildFull(reg, rules, 0.98, groups)
	}
}

func wantOrder(t *testing.T, r *Router, model, session string, want ...string) {
	t.Helper()
	pr := r.PickForSession(model, session)
	if len(want) == 0 {
		if pr.AccountID != "" || pr.Error == nil {
			t.Errorf("%s: picked %q, want none", model, pr.AccountID)
		}
		return
	}
	if pr.AccountID != want[0] || !slices.Equal(pr.Candidates, want) {
		t.Errorf("%s: pick %q, order %v; want %v", model, pr.AccountID, pr.Candidates, want)
	}
}

// The accounts to fail over to follow the same rules as the pick: the rest of
// the provider first, also when the pick was not the first in the list.
func TestFailoverOrderStaysWithTheProvider(t *testing.T) {
	r, use := provRouter(t, nil, nil, map[string]quota.Usage{
		"od1": usageReset(10, in(4)), "od2": usageReset(10, in(1)), "od3": usageReset(10, in(2)), "oc1": usageReset(10, in(0.5)),
	}, odAcct("od1"), ocAcct("oc1"), odAcct("od2"), odAcct("od3"))
	wantOrder(t, r, "open-design/m", "", "od2", "od3", "od1", "oc1")
	wantOrder(t, r, "m", "", "od2", "od3", "od1", "oc1")
	// Over the threshold: after the healthy ones, before other providers.
	use("od2", usageReset(99, in(1)))
	wantOrder(t, r, "open-design/m", "", "od3", "od1", "od2", "oc1")
	// Without a pinned provider, a healthy account of another one comes first.
	wantOrder(t, r, "m", "", "od3", "od1", "oc1", "od2")
	// A full account comes last: it may be back by the time it is its turn.
	use("od3", limitedUsageWithReset(in(2)))
	wantOrder(t, r, "open-design/m", "", "od1", "od2", "oc1", "od3")
}

// A session keeps one account per model, and an account of another provider
// only as long as the pinned provider has none to offer.
func TestStickySessionDoesNotLeaveThePinnedProvider(t *testing.T) {
	r, use := provRouter(t, nil, nil, map[string]quota.Usage{
		"od1": usageReset(10, in(4)), "oc1": usageReset(10, in(1)),
	}, odAcct("od1"), ocAcct("oc1"))
	wantOrder(t, r, "opencode-go/m", "s", "oc1", "od1")
	wantOrder(t, r, "open-design/m", "s", "od1", "oc1")

	use("od1", limitedUsageWithReset(in(4)))
	wantOrder(t, r, "open-design/m", "s", "oc1", "od1")
	use("od1", usageReset(10, in(4)))
	wantOrder(t, r, "open-design/m", "s", "od1", "oc1")
}

// The reset time decides between equals only: not against the user's order of a
// routing rule, and not against a group.
func TestResetTimeDoesNotOverruleTheUser(t *testing.T) {
	use := map[string]quota.Usage{
		"od1": usageReset(10, in(4)), "od2": usageReset(10, in(1)), "od3": usageReset(10, in(0.5)),
	}
	accts := []config.Account{odAcct("od1"), odAcct("od2"), odAcct("od3")}
	r, _ := provRouter(t, []config.RoutingRule{{Model: "m", Chain: []string{"od1", "od2"}}}, nil, use, accts...)
	wantOrder(t, r, "m", "", "od1", "od2")

	r, set := provRouter(t, nil, []config.ProviderGroup{{ID: "g", Accounts: []string{"od1", "od2"}, Enabled: true}}, use, accts...)
	wantOrder(t, r, "m", "s", "od2", "od1", "od3")
	wantOrder(t, r, "open-design/m", "", "od2", "od1", "od3")
	// The session returns to the group as soon as a member can serve again.
	set("od1", limitedUsageWithReset(in(4)))
	set("od2", limitedUsageWithReset(in(1)))
	wantOrder(t, r, "m", "s", "od3", "od1", "od2")
	set("od1", usageReset(10, in(4)))
	wantOrder(t, r, "m", "s", "od1", "od3", "od2")
}

// "Use this one first" applies to running sessions too, and to model ids that
// name its provider; a routing rule outranks it.
func TestPreferredAccountAppliesToRunningSessions(t *testing.T) {
	use := map[string]quota.Usage{"od1": usageReset(10, in(1)), "od2": usageReset(10, in(4))}
	accts := []config.Account{odAcct("od1"), odAcct("od2")}
	r, set := provRouter(t, nil, nil, use, accts...)
	wantOrder(t, r, "m", "s", "od1", "od2")
	if err := r.SetPreferred("od2"); err != nil {
		t.Fatal(err)
	}
	wantOrder(t, r, "m", "s", "od2", "od1")
	wantOrder(t, r, "open-design/m", "", "od2", "od1")
	// Over the threshold it is no better than any other account.
	set("od2", usageReset(99, in(4)))
	wantOrder(t, r, "m", "new", "od1", "od2")

	r, _ = provRouter(t, []config.RoutingRule{{Model: "m", Chain: []string{"od1", "od2"}}}, nil, use, accts...)
	_ = r.SetPreferred("od2")
	wantOrder(t, r, "m", "", "od1", "od2")
}

// What the dashboard and the preview show is what happens.
func TestNextAndPreviewMatchThePick(t *testing.T) {
	use := map[string]quota.Usage{"od1": usageReset(10, in(4)), "od2": usageReset(10, in(1)), "oc1": usageReset(10, in(0.5))}
	accts := []config.Account{odAcct("od1"), odAcct("od2"), ocAcct("oc1")}
	r, _ := provRouter(t, nil, nil, use, accts...)
	pr := r.Pick("m")
	if next := r.NextUnpinned(); next.AccountID != "od2" || pr.AccountID != "od2" {
		t.Errorf("next = %q, pick = %q, want od2", next.AccountID, pr.AccountID)
	}
	if p := r.Preview("m"); p.Next == nil || p.Next.AccountID != "od2" || !slices.Equal(p.Candidates, pr.Candidates) {
		t.Errorf("preview = %+v, pick order %v", p, pr.Candidates)
	}
	r, _ = provRouter(t, []config.RoutingRule{{Model: "*", Chain: []string{"oc1"}}}, nil, use, accts...)
	if next := r.NextUnpinned(); next.AccountID != "oc1" {
		t.Errorf("next with a rule for all models = %q, want oc1", next.AccountID)
	}
	r.SetPaused(true)
	if next := r.NextUnpinned(); next.AccountID != "" || next.Note == "" {
		t.Errorf("next while paused = %+v", next)
	}
}

// A session that keeps working keeps its account: the 24 hours count from the
// last request.
func TestStickyTimeCountsFromTheLastRequest(t *testing.T) {
	r, _ := provRouter(t, nil, nil, map[string]quota.Usage{"od1": usageReset(10, in(1))}, odAcct("od1"))
	r.PickForSession("m", "s")
	k := stickyKey{"s", "m"}
	r.sticky[k] = stickyEntry{accountID: "od1", expires: time.Now().Add(time.Minute)}
	r.PickForSession("m", "s")
	if left := time.Until(r.sticky[k].expires); left < 23*time.Hour {
		t.Errorf("the session's account expires in %v, want a day from now", left)
	}
}

// A session's second model starts without a habit: it has no prompt cache yet.
func TestStickyAccountIsPerModel(t *testing.T) {
	r, set := provRouter(t, nil, nil, map[string]quota.Usage{"od1": usageReset(10, in(1)), "od2": usageReset(10, in(4))}, odAcct("od1"), odAcct("od2"))
	wantOrder(t, r, "m1", "s", "od1", "od2")
	set("od2", usageReset(10, in(0.2)))
	wantOrder(t, r, "m1", "s", "od1", "od2")
	wantOrder(t, r, "m2", "s", "od2", "od1")
}
