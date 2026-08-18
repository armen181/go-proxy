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
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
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
}

// NewRegistry builds an empty user registry.
func NewRegistry() *Registry {
	return &Registry{
		users:      map[string]*User{},
		tokenIndex: map[string]string{},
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
	for _, u := range cfg.Users {
		ru := &User{
			ID:            u.ID,
			Name:          u.Name,
			TokenHash:     u.TokenHash,
			Enabled:       u.Enabled,
			MonthlyBudget: u.MonthlyBudget,
		}
		if t, err := time.Parse(time.RFC3339, u.CreatedAt); err == nil {
			ru.CreatedAt = t
		}
		r.users[u.ID] = ru
		r.order = append(r.order, u.ID)
		r.tokenIndex[u.TokenHash] = u.ID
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
// monthly spend cap in USD (0 = unlimited).
func (r *Registry) Create(name string, enabled bool, monthlyBudget float64) (User, string, error) {
	if strings.TrimSpace(name) == "" {
		return User{}, "", errors.New("name is required")
	}
	token, err := GenerateToken()
	if err != nil {
		return User{}, "", err
	}
	hash := HashToken(token)
	id := fmt.Sprintf("user-%d", time.Now().UnixNano()%1000000)
	u := &User{
		ID: id, Name: strings.TrimSpace(name), TokenHash: hash,
		Enabled: enabled, CreatedAt: time.Now().UTC(),
		MonthlyBudget: monthlyBudget,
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
// values to 0).
func (r *Registry) Update(id string, name *string, enabled *bool, monthlyBudget *float64) (User, error) {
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

// Count returns the number of users.
func (r *Registry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.users)
}

// MonthlySpend sums the estimated USD cost of the user's proxied requests in
// the calendar month containing now. Records with a matching UserID whose
// Time falls in the same year+month window are included.
func (r *Registry) MonthlySpend(recs []store.RequestRecord, userID string, now time.Time) float64 {
	var spent float64
	for i := range recs {
		rec := &recs[i]
		if rec.UserID != userID {
			continue
		}
		if rec.Time.Year() != now.Year() || rec.Time.Month() != now.Month() {
			continue
		}
		spent += rec.EstimatedCost
	}
	return spent
}

func clone(u *User) *User {
	cp := *u
	return &cp
}
