// Package accounts implements the in-memory account registry: concurrency-safe
// CRUD over enabled/disabled OpenCode Go subscription keys, per-account quota
// and health state, cooldowns, and validation probes against the upstream
// usage endpoint. Keys live in memory only and are never logged.
package accounts

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// Account is one managed subscription.
type Account struct {
	ID         string                   `json:"id"`
	Name       string                   `json:"name"`
	Key        string                   `json:"-"` // never serialized; in-memory only
	ControlKey string                   `json:"-"` // Open-Design control plane (vela_ctrl_…)
	Enabled    bool                     `json:"enabled"`
	Provider   config.ProviderKind      `json:"provider,omitempty"`
	VPN        *config.AccountVPNConfig `json:"vpn,omitempty"`
	State      quota.State              `json:"state"`
	Quota      quota.Usage              `json:"quota"`
	// QuotaAdvisory records that Quota was read with the control-plane key
	// (Open-Design). It counts for the threshold and the full-limit check, but
	// such a poll never lifts a bench the provider caused (see ApplyUsage).
	QuotaAdvisory bool `json:"quotaAdvisory,omitempty"`
	// CooldownUntil and InvalidRetryAt are wall clock times (Round(0)): Go's own
	// clock stands still while the computer sleeps, and a bench would last
	// longer by that time.
	CooldownUntil time.Time        `json:"cooldownUntil"`
	CooldownLimit quota.WindowName `json:"cooldownLimit"`
	Invalid       bool             `json:"invalid"`
	InvalidMsg    string           `json:"invalidMsg"`
	// InvalidRetryAt is when an account whose key was refused may be asked
	// again, as a last resort: the provider's sign-in may just have been down.
	InvalidRetryAt time.Time `json:"-"`
	invalidTries   int
	LastChecked    time.Time `json:"lastChecked"`
	UpdatedAt      time.Time `json:"updatedAt"`
	// CooldownManual records that the current cooldown was imposed by an
	// operator (PATCH /api/accounts/{id}) rather than derived from an upstream
	// 429. Manual cooldowns are never retired automatically by a healthy poll —
	// only an explicit clear (or expiry) lifts them.
	CooldownManual bool `json:"cooldownManual,omitempty"`
	// CooldownReason says why the account is benched ("quota exhausted",
	// "rate limited", "manual"); empty when not benched or unknown. Shown in
	// the UI next to CooldownUntil and persisted in state.json.
	CooldownReason string `json:"cooldownReason,omitempty"`
	// PollFailures counts consecutive usage-poll failures. At
	// maxPollFailures the cached quota is flagged Stale: the account is still
	// usable as a last resort, but it no longer counts as healthy for the
	// switch-threshold decision, so a broken usage endpoint cannot keep an
	// account routing on a percent that may be hours old.
	PollFailures int  `json:"pollFailures,omitempty"`
	Stale        bool `json:"stale,omitempty"`
	// NoApiAccess is true when the Command Code gateway remembered this
	// account's credential as plan-gated (a Go-plan key with no Provider API
	// access, per the /provider/v1 entitlement probe). Only set for
	// commandcode accounts; consulted on /api/state and by the proxy so such
	// accounts are surfaced as "no API access" instead of failing at
	// generation time. It is informational — the account is not marked
	// invalid (that flag means the key was rejected outright).
	NoApiAccess bool `json:"noApiAccess,omitempty"`
}

// IsHealthy reports whether the account is currently eligible for routing:
// enabled, not invalid, not in cooldown.
func (a *Account) IsHealthy() bool {
	if !a.Enabled || a.Invalid {
		return false
	}
	if !a.CooldownUntil.IsZero() && time.Now().Before(a.CooldownUntil) {
		return false
	}
	return true
}

// RefusedKeyWait is how long an account rests after its key was refused; each
// further refusal doubles it, up to an hour.
var RefusedKeyWait = 5 * time.Minute

// KeyRefused reports whether the provider refused the account's key so lately
// that asking again makes no sense.
func (a *Account) KeyRefused(now time.Time) bool { return a.Invalid && now.Before(a.InvalidRetryAt) }

// MaskKey renders a key as `sk_…abcd` for display.
func MaskKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 7 {
		return strings.Repeat("•", len(key))
	}
	return key[:3] + "…" + key[len(key)-4:]
}

// ProbeResult is the outcome of validating a key against the upstream usage
// endpoint.
type ProbeResult struct {
	Workspace string
	Usage     quota.Usage
}

// ErrNotFound is returned when an account id is unknown.
var ErrNotFound = errors.New("account not found")

