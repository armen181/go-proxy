// Package router implements account selection for proxied requests: exact
// model pins, wildcard pins, the global account order, provider groups
// (named pools of accounts acting as a single provider with internal
// failover), switch-threshold eligibility, cooldowns, the manual "preferred
// account" override, and the best-effort / synthesized-429 fallbacks
// (Section 5.2/5.3 of ARCHITECTURE.md).
//
// The router keeps an immutable snapshot of routing state (rebuilt on any
// registry/config mutation) so Pick never takes locks on the request path.
package router

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// ErrNoCandidates is returned by Candidates when no account exists at all.
var ErrNoCandidates = errors.New("no account candidates")

// PickResult describes the outcome of a Pick.
type PickResult struct {
	// AccountID is the chosen account; empty when the pick synthesized an
	// error (all candidates hard-limited).
	AccountID string
	// GroupID is the provider group that owns the chosen account ("" when
	// routing resolved through flat account rules/order — no group).
	GroupID string
	// BestEffort is true when the account was over the switch threshold but
	// no better candidate existed.
	BestEffort bool
	// Error is a synthesized GoUsageLimitError when no account is eligible.
	Error *upstream.Error
}

// account mirrors accounts.Account with everything the picker needs, kept
// immutable inside a snapshot.
type account struct {
	enabled       bool
	invalid       bool
	cooldownUntil time.Time
	quota         quota.Usage
	state         quota.State
}

// group mirrors config.ProviderGroup inside the immutable snapshot.
type group struct {
	enabled  bool
	paused   bool
	accounts []string            // ordered member account ids
	allowed  map[string]bool     // allow-list (normalized model names); nil = unrestricted
	order    []string            // allow-list order preserved (display + stable fallback)
}

type snapshot struct {
	threshold float64
	order     []string             // global priority order
	rules     []config.RoutingRule // exact + wildcard pins
	groups    []config.ProviderGroup
	accounts  map[string]account
	groupOf   map[string]string // account id → owning group id (first group wins)
	ungrouped []string          // accounts not in any group (global order)
	preferred string            // manual override for un-pinned models
	paused    bool
	builtAt   time.Time
}

// Router holds the current routing snapshot.
type Router struct {
	cur atomic.Pointer[snapshot]
	mu  sync.Mutex // guards snapshot construction
}

// New returns a router with an empty snapshot.
func New() *Router {
	r := &Router{}
	r.cur.Store(&snapshot{threshold: config.DefaultSwitchThreshold})
	return r
}

// Rebuild replaces the routing snapshot from the registry and config. Call it
// whenever accounts, rules, groups, threshold, cooldowns, or the preferred
// account change (the daemon wires it to registry.SetOnChange).
func (r *Router) Rebuild(reg *accounts.Registry, rules []config.RoutingRule, threshold float64) {
	r.RebuildFull(reg, rules, threshold, nil)
}

// RebuildFull replaces the routing snapshot including the provider-group
// layer. groups may be nil (flat routing, unchanged behavior).
func (r *Router) RebuildFull(reg *accounts.Registry, rules []config.RoutingRule, threshold float64, groups []config.ProviderGroup) {
	list := reg.List()
	s := &snapshot{
		threshold: threshold,
		order:     reg.Order(),
		rules:     append([]config.RoutingRule(nil), rules...),
		groups:    append([]config.ProviderGroup(nil), groups...),
		accounts:  make(map[string]account, len(list)),
		groupOf:   make(map[string]string, len(list)),
		builtAt:   time.Now(),
	}
	for _, a := range list {
		s.accounts[a.ID] = account{
			enabled:       a.Enabled,
			invalid:       a.Invalid,
			cooldownUntil: a.CooldownUntil,
			quota:         a.Quota,
			state:         a.State,
		}
	}
	// Build the group layer: account → owning group (first group wins).
	for _, g := range s.groups {
		for _, id := range g.Accounts {
			if _, ok := s.accounts[id]; !ok {
				continue
			}
			if _, taken := s.groupOf[id]; !taken {
				s.groupOf[id] = g.ID
			}
		}
	}
	// Ungrouped accounts (not claimed by any group) in global order — the
	// fallback chain when no group permits a model.
	for _, id := range s.order {
		if _, ok := s.accounts[id]; ok {
			if _, grouped := s.groupOf[id]; !grouped {
				s.ungrouped = append(s.ungrouped, id)
			}
		}
	}
	// Preserve the preferred override across rebuilds unless it vanished. The
	// whole load→mutate→Store runs under r.mu so a concurrent SetPreferred/
	// SetPaused cannot race the rebuild (a lost store could silently revert
	// the kill-switch, a preferred account, or a cooldown mark).
	r.mu.Lock()
	prev := r.cur.Load()
	if prev.preferred != "" {
		if _, ok := s.accounts[prev.preferred]; ok {
			s.preferred = prev.preferred
		}
	}
	s.paused = prev.paused
	r.cur.Store(s)
	r.mu.Unlock()
}

