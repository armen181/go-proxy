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
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// Account is one managed subscription.
type Account struct {
	ID            string                      `json:"id"`
	Name          string                      `json:"name"`
	Key           string                      `json:"-"` // never serialized; in-memory only
	Enabled       bool                        `json:"enabled"`
	Provider      config.ProviderKind         `json:"provider,omitempty"`
	VPN           *config.AccountVPNConfig    `json:"vpn,omitempty"`
	State         quota.State                 `json:"state"`
	Quota         quota.Usage                 `json:"quota"`
	CooldownUntil time.Time                   `json:"cooldownUntil"`
	CooldownLimit quota.WindowName            `json:"cooldownLimit"`
	Invalid       bool                        `json:"invalid"`
	InvalidMsg    string                      `json:"invalidMsg"`
	LastChecked   time.Time                   `json:"lastChecked"`
	UpdatedAt     time.Time                   `json:"updatedAt"`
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
	mu        sync.RWMutex
	accounts  map[string]*Account
	order     []string
	client    *upstream.Client
	command   *upstream.CommandClient
	threshold float64
	onChange  func()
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
	r.mu.Lock()
	r.client = client
	r.command = commandClient
	r.mu.Unlock()
}

// SetOnChange registers a callback fired after any mutation (used by the
// daemon to rebuild the router's immutable snapshot).
func (r *Registry) SetOnChange(fn func()) {
	r.mu.Lock()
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

// SetThreshold updates the state-classification threshold.
func (r *Registry) SetThreshold(t float64) {
	r.mu.Lock()
	r.threshold = t
	for _, a := range r.accounts {
		if a.Invalid {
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
	r.mu.Lock()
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
			ID:       ac.ID,
			Name:     ac.Name,
			Key:      ac.Key,
			Enabled:  ac.Enabled,
			Provider: provider,
			VPN:      vpnCopy,
			State:    quota.StateUnknown,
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
		out = append(out, config.Account{ID: a.ID, Name: a.Name, Key: a.Key, Enabled: a.Enabled, Provider: a.Provider, VPN: vpnCopy})
	}
	return out
}

// Add validates the key against the account's provider usage endpoint and
// creates the account. It returns the created account.
func (r *Registry) Add(ctx context.Context, name, key string, enabled bool, provider config.ProviderKind) (*Account, error) {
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
	probe, err := r.Probe(ctx, key, provider)
	if err != nil {
		return nil, fmt.Errorf("key validation failed: %w", err)
	}
	id := newID()
	acct := &Account{
		ID:          id,
		Name:        name,
		Key:         key,
		Enabled:     enabled,
		Provider:    provider,
		State:       quota.Classify(probe.Usage, r.threshold),
		Quota:       probe.Usage,
		LastChecked: time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}
	if provider == config.ProviderCommandCode {
		r.probeEntitlement(ctx, acct)
	}
	r.mu.Lock()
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
	r.mu.Lock()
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
	Enabled       *bool
	Provider      *config.ProviderKind
	VPN           **config.AccountVPNConfig
	Cooldown      *time.Time
	ClearCooldown bool
}

// Update applies a patch to the named account.
func (r *Registry) Update(id string, patch UpdatePatch) (*Account, error) {
	r.mu.Lock()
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
	if patch.Enabled != nil {
		a.Enabled = *patch.Enabled
	}
	if patch.Provider != nil && *patch.Provider != "" {
		if !patch.Provider.Valid() {
			r.mu.Unlock()
			return nil, fmt.Errorf("invalid provider %q", *patch.Provider)
		}
		a.Provider = *patch.Provider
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
		a.CooldownUntil = time.Time{}
		a.CooldownLimit = ""
	}
	if patch.Cooldown != nil {
		a.CooldownUntil = *patch.Cooldown
	}
	a.UpdatedAt = time.Now().UTC()
	out := cloneAccount(a)
	r.mu.Unlock()
	r.notify()
	return out, nil
}

// Delete removes an account.
func (r *Registry) Delete(id string) error {
	r.mu.Lock()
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
	r.mu.Lock()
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
	if provider == "" {
		provider = config.ProviderOpenCode
	}
	if provider == config.ProviderCommandCode {
		if r.command == nil {
			return ProbeResult{}, errors.New("commandcode provider not configured (no command client)")
		}
		u, err := r.command.Usage(ctx, key)
		if err != nil {
			var ue *upstream.Error
			if errors.As(err, &ue) && ue.IsAuthError() {
				return ProbeResult{}, fmt.Errorf("invalid key (commandcode auth error): %s", ue.Message)
			}
			return ProbeResult{}, err
		}
		return ProbeResult{Usage: u}, nil
	}
	u, err := r.client.Usage(ctx, key)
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
func (r *Registry) Test(ctx context.Context, id string) (ProbeResult, error) {
	r.mu.RLock()
	a, ok := r.accounts[id]
	r.mu.RUnlock()
	if !ok {
		return ProbeResult{}, ErrNotFound
	}
	pr, err := r.Probe(ctx, a.Key, a.Provider)
	if err != nil {
		return pr, err
	}
	// Catalog fetch verifies the network path to the provider.
	switch a.Provider {
	case config.ProviderCommandCode:
		if r.command == nil {
			return pr, fmt.Errorf("commandcode provider not configured")
		}
		if _, err := r.command.Models(ctx, a.Key); err != nil {
			return pr, fmt.Errorf("catalog probe failed: %w", err)
		}
		// Also refresh the entitlement (plan) memory so the account view
		// reflects the current plan, and apply the decision to the account.
		entitled, known := r.command.CheckEntitlement(ctx, a.Key)
		if known {
			r.mu.Lock()
			if acct, ok := r.accounts[id]; ok {
				acct.NoApiAccess = !entitled
				acct.UpdatedAt = time.Now().UTC()
			}
			r.mu.Unlock()
		}
	default:
		if _, err := r.client.ModelsForce(ctx); err != nil {
			return pr, fmt.Errorf("catalog fetch failed: %w", err)
		}
	}
	r.mu.Lock()
	a.LastChecked = time.Now().UTC()
	a.UpdatedAt = time.Now().UTC()
	if a.Quota != pr.Usage {
		prev := a.State
		a.Quota = pr.Usage
		a.State = quota.Classify(pr.Usage, r.threshold)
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
	r.mu.Lock()
	a, ok := r.accounts[id]
	if ok {
		a.CooldownUntil = until
		a.CooldownLimit = limit
		a.State = quota.StateRateLimited
		if limit != "" {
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
	r.mu.Lock()
	a, ok := r.accounts[id]
	if ok {
		a.Invalid = true
		a.InvalidMsg = msg
		a.State = quota.StateRateLimited // excluded from routing
		a.UpdatedAt = time.Now().UTC()
	}
	r.mu.Unlock()
	if ok {
		r.notify()
	}
}

// ClearInvalid clears the invalid flag (after a successful probe/test).
func (r *Registry) ClearInvalid(id string) {
	r.mu.Lock()
	a, ok := r.accounts[id]
	if ok && a.Invalid {
		a.Invalid = false
		a.InvalidMsg = ""
		if !a.Quota.HardLimited() {
			a.State = quota.Classify(a.Quota, r.threshold)
		}
		a.UpdatedAt = time.Now().UTC()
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
	r.mu.Lock()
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
			out = append(out, quota.AccountRef{ID: a.ID, Name: a.Name, Key: a.Key, Enabled: a.Enabled, Provider: a.Provider})
		}
	}
	return out
}

// ApplyUsage implements quota.PollerSource: stores usage, recomputes state,
// returns (prev, next).
func (r *Registry) ApplyUsage(id string, u quota.Usage) (quota.State, quota.State) {
	r.mu.Lock()
	a, ok := r.accounts[id]
	if !ok {
		r.mu.Unlock()
		return quota.StateUnknown, quota.StateUnknown
	}
	prev := a.State
	a.Quota = u
	a.LastChecked = time.Now().UTC()
	a.UpdatedAt = time.Now().UTC()
	if !a.Invalid {
		a.State = quota.Classify(u, r.threshold)
	}
	// A rate-limited status resets cooldown? No: cooldown is separate; the
	// state reflects the fresh usage (status rate-limited → StateRateLimited).
	if u.HardLimited() {
		a.State = quota.StateRateLimited
	}
	next := a.State
	changed := prev != next
	r.mu.Unlock()
	if changed {
		r.notify()
	}
	return prev, next
}

// ApplyPollFailure implements quota.PollerSource (no state change; bookkeeping
// only).
func (r *Registry) ApplyPollFailure(id string, _ error) {
	r.mu.Lock()
	if a, ok := r.accounts[id]; ok {
		a.UpdatedAt = time.Now().UTC()
	}
	r.mu.Unlock()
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
				ID:            a.ID,
				Name:          a.Name,
				Enabled:       a.Enabled,
				Provider:      a.Provider,
				State:         a.State,
				Quota:         a.Quota,
				CooldownUntil: a.CooldownUntil,
				Invalid:       a.Invalid,
				NoApiAccess:   a.NoApiAccess,
			})
		}
	}
	return out
}

// SnapshotAccount is the non-secret view of an account persisted to state.json
// so the tray is correct before the first poll completes.
type SnapshotAccount struct {
	ID            string              `json:"id"`
	Name          string              `json:"name"`
	Enabled       bool                `json:"enabled"`
	Provider      config.ProviderKind `json:"provider,omitempty"`
	State         quota.State         `json:"state"`
	Quota         quota.Usage         `json:"quota"`
	CooldownUntil time.Time           `json:"cooldownUntil,omitempty"`
	Invalid       bool                `json:"invalid,omitempty"`
	NoApiAccess   bool                `json:"noApiAccess,omitempty"`
}

// RestoreState applies a persisted state snapshot to accounts whose quota is
// still unknown (keeps tray correct before first poll).
func (r *Registry) RestoreState(snaps []SnapshotAccount) {
	r.mu.Lock()
	for _, s := range snaps {
		if a, ok := r.accounts[s.ID]; ok && a.Quota.IsZero() {
			a.Quota = s.Quota
			a.State = s.State
			if !s.CooldownUntil.IsZero() && s.CooldownUntil.After(time.Now()) {
				a.CooldownUntil = s.CooldownUntil
				a.State = quota.StateRateLimited
			}
			a.NoApiAccess = s.NoApiAccess
		}
	}
	r.mu.Unlock()
	r.notify()
}

var _ quota.PollerSource = (*Registry)(nil)