// Registry is the concurrency-safe account store.
type Registry struct {
	mu         sync.RWMutex
	accounts   map[string]*Account
	order      []string
	client     *upstream.Client
	command    *upstream.CommandClient
	openDesign *upstream.OpenDesignClient
	threshold  float64
	onChange   func()
	// version increments on every write-locked section, so a reader that
	// took a consistent copy with ListWithVersion can tell a newer state
	// from an older one (see router.RebuildFull).
	version uint64
}

// lockW takes the write lock and bumps the version. Every mutation goes
// through it, so a version read under RLock always matches the state it
// was read with.
func (r *Registry) lockW() {
	r.mu.Lock()
	r.version++
}

// clients returns the upstream clients under the read lock; SetClients and
// SetOpenDesignClient may swap them at any time.
func (r *Registry) clients() (*upstream.Client, *upstream.CommandClient, *upstream.OpenDesignClient) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.client, r.command, r.openDesign
}

// ListWithVersion returns the accounts and priority order together with the
// registry version they were read at. The version increases on every
// mutation.
func (r *Registry) ListWithVersion() (accts []Account, order []string, version uint64) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	accts = make([]Account, 0, len(r.order))
	for _, id := range r.order {
		if a := r.accounts[id]; a != nil {
			accts = append(accts, *cloneAccount(a))
		}
	}
	return accts, append([]string(nil), r.order...), r.version
}

// NewRegistry builds an empty registry bound to the upstream clients (used
// for key validation probes and quota polling). commandClient may be nil
// when the Command Code provider is not configured; commandcode accounts
// then fail probes with a clear error.
func NewRegistry(client *upstream.Client, commandClient *upstream.CommandClient) *Registry {
	return &Registry{
		accounts:  map[string]*Account{},
		client:    client,
		command:   commandClient,
		threshold: config.DefaultSwitchThreshold,
	}
}

// SetClients swaps the upstream clients (used when per-provider VPN dialers rebuild).
func (r *Registry) SetClients(client *upstream.Client, commandClient *upstream.CommandClient) {
	r.lockW()
	r.client = client
	r.command = commandClient
	r.mu.Unlock()
}

// SetOpenDesignClient wires the Open-Design client (key validation + catalog
// probes). It is a separate setter so existing NewRegistry callers stay
// source-compatible.
func (r *Registry) SetOpenDesignClient(client *upstream.OpenDesignClient) {
	r.lockW()
	r.openDesign = client
	r.mu.Unlock()
}

// SetOnChange registers a callback fired after any mutation (used by the
// daemon to rebuild the router's immutable snapshot).
func (r *Registry) SetOnChange(fn func()) {
	r.lockW()
	r.onChange = fn
	r.mu.Unlock()
}

func (r *Registry) notify() {
	r.mu.RLock()
	fn := r.onChange
	r.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

// benchFullReason is the bench reason of an account whose own reading shows a
// full window.
const benchFullReason = "quota full"

// benchWhenFull benches an account whose reading shows a full window until
// that window resets (BlockedUntil), so the dashboard says "benched", the
// router skips it and a waiting request knows when it is back. A longer bench
// and one the operator set stay as they are. The caller holds the lock.
func benchWhenFull(a *Account, u quota.Usage) {
	if a.CooldownManual || !u.HardLimited() {
		return
	}
	if t := u.BlockedUntil(); t.After(time.Now()) && t.After(a.CooldownUntil) {
		a.CooldownUntil = t
		a.CooldownReason = benchFullReason
		a.CooldownLimit = ""
	}
}

// SetThreshold updates the state-classification threshold.
func (r *Registry) SetThreshold(t float64) {
	r.lockW()
	r.threshold = t
	for _, a := range r.accounts {
		if a.Invalid || a.Quota.Unsupported {
			continue
		}
		if a.Quota.HardLimited() {
			a.State = quota.StateRateLimited
		} else {
			a.State = quota.Classify(a.Quota, r.threshold)
		}
	}
	r.mu.Unlock()
	r.notify()
}

// ApplyConfig replaces registry contents from a config (used at startup).
func (r *Registry) ApplyConfig(cfg *config.Config) {
	r.lockW()
	r.accounts = make(map[string]*Account, len(cfg.Accounts))
	r.order = r.order[:0]
	for _, ac := range cfg.Accounts {
		provider := ac.Provider
		if provider == "" {
			provider = config.ProviderOpenCode
		}
		var vpnCopy *config.AccountVPNConfig
		if ac.VPN != nil {
			nv := *ac.VPN
			vpnCopy = &nv
		}
		r.accounts[ac.ID] = &Account{
			ID:         ac.ID,
			Name:       ac.Name,
			Key:        ac.Key,
			ControlKey: ac.ControlKey,
			Enabled:    ac.Enabled,
			Provider:   provider,
			VPN:        vpnCopy,
			State:      quota.StateUnknown,
		}
		r.order = append(r.order, ac.ID)
	}
	r.threshold = cfg.Settings.SwitchThreshold
	r.mu.Unlock()
	r.notify()
}

// ConfigAccounts renders the registry as config.Account entries (for saving).
func (r *Registry) ConfigAccounts() []config.Account {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]config.Account, 0, len(r.order))
	for _, id := range r.order {
		a := r.accounts[id]
		if a == nil {
			continue
		}
		var vpnCopy *config.AccountVPNConfig
		if a.VPN != nil {
			nv := *a.VPN
			vpnCopy = &nv
		}
		out = append(out, config.Account{ID: a.ID, Name: a.Name, Key: a.Key, ControlKey: a.ControlKey, Enabled: a.Enabled, Provider: a.Provider, VPN: vpnCopy})
	}
	return out
}

