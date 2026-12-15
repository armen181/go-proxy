// Package store implements local non-secret persistence: the request log
// (JSONL ring buffer capped at 5 MB), the captured request-body log (M2,
// JSONL ring buffer capped at 64 MB by default) and the last-known quota
// snapshot (state.json) that lets the tray/dashboard show correct data before
// the first poll completes.
package store

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
)

// DefaultMaxLogBytes is the request-log ring buffer cap (5 MB).
const DefaultMaxLogBytes = 5 << 20

// DefaultMaxBodiesBytes is the captured request-body log ring buffer cap
// (64 MB by default; adjustable via settings.ReplayMaxBodiesMB).
const DefaultMaxBodiesBytes = 64 << 20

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
	// CooldownLimit names the quota window the bench is attributed to, so a
	// restart keeps the rate-limited window and a later clear can lift it.
	CooldownLimit quota.WindowName `json:"cooldownLimit,omitempty"`
	// CooldownManual records an operator cooldown, which a healthy poll must
	// not lift (it would be lost across a restart otherwise).
	CooldownManual bool `json:"cooldownManual,omitempty"`
	// CooldownReason says why the account is benched (shown in the UI).
	CooldownReason string `json:"cooldownReason,omitempty"`
	Invalid        bool   `json:"invalid,omitempty"`
	// NoApiAccess remembers the Command Code plan-gate flag across restarts
	// (informational; the account is not invalid).
	NoApiAccess bool `json:"noApiAccess,omitempty"`
}

// RequestRecord is one proxied request outcome. It never contains prompt
// bodies or keys; request bodies are captured separately in the bodies log
// (request_bodies.log) keyed by [RequestRecord.ID] when capture is enabled
// (M2).
type RequestRecord struct {
	Time      time.Time `json:"time"`
	Model     string    `json:"model"`
	AccountID string    `json:"accountId,omitempty"`
	// Provider is the account provider that served the request
	// ("opencode" | "commandcode"). Empty when the request failed before an
	// account was chosen.
	Provider string `json:"provider,omitempty"`
	// GroupID is the provider group that served the request ("" when the
	// request was served outside any group).
	GroupID string `json:"groupId,omitempty"`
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
	// ID is the unique request id (M2). It is generated when a request body
	// is captured so the body can be fetched/replayed by id.
	ID string `json:"id,omitempty"`
	// Captured is true when the request body was written to the bodies log
	// (captureBodies enabled at request time).
	Captured bool `json:"captured,omitempty"`
	// ReplayID, when set, is the id of the original request this record was
	// replayed from (M2 replay API).
	ReplayID string `json:"replayId,omitempty"`
	// Mirrored marks a request that was traffic-mirrored to another account
	// (M2). Both the primary record and the mirror's own record carry it.
	Mirrored bool `json:"mirrored,omitempty"`
	// VisionReads is the number of vision-engine reads performed for this
	// request (vision bridge). 0 = no bridged turn. Phase B populates it.
	VisionReads int `json:"visionReads,omitempty"`
	// VisionEngine is the engine (account id or model id) that served the
	// vision reads for this request (vision bridge). Empty when no bridge
	// turn.
	VisionEngine string `json:"visionEngine,omitempty"`
	// ToolResultsAged is the number of tool results compacted to receipts in
	// this request's forwarded body (tool-result aging). 0 = no aging.
	ToolResultsAged int `json:"toolResultsAged,omitempty"`
	// ToolResultBytesSaved is the estimated input bytes removed from the
	// body by tool-result aging.
	ToolResultBytesSaved int64 `json:"toolResultBytesSaved,omitempty"`
	// SessionID / ParentSessionID are the opencode session headers
	// (x-opencode-session-id / x-opencode-parent-session-id) when present.
	SessionID       string `json:"sessionId,omitempty"`
	ParentSessionID string `json:"parentSessionId,omitempty"`
	// FirstTokenMS is the time from the request start to the first response
	// byte the forwarded reply wrote to the client (after any pause hold);
	// LatencyMS-FirstTokenMS is the generation time.
	FirstTokenMS int64 `json:"firstTokenMs,omitempty"`
	// PausedMS is the time the request was held for peak/pause hours.
	PausedMS int64 `json:"pausedMs,omitempty"`
	// Stream reports whether the client asked for a streamed reply.
	Stream bool `json:"stream,omitempty"`
}

