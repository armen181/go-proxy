// Package cachewatch detects sessions whose prompt cache keeps missing.
//
// A cache miss on a long context costs ~50× a cache hit, so a session that
// keeps missing burns quota fast (see docs/superpowers/specs/
// 2026-12-15-cache-guard-design.md). The proxy feeds every finished request
// to a Watcher; when a session accumulates Threshold unexpected misses among
// its last Window evaluated turns, the session is blocked until the user
// unblocks it (or starts a new session).
//
// A turn is "evaluated" only when a miss would be unexpected: the provider
// reported its cache figure, the previous turn of the same session succeeded
// on the same account and model not long ago, the client's own history still
// starts like the previous turn's, and the session has already had a cache
// hit (it was fine before). Messages are reduced to 64-bit fingerprints; no
// text is kept.
package cachewatch

import (
	"encoding/json"
	"hash/fnv"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// Miss causes.
const (
	// CauseProvider: the forwarded history kept its prefix, yet the provider
	// did not serve it from cache.
	CauseProvider = "provider"
	// CauseProxy: the client kept its history but the proxy's rewrites
	// changed the forwarded prefix.
	CauseProxy = "proxy"
)

// Config tunes detection.
type Config struct {
	Threshold      int           // unexpected misses that block (10)
	Window         int           // evaluated turns considered (20)
	MinInputTokens int           // shorter expected prefixes are ignored (50000)
	MissRatio      float64       // cached < MissRatio×expected is a miss (0.5)
	IdleReset      time.Duration // longer gaps: provider cache expired (30m)
	MaxSessions    int           // tracked sessions, least recently seen evicted (256)
}

// DefaultConfig returns the agreed defaults.
func DefaultConfig() Config {
	return Config{Threshold: 10, Window: 20, MinInputTokens: 50000, MissRatio: 0.5, IdleReset: 30 * time.Minute, MaxSessions: 256}
}

// ConfigFrom maps settings.cacheGuard onto a Config (zero fields → defaults).
func ConfigFrom(cg *config.CacheGuardSettings) Config {
	c := DefaultConfig()
	if cg == nil {
		return c
	}
	if cg.Threshold > 0 {
		c.Threshold = cg.Threshold
	}
	if cg.Window > 0 {
		c.Window = cg.Window
	}
	if cg.MinInputTokens > 0 {
		c.MinInputTokens = cg.MinInputTokens
	}
	if cg.MissRatio > 0 {
		c.MissRatio = cg.MissRatio
	}
	return sanitize(c)
}

// Turn is one finished request of a session.
type Turn struct {
	SessionID string
	ParentID  string // set for subagents (informational)
	AccountID string
	Model     string
	// Client / Forwarded are Fingerprints of the history as received from
	// the client and as forwarded upstream (after proxy rewrites).
	Client, Forwarded []uint64
	Status            int
	Input, Cached     int
	// CacheObserved is true when the provider reported the cached figure.
	CacheObserved bool
	Time          time.Time
}

// Outcome is what Observe concluded about one turn.
type Outcome struct {
	Evaluated   bool
	Miss        bool
	Cause       string
	Expected    int
	JustBlocked bool
}

// BlockInfo describes a blocked session.
type BlockInfo struct {
	Since        time.Time
	Misses       int
	Window       int
	WastedTokens int // tokens re-sent uncached that the cache should have served
	Cause        string
}

// SessionView is a session's state for the admin API.
type SessionView struct {
	ID           string    `json:"id"`
	ParentID     string    `json:"parentId,omitempty"`
	AccountID    string    `json:"accountId,omitempty"`
	Model        string    `json:"model,omitempty"`
	LastSeen     time.Time `json:"lastSeen"`
	Evaluated    int       `json:"evaluated"`
	Misses       int       `json:"misses"`
	WastedTokens int       `json:"wastedTokens"`
	Blocked      bool      `json:"blocked"`
	BlockedAt    time.Time `json:"blockedAt,omitempty"`
	Cause        string    `json:"cause,omitempty"`
}

type prevTurn struct {
	client, forwarded []uint64
	account, model    string
	input             int
	time              time.Time
}

type session struct {
	id, parent  string
	prev        *prevTurn
	hadHit      bool
	window      []bool // evaluated outcomes, true = miss; oldest first
	wasted      int
	lastCause   string
	blocked     bool
	blockedAt   time.Time
	blockMisses int
	lastSeen    time.Time
	lastAccount string
	lastModel   string
}

// Watcher tracks sessions. It is safe for concurrent use.
type Watcher struct {
	mu       sync.Mutex
	cfg      Config
	sessions map[string]*session
}

// New returns a Watcher.
func New(cfg Config) *Watcher {
	return &Watcher{cfg: sanitize(cfg), sessions: map[string]*session{}}
}

// Config returns the active configuration.
func (w *Watcher) Config() Config {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cfg
}

// SetConfig replaces the configuration (settings change).
func (w *Watcher) SetConfig(cfg Config) {
	w.mu.Lock()
	w.cfg = sanitize(cfg)
	w.mu.Unlock()
}

func sanitize(c Config) Config {
	d := DefaultConfig()
	if c.Threshold <= 0 {
		c.Threshold = d.Threshold
	}
	if c.Window < c.Threshold {
		c.Window = c.Threshold
	}
	if c.MinInputTokens <= 0 {
		c.MinInputTokens = d.MinInputTokens
	}
	if c.MissRatio <= 0 || c.MissRatio >= 1 {
		c.MissRatio = d.MissRatio
	}
	if c.IdleReset <= 0 {
		c.IdleReset = d.IdleReset
	}
	if c.MaxSessions <= 0 {
		c.MaxSessions = d.MaxSessions
	}
	return c
}

// Observe records one finished turn and returns the verdict.
func (w *Watcher) Observe(t Turn) Outcome {
	if t.SessionID == "" {
		return Outcome{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	cfg := w.cfg
	s := w.session(t.SessionID, t.Time)
	if t.ParentID != "" {
		s.parent = t.ParentID
	}
	if t.Status != 200 || !t.CacheObserved || t.Input <= 0 {
		return Outcome{} // nothing to judge; keep the previous turn as reference
	}
	s.lastAccount, s.lastModel = t.AccountID, t.Model
	prev := s.prev
	s.prev = &prevTurn{client: t.Client, forwarded: t.Forwarded, account: t.AccountID, model: t.Model, input: t.Input, time: t.Time}
	isHit := func(expected int) bool { return float64(t.Cached) >= cfg.MissRatio*float64(expected) }

	if prev == nil || prev.account != t.AccountID || prev.model != t.Model || t.Time.Sub(prev.time) > cfg.IdleReset ||
		!IsPrefix(prev.client, t.Client) || prev.input < cfg.MinInputTokens {
		// First turn, account/model switch, cache expiry, or the client
		// rewrote its own history: a miss here is expected.
		if t.Input >= cfg.MinInputTokens && isHit(t.Input) {
			s.hadHit = true
		}
		return Outcome{}
	}
	expected := prev.input
	miss := !isHit(expected)
	if !miss {
		s.hadHit = true
	}
	if !s.hadHit {
		// Never had a hit: the provider may not cache at all. Not a
		// regression, so nothing to block.
		return Outcome{}
	}
	cause := ""
	if miss {
		cause = CauseProvider
		if !IsPrefix(prev.forwarded, t.Forwarded) {
			cause = CauseProxy
		}
		s.wasted += expected - t.Cached
		s.lastCause = cause
	}
	s.window = append(s.window, miss)
	if len(s.window) > cfg.Window {
		s.window = s.window[len(s.window)-cfg.Window:]
	}
	out := Outcome{Evaluated: true, Miss: miss, Cause: cause, Expected: expected}
	if misses := countTrue(s.window); miss && !s.blocked && misses >= cfg.Threshold {
		s.blocked = true
		s.blockedAt = t.Time
		s.blockMisses = misses
		out.JustBlocked = true
	}
	return out
}

// Blocked reports whether a session is blocked.
func (w *Watcher) Blocked(id string) (BlockInfo, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.sessions[id]
	if s == nil || !s.blocked {
		return BlockInfo{}, false
	}
	return BlockInfo{Since: s.blockedAt, Misses: s.blockMisses, Window: len(s.window), WastedTokens: s.wasted, Cause: s.lastCause}, true
}

// Unblock clears a session's block and its miss history. It reports whether
// the session was known.
func (w *Watcher) Unblock(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.sessions[id]
	if s == nil {
		return false
	}
	s.blocked = false
	s.blockedAt = time.Time{}
	s.blockMisses = 0
	s.window = nil
	s.wasted = 0
	return true
}

// Sessions lists tracked sessions (blocked first, then most recently seen).
func (w *Watcher) Sessions() []SessionView {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]SessionView, 0, len(w.sessions))
	for _, s := range w.sessions {
		out = append(out, SessionView{
			ID: s.id, ParentID: s.parent, AccountID: s.lastAccount, Model: s.lastModel, LastSeen: s.lastSeen,
			Evaluated: len(s.window), Misses: countTrue(s.window), WastedTokens: s.wasted,
			Blocked: s.blocked, BlockedAt: s.blockedAt, Cause: s.lastCause,
		})
	}
	sortViews(out)
	return out
}

func (w *Watcher) session(id string, now time.Time) *session {
	s := w.sessions[id]
	if s == nil {
		if len(w.sessions) >= w.cfg.MaxSessions {
			w.evictLocked()
		}
		s = &session{id: id}
		w.sessions[id] = s
	}
	if now.After(s.lastSeen) {
		s.lastSeen = now
	}
	return s
}

// evictLocked drops the least recently seen session, preferring unblocked
// ones (a block must not vanish just because other sessions were busy).
func (w *Watcher) evictLocked() {
	var victim *session
	for _, s := range w.sessions {
		if victim == nil || (victim.blocked && !s.blocked) ||
			(victim.blocked == s.blocked && s.lastSeen.Before(victim.lastSeen)) {
			victim = s
		}
	}
	if victim != nil {
		delete(w.sessions, victim.id)
	}
}

func countTrue(b []bool) int {
	n := 0
	for _, v := range b {
		if v {
			n++
		}
	}
	return n
}

func sortViews(v []SessionView) {
	less := func(a, b SessionView) bool {
		if a.Blocked != b.Blocked {
			return a.Blocked
		}
		return a.LastSeen.After(b.LastSeen)
	}
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && less(v[j], v[j-1]); j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
}

// Fingerprints reduces a request body to per-element fingerprints of the
// prompt in order: tools, then chat messages / Responses instructions+input /
// Anthropic system+messages. Nil when the body is not a recognised shape.
func Fingerprints(body []byte) []uint64 {
	var doc struct {
		Tools        json.RawMessage   `json:"tools"`
		System       json.RawMessage   `json:"system"`
		Instructions json.RawMessage   `json:"instructions"`
		Messages     []json.RawMessage `json:"messages"`
		Input        json.RawMessage   `json:"input"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return nil
	}
	out := []uint64{fp(doc.Tools)}
	if len(doc.System) > 0 {
		out = append(out, fp(doc.System))
	}
	if len(doc.Instructions) > 0 {
		out = append(out, fp(doc.Instructions))
	}
	for _, m := range doc.Messages {
		out = append(out, fp(m))
	}
	if len(doc.Input) > 0 {
		var items []json.RawMessage
		if json.Unmarshal(doc.Input, &items) == nil {
			for _, it := range items {
				out = append(out, fp(it))
			}
		} else {
			out = append(out, fp(doc.Input))
		}
	}
	if len(out) == 1 {
		return nil // no prompt found
	}
	return out
}

// IsPrefix reports whether a is a prefix of b (equal counts as prefix).
func IsPrefix(a, b []uint64) bool {
	if len(a) == 0 || len(a) > len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func fp(b []byte) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(b)
	return h.Sum64()
}
