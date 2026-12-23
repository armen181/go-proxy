package router

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// AccountPlace says where one account stands for a model, and why.
type AccountPlace struct {
	ID       string              `json:"id"`
	Name     string              `json:"name"`
	Provider config.ProviderKind `json:"provider"`
	// Place is the position in the order the accounts are asked, from 1; 0:
	// not asked for this model.
	Place int `json:"place"`
	// State: next, ready, over (the switch threshold), unread (its quota is
	// not known now), waiting (Until says for how long), off, bad_key,
	// no_model, not_used.
	State   string     `json:"state"`
	Because string     `json:"because"`
	Until   *time.Time `json:"until,omitempty"`
}

// explain lists every account with its place for a model and the reason, from
// the same choices a request makes, and says why the first one is next ("" when
// none can serve).
func (r *Router) explain(s *snapshot, model string, crossOff bool) (out []AccountPlace, because string) {
	list := r.choices(s, s.tiers(model, crossOff))
	add := func(id string, place int, state, why string, until time.Time) {
		a := s.accounts[id]
		p := AccountPlace{ID: id, Name: cmp.Or(a.name, id), Provider: a.provider, Place: place, State: state, Because: why}
		if !until.IsZero() {
			p.Until = &until
		}
		out = append(out, p)
	}
	for i, c := range list {
		a := s.accounts[c.id]
		switch {
		case !c.usable:
			state, why, until := a.out()
			add(c.id, i+1, state, why, until)
		case a.invalid && i > 0:
			add(c.id, i+1, "bad_key", "the provider refused its key: asked again only when no other account is left", time.Time{})
		case i == 0:
			because = s.whyFirst(c, list, model)
			add(c.id, 1, "next", because, time.Time{})
		case c.bestEffort && a.stale:
			add(c.id, i+1, "unread", "its quota could not be read lately: only when no other account is left", time.Time{})
		case c.bestEffort:
			add(c.id, i+1, "over", fmt.Sprintf("over the switch threshold (%.4g %% used): only when no other account is left", a.quota.MaxPercent()), time.Time{})
		case c.fallback:
			add(c.id, i+1, "ready", helpsOut(list[0], model), time.Time{})
		default:
			add(c.id, i+1, "ready", "ready to serve", time.Time{})
		}
	}
	// The ones that are not asked, in the user's order.
	rest := slices.Concat(s.order, slices.Sorted(maps.Keys(s.accounts)))
	for i, id := range rest {
		a, ok := s.accounts[id]
		if !ok || slices.Contains(rest[:i], id) || slices.ContainsFunc(list, func(c choice) bool { return c.id == id }) {
			continue
		}
		state, why := "not_used", s.whyNot(id, model)
		if a.outForGood() != "" {
			state, why, _ = a.out()
		} else if s.lacksModel(id, model) && s.mayServe(id, model, crossOff) {
			state, why = "no_model", ProviderTitle(a.provider)+" does not have this model"
		}
		add(id, 0, state, why, time.Time{})
	}
	return out, because
}

// out says why an account cannot serve now.
func (a account) out() (state, why string, until time.Time) {
	now := time.Now()
	switch {
	case !a.enabled:
		return "off", a.outForGood(), until
	case a.invalid:
		return "bad_key", a.outForGood(), until
	case now.Before(a.cooldownUntil) && a.cooldownManual:
		return "waiting", "paused by you for another " + inWords(a.cooldownUntil.Sub(now)), a.cooldownUntil
	case now.Before(a.cooldownUntil):
		why := cmp.Or(a.cooldownWhy, "resting")
		if strings.HasPrefix(why, "quota ") { // "quota exhausted", "quota full"
			why = "out of quota"
		}
		return "waiting", why + " for another " + inWords(a.cooldownUntil.Sub(now)), a.cooldownUntil
	}
	until = a.quota.BlockedUntil()
	if until.IsZero() {
		return "waiting", "out of quota", until
	}
	return "waiting", "out of quota for another " + inWords(until.Sub(now)), until
}

