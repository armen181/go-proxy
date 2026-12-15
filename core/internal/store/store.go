// Package store implements local non-secret persistence: the request log
// (JSONL ring buffer capped at 5 MB), the captured request-body log (M2,
// JSONL ring buffer capped at 64 MB by default) and the last-known quota
// snapshot (state.json) that lets the tray/dashboard show correct data before
// the first poll completes.
package store

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// ErrRecordTooLarge is returned when a record exceeds half the ring cap.
var ErrRecordTooLarge = errors.New("store: record too large for ring")

// readFile and rewriteWrite are indirections so tests can count full-file
// reads and inject write failures.
var readFile = os.ReadFile

var rewriteWrite = func(f *os.File, b []byte) error {
	_, err := f.Write(b)
	return err
}

// DefaultRetentionDays is how long request history is kept (30 days). Entries
// older than this are pruned on append.
const DefaultRetentionDays = 30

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
	Log    *RequestLog
	Bodies *RequestLog
	// Ledger is the durable per-day usage ledger (budgets, local usage
	// windows). It survives restarts and is flushed on Close.
	Ledger  *UsageLedger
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
		_ = reqLog.Close()
		return nil, err
	}
	ledger, err := openLedgerSeeded(filepath.Join(dataDir, ledgerFileName), reqLog)
	if err != nil {
		_ = reqLog.Close()
		_ = bodies.Close()
		return nil, err
	}
	return &Store{Log: reqLog, Bodies: bodies, Ledger: ledger, dataDir: dataDir, bodiesRetention: DefaultBodiesRetention}, nil
}

// openLedgerSeeded opens the durable usage ledger. When the ledger file does
// not exist yet (first start after upgrading), it is seeded once from the
// request log so month-to-date budget usage carries over. A malformed ledger
// is moved aside (never deleted) and rebuilt from the log.
func openLedgerSeeded(path string, reqLog *RequestLog) (*UsageLedger, error) {
	_, statErr := os.Stat(path)
	fresh := os.IsNotExist(statErr)
	ledger, err := OpenLedger(path)
	if err != nil {
		aside := fmt.Sprintf("%s.corrupt-%d", path, time.Now().Unix())
		if rerr := os.Rename(path, aside); rerr != nil {
			return nil, fmt.Errorf("usage ledger unreadable and could not be moved aside: %w", rerr)
		}
		log.Printf("store: usage ledger unreadable (%v); moved to %s and rebuilding from requests.log", err, aside)
		fresh = true
		if ledger, err = OpenLedger(path); err != nil {
			return nil, err
		}
	}
	if fresh {
		recs, rerr := reqLog.Recent(0)
		if rerr != nil {
			log.Printf("store: seed usage ledger: %v", rerr)
		}
		for i := range recs {
			ledger.Add(recs[i])
		}
		ledger.dirty = true
		if ferr := ledger.Flush(); ferr != nil {
			return nil, ferr
		}
	}
	return ledger, nil
}

// Close flushes and closes both logs.
func (s *Store) Close() error {
	if s.Ledger != nil {
		_ = s.Ledger.Flush()
	}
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
	s.mu.Lock()
	cur := s.Bodies
	retention := s.bodiesRetention
	s.mu.Unlock()
	if cur == nil {
		return nil
	}
	if retention <= 0 {
		retention = DefaultBodiesRetention
	}
	// Open the replacement first: if that fails the live log keeps serving.
	l, err := NewRequestLogWithRetention(filepath.Join(s.dataDir, "request_bodies.log"), max, retention)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.Bodies = l
	s.mu.Unlock()
	return cur.Close()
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
	// RouteModel is the provider-scoped model id the request was routed with
	// (for example "open-design/deepseek-v4.1-flash"). A replay re-pins to it.
	// Empty for records written before this field existed.
	RouteModel string `json:"routeModel,omitempty"`
	// Redacted marks a stored body that the redactor changed. It is not what
	// the client sent, so it cannot be replayed (ErrBodyRedacted).
	Redacted bool `json:"redacted,omitempty"`
}

// ErrBodyRedacted is returned when a replay is requested for a body whose
// stored copy was redacted.
var ErrBodyRedacted = errors.New("body was redacted; replay unavailable")

