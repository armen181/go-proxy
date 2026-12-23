package router

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
)

func setNames(t *testing.T, p config.ProviderKind, ids ...string) {
	t.Helper()
	var list []config.ModelName
	for _, id := range ids {
		list = append(list, config.ModelName{ID: id})
	}
	config.SetModelNames(p, list)
	t.Cleanup(func() { config.SetModelNames(p, nil) })
}

// An account whose provider does not have the model is not asked while
// another one has it. When no list knows the model, all are asked as ever: a
// new model may not be in the lists yet.
func TestModelGoesToAProviderThatHasIt(t *testing.T) {
	r, use := provRouter(t, nil, nil, map[string]quota.Usage{
		"oc1": usageReset(10, in(1)), "cc1": usageReset(10, in(2)), "od1": usageReset(10, in(3)),
	}, ocAcct("oc1"), ccAcct("cc1"), odAcct("od1"))
	setNames(t, config.ProviderOpenCode, "glm-5.2")
	setNames(t, config.ProviderCommandCode, "zai-org/GLM-5.4", "zai/glm-5.2")
	wantOrder(t, r, "glm-5.2", "", "oc1", "cc1", "od1") // Open-Design's list is not known
	wantOrder(t, r, "glm-5.4", "", "cc1", "od1")
	wantOrder(t, r, "brand-new", "", "oc1", "cc1", "od1")
	// An account that is turned off does not count as having it.
	setNames(t, config.ProviderOpenDesign, "only-there")
	r2, _ := provRouter(t, nil, nil, nil, ocAcct("oc1"), func() config.Account { a := odAcct("od1"); a.Enabled = false; return a }())
	wantOrder(t, r2, "only-there", "", "oc1", "od1")
	config.SetModelNames(config.ProviderOpenDesign, nil)
	// The provider named in the id is asked in any case.
	wantOrder(t, r, "opencode-go/glm-5.4", "", "oc1", "cc1", "od1")
	// Its quota is not what the client waits for either.
	use("cc1", limitedUsageWithReset(in(5)))
	use("od1", limitedUsageWithReset(in(6)))
	use("oc1", limitedUsageWithReset(in(1)))
	if e := r.Pick("glm-5.4").Error; e == nil || e.RetryAfterSecs < 4*3600 || strings.Contains(e.Message, "oc1") {
		t.Errorf("error = %+v, want the wait for cc1", e)
	}
	if got := r.Candidates("glm-5.4"); !slices.Equal(got, []string{"cc1", "od1"}) {
		t.Errorf("candidates = %v", got)
	}
}

func TestExactOrder(t *testing.T) {
	r, use := provRouter(t, nil, nil, map[string]quota.Usage{
		"oc1": usageReset(10, in(9)), "cc1": usageReset(10, in(2)), "oc2": usageReset(10, in(1)),
	}, ocAcct("oc1"), ccAcct("cc1"), ocAcct("oc2"))
	wantOrder(t, r, "m", "", "oc2", "oc1", "cc1")
	r.SetExactOrder(true)
	wantOrder(t, r, "m", "", "oc1", "cc1", "oc2")
	wantOrder(t, r, "opencode-go/m", "", "oc1", "oc2", "cc1")
	use("oc1", usageReset(99, in(9))) // over the threshold
	wantOrder(t, r, "m", "", "cc1", "oc2", "oc1")
}

// A rule counts for the model however a client writes its name. A rule that
// names a provider counts for requests that name it too.
func TestRuleCountsForEveryNameOfTheModel(t *testing.T) {
	r, _ := provRouter(t, []config.RoutingRule{
		{Model: "commandcode/zai/glm-5.2", Chain: []string{"cc1"}},
		{Model: "commandcode/kimi-k3", Chain: []string{"cc1"}},
		{Model: "glm-5.2", Chain: []string{"oc2"}},
		{Model: "*", Chain: []string{"od1"}},
	}, nil, map[string]quota.Usage{"oc1": okUsage(1), "oc2": okUsage(1), "cc1": okUsage(1), "od1": okUsage(1)},
		ocAcct("oc1"), ocAcct("oc2"), ccAcct("cc1"), odAcct("od1"))
	for model, want := range map[string]string{
		"glm-5.2": "oc2", "opencode-go/glm-5.2": "oc2", "zai-org/GLM-5.2": "oc2", "open-design/glm-5.2": "oc2",
		"commandcode/zai/glm-5.2": "cc1", "commandcode/glm-5.2": "cc1",
		"glm-5.4": "od1", "opencode-go/kimi-k3": "od1", "kimi-k3": "od1", "commandcode/moonshotai/Kimi-K3": "cc1",
	} {
		wantOrder(t, r, model, "", want)
	}
}

