package router

import (
	"cmp"
	"slices"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// How an account is chosen. The accounts that may serve a model form tiers,
// which come from what the user set: an exception for the model (routing
// rule), provider groups, the provider named in the model id, the account
// order. Accounts of a provider that does not have the model are left out.
// Then:
//
//  1. Healthy accounts below the switch threshold, tier by tier. Within a tier
//     the account whose quota resets first leads, because what is left of its
//     quota is lost soonest. (A rule, and settings.exactAccountOrder, are an
//     order of their own.)
//  2. Accounts over the threshold that still have quota.
//  3. Steps 1 and 2 for the accounts that only help out: other providers for a
//     model id that names one, and other accounts for a rule that allows it.
//
// A session stays on its account while that is usable: another one has to
// process the whole conversation anew. It leaves a fallback account as soon as
// a first-choice account can serve again.

// tier is a set of accounts that are equal for the user.
type tier struct {
	ids []string
	// fallback: only for when no first-choice account can serve.
	fallback bool
	// apart: comes after the first tiers' accounts that are over the threshold.
	apart bool
	// chosen: the account the user selected by hand.
	chosen bool
	// rule is the model name of the routing rule the tier comes from.
	rule string
}

// tiers resolves the accounts that may serve a model.
func (s *snapshot) tiers(model string, crossOff bool) []tier {
	return s.withModel(model, s.allTiers(model, crossOff))
}

func (s *snapshot) allTiers(model string, crossOff bool) []tier {
	var out []tier
	// An explicit routing rule outranks everything: for the model, then "*".
	for _, rule := range []*config.RoutingRule{s.ruleFor(model), s.ruleNamed("*")} {
		if rule == nil {
			continue
		}
		for _, id := range rule.Chain {
			out = append(out, tier{ids: []string{id}, rule: rule.Model, fallback: len(out) >= len(rule.Chain), apart: len(out) >= len(rule.Chain)})
		}
		if !rule.UseOthers {
			return out
		}
	}
	first := len(out) == 0
	for _, t := range s.orderTiers(model, crossOff) {
		if !first {
			t.fallback, t.apart, t.chosen = true, true, false
		}
		out = append(out, t)
	}
	return out
}

// orderTiers are the tiers without any routing rule.
func (s *snapshot) orderTiers(model string, crossOff bool) []tier {
	members, others := s.groupMembers(model)
	home, pinned := providerForModel(model)
	var out []tier
	prefer := func(ids []string) {
		if s.preferred != "" && slices.Contains(ids, s.preferred) {
			out = append(out, tier{ids: []string{s.preferred}, chosen: true})
		}
	}
	if !pinned {
		if len(s.groups) > 0 {
			if len(members) > 0 {
				prefer(members)
			} else {
				prefer(others)
			}
			out = append(out, s.byProvider(members, tier{})...)
			return append(out, s.byProvider(others, tier{fallback: len(members) > 0})...)
		}
		prefer(s.order)
		return append(out, s.byProvider(s.order, tier{})...)
	}
	// A provider-scoped id is served by the provider it names. Groups still
	// say which of its accounts come first; the rest follow.
	of := func(ids []string, own bool) (out []string) {
		for _, id := range ids {
			if a, ok := s.accounts[id]; ok && (a.provider == home) == own {
				out = append(out, id)
			}
		}
		return out
	}
	prefer(of(s.order, true))
	out = append(out, s.byProvider(of(members, true), tier{})...)
	out = append(out, s.byProvider(of(s.order, true), tier{})...)
	if crossOff {
		return out
	}
	// The same model on every other provider's accounts, so an exhausted
	// provider never stops the work. Group allow-lists still decide which.
	rest := s.order
	if len(s.groups) > 0 {
		rest = append(slices.Clip(members), others...)
	}
	return append(out, s.byProvider(of(rest, false), tier{fallback: true, apart: true})...)
}

// ruleFor finds the routing rule of a model, however the client writes its
// name ("glm-5.2", "opencode-go/glm-5.2", "zai-org/GLM-5.2"). A rule that names
// a provider is only for requests that name it too.
func (s *snapshot) ruleFor(model string) *config.RoutingRule {
	if rule := s.ruleNamed(model); rule != nil {
		return rule
	}
	home, pinned := providerForModel(model)
	norm := upstream.NormalizeModelName(model)
	var general *config.RoutingRule
	for i := range s.rules {
		rule := &s.rules[i]
		if rule.Model == "*" || upstream.NormalizeModelName(rule.Model) != norm {
			continue
		}
		p, scoped := providerForModel(rule.Model)
		if scoped && pinned && p == home {
			return rule
		}
		if !scoped && general == nil {
			general = rule
		}
	}
	return general
}

func (s *snapshot) ruleNamed(model string) *config.RoutingRule {
	if i := slices.IndexFunc(s.rules, func(r config.RoutingRule) bool { return r.Model == model }); i >= 0 {
		return &s.rules[i]
	}
	return nil
}

// withModel leaves out the accounts whose provider does not have the model,
// as long as another account's provider does. The provider named in the model
// id always stays.
func (s *snapshot) withModel(model string, tiers []tier) []tier {
	found := false
	for _, t := range tiers {
		found = found || slices.ContainsFunc(t.ids, func(id string) bool {
			a := s.accounts[id]
			_, has, _ := config.ModelIDOn(a.provider, model)
			return has && a.enabled && !a.invalid
		})
	}
	if !found {
		return tiers // no list knows it: it may be new
	}
	for i := range tiers {
		tiers[i].ids = slices.DeleteFunc(slices.Clone(tiers[i].ids), func(id string) bool { return s.lacksModel(id, model) })
	}
	return tiers
}

// lacksModel reports whether the provider of an account is known not to have
// the model.
func (s *snapshot) lacksModel(id, model string) bool {
	a := s.accounts[id]
	if home, pinned := providerForModel(model); pinned && a.provider == home {
		return false
	}
	_, has, known := config.ModelIDOn(a.provider, model)
	return known && !has
}

// byProvider splits ids into one tier per provider, in order of appearance:
// reset times must not move traffic between providers. In an exact order every
// account is a tier of its own.
func (s *snapshot) byProvider(ids []string, like tier) []tier {
	var out []tier
	if s.exactOrder {
		for _, id := range ids {
			t := like
			t.ids = []string{id}
			out = append(out, t)
		}
		return out
	}
	at := map[config.ProviderKind]int{}
	for _, id := range ids {
		p := s.accounts[id].provider
		i, ok := at[p]
		if !ok {
			i = len(out)
			at[p] = i
			out = append(out, like)
		}
		out[i].ids = append(out[i].ids, id)
	}
	return out
}

// groupMembers returns the accounts of the groups that serve the model, in
// group order, and the accounts outside every group.
func (s *snapshot) groupMembers(model string) (members, ungrouped []string) {
	norm := upstream.NormalizeModelName(model)
	for _, g := range s.groups {
		if g.Enabled && !g.Paused && s.groupAllows(g, norm) {
			members = append(members, g.Accounts...)
		}
	}
	return members, s.ungrouped
}

// choice is one account in the order a request asks them.
type choice struct {
	id                 string
	usable, bestEffort bool
	fallback, chosen   bool
	rule               string
	// rivals are the accounts of the same tier that could serve as well.
	rivals []string
}

// choices puts the accounts of the tiers in the order they are asked. The
// ones that cannot serve now come last: a slow request may outlive a bench.
func (r *Router) choices(s *snapshot, tiers []tier) []choice {
	var out, last []choice
	seen := map[string]bool{}
	for _, apart := range []bool{false, true} {
		var over []choice
		for _, t := range tiers {
			if t.apart != apart {
				continue
			}
			var ready []string
			for _, id := range t.ids {
				a, ok := s.accounts[id]
				if !ok || seen[id] {
					continue
				}
				seen[id] = true
				switch {
				case r.eligible(s, a):
					ready = append(ready, id)
				case r.softEligible(s, a):
					over = append(over, choice{id: id, usable: true, bestEffort: true, fallback: t.fallback, rule: t.rule})
				default:
					last = append(last, choice{id: id, fallback: t.fallback, rule: t.rule})
				}
			}
			for len(ready) > 0 {
				best := 0
				for i := range ready {
					if soonerReset(s.accounts[ready[i]], s.accounts[ready[best]]) {
						best = i
					}
				}
				out = append(out, choice{id: ready[best], usable: true, fallback: t.fallback, chosen: t.chosen, rule: t.rule, rivals: slices.Clone(ready)})
				ready = slices.Delete(ready, best, best+1)
			}
		}
		out = append(out, over...)
	}
	// Asked again after a refused key: when really nothing else is left.
	slices.SortStableFunc(out, func(a, b choice) int {
		return cmp.Compare(b2i(s.accounts[a.id].invalid), b2i(s.accounts[b.id].invalid))
	})
	return append(out, last...)
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Candidates returns every account that may serve a model, whatever its state,
// in the order the user's settings give.
func (r *Router) Candidates(model string) []string {
	s := r.cur.Load()
	var out []string
	for _, t := range s.tiers(model, r.crossOff.Load()) {
		for _, id := range t.ids {
			if _, ok := s.accounts[id]; ok && !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	return out
}

// Pick resolves the best account for model (no session stickiness). If none
// is usable it returns a synthesized GoUsageLimitError with retry-after = the
// time the first account is back.
func (r *Router) Pick(model string) PickResult {
	return r.PickForSession(model, "")
}

// PickForSession is Pick for a session, which stays on the account that
// served it before, also over the switch threshold (that applies to new
// sessions only).
func (r *Router) PickForSession(model, session string) PickResult {
	s := r.cur.Load()
	if s.paused {
		return PickResult{Error: synthesizedLimit(s, nil, "Routing is paused by the kill-switch.")}
	}
	list := r.choices(s, s.tiers(model, r.crossOff.Load()))
	if len(list) == 0 {
		var why []string
		places, _ := r.explain(s, model, r.crossOff.Load())
		for _, p := range places {
			why = append(why, p.Name+": "+p.Because)
		}
		return PickResult{Error: unavailable(model, why)}
	}
	if session != "" {
		if id, ok := r.stickyLookup(session, model); ok {
			i := slices.IndexFunc(list, func(c choice) bool { return c.id == id })
			if i >= 0 && list[i].usable && !list[0].chosen && (!list[i].fallback || list[0].fallback) {
				c := list[i]
				list = slices.Insert(slices.Delete(list, i, i+1), 0, c)
			}
		}
	}
	ids := make([]string, len(list))
	for i, c := range list {
		ids[i] = c.id
	}
	if !list[0].usable {
		return PickResult{Error: exhaustedError(s, model, ids), Candidates: ids}
	}
	if session != "" {
		r.stickySet(session, model, list[0].id)
	}
	return PickResult{AccountID: list[0].id, GroupID: s.groupOf[list[0].id], BestEffort: list[0].bestEffort, Candidates: ids}
}