// Add validates the key against the account's provider usage endpoint and
// creates the account. It returns the created account. (Use AddWithControl to
// supply the Open-Design control-plane credential.)
func (r *Registry) Add(ctx context.Context, name, key string, enabled bool, provider config.ProviderKind) (*Account, error) {
	return r.AddWithControl(ctx, name, key, "", enabled, provider)
}

// AddWithControl is Add plus the optional Open-Design control-plane key. The
// control key is stored but never validated against the model plane; a missing
// or broken control key only makes usage unsupported.
func (r *Registry) AddWithControl(ctx context.Context, name, key, controlKey string, enabled bool, provider config.ProviderKind) (*Account, error) {
	if strings.TrimSpace(key) == "" {
		return nil, errors.New("key is required")
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("name is required")
	}
	if provider == "" {
		provider = config.ProviderOpenCode
	}
	if !provider.Valid() {
		return nil, fmt.Errorf("invalid provider %q", provider)
	}
	if controlKey != "" && provider != config.ProviderOpenDesign {
		return nil, fmt.Errorf("control key is only supported for open-design accounts")
	}
	probe, err := r.Probe(ctx, key, provider)
	if err != nil {
		return nil, fmt.Errorf("key validation failed: %w", err)
	}
	r.mu.RLock()
	threshold := r.threshold
	r.mu.RUnlock()
	id := newID()
	acct := &Account{
		ID:          id,
		Name:        name,
		Key:         key,
		ControlKey:  strings.TrimSpace(controlKey),
		Enabled:     enabled,
		Provider:    provider,
		State:       quota.Classify(probe.Usage, threshold),
		Quota:       probe.Usage,
		LastChecked: time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}
	if provider == config.ProviderCommandCode {
		r.probeEntitlement(ctx, acct)
	}
	r.lockW()
	r.accounts[id] = acct
	r.order = append(r.order, id)
	r.mu.Unlock()
	r.notify()
	return cloneAccount(acct), nil
}

// probeEntitlement runs the Command Code entitlement probe for a key and
// applies the remembered decision to the account's NoApiAccess flag. It is
// best-effort: a probe failure leaves the flag as-is and never blocks the
// caller (the proxy re-probes on the first /alpha/generate 403).
func (r *Registry) probeEntitlement(ctx context.Context, acct *Account) {
	if r.command == nil {
		return
	}
	entitled, known := r.command.CheckEntitlement(ctx, acct.Key)
	if !known {
		return
	}
	acct.NoApiAccess = !entitled
}

// AddKnown inserts an account without probing (startup path; quota is filled
// by the poller).
func (r *Registry) AddKnown(name, key string, enabled bool, provider config.ProviderKind) *Account {
	if provider == "" {
		provider = config.ProviderOpenCode
	}
	id := newID()
	acct := &Account{ID: id, Name: name, Key: key, Enabled: enabled, Provider: provider, State: quota.StateUnknown}
	r.lockW()
	r.accounts[id] = acct
	r.order = append(r.order, id)
	r.mu.Unlock()
	r.notify()
	return cloneAccount(acct)
}

// Update patches an account. Empty fields are ignored; use pointers to
// distinguish "not provided".
type UpdatePatch struct {
	Name          *string
	Key           *string
	ControlKey    *string
	Enabled       *bool
	Provider      *config.ProviderKind
	VPN           **config.AccountVPNConfig
	Cooldown      *time.Time
	ClearCooldown bool
}