// AppendBody writes one captured request body to the bodies ring.
func (s *Store) AppendBody(rec BodyRecord) error {
	if s.Bodies == nil {
		return nil
	}
	// Bodies never touch the request log; the ring cap + retention are the
	// same trim logic as requests.log.
	err := s.Bodies.AppendRaw(rec)
	if errors.Is(err, ErrRecordTooLarge) {
		// Oversized bodies are dropped by design (they would thrash the ring).
		log.Printf("store: dropped oversized request body (%d bytes)", len(rec.RequestJSON))
		return nil
	}
	return err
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
//
// Invariants:
//   - oldest is the time of the earliest record in the file (zero = unknown).
//     Appends consult it instead of re-reading the file. A full rewrite runs
//     only when oldest is past the retention cutoff (at most once per
//     pruneInterval), or when the file is over its cap.
//   - Rewrites are atomic: the new content goes to a temp file in the same
//     directory and is renamed over the log. The live handle is swapped only
//     after the rename succeeds, so a failed rewrite leaves appends working.
type RequestLog struct {
	mu        sync.Mutex
	path      string
	max       int64
	retention time.Duration
	f         *os.File
	size      int64
	oldest    time.Time
	lastPrune time.Time
}

const (
	// pruneCheckMinSize: below this size the retention scan is skipped.
	pruneCheckMinSize = 64 * 1024
	// pruneInterval bounds how often an append may trigger a full rewrite.
	pruneInterval = 10 * time.Minute
	// openProbeMax bounds how much of the file is read to seed oldest on open.
	openProbeMax = 1 << 20
)

// NewRequestLog opens (or creates) the log file.
func NewRequestLog(path string, maxBytes int64) (*RequestLog, error) {
	return NewRequestLogWithRetention(path, maxBytes, DefaultRetentionDays*24*time.Hour)
}

// NewRequestLogWithRetention opens the log with an explicit retention window.
// A torn last line (crash mid-write) is cut off so the next record starts on a
// fresh line; every complete record is kept.
func NewRequestLogWithRetention(path string, maxBytes int64, retention time.Duration) (*RequestLog, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxLogBytes
	}
	if retention <= 0 {
		retention = DefaultRetentionDays * 24 * time.Hour
	}
	l := &RequestLog{path: path, max: maxBytes, retention: retention, f: f}
	if err := l.repairTornTail(); err != nil {
		_ = f.Close()
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	l.size = st.Size()
	l.oldest = probeOldest(path, l.size)
	return l, nil
}

// repairTornTail truncates the file to its last newline when the file does not
// end in one. Scans backwards in chunks, so a long torn line costs no more
// than the line itself.
func (l *RequestLog) repairTornTail() error {
	st, err := l.f.Stat()
	if err != nil {
		return err
	}
	size := st.Size()
	if size == 0 {
		return nil
	}
	last := make([]byte, 1)
	if _, err := l.f.ReadAt(last, size-1); err != nil {
		return err
	}
	if last[0] == '\n' {
		return nil
	}
	const chunk = 64 << 10
	var cut int64
	for end := size; end > 0; {
		start := end - chunk
		if start < 0 {
			start = 0
		}
		b := make([]byte, end-start)
		if _, err := l.f.ReadAt(b, start); err != nil {
			return err
		}
		if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
			cut = start + int64(i) + 1
			break
		}
		end = start
	}
	return l.f.Truncate(cut)
}

// probeOldest reads at most openProbeMax bytes from the head of the file and
// returns the time of its first record (zero when unknown).
func probeOldest(path string, size int64) time.Time {
	if size == 0 {
		return time.Time{}
	}
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}
	}
	defer func() { _ = f.Close() }()
	n := size
	if n > openProbeMax {
		n = openProbeMax
	}
	buf := make([]byte, n)
	m, _ := io.ReadFull(f, buf)
	return firstLineTime(buf[:m])
}

// firstLineTime returns the record time of the first line in b (zero when b
// has no parseable first line).
func firstLineTime(b []byte) time.Time {
	if len(b) == 0 {
		return time.Time{}
	}
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		b = b[:i]
	}
	return lineTime(b)
}