// whyFirst says why the first account of the list is the next one.
func (s *snapshot) whyFirst(c choice, list []choice, model string) string {
	first := s.accounts[c.id]
	able := 0
	for _, o := range list {
		if o.usable && !o.bestEffort {
			able++
		}
	}
	home, pinned := providerForModel(model)
	switch {
	case first.invalid:
		return "no other account can serve, so its key is tried once more"
	case c.chosen:
		return "you chose it to be used first"
	case c.bestEffort && first.stale:
		return "no other account can serve; its own quota could not be read lately"
	case c.bestEffort:
		return "every account that could serve is over the switch threshold, and it comes first"
	case c.rule != "" && !c.fallback:
		if rule := s.ruleNamed(c.rule); rule != nil && rule.Chain[0] == c.id {
			return "it is first in " + exception(c.rule)
		}
		return "it is the first account in " + exception(c.rule) + " that can serve"
	case c.fallback && s.ruleFor(model) != nil:
		return "no account in " + exception(s.ruleFor(model).Model) + " can serve now, so another one helps out"
	case c.fallback && pinned && first.provider != home:
		return "no " + ProviderTitle(home) + " account can serve now, so another provider helps out"
	case c.fallback:
		return "no account of the model's group can serve now"
	case able == 1:
		return "it is the only one that can serve now"
	case s.exactOrder:
		return "it is the first account in your order that can serve"
	}
	for _, id := range c.rivals {
		if soonerReset(first, s.accounts[id]) {
			return "its quota resets first, in " + inWords(time.Until(resetAt(first)))
		}
	}
	return "it comes first in your order"
}

// helpsOut says what a fallback account is for.
func helpsOut(first choice, model string) string {
	if first.rule != "" {
		return "helps out when the accounts of the exception are out"
	}
	if home, pinned := providerForModel(model); pinned {
		return "helps out when no " + ProviderTitle(home) + " account can serve"
	}
	return "helps out when no account of the model's group can serve"
}

// whyNot says which of the user's settings keeps an account away from a model.
func (s *snapshot) whyNot(id, model string) string {
	rule := s.ruleFor(model)
	if rule == nil || rule.UseOthers {
		if all := s.ruleNamed("*"); all != nil {
			rule = all
		}
	}
	if rule != nil && !rule.UseOthers {
		return "not in " + exception(rule.Model)
	}
	if s.groupOf[id] != "" {
		return "its group does not serve this model"
	}
	home, _ := providerForModel(model)
	return "the model id names " + ProviderTitle(home) + ", and other providers may not help out"
}

// mayServe reports whether the user's settings let an account serve a model.
func (s *snapshot) mayServe(id, model string, crossOff bool) bool {
	return slices.ContainsFunc(s.allTiers(model, crossOff), func(t tier) bool { return slices.Contains(t.ids, id) })
}

// exception names a routing rule the way the Routing page does.
func exception(model string) string {
	if model == "*" {
		return "your exception for all models"
	}
	return "your exception for " + model
}

// ProviderTitle is the name of a provider the user knows.
func ProviderTitle(p config.ProviderKind) string {
	switch p {
	case config.ProviderCommandCode:
		return "Command Code"
	case config.ProviderOpenDesign:
		return "Open-Design"
	}
	return "OpenCode Go"
}

// inWords renders a time span for a person: "12 min", "2 h 10 min", "3 days 4 h".
func inWords(d time.Duration) string {
	m := int(d.Round(time.Minute) / time.Minute)
	part := func(n int, unit string) string {
		if n == 0 {
			return ""
		}
		return fmt.Sprintf(" %d %s", n, unit)
	}
	switch {
	case m < 1:
		return "less than a minute"
	case m < 60:
		return fmt.Sprintf("%d min", m)
	case m < 48*60:
		return fmt.Sprintf("%d h", m/60) + part(m%60, "min")
	}
	return fmt.Sprintf("%d days", m/(24*60)) + part(m/60%24, "h")
}