// A dated build is the same model: the Models page shows both as one.
func TestRulesAndGroupsCountForADatedBuild(t *testing.T) {
	usage := map[string]quota.Usage{"oc1": okUsage(1), "od1": okUsage(1)}
	r, _ := provRouter(t, []config.RoutingRule{{Model: "deepseek-v4.1-flash", Chain: []string{"od1"}}}, nil, usage, ocAcct("oc1"), odAcct("od1"))
	wantOrder(t, r, "deepseek-v4.1-flash-1214", "", "od1")
	wantOrder(t, r, "open-design/deepseek-v4.1-flash-1214", "", "od1")
	r, _ = provRouter(t, []config.RoutingRule{{Model: "open-design/deepseek-v4.1-flash-1214", Chain: []string{"od1"}}}, nil, usage, ocAcct("oc1"), odAcct("od1"))
	wantOrder(t, r, "open-design/deepseek-v4.1-flash", "", "od1")

	groups := []config.ProviderGroup{{ID: "g", Name: "g", Enabled: true, Accounts: []string{"od1"}, Models: []string{"deepseek-v4.1-flash-1214"}}}
	r, _ = provRouter(t, nil, groups, usage, ocAcct("oc1"), odAcct("od1"))
	if got := r.Pick("deepseek-v4.1-flash").AccountID; got != "od1" {
		t.Errorf("the group's model goes to %q", got)
	}
}

// "Use my other accounts" when the rule's accounts are out.
func TestRuleWithOtherAccounts(t *testing.T) {
	rules := []config.RoutingRule{{Model: "m", Chain: []string{"oc2", "cc1"}, UseOthers: true}}
	r, use := provRouter(t, rules, nil, map[string]quota.Usage{
		"oc1": usageReset(10, in(1)), "oc2": usageReset(10, in(5)), "cc1": usageReset(10, in(1)), "od1": usageReset(10, in(1)),
	}, ocAcct("oc1"), ocAcct("oc2"), ccAcct("cc1"), odAcct("od1"))
	wantOrder(t, r, "m", "", "oc2", "cc1", "oc1", "od1")
	use("oc2", usageReset(99, in(5))) // over the threshold: still before the others
	use("cc1", limitedUsageWithReset(in(5)))
	wantOrder(t, r, "m", "", "oc2", "oc1", "od1", "cc1")
	use("oc2", limitedUsageWithReset(in(5)))
	wantOrder(t, r, "m", "s", "oc1", "od1", "oc2", "cc1")
	// The session goes back as soon as an account of the rule can serve.
	use("cc1", okUsage(1))
	if pr := r.PickForSession("m", "s"); pr.AccountID != "cc1" {
		t.Errorf("session stays on %q", pr.AccountID)
	}
	// With a rule for everything else, the others are that rule's.
	r, _ = provRouter(t, []config.RoutingRule{{Model: "*", Chain: []string{"od1"}}, {Model: "m", Chain: []string{"oc2"}, UseOthers: true}}, nil,
		map[string]quota.Usage{"oc1": okUsage(1), "oc2": okUsage(1), "od1": okUsage(1)}, ocAcct("oc1"), ocAcct("oc2"), odAcct("od1"))
	wantOrder(t, r, "m", "", "oc2", "od1")
}