// Tokens is the canonical token accounting for one request.
//
// Semantics (mirrors the opencodex usage model so every surface agrees):
//   - Input is the FULL prompt side: fresh input + cache reads + cache writes.
//     OpenAI-style prompt_tokens already includes cached tokens; Anthropic-style
//     input_tokens excludes them and the parser folds cache_read/cache_creation
//     in, so both land on this one definition.
//   - Cached is the cache-READ subset of Input; CacheWrite is the
//     cache-CREATION (cache-write) subset. Both are decompositions and are
//     NEVER added to Total again.
//   - Output is the completion side.
//   - Total is Input + Output (canonical, provider-independent).
//   - Reported is false when the upstream never sent a usage object; an
//     unreported request is not a zero-token request.
//   - CacheProvenance says whether cached counts may be averaged: "observed"
//     (a cache field carried a nonzero count), "synthesized" (cache fields were
//     present but all zero on a wire-parsed usage) or "unknown" (no cache
//     fields at all).
type Tokens struct {
	Input           int    `json:"input,omitempty"`
	Output          int    `json:"output,omitempty"`
	Cached          int    `json:"cached,omitempty"`
	CacheWrite      int    `json:"cacheWrite,omitempty"`
	Total           int    `json:"total,omitempty"`
	Reported        bool   `json:"reported,omitempty"`
	CacheProvenance string `json:"cacheProvenance,omitempty"`
}

// Cache telemetry provenance values.
const (
	CacheObserved    = "observed"
	CacheSynthesized = "synthesized"
	CacheUnknown     = "unknown"
)

// AccountingTotal returns the canonical token total (Input+Output). Cached and
// CacheWrite are subsets of Input and must not be counted again.
func (t Tokens) AccountingTotal() int { return t.Input + t.Output }

// Store bundles the request log, the captured request-body log and the state
// snapshot persistence in one data directory.
type Store struct {
	Log     *RequestLog
	Bodies  *RequestLog
	dataDir string
	mu      sync.Mutex
	// bodiesRetention is the bodies-ring window (zero = DefaultBodiesRetention).
	bodiesRetention time.Duration
}

// DefaultBodiesRetention is how long captured request bodies are kept unless
// settings.bodiesRetentionHours says otherwise (24 h).
const DefaultBodiesRetention = 24 * time.Hour

// New opens (or creates) the store in dataDir. Files: requests.log,
// request_bodies.log, state.json.
func New(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	reqLog, err := NewRequestLog(filepath.Join(dataDir, "requests.log"), DefaultMaxLogBytes)
	if err != nil {
		return nil, err
	}
	bodies, err := NewRequestLogWithRetention(filepath.Join(dataDir, "request_bodies.log"), DefaultMaxBodiesBytes, DefaultBodiesRetention)
	if err != nil {
		reqLog.Close()
		return nil, err
	}
	return &Store{Log: reqLog, Bodies: bodies, dataDir: dataDir, bodiesRetention: DefaultBodiesRetention}, nil
}

// Close flushes and closes both logs.
func (s *Store) Close() error {
	_ = s.Log.Close()
	return s.Bodies.Close()
}

// SetBodiesMax reopens the bodies ring with a new size cap (MB). It is called
// at startup from settings.ReplayMaxBodiesMB so the configured cap is honored
// (the requests.log cap stays fixed at DefaultMaxLogBytes). 0 → default.
func (s *Store) SetBodiesMax(mb int) error {
	max := int64(mb) << 20
	if mb <= 0 {
		max = DefaultMaxBodiesBytes
	}
	if s.Bodies == nil {
		return nil
	}
	if err := s.Bodies.Close(); err != nil {
		return err
	}
	s.mu.Lock()
	retention := s.bodiesRetention
	s.mu.Unlock()
	if retention <= 0 {
		retention = DefaultBodiesRetention
	}
	l, err := NewRequestLogWithRetention(filepath.Join(s.dataDir, "request_bodies.log"), max, retention)
	if err != nil {
		return err
	}
	s.Bodies = l
	return nil
}

// BodyRecord is one captured request body (M2). It lives in the separate
// request_bodies.log ring so requests.log stays content-free.
type BodyRecord struct {
	// ID matches RequestRecord.ID of the request that produced the body.
	ID     string    `json:"id"`
	Time   time.Time `json:"time"`
	Method string    `json:"method"`
	// Path is the proxied path (e.g. "/v1/chat/completions").
	Path string `json:"path"`
	// RequestJSON is the raw request body as received (up to the 32 MB cap).
	RequestJSON []byte `json:"requestJson"`
}

// AppendBody writes one captured request body to the bodies ring.
func (s *Store) AppendBody(rec BodyRecord) error {
	if s.Bodies == nil {
		return nil
	}
	// Bodies never touch the request log; the ring cap + retention are the
	// same trim logic as requests.log.
	return s.Bodies.AppendRaw(rec)
}

// GetBody returns the captured body record for a request id ("" when absent).
func (s *Store) GetBody(id string) (BodyRecord, bool) {
	if s.Bodies == nil || id == "" {
		return BodyRecord{}, false
	}
	lines, err := s.Bodies.readAllLines(0)
	if err != nil {
		return BodyRecord{}, false
	}
	// readAllLines returns newest first; scan for the matching id.
	for _, ln := range lines {
		var rec BodyRecord
		if json.Unmarshal(ln, &rec) != nil {
			continue
		}
		if rec.ID == id {
			return rec, true
		}
	}
	return BodyRecord{}, false
}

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
	return l.appendJSON(rec)
}