// Update applies a patch to the named account.
func (r *Registry) Update(id string, patch UpdatePatch) (*Account, error) {
	r.lockW()
	a, ok := r.accounts[id]
	if !ok {
		r.mu.Unlock()
		return nil, ErrNotFound
	}
	if patch.Name != nil {
		a.Name = *patch.Name
	}
	if patch.Key != nil {
		a.Key = *patch.Key
	}
	if patch.ControlKey != nil {
		a.ControlKey = strings.TrimSpace(*patch.ControlKey)
	}
	if patch.Enabled != nil {
		a.Enabled = *patch.Enabled
	}
	if patch.Provider != nil && *patch.Provider != "" {
		if !patch.Provider.Valid() {
			r.mu.Unlock()
			return nil, fmt.Errorf("invalid provider %q", *patch.Provider)
		}
		a.Provider = *patch.Provider
		if a.Provider != config.ProviderOpenDesign {
			a.ControlKey = ""
		}
	}
	if patch.VPN != nil {
		if *patch.VPN == nil {
			a.VPN = nil
		} else {
			nv := **patch.VPN
			a.VPN = &nv
		}
	}
	if patch.ClearCooldown {
		// Release the quota window the bench marked too, so a topped-up
		// account is routable at once (the next poll reports real figures).
		if a.CooldownLimit != "" {
			a.Quota = a.Quota.ClearWindowRateLimited(a.CooldownLimit)
		}
		a.CooldownUntil = time.Time{}
		a.CooldownLimit = ""
		a.CooldownManual = false
		a.CooldownReason = ""
		if !a.Invalid {
			if a.Quota.Unsupported {
				a.State = quota.StateOK
			} else {
				a.State = quota.Classify(a.Quota, r.threshold)
			}
		}
	}
	if patch.Cooldown != nil {
		a.CooldownUntil = patch.Cooldown.Round(0)
		// An operator cooldown outlives a healthy poll (see ApplyUsage).
		a.CooldownManual = true
		a.CooldownReason = "manual"
	}
	a.UpdatedAt = time.Now().UTC()
	out := cloneAccount(a)
	r.mu.Unlock()
	r.notify()
	return out, nil
}

// Delete removes an account.
func (r *Registry) Delete(id string) error {
	r.lockW()
	defer r.mu.Unlock()
	if _, ok := r.accounts[id]; !ok {
		return ErrNotFound
	}
	delete(r.accounts, id)
	for i, x := range r.order {
		if x == id {
			r.order = append(r.order[:i], r.order[i+1:]...)
			break
		}
	}
	return nil
}

// Get returns a copy of the account.
func (r *Registry) Get(id string) (Account, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.accounts[id]
	if !ok {
		return Account{}, false
	}
	return *cloneAccount(a), true
}

// List returns a snapshot of all accounts in priority order.
func (r *Registry) List() []Account {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Account, 0, len(r.order))
	for _, id := range r.order {
		if a := r.accounts[id]; a != nil {
			out = append(out, *cloneAccount(a))
		}
	}
	return out
}

// Order returns the current priority order.
func (r *Registry) Order() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.order...)
}

// SetOrder reorders the priority list (must contain exactly the same ids).
func (r *Registry) SetOrder(ids []string) error {
	r.lockW()
	defer r.mu.Unlock()
	if len(ids) != len(r.order) {
		return errors.New("order must contain exactly the existing accounts")
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] || r.accounts[id] == nil {
			return errors.New("order contains unknown or duplicate account ids")
		}
		seen[id] = true
	}
	r.order = append(r.order[:0], ids...)
	return nil
}

// Probe validates a key against the account's provider usage endpoint and
// returns the usage snapshot.
func (r *Registry) Probe(ctx context.Context, key string, provider config.ProviderKind) (ProbeResult, error) {
	client, command, openDesign := r.clients()
	if provider == "" {
		provider = config.ProviderOpenCode
	}
	if provider == config.ProviderCommandCode {
		if command == nil {
			return ProbeResult{}, errors.New("commandcode provider not configured (no command client)")
		}
		u, err := command.Usage(ctx, key)
		if err != nil {
			var ue *upstream.Error
			if errors.As(err, &ue) && ue.IsAuthError() {
				return ProbeResult{}, fmt.Errorf("invalid key (commandcode auth error): %s", ue.Message)
			}
			return ProbeResult{}, err
		}
		return ProbeResult{Usage: u}, nil
	}
	if provider == config.ProviderOpenDesign {
		if openDesign == nil {
			return ProbeResult{}, errors.New("open-design provider not configured (no open-design client)")
		}
		// The link API has no usage endpoint: validity is checked with a
		// forced catalog fetch and the reported usage carries no windows.
		if err := openDesign.Validate(ctx, key); err != nil {
			var ue *upstream.Error
			if errors.As(err, &ue) && ue.IsAuthError() {
				return ProbeResult{}, fmt.Errorf("invalid key (open-design auth error): %s", ue.Message)
			}
			return ProbeResult{}, err
		}
		return ProbeResult{Usage: quota.Usage{}}, nil
	}
	u, err := client.Usage(ctx, key)
	if err != nil {
		var ue *upstream.Error
		if errors.As(err, &ue) && ue.IsAuthError() {
			return ProbeResult{}, fmt.Errorf("invalid key (upstream auth error): %s", ue.Message)
		}
		return ProbeResult{}, err
	}
	return ProbeResult{Usage: u}, nil
}