// SetPreferred overrides routing for un-pinned models (manual selection).
func (r *Router) SetPreferred(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.cur.Load()
	if id != "" {
		if _, ok := s.accounts[id]; !ok {
			return errors.New("preferred account not found")
		}
		if !s.accounts[id].enabled {
			return errors.New("preferred account is disabled")
		}
	}
	s2 := *s
	s2.preferred = id
	r.cur.Store(&s2)
	return nil
}

// Preferred returns the manual override account id ("" if none).
func (r *Router) Preferred() string { return r.cur.Load().preferred }

// SetPaused enables/disables the kill-switch: when paused, Pick always fails.
func (r *Router) SetPaused(paused bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.cur.Load()
	s2 := *s
	s2.paused = paused
	r.cur.Store(&s2)
}

// Paused reports the kill-switch state.
func (r *Router) Paused() bool { return r.cur.Load().paused }

// Candidates returns the ordered candidate account ids for a model:
// exact pin chain → wildcard "*" chain → global order (with the preferred
// override lifted to the front for un-pinned models). When provider groups
// are configured and no rule pins the model, the group order (config order)
// supplies the chain: every enabled, un-paused group whose allow-list permits
// the model contributes its member accounts in order.
func (r *Router) Candidates(model string) []string {
	s := r.cur.Load()
	if len(s.accounts) == 0 {
		return nil
	}
	// Rule pins (exact + wildcard) take precedence over groups — the
	// account-level chain semantics are unchanged.
	var chain []string
	for _, rule := range s.rules {
		if rule.Model == model {
			chain = rule.Chain
			break
		}
	}
	if chain == nil {
		for _, rule := range s.rules {
			if rule.Model == "*" {
				chain = rule.Chain
				break
			}
		}
	}
	if chain == nil {
		chain = s.groupChain(model)
	}
	// When groups are configured, the group chain is authoritative even when
	// empty (no group permits the model → no candidates); the global order
	// fallback applies only in flat routing (no groups).
	if chain == nil && len(s.groups) == 0 {
		chain = s.order
	}
	// Filter to accounts that exist, dedupe.
	seen := map[string]bool{}
	var out []string
	if s.preferred != "" && !exactOrWildcardMatch(s.rules, model) && len(s.groups) == 0 {
		// Preferred applies to un-pinned models only (and only in flat
		// routing; a group-managed account pool ignores the manual override).
		if _, ok := s.accounts[s.preferred]; ok && !seen[s.preferred] {
			out = append(out, s.preferred)
			seen[s.preferred] = true
		}
	}
	for _, id := range chain {
		if _, ok := s.accounts[id]; ok && !seen[id] {
			out = append(out, id)
			seen[id] = true
		}
	}
	return out
}

// groupChain resolves the ordered account chain contributed by the provider
// groups for a model: every enabled, un-paused group whose allow-list permits
// the model contributes its member accounts (in group order). The ungrouped
// accounts (accounts outside every group, in global order) are appended as a
// SECONDARY fallback chain: a group is the PRIMARY provider for its allowed
// models, and other providers are only used when every member of every
// matching group is at its limit (the picker walks group members first and
// only reaches the fallback when they are all exhausted).
func (s *snapshot) groupChain(model string) []string {
	if len(s.groups) == 0 {
		return nil
	}
	norm := upstream.NormalizeModelName(model)
	var out []string
	for _, g := range s.groups {
		if !g.Enabled || g.Paused {
			continue
		}
		if !s.groupAllows(g, norm) {
			continue
		}
		out = append(out, g.Accounts...)
	}
	if len(out) > 0 {
		// Group members first; ungrouped accounts as the fallback tier.
		return append(out, s.ungrouped...)
	}
	return s.ungrouped
}

// groupAllows reports whether a group's model allow-list permits the model
// (normalized match). An empty allow-list is unrestricted.
func (s *snapshot) groupAllows(g config.ProviderGroup, norm string) bool {
	if len(g.Models) == 0 {
		return true
	}
	for _, m := range g.Models {
		if upstream.NormalizeModelName(m) == norm {
			return true
		}
	}
	return false
}

func exactOrWildcardMatch(rules []config.RoutingRule, model string) bool {
	for _, rule := range rules {
		if rule.Model == model || rule.Model == "*" {
			return true
		}
	}
	return false
}

