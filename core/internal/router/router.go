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
	"fmt"
	"strings"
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
	name          string
	enabled       bool
	invalid       bool
	cooldownUntil time.Time
	quota         quota.Usage
	state         quota.State
	provider      config.ProviderKind
	// quotaAdvisory marks a display-only reading (Open-Design control plane):
	// its percentages are not evidence about the runtime credential, so the
	// threshold/hard-limit rules ignore it.
	quotaAdvisory bool
	// stale is true when the cached quota could not be refreshed for several
	// consecutive polls. A stale account still serves as a last resort but no
	// longer counts as healthy for the switch-threshold decision.
	stale bool
}

// group mirrors config.ProviderGroup inside the immutable snapshot.
type group struct {
	enabled  bool
	paused   bool
	accounts []string        // ordered member account ids
	allowed  map[string]bool // allow-list (normalized model names); nil = unrestricted
	order    []string        // allow-list order preserved (display + stable fallback)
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
	// version is the registry version this snapshot was built from. A
	// rebuild that read an older registry must not replace a newer snapshot.
	version uint64
}

// Router holds the current routing snapshot.
type Router struct {
	cur atomic.Pointer[snapshot]
	mu  sync.Mutex // guards snapshot construction
	// crossOff disables the other-provider fallback tier for provider-pinned
	// models (zero value = fallback on, the default).
	crossOff atomic.Bool
}