// Test runs a live probe for an existing account (usage + catalog fetch).
// The account fields it needs are copied under the read lock, so the probe
// never reads a struct that Update may be rewriting; the account is looked up
// again under the write lock before any state is stored.
func (r *Registry) Test(ctx context.Context, id string) (ProbeResult, error) {
	r.mu.RLock()
	a, ok := r.accounts[id]
	if !ok {
		r.mu.RUnlock()
		return ProbeResult{}, ErrNotFound
	}
	key, provider, name, controlKey, enabled := a.Key, a.Provider, a.Name, a.ControlKey, a.Enabled
	r.mu.RUnlock()
	client, command, openDesign := r.clients()
	pr, err := r.Probe(ctx, key, provider)
	if err != nil {
		return pr, err
	}
	// Catalog fetch verifies the network path to the provider.
	switch provider {
	case config.ProviderCommandCode:
		if command == nil {
			return pr, fmt.Errorf("commandcode provider not configured")
		}
		if err := command.Ping(ctx, key); err != nil {
			return pr, fmt.Errorf("test request failed: %w", err)
		}
		// Also refresh the entitlement (plan) memory so the account view
		// reflects the current plan, and apply the decision to the account.
		entitled, known := command.CheckEntitlement(ctx, key)
		if known {
			r.lockW()
			if acct, ok := r.accounts[id]; ok {
				acct.NoApiAccess = !entitled
				acct.UpdatedAt = time.Now().UTC()
			}
			r.mu.Unlock()
		}
	case config.ProviderOpenDesign:
		if openDesign == nil {
			return pr, fmt.Errorf("open-design provider not configured")
		}
		if _, err := openDesign.ModelsForce(ctx, key); err != nil {
			return pr, fmt.Errorf("catalog probe failed: %w", err)
		}
		// The Coding Plan allowance lives on the control plane; read it with
		// the account's control key (advisory, display-only). Missing key →
		// unsupported with no request.
		u, uerr := openDesign.UsageFor(ctx, quota.AccountRef{ID: id, Name: name, Key: key, ControlKey: controlKey, Enabled: enabled, Provider: provider})
		if uerr != nil {
			return pr, fmt.Errorf("control-plane usage probe failed: %w", uerr)
		}
		pr.Usage = u
	default:
		if _, err := client.ModelsForce(ctx); err != nil {
			return pr, fmt.Errorf("catalog fetch failed: %w", err)
		}
	}
	r.lockW()
	a, ok = r.accounts[id]
	if !ok {
		r.mu.Unlock()
		return pr, ErrNotFound
	}
	a.LastChecked = time.Now().UTC()
	a.UpdatedAt = time.Now().UTC()
	wasInvalid := a.Invalid
	if a.Key == key {
		a.keyWorks(r.threshold) // every step above used it
	}
	changed := wasInvalid != a.Invalid || a.Quota != pr.Usage || a.QuotaAdvisory != (pr.Usage.Advisory || pr.Usage.Unsupported)
	if changed {
		prev := a.State
		a.Quota = pr.Usage
		a.QuotaAdvisory = pr.Usage.Advisory || pr.Usage.Unsupported
		// An unreadable allowance (no control key) never classifies the account.
		if !pr.Usage.Unsupported {
			a.State = quota.Classify(pr.Usage, r.threshold)
			if pr.Usage.HardLimited() {
				a.State = quota.StateRateLimited
			}
			benchWhenFull(a, pr.Usage)
		}
		r.mu.Unlock()
		if prev != a.State {
			r.notify()
		}
		return pr, nil
	}
	r.mu.Unlock()
	return pr, nil
}

