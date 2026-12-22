package config

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"time"
)

// APITokenPersistInterval bounds how often a device token's lastUsedAt is
// written to disk. The in-memory value is always current.
const APITokenPersistInterval = 10 * time.Minute

// APITokenMaxIdle is how long a device token may go unused before it expires:
// a phone lost or left in a drawer stops working after 90 idle days.
const APITokenMaxIdle = 90 * 24 * time.Hour

// APIToken is a per-device admin API credential (e.g. the phone app). Only a
// SHA-256 hash of the secret is stored; the plaintext is shown once at
// creation. Prefix is the first 8 characters of the token and is safe to show.
type APIToken struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Prefix     string    `json:"prefix,omitempty"`
	Hash       string    `json:"hash"`
	CreatedAt  time.Time `json:"createdAt"`
	LastUsedAt time.Time `json:"lastUsedAt,omitempty"`
	// ReadOnly limits the token to reads and the SSE ticket. Off by default:
	// the phone app makes its changes with its own token.
	ReadOnly bool `json:"readOnly,omitempty"`
}

// HashAPIToken returns the hex SHA-256 digest used to store a device token.
func HashAPIToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Expired reports whether the token has been unused longer than
// APITokenMaxIdle (a never-used token ages from CreatedAt).
func (t APIToken) Expired(now time.Time) bool {
	last := t.LastUsedAt
	if last.IsZero() {
		last = t.CreatedAt
	}
	return !last.IsZero() && now.Sub(last) > APITokenMaxIdle
}

// MatchAPIToken reports the ID of the device token equal to token, ignoring
// tokens that have expired after APITokenMaxIdle without use. The comparison
// runs on the hashes in constant time.
func (l *LiveConfig) MatchAPIToken(token string) (string, bool) {
	return l.MatchAPITokenAt(token, time.Now().UTC())
}

// MatchAPITokenAt is MatchAPIToken with an explicit clock (tests).
func (l *LiveConfig) MatchAPITokenAt(token string, now time.Time) (string, bool) {
	t, ok := l.findAPITokenAt(token, now)
	return t.ID, ok
}

// FindAPIToken returns the stored entry of a valid device token (its access
// and name), with the same rules as MatchAPIToken.
func (l *LiveConfig) FindAPIToken(token string) (APIToken, bool) {
	return l.findAPITokenAt(token, time.Now().UTC())
}

func (l *LiveConfig) findAPITokenAt(token string, now time.Time) (APIToken, bool) {
	if token == "" {
		return APIToken{}, false
	}
	want := []byte(HashAPIToken(token))
	l.mu.RLock()
	defer l.mu.RUnlock()
	var match APIToken
	found := false
	for _, t := range l.cfg.APITokens {
		if t.Expired(now) {
			continue
		}
		if subtle.ConstantTimeCompare(want, []byte(t.Hash)) == 1 {
			match = t
			found = true
		}
	}
	return match, found
}

// TouchAPIToken records a use of token id at now (in memory). It returns true
// when the caller should persist the config: the first use since start, or
// the last persist is at least APITokenPersistInterval old.
func (l *LiveConfig) TouchAPIToken(id string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	idx := -1
	for i := range l.cfg.APITokens {
		if l.cfg.APITokens[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	l.cfg.APITokens[idx].LastUsedAt = now
	if l.tokenPersisted == nil {
		l.tokenPersisted = make(map[string]time.Time)
	}
	last, seen := l.tokenPersisted[id]
	if seen && now.Sub(last) < APITokenPersistInterval {
		return false
	}
	l.tokenPersisted[id] = now
	return true
}