// Pick resolves the best account for model. If none is eligible it returns a
// best-effort pick (over-threshold but not hard-limited) or a synthesized
// GoUsageLimitError with retry-after = earliest resetsAt across candidates.
func (r *Router) Pick(model string) PickResult {
	s := r.cur.Load()
	if s.paused {
		return PickResult{Error: synthesizedLimit(s, "Routing is paused by the kill-switch.")}
	}
	candidates := r.Candidates(model)
	if len(candidates) == 0 {
		return PickResult{Error: synthesizedLimit(s, "No Go subscription accounts configured.")}
	}
	for _, id := range candidates {
		a, ok := s.accounts[id]
		if !ok {
			continue
		}
		if r.eligible(s, a) {
			return PickResult{AccountID: id, GroupID: s.groupOf[id]}
		}
	}
	// Best effort: enabled, not hard-limited, not invalid, not in cooldown —
	// but over the switch threshold.
	for _, id := range candidates {
		a, ok := s.accounts[id]
		if !ok {
			continue
		}
		if r.softEligible(s, a) {
			return PickResult{AccountID: id, GroupID: s.groupOf[id], BestEffort: true}
		}
	}
	return PickResult{Error: synthesizedLimit(s, "All Go subscription accounts are at their usage limit.")}
}

// eligible is the strict rule: enabled, healthy, every window below the
// switch threshold.
func (r *Router) eligible(s *snapshot, a account) bool {
	if !a.enabled || a.invalid {
		return false
	}
	if !a.cooldownUntil.IsZero() && time.Now().Before(a.cooldownUntil) {
		return false
	}
	if a.quota.HardLimited() {
		return false
	}
	return a.quota.MaxPercent() < s.threshold*100
}

// softEligible relaxes the threshold: the account is merely over-threshold
// but not hard-limited, invalid, or in cooldown.
func (r *Router) softEligible(s *snapshot, a account) bool {
	if !a.enabled || a.invalid {
		return false
	}
	if !a.cooldownUntil.IsZero() && time.Now().Before(a.cooldownUntil) {
		return false
	}
	return !a.quota.HardLimited()
}

// synthesizedLimit builds the 429 error the proxy returns to opencode when no
// account is eligible. retry-after = seconds until the earliest resetsAt
// across candidates (min 60s so clients don't hammer).
func synthesizedLimit(s *snapshot, message string) *upstream.Error {
	earliest := time.Time{}
	for _, a := range s.accounts {
		if er := a.quota.EarliestReset(); !er.IsZero() && (earliest.IsZero() || er.Before(earliest)) {
			earliest = er
		}
	}
	secs := 3600
	if !earliest.IsZero() {
		d := int(time.Until(earliest).Seconds())
		if d < 60 {
			d = 60
		}
		secs = d
	}
	return &upstream.Error{
		StatusCode:     429,
		Type:           "GoUsageLimitError",
		Message:        message,
		LimitName:      "monthly",
		RetryAfterSecs: secs,
	}
}

// HealthyCount returns the number of accounts currently eligible for routing
// (used by healthz and the UI).
func (r *Router) HealthyCount() int {
	s := r.cur.Load()
	n := 0
	for _, a := range s.accounts {
		if r.eligible(s, a) {
			n++
		}
	}
	return n
}

// Snapshot exposes the current immutable snapshot (admin/UI).
func (r *Router) Snapshot() Snapshot {
	s := r.cur.Load()
	return Snapshot{
		Threshold: s.threshold,
		Order:     append([]string(nil), s.order...),
		Rules:     append([]config.RoutingRule(nil), s.rules...),
		Groups:    append([]config.ProviderGroup(nil), s.groups...),
		Preferred: s.preferred,
		Paused:    s.paused,
		Accounts:  len(s.accounts),
		BuiltAt:   s.builtAt,
	}
}

// GroupCount returns the number of configured provider groups.
func (r *Router) GroupCount() int {
	return len(r.cur.Load().groups)
}

// GroupOf returns the provider group id that owns an account ("" when the
// account is not in any group).
func (r *Router) GroupOf(accountID string) string {
	s := r.cur.Load()
	if s == nil {
		return ""
	}
	return s.groupOf[accountID]
}

// Snapshot is the admin-facing view of routing state.
type Snapshot struct {
	Threshold float64              `json:"threshold"`
	Order     []string             `json:"order"`
	Rules     []config.RoutingRule `json:"rules"`
	Groups    []config.ProviderGroup `json:"groups,omitempty"`
	Preferred string               `json:"preferred,omitempty"`
	Paused    bool                 `json:"paused"`
	Accounts  int                  `json:"accountCount"`
	BuiltAt   time.Time            `json:"builtAt"`
}