// MarkCooldown puts an account into cooldown until the given time (a window
// hit its limit).
func (r *Registry) MarkCooldown(id string, until time.Time, limit quota.WindowName) {
	r.MarkBenched(id, until, limit, "")
}

// MarkBenched takes an account out of routing until the given time because
// the upstream said it is out of quota/balance or rate-limited; reason is
// shown in the UI ("quota exhausted", "rate limited"). limit names the quota
// window to mark rate-limited ("" marks none). The bench is upstream-derived:
// an authoritative healthy poll may lift it early (ApplyUsage); advisory
// Open-Design readings never do.
func (r *Registry) MarkBenched(id string, until time.Time, limit quota.WindowName, reason string) {
	r.lockW()
	a, ok := r.accounts[id]
	if ok {
		// Two requests may bench an account at once: the later end counts. The
		// user's own pause ends when the user said.
		running := time.Now().Before(a.CooldownUntil)
		if !running || (!a.CooldownManual && until.After(a.CooldownUntil)) {
			a.CooldownUntil = until.Round(0) // wall clock: see CooldownUntil
			a.CooldownReason = reason
			a.CooldownLimit = limit
			// Upstream-derived: a later healthy poll retires it (ApplyUsage).
			a.CooldownManual = false
		}
		// Only an authoritative quota wall (a named window) changes the
		// account's state. An Open-Design bench or a short rate limit is
		// carried by CooldownUntil alone: a rate-limited state would outlive
		// it (advisory polls never reclassify) and makes the VPN managers
		// treat the account as inactive.
		if limit != "" {
			a.State = quota.StateRateLimited
			a.Quota = a.Quota.MarkWindowRateLimited(limit, until)
		}
		a.UpdatedAt = time.Now().UTC()
	}
	r.mu.Unlock()
	if ok {
		r.notify()
	}
}

// MarkInvalid flags an account as auth-invalid (401 seen during routing).
func (r *Registry) MarkInvalid(id, msg string) {
	r.lockW()
	a, ok := r.accounts[id]
	if ok {
		a.Invalid = true
		a.InvalidMsg = msg
		a.InvalidRetryAt = time.Now().Round(0).Add(min(RefusedKeyWait<<min(a.invalidTries, 10), time.Hour))
		a.invalidTries++
		a.State = quota.StateRateLimited // excluded from routing
		a.UpdatedAt = time.Now().UTC()
	}
	r.mu.Unlock()
	if ok {
		r.notify()
	}
}

// keyWorks ends the refused state: something was read or answered with the
// account's key. The caller holds the lock.
func (a *Account) keyWorks(threshold float64) {
	a.invalidTries = 0
	if !a.Invalid {
		return
	}
	a.Invalid, a.InvalidMsg, a.InvalidRetryAt = false, "", time.Time{}
	if a.Quota.Unsupported {
		a.State = quota.StateOK
	} else if !a.Quota.HardLimited() {
		a.State = quota.Classify(a.Quota, threshold)
	}
	a.UpdatedAt = time.Now().UTC()
}

// ClearInvalid clears the invalid flag: the account has a new key, or the
// provider answered a request with it.
func (r *Registry) ClearInvalid(id string) {
	r.lockW()
	a, ok := r.accounts[id]
	if ok {
		a.keyWorks(r.threshold)
	}
	r.mu.Unlock()
	if ok {
		r.notify()
	}
}

// MarkNoApiAccess flags a commandcode account as plan-gated (the gateway
// answered 403 upgrade_required). The account is NOT marked invalid — the key
// is genuine, just not entitled to the Provider API — so routing/state
// machinery is untouched; the flag only informs the UI ("no API access").
func (r *Registry) MarkNoApiAccess(id string) {
	r.lockW()
	a, ok := r.accounts[id]
	if ok {
		a.NoApiAccess = true
		a.UpdatedAt = time.Now().UTC()
	}
	r.mu.Unlock()
	if ok {
		r.notify()
	}
}

// --- PollerSource implementation ---

// PollerAccounts implements quota.PollerSource.
func (r *Registry) PollerAccounts() []quota.AccountRef {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]quota.AccountRef, 0, len(r.order))
	for _, id := range r.order {
		if a := r.accounts[id]; a != nil {
			out = append(out, quota.AccountRef{ID: a.ID, Name: a.Name, Key: a.Key, ControlKey: a.ControlKey, Enabled: a.Enabled, Provider: a.Provider})
		}
	}
	return out
}