// The account set by hand leads wherever it may serve at all.
func TestPreferredAccountWithProviderAndGroups(t *testing.T) {
	groups := []config.ProviderGroup{{ID: "g", Name: "g", Enabled: true, Accounts: []string{"oc1", "oc2"}, Models: []string{"m"}}}
	r, _ := provRouter(t, nil, nil, map[string]quota.Usage{"oc1": usageReset(1, in(1)), "oc2": usageReset(1, in(5)), "cc1": okUsage(1)},
		ocAcct("oc1"), ocAcct("oc2"), ccAcct("cc1"))
	if err := r.SetPreferred("oc2"); err != nil {
		t.Fatal(err)
	}
	wantOrder(t, r, "opencode-go/m", "", "oc2", "oc1", "cc1")
	wantOrder(t, r, "commandcode/m", "", "cc1", "oc1", "oc2") // names another provider
	r, _ = provRouter(t, nil, groups, map[string]quota.Usage{"oc1": usageReset(1, in(1)), "oc2": usageReset(1, in(5)), "cc1": okUsage(1)},
		ocAcct("oc1"), ocAcct("oc2"), ccAcct("cc1"))
	_ = r.SetPreferred("oc2")
	wantOrder(t, r, "m", "", "oc2", "oc1", "cc1")
	wantOrder(t, r, "other", "", "cc1") // the group does not serve it
}

// Nothing can come back by itself: the client gets the reason at once and is
// not told to wait for a quota.
func TestNoAccountComesBackByItself(t *testing.T) {
	r, _ := provRouter(t, nil, nil, map[string]quota.Usage{"oc1": okUsage(1), "oc2": okUsage(1)}, ocAcct("oc1"), ocAcct("oc2"))
	reg := buildProviderRegistry(t, []config.Account{ocAcct("oc1"), ocAcct("oc2")}, map[string]quota.Usage{"oc1": okUsage(1), "oc2": okUsage(1)})
	reg.MarkInvalid("oc1", "401")
	enable := func(on bool) {
		if _, err := reg.Update("oc2", accounts.UpdatePatch{Enabled: &on}); err != nil {
			t.Fatal(err)
		}
	}
	enable(false)
	r.RebuildFull(reg, nil, 0.98, nil)
	e := r.Pick("m").Error
	if e == nil || e.StatusCode != http.StatusServiceUnavailable || e.RetryAfterSecs != 0 ||
		!strings.Contains(e.Message, "oc1: the provider refuses its key") || !strings.Contains(e.Message, "oc2: turned off") {
		t.Errorf("error = %+v", e)
	}
	// Its key is tried again after a while, when nothing else is left.
	old := accounts.RefusedKeyWait
	accounts.RefusedKeyWait = -time.Second
	defer func() { accounts.RefusedKeyWait = old }()
	reg.MarkInvalid("oc1", "401")
	r.RebuildFull(reg, nil, 0.98, nil)
	if p := r.Preview("m"); p.Next == nil || p.Next.AccountID != "oc1" || p.Because != "no other account can serve, so its key is tried once more" {
		t.Errorf("second try: %+v", p)
	}
	enable(true)
	r.RebuildFull(reg, nil, 0.98, nil)
	wantOrder(t, r, "m", "", "oc2", "oc1")
	if a := r.Preview("m").Accounts[1]; a.State != "bad_key" || a.Place != 2 {
		t.Errorf("refused account = %+v", a)
	}
	reg.ApplyUsage("oc2", usageReset(99, in(1))) // also after one that is over the threshold
	r.RebuildFull(reg, nil, 0.98, nil)
	wantOrder(t, r, "m", "", "oc2", "oc1")
	reg.ApplyUsage("oc2", okUsage(1))
	enable(false)
	accounts.RefusedKeyWait = time.Hour
	reg.MarkInvalid("oc1", "401")
	// One that does come back: wait for it.
	reg.MarkCooldown("oc2", time.Now().Add(time.Hour), quota.WindowWeekly)
	enable(true)
	r.RebuildFull(reg, nil, 0.98, nil)
	if e := r.Pick("m").Error; e == nil || e.StatusCode != http.StatusTooManyRequests || e.RetryAfterSecs < 3000 {
		t.Errorf("error = %+v", e)
	}
}

