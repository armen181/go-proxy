// Package config implements the GoProxy core configuration model and its
// encrypted-at-rest persistence.
//
// A Config is held in memory in plaintext at runtime. When persisted with a
// password it is serialized to JSON, encrypted with AES-256-GCM using a key
// derived from the password via Argon2id, and stored as an encrypted envelope
// (salt + nonce + ciphertext). When no password is supplied the file is a
// plain JSON document — a deliberate dev/headless affordance.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// ConfigVersion is the current on-disk schema version.
	ConfigVersion = 1

	// DefaultProxyPort is the loopback port opencode points at.
	DefaultProxyPort = 4880
	// DefaultAdminPort is the loopback port for the admin REST/SSE API.
	DefaultAdminPort = 4881
	// DefaultSwitchThreshold is the fraction of any window at which an
	// account stops being eligible for routing (98%).
	DefaultSwitchThreshold = 0.98
	// DefaultPollIntervalSec is the quota poll period in seconds.
	DefaultPollIntervalSec = 60

	// MinSwitchThreshold / MaxSwitchThreshold bound the configurable switch
	// threshold (50%–100%).
	MinSwitchThreshold = 0.50
	MaxSwitchThreshold = 1.00
)

// ProviderKind identifies the upstream provider an account belongs to.
type ProviderKind string

const (
	// ProviderOpenCode is the OpenCode Go Zen API (default).
	ProviderOpenCode ProviderKind = "opencode"
	// ProviderCommandCode is the Command Code gateway (api.commandcode.ai).
	ProviderCommandCode ProviderKind = "commandcode"
)

// Valid reports whether p is a known provider kind. Empty (unset) is valid —
// Normalize defaults it to opencode.
func (p ProviderKind) Valid() bool {
	switch p {
	case "", ProviderOpenCode, ProviderCommandCode:
		return true
	default:
		return false
	}
}

// String renders the provider kind (used for display).
func (p ProviderKind) String() string {
	if p == "" {
		return string(ProviderOpenCode)
	}
	return string(p)
}

// Account is one managed subscription (OpenCode Go or Command Code).
type Account struct {
	ID       string       `json:"id"`
	Name     string       `json:"name"`
	Key      string       `json:"key"`
	Enabled  bool         `json:"enabled"`
	Provider ProviderKind `json:"provider,omitempty"`
}

// User is one managed API user. Each user holds a bearer token (stored as a
// SHA-256 hash — the plaintext is shown once at creation) that opencode or any
// client presents on the proxy port; the proxy attributes every proxied
// request to the matching user for per-user statistics.
type User struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// TokenHash is SHA-256 hex of the bearer token; the plaintext token is
	// never persisted.
	TokenHash string `json:"tokenHash"`
	Enabled   bool   `json:"enabled"`
	CreatedAt string `json:"createdAt,omitempty"`
	// MonthlyBudget is the user's monthly spend cap in USD (0 = unlimited).
	MonthlyBudget float64 `json:"monthlyBudget,omitempty"`
	// RPM is the user's requests-per-minute cap (0 = unlimited).
	RPM int `json:"rpm,omitempty"`
	// TPM is the user's tokens-per-minute cap (0 = unlimited).
	TPM int `json:"tpm,omitempty"`
	// AllowedModels restricts the user to these models (normalized match;
	// empty = all models allowed).
	AllowedModels []string `json:"allowedModels,omitempty"`
	// DeniedModels blocks these models regardless of AllowedModels
	// (normalized match; denied wins over allowed).
	DeniedModels []string `json:"deniedModels,omitempty"`
}

// RoutingRule pins a model (or "*" for the wildcard rule) to an ordered
// fallback chain of account IDs.
type RoutingRule struct {
	Model string   `json:"model"`
	Chain []string `json:"chain"`
}

// Settings holds the tunable runtime settings.
type Settings struct {
	ProxyPort       int     `json:"proxyPort"`
	AdminPort       int     `json:"adminPort"`
	SwitchThreshold float64 `json:"switchThreshold"`
	PollIntervalSec int     `json:"pollIntervalSec"`
	Autostart       bool    `json:"autostart"`
	// Notifications enables desktop notifications for account switch /
	// all-accounts-limited events (ARCHITECTURE.md §14 Q4; default ON).
	//
	// It is a *bool so a nil (absent from JSON) means "default": old configs
	// and clients that don't send the field keep the default instead of
	// silently flipping to false.
	Notifications *bool `json:"notifications"`
	// ProxyToken, when set, is the only API key the proxy accepts from
	// opencode (optional; empty means accept anything on loopback).
	ProxyToken string `json:"proxyToken,omitempty"`
	// ResponseCache enables the local response cache: identical non-streaming
	// requests are served from memory instead of being re-billed upstream
	// (default OFF — opt-in).
	ResponseCache bool `json:"responseCache,omitempty"`
	// ResponseCacheMaxMB caps the total in-memory size of the response cache
	// (default 64 MB; 0 → default).
	ResponseCacheMaxMB int `json:"responseCacheMaxMB,omitempty"`
}