// ApplyUsage implements quota.PollerSource: stores usage, recomputes state,
// returns (prev, next).
func (r *Registry) ApplyUsage(id string, u quota.Usage) (quota.State, quota.State) {
	r.lockW()
	a, ok := r.accounts[id]
	if !ok {
		r.mu.Unlock()
		return quota.StateUnknown, quota.StateUnknown
	}
	prev := a.State
	a.Quota = u
	a.QuotaAdvisory = u.Advisory
	a.LastChecked = time.Now().UTC()
	a.UpdatedAt = time.Now().UTC()
	// A successful poll ends the failure streak and clears the stale flag.
	a.PollFailures = 0
	a.Stale = false
	// An Open-Design plan reading is made with another key; KeyWorks says that
	// the account's own was tried, too.
	if u.KeyWorks || !u.Advisory && !u.Unsupported {
		a.keyWorks(r.threshold)
	}
	// Every reading classifies the account, an Open-Design control-plane one
	// too (signed in for the same plan); only an unreadable allowance does not.
	if !u.Unsupported {
		if !a.Invalid {
			a.State = quota.Classify(u, r.threshold)
		}
		// A rate-limited status resets cooldown? No: cooldown is separate; the
		// state reflects the fresh usage (status rate-limited → StateRateLimited).
		if u.HardLimited() {
			a.State = quota.StateRateLimited
		}
		// The usage API is the source of truth for the windows, so a poll that
		// proves the account healthy retires a cooldown imposed by an earlier 429.
		// Without this, one GoUsageLimitError benched the account for the whole
		// retry-after — up to the monthly reset, days away — even after every
		// window had recovered and the account was serving traffic again. Only a
		// fully-healthy classification clears it; a poll that still shows a hot
		// window leaves the cooldown in place. Operator-imposed cooldowns are left
		// alone (CooldownManual).
		// A usage poll says nothing about per-minute rate limits, so a "rate
		// limited" bench is left to expire on its own.
		// A control-plane reading never does: the provider's own refusal stands
		// until the bench ends (otherwise an account the plane still shows
		// below 100 % would be asked again after every poll).
		if a.State == quota.StateOK && !u.Advisory && !a.CooldownUntil.IsZero() && !a.CooldownManual && a.CooldownReason != "rate limited" {
			a.CooldownUntil = time.Time{}
			a.CooldownReason = ""
			a.CooldownLimit = ""
		}
		// A bench that came from a reading ends with a reading: the window was
		// reset early, or the plan was changed.
		if a.CooldownReason == benchFullReason && !a.CooldownManual && !u.HardLimited() {
			a.CooldownUntil, a.CooldownReason, a.CooldownLimit = time.Time{}, "", ""
		}
		benchWhenFull(a, u)
	}
	next := a.State
	r.mu.Unlock()
	// Rebuild the routing snapshot on EVERY successful poll, not only on state
	// transitions: the router compares each account's percent against the
	// switch threshold, so a snapshot that only follows transitions keeps
	// routing on a percent that can be a whole poll interval out of date.
	r.notify()
	return prev, next
}

// maxPollFailures is how many consecutive usage-poll failures an account may
// accumulate before its cached quota is treated as stale.
const maxPollFailures = 3

// ApplyPollFailure implements quota.PollerSource. It counts consecutive
// failures and, past maxPollFailures, flags the cached quota stale so routing
// stops treating it as healthy. Previously a failure only bumped UpdatedAt, so
// an account whose usage endpoint was unreachable (VPN down, persistent 5xx)
// kept its last-known percent forever and kept being routed on it.
func (r *Registry) ApplyPollFailure(id string, _ error) {
	r.lockW()
	a, ok := r.accounts[id]
	if !ok {
		r.mu.Unlock()
		return
	}
	a.UpdatedAt = time.Now().UTC()
	a.PollFailures++
	wasStale := a.Stale
	if a.PollFailures >= maxPollFailures {
		a.Stale = true
	}
	stale := a.Stale
	r.mu.Unlock()
	if stale && !wasStale {
		r.notify()
	}
}

// HasHotAccount reports whether any account is at or near its switch threshold
// (or already limited). The poller uses it to poll faster while an account is
// close to a limit, so the threshold decision does not have to wait out the
// normal interval.
func (r *Registry) HasHotAccount() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, a := range r.accounts {
		if !a.Enabled || a.Invalid || a.Quota.Unsupported {
			continue
		}
		if a.State == quota.StateNearLimit || a.State == quota.StateRateLimited {
			return true
		}
		if a.Quota.MaxPercent() >= r.threshold*100-5 {
			return true
		}
	}
	return false
}