// Every account with its place and the reason, from the router itself.
func TestPreviewExplains(t *testing.T) {
	r, use := provRouter(t, []config.RoutingRule{{Model: "ruled", Chain: []string{"oc2"}}, {Model: "open", Chain: []string{"oc2"}, UseOthers: true}}, nil, map[string]quota.Usage{
		"oc1": usageReset(10, in(2.005)), "oc2": usageReset(10, in(50.01)), "oc3": usageReset(99.2, in(1)), "cc1": limitedUsageWithReset(in(5.005)), "od1": okUsage(1),
	}, ocAcct("oc1"), ocAcct("oc2"), ocAcct("oc3"), ccAcct("cc1"), odAcct("od1"))
	setNames(t, config.ProviderOpenCode, "m", "ruled", "open")
	setNames(t, config.ProviderOpenDesign, "other")
	check := func(model, because string, want ...string) {
		t.Helper()
		p := r.Preview(model)
		if p.Because != because {
			t.Errorf("%s: because %q, want %q", model, p.Because, because)
		}
		var got []string
		for _, a := range p.Accounts {
			got = append(got, a.ID+"|"+a.State+"|"+a.Because)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s:\n got %s\nwant %s", model, strings.Join(got, "\n     "), strings.Join(want, "\n     "))
		}
	}
	check("m", "its quota resets first, in 2 h",
		"oc1|next|its quota resets first, in 2 h",
		"oc2|ready|ready to serve",
		"oc3|over|over the switch threshold (99.2 % used): only when no other account is left",
		"cc1|waiting|out of quota for another 5 h",
		"od1|no_model|Open-Design does not have this model")
	check("ruled", "it is first in your exception for ruled",
		"oc2|next|it is first in your exception for ruled",
		"oc1|not_used|not in your exception for ruled", "oc3|not_used|not in your exception for ruled",
		"cc1|not_used|not in your exception for ruled", "od1|not_used|not in your exception for ruled")
	check("open", "it is first in your exception for open",
		"oc2|next|it is first in your exception for open",
		"oc1|ready|helps out when the accounts of the exception are out",
		"oc3|over|over the switch threshold (99.2 % used): only when no other account is left",
		"cc1|waiting|out of quota for another 5 h",
		"od1|no_model|Open-Design does not have this model")
	if p := r.Preview("m"); p.Accounts[0].Place != 1 || p.Accounts[3].Place != 4 || p.Accounts[4].Place != 0 ||
		p.Accounts[3].Until == nil || p.Accounts[0].Name != "oc1" || p.Accounts[0].Provider != config.ProviderOpenCode {
		t.Errorf("accounts = %+v", p.Accounts)
	}
	if err := r.SetPreferred("oc2"); err != nil {
		t.Fatal(err)
	}
	if got := r.Preview("m").Because; got != "you chose it to be used first" {
		t.Errorf("preferred: %q", got)
	}
	_ = r.SetPreferred("")
	r.SetExactOrder(true)
	if got := r.Preview("m").Because; got != "it is the first account in your order that can serve" {
		t.Errorf("exact order: %q", got)
	}
	r.SetExactOrder(false)
	use("oc1", limitedUsageWithReset(in(2)))
	use("oc3", limitedUsageWithReset(in(2)))
	if got := r.Preview("m").Because; got != "it is the only one that can serve now" {
		t.Errorf("only one: %q", got)
	}
	use("oc2", usageReset(98.5, in(3)))
	if got := r.Preview("m").Because; got != "every account that could serve is over the switch threshold, and it comes first" {
		t.Errorf("over: %q", got)
	}
	use("oc2", limitedUsageWithReset(in(3)))
	use("cc1", okUsage(1))
	if got := r.Preview("opencode-go/m").Because; got != "no OpenCode Go account can serve now, so another provider helps out" {
		t.Errorf("fallback: %q", got)
	}
	r.SetCrossProviderFailover(false)
	p := r.Preview("opencode-go/m")
	if p.Next != nil || p.Error == nil || p.Because != "" {
		t.Errorf("no account: %+v", p)
	}
	if a := p.Accounts[3]; a.State != "not_used" || a.Because != "the model id names OpenCode Go, and other providers may not help out" {
		t.Errorf("other provider = %+v", a)
	}
	r.SetPaused(true)
	if p := r.Preview("m"); !p.Paused || p.Next != nil || len(p.Accounts) != 5 {
		t.Errorf("paused: %+v", p)
	}
}