// DefaultResponseCacheMaxMB is the default response cache size cap in MB.
const DefaultResponseCacheMaxMB = 64

// NotificationsEnabled resolves the notifications toggle with the default.
func (s Settings) NotificationsEnabled() bool {
	return s.Notifications == nil || *s.Notifications
}

// PriceRow is the per-1M-token USD price entry for one model (Section 12 of
// ARCHITECTURE.md). It is estimator-only data: the upstream /usage percent is
// always authoritative for routing.
type PriceRow struct {
	Model      string  `json:"model"`
	In         float64 `json:"in"`
	Out        float64 `json:"out"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
	// U is the monthly usage allowance (USD) embedded per model.
	U float64 `json:"u"`
}

// PriceTable maps model ID → price row. It ships with the config so it can be
// updated without a release.
type PriceTable map[string]PriceRow

// Config is the full on-disk configuration.
type Config struct {
	Version  int           `json:"version"`
	Accounts []Account     `json:"accounts"`
	Users    []User        `json:"users,omitempty"`
	Routing  []RoutingRule `json:"routing"`
	Settings Settings      `json:"settings"`
	Prices   PriceTable    `json:"prices"`
}

// New returns a Config with defaults applied.
func New() *Config {
	return &Config{
		Version:  ConfigVersion,
		Settings: DefaultSettings(),
		Prices:   DefaultPriceTable(),
	}
}

// DefaultSettings returns the documented defaults.
func DefaultSettings() Settings {
	t := true
	return Settings{
		ProxyPort:          DefaultProxyPort,
		AdminPort:          DefaultAdminPort,
		SwitchThreshold:    DefaultSwitchThreshold,
		PollIntervalSec:    DefaultPollIntervalSec,
		Notifications:      &t,
		ResponseCacheMaxMB: DefaultResponseCacheMaxMB,
	}
}

// Normalize fills in defaults for zero-valued settings and clamps the switch
// threshold into [MinSwitchThreshold, MaxSwitchThreshold]. It returns the
// receiver for chaining.
func (c *Config) Normalize() *Config {
	if c.Version == 0 {
		c.Version = ConfigVersion
	}
	if c.Settings.ProxyPort == 0 {
		c.Settings.ProxyPort = DefaultProxyPort
	}
	if c.Settings.AdminPort == 0 {
		c.Settings.AdminPort = DefaultAdminPort
	}
	if c.Settings.SwitchThreshold == 0 {
		c.Settings.SwitchThreshold = DefaultSwitchThreshold
	}
	if c.Settings.SwitchThreshold < MinSwitchThreshold {
		c.Settings.SwitchThreshold = MinSwitchThreshold
	}
	if c.Settings.SwitchThreshold > MaxSwitchThreshold {
		c.Settings.SwitchThreshold = MaxSwitchThreshold
	}
	if c.Settings.PollIntervalSec == 0 {
		c.Settings.PollIntervalSec = DefaultPollIntervalSec
	}
	if c.Settings.Notifications == nil {
		t := true
		c.Settings.Notifications = &t
	}
	if c.Settings.ResponseCacheMaxMB == 0 {
		c.Settings.ResponseCacheMaxMB = DefaultResponseCacheMaxMB
	}
	if c.Prices == nil {
		c.Prices = DefaultPriceTable()
	}
	// Deduplicate account IDs and fill missing IDs.
	seen := map[string]bool{}
	kept := c.Accounts[:0]
	for _, a := range c.Accounts {
		if a.ID == "" || seen[a.ID] {
			continue
		}
		seen[a.ID] = true
		kept = append(kept, a)
	}
	c.Accounts = kept
	// Fill missing account IDs (stable-ish generated ids).
	for i := range c.Accounts {
		if c.Accounts[i].ID == "" {
			c.Accounts[i].ID = newID()
		}
		// Default the provider to opencode (backward-compatible).
		if c.Accounts[i].Provider == "" {
			c.Accounts[i].Provider = ProviderOpenCode
		}
	}
	// Fill missing user IDs and drop users without a token hash.
	seenUsers := map[string]bool{}
	keptUsers := c.Users[:0]
	for _, u := range c.Users {
		if u.TokenHash == "" {
			continue
		}
		if u.ID == "" || seenUsers[u.ID] {
			continue
		}
		seenUsers[u.ID] = true
		keptUsers = append(keptUsers, u)
	}
	c.Users = keptUsers
	for i := range c.Users {
		if c.Users[i].ID == "" {
			c.Users[i].ID = "user-" + newID()
		}
	}
	return c
}

// Validate performs structural validation and returns a descriptive error.
func (c *Config) Validate() error {
	if c.Settings.SwitchThreshold < MinSwitchThreshold || c.Settings.SwitchThreshold > MaxSwitchThreshold {
		return fmt.Errorf("switchThreshold %v out of range [%v, %v]", c.Settings.SwitchThreshold, MinSwitchThreshold, MaxSwitchThreshold)
	}
	if c.Settings.ProxyPort < 1 || c.Settings.ProxyPort > 65535 {
		return fmt.Errorf("proxyPort %d out of range", c.Settings.ProxyPort)
	}
	if c.Settings.AdminPort < 1 || c.Settings.AdminPort > 65535 {
		return fmt.Errorf("adminPort %d out of range", c.Settings.AdminPort)
	}
	if c.Settings.PollIntervalSec < 5 {
		return fmt.Errorf("pollIntervalSec %d too small (min 5)", c.Settings.PollIntervalSec)
	}
	ids := map[string]bool{}
	for _, a := range c.Accounts {
		if ids[a.ID] {
			return fmt.Errorf("duplicate account id %q", a.ID)
		}
		ids[a.ID] = true
		if strings.TrimSpace(a.Name) == "" {
			return fmt.Errorf("account %q has empty name", a.ID)
		}
		if a.Key == "" {
			return fmt.Errorf("account %q has empty key", a.ID)
		}
		if !a.Provider.Valid() {
			return fmt.Errorf("account %q has invalid provider %q", a.ID, a.Provider)
		}
	}
	for _, rule := range c.Routing {
		if len(rule.Chain) == 0 {
			return fmt.Errorf("routing rule for %q has empty chain", rule.Model)
		}
		for _, id := range rule.Chain {
			if !ids[id] {
				return fmt.Errorf("routing rule for %q references unknown account %q", rule.Model, id)
			}
		}
	}
	userIDs := map[string]bool{}
	for _, u := range c.Users {
		if userIDs[u.ID] {
			return fmt.Errorf("duplicate user id %q", u.ID)
		}
		userIDs[u.ID] = true
		if strings.TrimSpace(u.Name) == "" {
			return fmt.Errorf("user %q has empty name", u.ID)
		}
		if u.TokenHash == "" {
			return fmt.Errorf("user %q has empty token hash", u.ID)
		}
	}
	return nil
}

// AccountByID returns a copy of the account with the given id.
func (c *Config) AccountByID(id string) (Account, bool) {
	for _, a := range c.Accounts {
		if a.ID == id {
			return a, true
		}
	}
	return Account{}, false
}

// Save writes the config to path. If password is non-empty the payload is
// encrypted with AES-256-GCM (key = Argon2id(password, random salt));
// otherwise it is stored as plain JSON.
func (c *Config) Save(path, password string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := Marshal(c, password)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// Load reads the config at path. See Save for the plaintext/encrypted modes.
func Load(path, password string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := Unmarshal(data, password, &cfg); err != nil {
		return nil, err
	}
	return cfg.Normalize(), nil
}

// LoadOrCreate reads the config, creating a default config file at path when
// it does not exist yet.
func LoadOrCreate(path, password string) (*Config, bool, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		cfg := New()
		if err := cfg.Save(path, password); err != nil {
			return nil, false, err
		}
		return cfg, true, nil
	}
	cfg, err := Load(path, password)
	return cfg, false, err
}

// LiveConfig is a concurrency-safe holder for the plaintext runtime config.
// The proxy reads settings from it; the admin API mutates it and persists via
// the save callback. It intentionally keeps the config in memory only — keys
// are never written back out after decrypt except into the same encrypted file.
type LiveConfig struct {
	mu  sync.RWMutex
	cfg *Config
}

// NewLiveConfig wraps an initial config.
func NewLiveConfig(cfg *Config) *LiveConfig {
	return &LiveConfig{cfg: cfg.Normalize()}
}

// Get returns a copy of the current config (safe to mutate).
func (l *LiveConfig) Get() *Config {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return cloneConfig(l.cfg)
}

// Update applies fn to the current config under the lock. fn may return an
// error to abort the mutation. The updated (normalized) config is returned.
func (l *LiveConfig) Update(fn func(*Config) error) (*Config, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cp := cloneConfig(l.cfg)
	if err := fn(cp); err != nil {
		return nil, err
	}
	cp.Normalize()
	if err := cp.Validate(); err != nil {
		return nil, err
	}
	l.cfg = cp
	return cp, nil
}

func cloneConfig(c *Config) *Config {
	cp := *c
	cp.Accounts = append([]Account(nil), c.Accounts...)
	cp.Users = append([]User(nil), c.Users...)
	cp.Routing = append([]RoutingRule(nil), c.Routing...)
	prices := make(PriceTable, len(c.Prices))
	for k, v := range c.Prices {
		prices[k] = v
	}
	cp.Prices = prices
	return &cp
}

func newID() string {
	return fmt.Sprintf("acct-%d", time.Now().UnixNano()%100000)
}