// StateFor returns the current state of an account (StateUnknown when missing).
func (r *Registry) StateFor(id string) quota.State {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if a, ok := r.accounts[id]; ok {
		return a.State
	}
	return quota.StateUnknown
}

// --- helpers ---

func cloneAccount(a *Account) *Account {
	cp := *a
	if a.VPN != nil {
		nv := *a.VPN
		cp.VPN = &nv
	}
	return &cp
}

// newID returns a collision-resistant account id (crypto/rand-backed). The old
// time-modulo scheme wrapped every ms — two accounts created in the same slice
// collided and one silently overwrote the other (its key lost on save).
func newID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("acct-%d", time.Now().UnixNano())
	}
	return "acct-" + hex.EncodeToString(b)
}

// SnapshotForState renders accounts for state.json (keys excluded).
func (r *Registry) SnapshotForState() []SnapshotAccount {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]SnapshotAccount, 0, len(r.order))
	for _, id := range r.order {
		if a := r.accounts[id]; a != nil {
			out = append(out, SnapshotAccount{
				ID:             a.ID,
				Name:           a.Name,
				Enabled:        a.Enabled,
				Provider:       a.Provider,
				State:          a.State,
				Quota:          a.Quota,
				QuotaAdvisory:  a.QuotaAdvisory,
				CooldownUntil:  a.CooldownUntil,
				CooldownManual: a.CooldownManual,
				CooldownLimit:  a.CooldownLimit,
				CooldownReason: a.CooldownReason,
				Invalid:        a.Invalid,
				NoApiAccess:    a.NoApiAccess,
			})
		}
	}
	return out
}

// SnapshotAccount is the non-secret view of an account persisted to state.json
// so the tray is correct before the first poll completes.
type SnapshotAccount struct {
	ID             string              `json:"id"`
	Name           string              `json:"name"`
	Enabled        bool                `json:"enabled"`
	Provider       config.ProviderKind `json:"provider,omitempty"`
	State          quota.State         `json:"state"`
	Quota          quota.Usage         `json:"quota"`
	QuotaAdvisory  bool                `json:"quotaAdvisory,omitempty"`
	CooldownUntil  time.Time           `json:"cooldownUntil,omitempty"`
	CooldownManual bool                `json:"cooldownManual,omitempty"`
	CooldownLimit  quota.WindowName    `json:"cooldownLimit,omitempty"`
	CooldownReason string              `json:"cooldownReason,omitempty"`
	Invalid        bool                `json:"invalid,omitempty"`
	NoApiAccess    bool                `json:"noApiAccess,omitempty"`
}

// RestoreState applies a persisted state snapshot to accounts whose quota is
// still unknown (keeps tray correct before first poll).
func (r *Registry) RestoreState(snaps []SnapshotAccount) {
	r.lockW()
	for _, s := range snaps {
		if a, ok := r.accounts[s.ID]; ok && a.Quota.IsZero() {
			a.Quota = clampUsage(s.Quota)
			// The advisory (control-plane) reading is only ever meaningful
			// for open-design accounts.
			a.QuotaAdvisory = a.Provider == config.ProviderOpenDesign && (s.QuotaAdvisory || s.Quota.Advisory)
			a.State = knownState(s.State)
			if !s.CooldownUntil.IsZero() && s.CooldownUntil.After(time.Now()) {
				a.CooldownUntil = s.CooldownUntil
				a.CooldownManual = s.CooldownManual
				a.CooldownLimit = s.CooldownLimit
				a.CooldownReason = s.CooldownReason
				// Keep the saved state (set above): a bench that named no
				// quota window (Open-Design, rate limit) never meant
				// rate-limited, and CooldownUntil alone excludes it.
			}
			a.NoApiAccess = s.NoApiAccess
		}
	}
	r.mu.Unlock()
	r.notify()
}

// knownState keeps a restored state only when it is one of the known values.
func knownState(st quota.State) quota.State {
	for _, k := range quota.AllStates {
		if st == k {
			return st
		}
	}
	return quota.StateUnknown
}

// clampUsage bounds every window percent to [0, 100] (NaN becomes 0).
func clampUsage(u quota.Usage) quota.Usage {
	u.Rolling.Percent = clampPct(u.Rolling.Percent)
	u.Weekly.Percent = clampPct(u.Weekly.Percent)
	u.Monthly.Percent = clampPct(u.Monthly.Percent)
	return u
}

func clampPct(p float64) float64 {
	switch {
	case math.IsNaN(p) || p < 0:
		return 0
	case p > 100:
		return 100
	}
	return p
}

var _ quota.PollerSource = (*Registry)(nil)