// SetCrossProviderFailover turns the other-provider fallback tier for
// provider-pinned models on or off (settings.crossProviderFailover).
func (r *Router) SetCrossProviderFailover(on bool) { r.crossOff.Store(!on) }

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
	// One consistent read: accounts, order and the version they belong to.
	list, order, version := reg.ListWithVersion()
	s := &snapshot{
		threshold: threshold,
		order:     order,
		version:   version,
		rules:     copyRules(rules),
		groups:    append([]config.ProviderGroup(nil), groups...),
		accounts:  make(map[string]account, len(list)),
		groupOf:   make(map[string]string, len(list)),
		builtAt:   time.Now(),
	}
	for _, a := range list {
		s.accounts[a.ID] = account{
			name:          a.Name,
			enabled:       a.Enabled,
			invalid:       a.Invalid,
			cooldownUntil: a.CooldownUntil,
			quota:         a.Quota,
			state:         a.State,
			provider:      a.Provider,
			quotaAdvisory: a.QuotaAdvisory || a.Quota.Advisory,
			stale:         a.Stale,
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
	// the kill-switch, a preferred account, or a cooldown mark). A snapshot
	// built from an older registry version than the current one is dropped:
	// the newer rebuild that followed the mutation already carries it.
	r.mu.Lock()
	prev := r.cur.Load()
	if version < prev.version {
		r.mu.Unlock()
		return
	}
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
	ruled := false
	for _, rule := range s.rules {
		if rule.Model == model {
			chain = rule.Chain
			ruled = true
			break
		}
	}
	if !ruled {
		for _, rule := range s.rules {
			if rule.Model == "*" {
				chain = rule.Chain
				ruled = true
				break
			}
		}
	}
	// A provider-scoped model id restricts routing to the provider it names
	// (AGENTS.md §3: provider-scoped ids decide which upstream account is
	// used). Group allow-lists still order the chain *within* that provider and
	// its remaining accounts form the failover tier. An explicit routing rule
	// outranks the prefix — an operator-pinned chain is deliberate.
	pinned := false
	if !ruled {
		if p, ok := providerForModel(model); ok {
			chain = s.providerChain(p, model)
			// Fallback tier: the same model on every other provider's
			// accounts, so an exhausted provider never stops the work (the
			// proxy maps the model id per provider). Group allow-lists still
			// gate it: with groups configured, only accounts whose group
			// permits the model (plus ungrouped ones) join; else global order.
			if !r.crossOff.Load() {
				tier := s.order
				if len(s.groups) > 0 {
					tier = s.groupChain(model)
				}
				for _, id := range tier {
					if a, ok := s.accounts[id]; ok && a.provider != p {
						chain = append(chain, id)
					}
				}
			}
			pinned = true
		}
	}
	if !ruled && !pinned {
		chain = s.groupChain(model)
	}
	// When groups are configured, the group chain is authoritative even when
	// empty (no group permits the model → no candidates); the global order
	// fallback applies only in flat routing (no groups).
	if !pinned && chain == nil && len(s.groups) == 0 {
		chain = s.order
	}
	// Filter to accounts that exist, dedupe.
	seen := map[string]bool{}
	var out []string
	if s.preferred != "" && !ruled && !pinned && len(s.groups) == 0 {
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

// providerForModel reports which provider a provider-scoped model id pins:
// "commandcode/<slug>" → Command Code, "opencode-go/<id>" → OpenCode,
// "open-design/<id>" → Open-Design. ok is false for bare ids, which route
// through the group/order chain.
func providerForModel(model string) (config.ProviderKind, bool) {
	switch {
	case strings.HasPrefix(model, "commandcode/"):
		return config.ProviderCommandCode, true
	case strings.HasPrefix(model, "opencode-go/"):
		return config.ProviderOpenCode, true
	case strings.HasPrefix(model, "open-design/"):
		return config.ProviderOpenDesign, true
	}
	return "", false
}

// providerChain resolves the candidate chain for a provider-pinned model:
// accounts of that provider ONLY, with the model's matching-group members
// first (the group still expresses preference), then the rest of the
// provider's accounts in global priority order.
func (s *snapshot) providerChain(p config.ProviderKind, model string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(id string) {
		a, ok := s.accounts[id]
		if !ok || seen[id] || a.provider != p {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	for _, id := range s.groupChain(model) {
		add(id)
	}
	for _, id := range s.order {
		add(id)
	}
	return out
}

// Pick resolves the best account for model. If none is eligible it returns a
// best-effort pick (over-threshold but not hard-limited) or a synthesized
// GoUsageLimitError with retry-after = earliest resetsAt across candidates.
func (r *Router) Pick(model string) PickResult {
	s := r.cur.Load()
	if s.paused {
		return PickResult{Error: synthesizedLimit(s, nil, "Routing is paused by the kill-switch.")}
	}
	candidates := r.Candidates(model)
	if len(candidates) == 0 {
		return PickResult{Error: synthesizedLimit(s, nil,
			fmt.Sprintf("No account can serve model %q: no enabled account of its provider matches.", model))}
	}
	// Every id comes from Candidates(), which already filtered to accounts in
	// this same immutable snapshot, so the lookups cannot miss. A pinned model
	// is picked in tiers: the pinned provider's accounts (strict, then best
	// effort) before the other-provider fallback tier, so the fallback only
	// serves when the pinned provider cannot serve at all.
	tiers := [][]string{candidates}
	if p, ok := providerForModel(model); ok {
		var home, other []string
		for _, id := range candidates {
			if s.accounts[id].provider == p {
				home = append(home, id)
			} else {
				other = append(other, id)
			}
		}
		tiers = [][]string{home, other}
	}
	for _, tier := range tiers {
		for _, id := range tier {
			if r.eligible(s, s.accounts[id]) {
				return PickResult{AccountID: id, GroupID: s.groupOf[id]}
			}
		}
		// Best effort: enabled, not hard-limited, not invalid, not in
		// cooldown — but over the switch threshold.
		for _, id := range tier {
			if r.softEligible(s, s.accounts[id]) {
				return PickResult{AccountID: id, GroupID: s.groupOf[id], BestEffort: true}
			}
		}
	}
	return PickResult{Error: exhaustedError(s, model, candidates)}
}

// eligible is the strict rule: enabled, healthy, fresh data, every window below
// the switch threshold.
func (r *Router) eligible(s *snapshot, a account) bool {
	if !a.enabled || a.invalid || a.stale {
		return false
	}
	if !a.cooldownUntil.IsZero() && time.Now().Before(a.cooldownUntil) {
		return false
	}
	if a.quotaAdvisory {
		// A control-plane reading is display-only; it cannot exclude the
		// runtime credential from routing.
		return true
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
	if a.quotaAdvisory {
		return true
	}
	return !a.quota.HardLimited()
}

// ExhaustedError builds the single error a client sees when every candidate
// account for model is benched or out of quota: it names the account that
// comes back first and when, and never carries upstream wording (such as
// "insufficient_balance"). Status 429 + GoUsageLimitError keep existing
// clients parsing it as a usage limit.
func (r *Router) ExhaustedError(model string, candidates []string) *upstream.Error {
	return exhaustedError(r.cur.Load(), model, candidates)
}

func exhaustedError(s *snapshot, model string, candidates []string) *upstream.Error {
	now := time.Now()
	var next time.Time
	var nextName string
	consider := func(t time.Time, name string) {
		if t.After(now) && (next.IsZero() || t.Before(next)) {
			next, nextName = t, name
		}
	}
	for _, id := range candidates {
		a, ok := s.accounts[id]
		if !ok || !a.enabled || a.invalid {
			continue // never comes back on its own
		}
		consider(a.cooldownUntil, a.name)
		if !a.quotaAdvisory && a.quota.HardLimited() {
			consider(a.quota.EarliestReset(), a.name)
		}
	}
	msg := fmt.Sprintf("All accounts for %q are out of quota or rate-limited.", model)
	secs := 3600
	if !next.IsZero() {
		d := next.Sub(now)
		msg += fmt.Sprintf(" Next available: %s at %s (in %s).", nextName, next.UTC().Format("2006-01-02 15:04 UTC"), humanDuration(d))
		// The real wait (rounded up), not an inflated floor: a 2s upstream
		// Retry-After must not become a minute of local 429s.
		secs = int((d + time.Second - 1) / time.Second)
		if secs < 1 {
			secs = 1
		}
	}
	return &upstream.Error{
		StatusCode:     429,
		Type:           "GoUsageLimitError",
		Message:        msg,
		LimitName:      "monthly",
		RetryAfterSecs: secs,
	}
}

// humanDuration renders d rounded to the minute without the trailing "0s"
// ("1m", "95h59m"); under a minute is "<1m".
func humanDuration(d time.Duration) string {
	d = d.Round(time.Minute)
	if d < time.Minute {
		return "<1m"
	}
	return strings.TrimSuffix(d.String(), "0s")
}

// synthesizedLimit builds the 429 error the proxy returns to opencode when no
// account is eligible. retry-after = seconds until the earliest resetsAt across
// the model's candidates (min 60s so clients don't hammer); it is scoped to the
// candidates because an unrelated account's reset would otherwise advertise a
// wait that has nothing to do with the model being requested.
func synthesizedLimit(s *snapshot, candidates []string, message string) *upstream.Error {
	earliest := time.Time{}
	for _, id := range candidates {
		acct := s.accounts[id]
		if acct.quotaAdvisory {
			// A display-only reading cannot advertise a recovery time.
			continue
		}
		if er := acct.quota.EarliestReset(); !er.IsZero() &&
			(earliest.IsZero() || er.Before(earliest)) {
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
	Threshold float64                `json:"threshold"`
	Order     []string               `json:"order"`
	Rules     []config.RoutingRule   `json:"rules"`
	Groups    []config.ProviderGroup `json:"groups,omitempty"`
	Preferred string                 `json:"preferred,omitempty"`
	Paused    bool                   `json:"paused"`
	Accounts  int                    `json:"accountCount"`
	BuiltAt   time.Time              `json:"builtAt"`
}

// copyRules deep-copies routing rules so a snapshot never shares chain slices
// with the caller's config (a later in-place edit must not reach routing).
func copyRules(rules []config.RoutingRule) []config.RoutingRule {
	out := make([]config.RoutingRule, len(rules))
	for i, r := range rules {
		out[i] = r
		out[i].Chain = append([]string(nil), r.Chain...)
	}
	return out
}
