// Package users implements the API user registry: concurrency-safe CRUD over
// named users, each with a bearer token stored as a SHA-256 hash. The
// plaintext token is generated on create and shown exactly once; clients
// present it on the proxy port and the proxy attributes proxied requests to
// the matching user for per-user statistics.
package users

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// ErrNotFound is returned when a user id is unknown.
var ErrNotFound = errors.New("user not found")

// User is the runtime view of a user.
type User struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	TokenHash string    `json:"-"` // never serialized to the admin API
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"createdAt"`
	// LastSeen is when the user's token was last presented on the proxy.
	LastSeen time.Time `json:"lastSeen,omitempty"`
	// MonthlyBudget is the user's monthly spend cap in USD (0 = unlimited).
	MonthlyBudget float64 `json:"monthlyBudget"`
	// RPM is the user's requests-per-minute cap (0 = unlimited).
	RPM int `json:"rpm"`
	// TPM is the user's tokens-per-minute cap (0 = unlimited).
	TPM int `json:"tpm"`
	// AllowedModels restricts the user to these models (normalized match;
	// empty = all models allowed).
	AllowedModels []string `json:"allowedModels,omitempty"`
	// DeniedModels blocks these models regardless of AllowedModels
	// (normalized match; denied wins over allowed).
	DeniedModels []string `json:"deniedModels,omitempty"`
	// ConsoleTokens are the opencode sign-in credentials (hashes only; never
	// serialized to the admin API).
	ConsoleTokens []config.ConsoleToken `json:"-"`
}

// MaxConsoleTokens caps the sign-in credentials kept per user; the oldest pair
// is dropped when a new one is issued.
const MaxConsoleTokens = 8

// ErrInvalidGrant is returned when a console refresh token is unknown, revoked
// or belongs to a disabled user.
var ErrInvalidGrant = errors.New("invalid_grant")

// limiter is the in-memory per-user rate-limit state: one minute bucket
// holding the request count and token count. Only the current minute is kept.
type limiter struct {
	mu        sync.Mutex
	minute    int64 // unix/60 of the bucket below
	rpmHits   int
	tpmTokens int
}

// Registry is the concurrency-safe user store.
type Registry struct {
	mu    sync.RWMutex
	users map[string]*User
	order []string
	// tokenIndex maps SHA-256(token) hex → user id for O(1) request
	// attribution on the proxy path.
	tokenIndex map[string]string
	onChange   func()
	// limits holds one limiter per user id (created lazily, small).
	limits map[string]*limiter
}

// NewRegistry builds an empty user registry.
func NewRegistry() *Registry {
	return &Registry{
		users:      map[string]*User{},
		tokenIndex: map[string]string{},
		limits:     map[string]*limiter{},
	}
}

// SetOnChange registers a callback fired after any mutation (used by the
// daemon to rebuild routing state / persist config).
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

// ApplyConfig replaces registry contents from a config (used at startup).
func (r *Registry) ApplyConfig(cfg *config.Config) {
	r.mu.Lock()
	r.users = make(map[string]*User, len(cfg.Users))
	r.order = r.order[:0]
	r.tokenIndex = make(map[string]string, len(cfg.Users))
	r.limits = map[string]*limiter{}
	for _, u := range cfg.Users {
		ru := &User{
			ID:            u.ID,
			Name:          u.Name,
			TokenHash:     u.TokenHash,
			Enabled:       u.Enabled,
			MonthlyBudget: u.MonthlyBudget,
			RPM:           u.RPM,
			TPM:           u.TPM,
			AllowedModels: append([]string(nil), u.AllowedModels...),
			DeniedModels:  append([]string(nil), u.DeniedModels...),
			ConsoleTokens: append([]config.ConsoleToken(nil), u.ConsoleTokens...),
		}
		if t, err := time.Parse(time.RFC3339, u.CreatedAt); err == nil {
			ru.CreatedAt = t
		}
		r.users[u.ID] = ru
		r.order = append(r.order, u.ID)
		r.tokenIndex[u.TokenHash] = u.ID
		for _, ct := range ru.ConsoleTokens {
			r.tokenIndex[ct.AccessHash] = u.ID
		}
	}
	r.mu.Unlock()
	r.notify()
}

// ConfigUsers renders the registry as config.User entries (for saving).
func (r *Registry) ConfigUsers() []config.User {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]config.User, 0, len(r.order))
	for _, id := range r.order {
		if u := r.users[id]; u != nil {
			out = append(out, config.User{
				ID: u.ID, Name: u.Name, TokenHash: u.TokenHash, Enabled: u.Enabled,
				CreatedAt:     u.CreatedAt.UTC().Format(time.RFC3339),
				MonthlyBudget: u.MonthlyBudget,
				RPM:           u.RPM,
				TPM:           u.TPM,
				AllowedModels: append([]string(nil), u.AllowedModels...),
				DeniedModels:  append([]string(nil), u.DeniedModels...),
				ConsoleTokens: append([]config.ConsoleToken(nil), u.ConsoleTokens...),
			})
		}
	}
	return out
}

// HashToken returns the SHA-256 hex of a token (the only form persisted).
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// GenerateToken returns a cryptographically random bearer token.
func GenerateToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Create validates the name, generates a token, and stores the user. The
// plaintext token is returned exactly once. monthlyBudget is the user's
// monthly spend cap in USD (0 = unlimited); rpm/tpm are the requests-per-minute
// and tokens-per-minute caps (negative clamps to 0). allowedModels /
// deniedModels are the per-user model access lists (nil = all allowed).
func (r *Registry) Create(name string, enabled bool, monthlyBudget float64, rpm, tpm int, allowedModels, deniedModels *[]string) (User, string, error) {
	if strings.TrimSpace(name) == "" {
		return User{}, "", errors.New("name is required")
	}
	token, err := GenerateToken()
	if err != nil {
		return User{}, "", err
	}
	hash := HashToken(token)
	// Collision-resistant id (crypto/rand): the old UnixNano%1e6 scheme wrapped
	// every ms, so a collision silently overwrote the existing user while the
	// OLD user's token hash still pointed at the id (cross-user attribution).
	idb := make([]byte, 8)
	if _, err := rand.Read(idb); err != nil {
		return User{}, "", err
	}
	id := "user-" + hex.EncodeToString(idb)
	u := &User{
		ID: id, Name: strings.TrimSpace(name), TokenHash: hash,
		Enabled: enabled, CreatedAt: time.Now().UTC(),
		MonthlyBudget: monthlyBudget,
		RPM:           clampInt(rpm),
		TPM:           clampInt(tpm),
	}
	if allowedModels != nil {
		u.AllowedModels = append([]string(nil), *allowedModels...)
	}
	if deniedModels != nil {
		u.DeniedModels = append([]string(nil), *deniedModels...)
	}
	r.mu.Lock()
	r.users[id] = u
	r.order = append(r.order, id)
	r.tokenIndex[hash] = id
	r.mu.Unlock()
	r.notify()
	return *clone(u), token, nil
}

// Update patches a user. Enabled can be toggled; Name and MonthlyBudget may
// change (nil keeps the current value; a non-nil monthlyBudget clamps negative
// values to 0). rpm/tpm follow the same pointer convention (nil keeps the
// current value; negative clamps to 0). allowedModels / deniedModels replace
// the lists when non-nil (nil keeps the current value).
func (r *Registry) Update(id string, name *string, enabled *bool, monthlyBudget *float64, rpm, tpm *int, allowedModels, deniedModels *[]string) (User, error) {
	r.mu.Lock()
	u, ok := r.users[id]
	if !ok {
		r.mu.Unlock()
		return User{}, ErrNotFound
	}
	if name != nil && strings.TrimSpace(*name) != "" {
		u.Name = strings.TrimSpace(*name)
	}
	if enabled != nil {
		u.Enabled = *enabled
	}
	if monthlyBudget != nil {
		if *monthlyBudget < 0 {
			u.MonthlyBudget = 0
		} else {
			u.MonthlyBudget = *monthlyBudget
		}
	}
	if rpm != nil {
		u.RPM = clampInt(*rpm)
	}
	if tpm != nil {
		u.TPM = clampInt(*tpm)
	}
	if allowedModels != nil {
		u.AllowedModels = append([]string(nil), *allowedModels...)
	}
	if deniedModels != nil {
		u.DeniedModels = append([]string(nil), *deniedModels...)
	}
	out := *clone(u)
	r.mu.Unlock()
	r.notify()
	return out, nil
}

// RegenerateToken issues a new token for a user (old one is invalidated).
func (r *Registry) RegenerateToken(id string) (string, error) {
	r.mu.Lock()
	u, ok := r.users[id]
	if !ok {
		r.mu.Unlock()
		return "", ErrNotFound
	}
	token, err := GenerateToken()
	if err != nil {
		r.mu.Unlock()
		return "", err
	}
	hash := HashToken(token)
	delete(r.tokenIndex, u.TokenHash)
	u.TokenHash = hash
	r.tokenIndex[hash] = id
	r.mu.Unlock()
	r.notify()
	return token, nil
}

// Delete removes a user.
func (r *Registry) Delete(id string) error {
	r.mu.Lock()
	u, ok := r.users[id]
	if !ok {
		r.mu.Unlock()
		return ErrNotFound
	}
	delete(r.users, id)
	delete(r.tokenIndex, u.TokenHash)
	for _, ct := range u.ConsoleTokens {
		delete(r.tokenIndex, ct.AccessHash)
	}
	delete(r.limits, id)
	for i, x := range r.order {
		if x == id {
			r.order = append(r.order[:i], r.order[i+1:]...)
			break
		}
	}
	r.mu.Unlock()
	r.notify()
	return nil
}

// Get returns a copy of a user.
func (r *Registry) Get(id string) (User, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	u, ok := r.users[id]
	if !ok {
		return User{}, false
	}
	return *clone(u), true
}

// List returns all users in creation order.
func (r *Registry) List() []User {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]User, 0, len(r.order))
	for _, id := range r.order {
		if u := r.users[id]; u != nil {
			out = append(out, *clone(u))
		}
	}
	return out
}

// ByToken resolves a presented bearer token to a user id ("" when unknown or
// disabled). Used by the proxy to attribute requests.
func (r *Registry) ByToken(token string) string {
	if token == "" {
		return ""
	}
	hash := HashToken(token)
	r.mu.Lock()
	defer r.mu.Unlock()
	id, ok := r.tokenIndex[hash]
	if !ok {
		return ""
	}
	u := r.users[id]
	if u == nil || !u.Enabled {
		return ""
	}
	u.LastSeen = time.Now().UTC()
	return id
}

// ModelAllowed reports whether a user may use a model under their allow/deny
// lists. Matching is normalized (vendor prefix stripped, lowercase,
// non-alphanumerics removed — see normalizeModelName), so "deepseek-v4-flash"
// matches "commandcode/deepseek/deepseek-v4-flash". A model is allowed when
// (AllowedModels is empty OR the normalized model ∈ normalized AllowedModels)
// AND the normalized model ∉ normalized DeniedModels — denied wins over
// allowed. Unknown users are always allowed.
func (r *Registry) ModelAllowed(userID, model string) bool {
	r.mu.RLock()
	u, ok := r.users[userID]
	if !ok {
		r.mu.RUnlock()
		return true
	}
	allowed, denied := u.AllowedModels, u.DeniedModels
	r.mu.RUnlock()

	norm := normalizeModelName(model)
	deniedSet := map[string]bool{}
	for _, m := range denied {
		deniedSet[normalizeModelName(m)] = true
	}
	if deniedSet[norm] {
		return false
	}
	if len(allowed) == 0 {
		return true
	}
	for _, m := range allowed {
		if normalizeModelName(m) == norm {
			return true
		}
	}
	return false
}

// normalizeModelName canonicalizes a model id for cross-provider matching:
// strips any vendor prefix (after the last "/"), lowercases and removes
// non-alphanumerics, so "deepseek-v4-flash" matches
// "deepseek/deepseek-v4-flash".
func normalizeModelName(s string) string {
	// Strip vendor prefix: keep only the part after the last "/".
	idx := -1
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '/' {
			idx = i
			break
		}
	}
	if idx >= 0 {
		s = s[idx+1:]
	}
	var b []byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b = append(b, c)
		}
	}
	return string(b)
}

// Allow checks the user's rate limits for the current minute: RPM caps the
// number of allowed requests, TPM caps the sum of estTokens. When allowed the
// request (and its estimated tokens) are counted. When rejected,
// retryAfterSecs is the seconds until the minute bucket rolls over. Unknown or
// unlimited users are always allowed.
func (r *Registry) Allow(id string, estTokens int) (allowed bool, retryAfterSecs int) {
	return r.allowAt(id, estTokens, time.Now())
}

// allowAt is Allow with an injectable clock (deterministic tests).
func (r *Registry) allowAt(id string, estTokens int, now time.Time) (allowed bool, retryAfterSecs int) {
	r.mu.RLock()
	u, ok := r.users[id]
	if !ok {
		r.mu.RUnlock()
		return true, 0
	}
	rpm, tpm := u.RPM, u.TPM
	lim := r.limits[id]
	r.mu.RUnlock()

	if rpm <= 0 && tpm <= 0 {
		return true, 0
	}
	minute := now.Unix() / 60
	retryAfterSecs = 60 - now.Second()

	// Take the per-user limiter lock (a new limiter when none exists).
	if lim == nil {
		r.mu.Lock()
		lim = r.limits[id]
		if lim == nil {
			lim = &limiter{}
			r.limits[id] = lim
		}
		r.mu.Unlock()
	}
	lim.mu.Lock()
	defer lim.mu.Unlock()
	if lim.minute != minute {
		// New minute bucket: reset both counters.
		lim.minute = minute
		lim.rpmHits = 0
		lim.tpmTokens = 0
	}
	if rpm > 0 && lim.rpmHits >= rpm {
		return false, retryAfterSecs
	}
	if tpm > 0 && lim.tpmTokens+estTokens > tpm {
		return false, retryAfterSecs
	}
	lim.rpmHits++
	lim.tpmTokens += estTokens
	return true, 0
}

// clampInt clamps negative values to 0 (unlimited).
func clampInt(v int) int {
	if v < 0 {
		return 0
	}
	return v
}

func clone(u *User) *User {
	cp := *u
	cp.AllowedModels = append([]string(nil), u.AllowedModels...)
	cp.DeniedModels = append([]string(nil), u.DeniedModels...)
	cp.ConsoleTokens = append([]config.ConsoleToken(nil), u.ConsoleTokens...)
	return &cp
}

// HasEnabled reports whether at least one API user is enabled. The proxy
// requires auth as soon as one is.
func (r *Registry) HasEnabled() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, u := range r.users {
		if u != nil && u.Enabled {
			return true
		}
	}
	return false
}

// AddConsoleToken issues an opencode sign-in credential pair for a user and
// returns the plaintext access and refresh tokens exactly once. Only their
// hashes are kept. The newest MaxConsoleTokens pairs are kept.
func (r *Registry) AddConsoleToken(id, label string) (access, refresh string, err error) {
	access, err = GenerateToken()
	if err != nil {
		return "", "", err
	}
	refresh, err = GenerateToken()
	if err != nil {
		return "", "", err
	}
	r.mu.Lock()
	u, ok := r.users[id]
	if !ok {
		r.mu.Unlock()
		return "", "", ErrNotFound
	}
	r.appendConsoleTokenLocked(u, config.ConsoleToken{
		AccessHash:  HashToken(access),
		RefreshHash: HashToken(refresh),
		CreatedAt:   time.Now().UTC().Format(time.RFC3339),
		Label:       label,
	})
	r.mu.Unlock()
	r.notify()
	return access, refresh, nil
}

// appendConsoleTokenLocked appends a pair and evicts the oldest beyond the
// cap, keeping the token index in step. Caller holds r.mu for writing.
func (r *Registry) appendConsoleTokenLocked(u *User, ct config.ConsoleToken) {
	u.ConsoleTokens = append(u.ConsoleTokens, ct)
	for len(u.ConsoleTokens) > MaxConsoleTokens {
		delete(r.tokenIndex, u.ConsoleTokens[0].AccessHash)
		u.ConsoleTokens = append([]config.ConsoleToken(nil), u.ConsoleTokens[1:]...)
	}
	r.tokenIndex[ct.AccessHash] = u.ID
}

// RefreshConsoleToken exchanges a refresh token for a new access and refresh
// pair of the same user. Older pairs stay valid. An unknown refresh token, or
// one whose user is disabled, returns ErrInvalidGrant.
func (r *Registry) RefreshConsoleToken(refresh string) (access, newRefresh, userID string, err error) {
	if refresh == "" {
		return "", "", "", ErrInvalidGrant
	}
	hash := HashToken(refresh)
	access, err = GenerateToken()
	if err != nil {
		return "", "", "", err
	}
	newRefresh, err = GenerateToken()
	if err != nil {
		return "", "", "", err
	}
	r.mu.Lock()
	var (
		u     *User
		label string
	)
	for _, cand := range r.users {
		for _, ct := range cand.ConsoleTokens {
			if ct.RefreshHash == hash {
				u, label = cand, ct.Label
				break
			}
		}
		if u != nil {
			break
		}
	}
	if u == nil || !u.Enabled {
		r.mu.Unlock()
		return "", "", "", ErrInvalidGrant
	}
	r.appendConsoleTokenLocked(u, config.ConsoleToken{
		AccessHash:  HashToken(access),
		RefreshHash: HashToken(newRefresh),
		CreatedAt:   time.Now().UTC().Format(time.RFC3339),
		Label:       label,
	})
	userID = u.ID
	r.mu.Unlock()
	r.notify()
	return access, newRefresh, userID, nil
}

// ClearConsoleTokens revokes every opencode sign-in credential of a user.
// Their access tokens stop authenticating and their refresh tokens return
// ErrInvalidGrant at once.
func (r *Registry) ClearConsoleTokens(id string) error {
	r.mu.Lock()
	u, ok := r.users[id]
	if !ok {
		r.mu.Unlock()
		return ErrNotFound
	}
	for _, ct := range u.ConsoleTokens {
		delete(r.tokenIndex, ct.AccessHash)
	}
	u.ConsoleTokens = nil
	r.mu.Unlock()
	r.notify()
	return nil
}

// ConsoleTokenCount returns how many opencode sign-in credential pairs a user
// holds (0 for an unknown user).
func (r *Registry) ConsoleTokenCount(id string) int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if u, ok := r.users[id]; ok {
		return len(u.ConsoleTokens)
	}
	return 0
}

// FindByName returns the first user (creation order) whose name matches,
// ignoring case and surrounding spaces.
func (r *Registry) FindByName(name string) (User, bool) {
	want := strings.TrimSpace(name)
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, id := range r.order {
		if u := r.users[id]; u != nil && strings.EqualFold(u.Name, want) {
			return *clone(u), true
		}
	}
	return User{}, false
}
