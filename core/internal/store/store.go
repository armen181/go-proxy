// Package store implements local non-secret persistence: the request log
// (JSONL ring buffer capped at 5 MB) and the last-known quota snapshot
// (state.json) that lets the tray/dashboard show correct data before the
// first poll completes.
package store

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
)

// DefaultMaxLogBytes is the request-log ring buffer cap (5 MB).
const DefaultMaxLogBytes = 5 << 20

// DefaultRetentionDays is how long request history is kept (30 days). Entries
// older than this are pruned on append.
const DefaultRetentionDays = 30

// indexByte returns the index of c in b, or -1.
func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

// StateSnapshot is the non-secret persisted state.
type StateSnapshot struct {
	SavedAt   time.Time      `json:"savedAt"`
	Version   int            `json:"version"`
	Accounts  []StateAccount `json:"accounts"`
	Preferred string         `json:"preferred,omitempty"`
	Paused    bool           `json:"paused,omitempty"`
}

// StateAccount is the persisted non-secret view of one account.
type StateAccount struct {
	ID            string              `json:"id"`
	Name          string              `json:"name"`
	Enabled       bool                `json:"enabled"`
	Provider      config.ProviderKind `json:"provider,omitempty"`
	State         quota.State         `json:"state"`
	Quota         quota.Usage         `json:"quota"`
	CooldownUntil time.Time           `json:"cooldownUntil,omitempty"`
	Invalid       bool                `json:"invalid,omitempty"`
}

// RequestRecord is one proxied request outcome (never contains prompt bodies
// or keys).
type RequestRecord struct {
	Time      time.Time `json:"time"`
	Model     string    `json:"model"`
	AccountID string    `json:"accountId,omitempty"`
	// Provider is the account provider that served the request
	// ("opencode" | "commandcode"). Empty when the request failed before an
	// account was chosen.
	Provider string `json:"provider,omitempty"`
	// UserID is the API user that presented the bearer token ("" when the
	// request was unauthenticated / no user matched).
	UserID    string `json:"userId,omitempty"`
	UserName  string `json:"userName,omitempty"`
	Status    int    `json:"status"`
	LatencyMS int64  `json:"latencyMs"`
	Tokens    Tokens `json:"tokens,omitempty"`
	// EstimatedCost is the estimated USD cost of this request derived from its
	// tokens via the per-model price table (estimator-only data, Section 5.5).
	EstimatedCost float64 `json:"estimatedCost,omitempty"`
	Error         string  `json:"error,omitempty"`
	BestEffort    bool    `json:"bestEffort,omitempty"`
	// CacheHit marks a request served from the local response cache (no
	// upstream call, no token usage).
	CacheHit bool `json:"cacheHit,omitempty"`
}

// Tokens is the parsed usage token breakdown when available.
type Tokens struct {
	Input  int `json:"input,omitempty"`
	Output int `json:"output,omitempty"`
	Cached int `json:"cached,omitempty"`
	Total  int `json:"total,omitempty"`
}

// Store bundles the request log and state snapshot persistence in one data
// directory.
type Store struct {
	Log     *RequestLog
	dataDir string
	mu      sync.Mutex
}

// New opens (or creates) the store in dataDir. Files: requests.log,
// state.json.
func New(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	log, err := NewRequestLog(filepath.Join(dataDir, "requests.log"), DefaultMaxLogBytes)
	if err != nil {
		return nil, err
	}
	return &Store{Log: log, dataDir: dataDir}, nil
}

// Close flushes and closes the request log.
func (s *Store) Close() error { return s.Log.Close() }