// AppendRaw appends any JSON value with the same ring/retention logic as
// Append. It is used by the captured request-body log (M2), whose records
// carry a Time field that drives the retention prune.
func (l *RequestLog) AppendRaw(v any) error {
	return l.appendJSON(v)
}

func (l *RequestLog) appendJSON(v any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	data, err := json.Marshal(v)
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

// lineTime extracts the JSON "time" field from one JSONL line (any record
// shape); zero time when unparseable.
func lineTime(line []byte) time.Time {
	var probe struct {
		Time time.Time `json:"time"`
	}
	if json.Unmarshal(line, &probe) != nil {
		return time.Time{}
	}
	return probe.Time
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
		if t := lineTime(first); !t.IsZero() && t.After(cutoff) {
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
		if t := lineTime(line); !t.IsZero() && t.After(cutoff) {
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

// readAllLines returns all non-empty JSONL lines (newest first, capped at n
// when n > 0).
func (l *RequestLog) readAllLines(n int) ([][]byte, error) {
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
	sc.Buffer(make([]byte, 64*1024), 64<<20)
	var lines [][]byte
	for sc.Scan() {
		lines = append(lines, append([]byte(nil), sc.Bytes()...))
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if n > 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	// Reverse → newest first.
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return lines, nil
}

// Recent returns the last n records (newest first).
func (l *RequestLog) Recent(n int) ([]RequestRecord, error) {
	lines, err := l.readAllLines(n)
	if err != nil {
		return nil, err
	}
	var recs []RequestRecord
	for _, ln := range lines {
		var rec RequestRecord
		if err := json.Unmarshal(ln, &rec); err != nil {
			continue // tolerate partial/corrupt lines
		}
		recs = append(recs, rec)
	}
	return recs, nil
}

// RecentRaw returns the last n lines decoded as generic JSON values (newest
// first). Used by the captured request-body log.
func (l *RequestLog) RecentRaw(n int) ([]map[string]any, error) {
	lines, err := l.readAllLines(n)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(lines))
	for _, ln := range lines {
		var m map[string]any
		if err := json.Unmarshal(ln, &m); err != nil {
			continue // tolerate partial/corrupt lines
		}
		out = append(out, m)
	}
	return out, nil
}

// Close flushes and closes the log file.
func (l *RequestLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.Close()
}

// Prune drops entries older than the retention window now.
func (l *RequestLog) Prune() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pruneLocked()
}

// SetRetention changes the window used by Prune and appends. d <= 0 means the
// default window.
func (l *RequestLog) SetRetention(d time.Duration) {
	if d <= 0 {
		d = DefaultRetentionDays * 24 * time.Hour
	}
	l.mu.Lock()
	l.retention = d
	l.mu.Unlock()
}

// Purge empties the ring. The replacement is written to a temp file in the same
// directory and renamed over the log, so a crash leaves either the old or the
// empty file, never a partial one.
func (l *RequestLog) Purge() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	dir := filepath.Dir(l.path)
	tmp, err := os.CreateTemp(dir, filepath.Base(l.path)+".purge-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := l.f.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, l.path); err != nil {
		os.Remove(tmpName)
		// Reopen the original so the ring keeps working.
		if f, oerr := os.OpenFile(l.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600); oerr == nil {
			l.f = f
		}
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	l.f = f
	l.size = 0
	return nil
}

// SetBodiesRetention sets how long captured bodies are kept (settings
// bodiesRetentionHours). It applies to the bodies ring only; requests.log keeps
// its own window. d <= 0 falls back to DefaultBodiesRetention.
func (s *Store) SetBodiesRetention(d time.Duration) {
	if d <= 0 {
		d = DefaultBodiesRetention
	}
	s.mu.Lock()
	s.bodiesRetention = d
	s.mu.Unlock()
	if s.Bodies != nil {
		s.Bodies.SetRetention(d)
	}
}

// Prune applies the retention window to both rings now, without requiring an
// append. It is what the retention ticker runs.
func (s *Store) Prune() error {
	var errs []error
	if s.Log != nil {
		if err := s.Log.Prune(); err != nil {
			errs = append(errs, fmt.Errorf("requests.log: %w", err))
		}
	}
	if s.Bodies != nil {
		if err := s.Bodies.Prune(); err != nil {
			errs = append(errs, fmt.Errorf("request_bodies.log: %w", err))
		}
	}
	return errors.Join(errs...)
}

// StartRetention prunes both rings every `every` until ctx is cancelled. Older
// behaviour pruned only on append, so disabling capture left expired data on
// disk forever.
func (s *Store) StartRetention(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = time.Hour
	}
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := s.Prune(); err != nil {
					log.Printf("store: retention prune: %v", err)
				}
			}
		}
	}()
}

// PurgeBodies empties request_bodies.log. It is called when captureBodies is
// turned off so previously captured prompts do not linger.
func (s *Store) PurgeBodies() error {
	if s.Bodies == nil {
		return nil
	}
	return s.Bodies.Purge()
}