// Append records one request. Entries older than the retention window are
// pruned (when due), and if the file would exceed the size cap it is trimmed
// to the most recent half before the append lands.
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
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if int64(len(data)) > l.max/2 {
		return ErrRecordTooLarge
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.ensureOpenLocked(); err != nil {
		return err
	}
	if l.pruneDueLocked(time.Now()) {
		if err := l.pruneLocked(); err != nil {
			return err
		}
	}
	if l.size+int64(len(data)) > l.max {
		if err := l.trimLocked(); err != nil {
			return err
		}
	}
	wasEmpty := l.size == 0
	n, err := l.f.Write(data)
	if err != nil {
		return err
	}
	l.size += int64(n)
	if wasEmpty {
		l.oldest = firstLineTime(data)
	}
	return nil
}

// ensureOpenLocked reopens the handle when a failed rewrite left it closed.
func (l *RequestLog) ensureOpenLocked() error {
	if l.f != nil {
		return nil
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	l.f = f
	return nil
}

// pruneDueLocked reports whether an append should run the retention scan. It
// never reads the file: it uses the in-memory oldest timestamp.
func (l *RequestLog) pruneDueLocked(now time.Time) bool {
	if l.size <= pruneCheckMinSize {
		return false
	}
	if !l.lastPrune.IsZero() && now.Sub(l.lastPrune) < pruneInterval {
		return false
	}
	if l.oldest.IsZero() {
		return true // unknown: check, the rewrite re-establishes oldest
	}
	return l.oldest.Before(now.Add(-l.retention))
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
	now := time.Now()
	l.lastPrune = now
	cutoff := now.Add(-l.retention)
	data, err := readFile(l.path)
	if err != nil {
		return err
	}
	// Fast path: check the first line's timestamp.
	if t := firstLineTime(data); !t.IsZero() && t.After(cutoff) {
		l.oldest = t
		return nil
	}
	var keep []byte
	for len(data) > 0 {
		idx := bytes.IndexByte(data, '\n')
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
	return l.rewriteLocked(keep)
}

// trimLocked rewrites the file keeping only the most recent half of the cap.
func (l *RequestLog) trimLocked() error {
	data, err := readFile(l.path)
	if err != nil {
		return err
	}
	return l.rewriteLocked(trimKeep(data, l.max/2))
}

// trimKeep returns the complete lines of data that fit in keepBytes, starting
// at the first newline at or after the cut point. When no complete line fits,
// it keeps nothing.
func trimKeep(data []byte, keepBytes int64) []byte {
	if int64(len(data)) <= keepBytes {
		return data
	}
	start := int64(len(data)) - keepBytes
	if start > 0 && data[start-1] == '\n' {
		return data[start:]
	}
	idx := bytes.IndexByte(data[start:], '\n')
	if idx < 0 {
		return nil
	}
	return data[start+int64(idx)+1:]
}

// rewriteLocked atomically replaces the log with keep (nil empties it). The
// content goes to a temp file in the same directory, is synced, then renamed
// over the log. The old handle stays in use until the rename has succeeded, so
// an error before that leaves appends working. If the reopen fails after the
// rename, l.f stays nil and ensureOpenLocked retries on the next append.
func (l *RequestLog) rewriteLocked(keep []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(l.path), filepath.Base(l.path)+".rewrite-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if err := rewriteWrite(tmp, keep); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, l.path); err != nil {
		return err
	}
	committed = true
	if l.f != nil {
		// The rewritten file is already committed; the old handle is replaced below.
		_ = l.f.Close()
	}
	l.f, err = os.OpenFile(l.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		l.f = nil
	}
	l.size = int64(len(keep))
	l.oldest = firstLineTime(keep)
	return err
}

// readAllLines returns all non-empty JSONL lines (newest first, capped at n
// when n > 0).
func (l *RequestLog) readAllLines(n int) ([][]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.Open(l.path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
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
	if l.f == nil {
		return nil
	}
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

// Purge empties the ring atomically (see rewriteLocked).
func (l *RequestLog) Purge() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rewriteLocked(nil)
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
