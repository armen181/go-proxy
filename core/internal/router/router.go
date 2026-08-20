// Package router implements account selection for proxied requests: exact
// model pins, wildcard pins, the global account order, switch-threshold
// eligibility, cooldowns, the manual "preferred account" override, and the
// best-effort / synthesized-429 fallbacks (Section 5.2/5.3 of ARCHITECTURE.md).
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

type snapshot struct {
	threshold float64
	order     []string             // global priority order
	rules     []config.RoutingRule // exact + wildcard pins
	accounts  map[string]account
	preferred string // manual override for un-pinned models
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
// whenever accounts, rules, threshold, cooldowns, or the preferred account
// change (the daemon wires it to registry.SetOnChange).
func (r *Router) Rebuild(reg *accounts.Registry, rules []config.RoutingRule, threshold float64) {
	list := reg.List()
	s := &snapshot{
		threshold: threshold,
		order:     reg.Order(),
		rules:     append([]config.RoutingRule(nil), rules...),
		accounts:  make(map[string]account, len(list)),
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
// override lifted to the front for un-pinned models).
func (r *Router) Candidates(model string) []string {
	s := r.cur.Load()
	if len(s.accounts) == 0 {
		return nil
	}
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
		chain = s.order
	}
	// Filter to accounts that exist, dedupe.
	seen := map[string]bool{}
	var out []string
	if s.preferred != "" && !exactOrWildcardMatch(s.rules, model) {
		// Preferred applies to un-pinned models only.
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
			return PickResult{AccountID: id}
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
			return PickResult{AccountID: id, BestEffort: true}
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
		Preferred: s.preferred,
		Paused:    s.paused,
		Accounts:  len(s.accounts),
		BuiltAt:   s.builtAt,
	}
}

// Snapshot is the admin-facing view of routing state.
type Snapshot struct {
	Threshold float64              `json:"threshold"`
	Order     []string             `json:"order"`
	Rules     []config.RoutingRule `json:"rules"`
	Preferred string               `json:"preferred,omitempty"`
	Paused    bool                 `json:"paused"`
	Accounts  int                  `json:"accountCount"`
	BuiltAt   time.Time            `json:"builtAt"`
}
