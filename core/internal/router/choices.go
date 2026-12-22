package router

import (
	"fmt"
	"slices"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// How an account is chosen. The accounts that may serve a model form tiers,
// which come from what the user set: a routing rule, provider groups, the
// provider named in the model id, the account order. Then:
//
//  1. Healthy accounts below the switch threshold, tier by tier. Within a tier
//     the account whose quota resets first leads, because what is left of its
//     quota is lost soonest. (A routing rule is an order of its own.)
//  2. Accounts over the threshold that still have quota.
//  3. For a model id that names a provider: steps 1 and 2 for the accounts of
//     other providers.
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
}

// tiers resolves the accounts that may serve a model.
func (s *snapshot) tiers(model string, crossOff bool) []tier {
	// An explicit routing rule outranks everything: exact, then "*".
	for _, want := range []string{model, "*"} {
		for _, rule := range s.rules {
			if rule.Model == want {
				var out []tier
				for _, id := range rule.Chain {
					out = append(out, tier{ids: []string{id}})
				}
				return out
			}
		}
	}
	members, others := s.groupMembers(model)
	home, pinned := providerForModel(model)
	if !pinned {
		if len(s.groups) > 0 {
			return append(s.byProvider(members, tier{}), s.byProvider(others, tier{fallback: len(members) > 0})...)
		}
		var out []tier
		if s.preferred != "" {
			out = append(out, tier{ids: []string{s.preferred}, chosen: true})
		}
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
	out := []tier{{ids: of(members, true)}, {ids: of(s.order, true)}}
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

// byProvider splits ids into one tier per provider, in order of appearance:
// reset times must not move traffic between providers.
func (s *snapshot) byProvider(ids []string, like tier) []tier {
	var out []tier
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
					over = append(over, choice{id: id, usable: true, bestEffort: true, fallback: t.fallback})
				default:
					last = append(last, choice{id: id, fallback: t.fallback})
				}
			}
			for len(ready) > 0 {
				best := 0
				for i := range ready {
					if soonerReset(s.accounts[ready[i]], s.accounts[ready[best]]) {
						best = i
					}
				}
				out = append(out, choice{id: ready[best], usable: true, fallback: t.fallback, chosen: t.chosen})
				ready = slices.Delete(ready, best, best+1)
			}
		}
		out = append(out, over...)
	}
	return append(out, last...)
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
		return PickResult{Error: synthesizedLimit(s, nil,
			fmt.Sprintf("No account can serve model %q: no enabled account of its provider matches.", model))}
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