// SaveState writes the snapshot to state.json (atomic rename).
func (s *Store) SaveState(snap StateSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap.SavedAt = time.Now().UTC()
	if snap.Version == 0 {
		snap.Version = 1
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(s.dataDir, "state.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// LoadState reads the last-known state.json (empty snapshot when absent).
func (s *Store) LoadState() (StateSnapshot, error) {
	var snap StateSnapshot
	data, err := os.ReadFile(filepath.Join(s.dataDir, "state.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return snap, nil
		}
		return snap, err
	}
	if err := json.Unmarshal(data, &snap); err != nil {
		return snap, fmt.Errorf("corrupt state.json: %w", err)
	}
	return snap, nil
}

// RequestLog is the JSONL request history with a size ring buffer.
type RequestLog struct {
	mu        sync.Mutex
	path      string
	max       int64
	retention time.Duration
	f         *os.File
	size      int64
}

// NewRequestLog opens (or creates) the log file.
func NewRequestLog(path string, maxBytes int64) (*RequestLog, error) {
	return NewRequestLogWithRetention(path, maxBytes, DefaultRetentionDays*24*time.Hour)
}

// NewRequestLogWithRetention opens the log with an explicit retention window.
func NewRequestLogWithRetention(path string, maxBytes int64, retention time.Duration) (*RequestLog, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxLogBytes
	}
	if retention <= 0 {
		retention = DefaultRetentionDays * 24 * time.Hour
	}
	return &RequestLog{path: path, max: maxBytes, retention: retention, f: f, size: st.Size()}, nil
}

// Append records one request. Entries older than the retention window are
// pruned, and if the file exceeds the size cap it is trimmed to the most
// recent half before the append lands.
func (l *RequestLog) Append(rec RequestRecord) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	// Time-based retention: drop entries older than the window. Only do the
	// scan when the file is non-trivial (avoids re-reading tiny logs).
	if l.size > 64*1024 {
		if err := l.pruneLocked(); err != nil {
			return err
		}
	}
	if l.size+int64(len(data)) > l.max {
		if err := l.trimLocked(); err != nil {
			return err
		}
	}
	n, err := l.f.Write(data)
	if err != nil {
		return err
	}
	l.size += int64(n)
	return nil
}

// pruneLocked rewrites the file keeping only entries newer than the retention
// window. No-op when the earliest entry is still within the window.
func (l *RequestLog) pruneLocked() error {
	cutoff := time.Now().Add(-l.retention)
	data, err := os.ReadFile(l.path)
	if err != nil {
		return err
	}
	// Fast path: check the first line's timestamp.
	first := data
	if idx := indexByte(first, '\n'); idx >= 0 {
		first = first[:idx]
	}
	if len(first) > 0 {
		var head RequestRecord
		if json.Unmarshal(first, &head) == nil && head.Time.After(cutoff) {
			return nil // nothing older than the window
		}
	}
	// Rewrite keeping only lines with Time > cutoff.
	var keep []byte
	for len(data) > 0 {
		idx := indexByte(data, '\n')
		var line []byte
		if idx < 0 {
			line, data = data, nil
		} else {
			line, data = data[:idx], data[idx+1:]
		}
		if len(line) == 0 {
			continue
		}
		var rec RequestRecord
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		if rec.Time.After(cutoff) {
			keep = append(keep, line...)
			keep = append(keep, '\n')
		}
	}
	if err := l.f.Close(); err != nil {
		return err
	}
	if err := os.WriteFile(l.path, keep, 0o600); err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	l.f = f
	l.size = int64(len(keep))
	return nil
}

// trimLocked rewrites the file keeping only the last half of the ring.
func (l *RequestLog) trimLocked() error {
	if err := l.f.Close(); err != nil {
		return err
	}
	data, err := os.ReadFile(l.path)
	if err != nil {
		return err
	}
	keepBytes := l.max / 2
	var keep []byte
	if int64(len(data)) > keepBytes {
		// Find the first complete line starting at or after len(data)-keepBytes.
		start := int64(len(data)) - keepBytes
		i := start
		for i > 0 && data[i-1] != '\n' {
			i--
		}
		keep = append(keep, data[i:]...)
	} else {
		keep = data
	}
	if err := os.WriteFile(l.path, keep, 0o600); err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	l.f = f
	l.size = int64(len(keep))
	return nil
}

// Recent returns the last n records (newest first).
func (l *RequestLog) Recent(n int) ([]RequestRecord, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.f.Sync(); err != nil {
		// Best-effort: still read.
		_ = err
	}
	f, err := os.Open(l.path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	var recs []RequestRecord
	for sc.Scan() {
		var rec RequestRecord
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			continue // tolerate partial/corrupt lines
		}
		recs = append(recs, rec)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if n > 0 && len(recs) > n {
		recs = recs[len(recs)-n:]
	}
	// Reverse → newest first.
	for i, j := 0, len(recs)-1; i < j; i, j = i+1, j-1 {
		recs[i], recs[j] = recs[j], recs[i]
	}
	return recs, nil
}

// Close flushes and closes the log file.
func (l *RequestLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.Close()
}
