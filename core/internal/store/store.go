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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goproxy/goproxy-core/internal/atomicfile"
	"github.com/goproxy/goproxy-core/internal/guard"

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

// readFile, appendWrite and rewriteWrite are indirections so tests can count
// full-file reads and inject write failures.
var readFile = os.ReadFile

var appendWrite = (*os.File).Write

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
	// ErrorsClearedAt is the operator's "Clear errors" mark: failures from
	// before it no longer count. Filled in by SaveState from the store.
	ErrorsClearedAt time.Time `json:"errorsClearedAt,omitzero"`
	// ContextRatios is what the context guard learned per model: real tokens
	// per estimated token. Filled in by SaveState from the store.
	ContextRatios map[string]float64 `json:"contextRatios,omitempty"`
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

// RequestTry is one upstream attempt for a request.
type RequestTry struct {
	AccountID  string `json:"accountId,omitempty"`
	Provider   string `json:"provider,omitempty"`
	Status     int    `json:"status,omitempty"`
	Error      string `json:"error,omitempty"`
	RequestID  string `json:"requestId,omitempty"`
	DurationMS int64  `json:"durationMs,omitempty"`
}

// ContextGuardRecord describes what the context guard did for a request.
type ContextGuardRecord struct {
	EstBefore    int  `json:"estBefore,omitempty"`
	EstAfter     int  `json:"estAfter,omitempty"`
	Limit        int  `json:"limit,omitempty"`
	Budget       int  `json:"budget,omitempty"`
	DroppedMsgs  int  `json:"droppedMsgs,omitempty"`
	DroppedUnits int  `json:"droppedUnits,omitempty"`
	Overflow     bool `json:"overflow,omitempty"`
	Retried      bool `json:"retried,omitempty"`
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
	// CacheHit is read from old request-log lines only. The response cache
	// was removed; nothing sets it any more.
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
	// Mirrored is read from old request-log lines only. Traffic mirroring was
	// removed; nothing sets it any more.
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
	// ImagesShrunk is the number of screenshots replaced by a smaller version
	// in this request's forwarded body (settings.shrinkImages). 0 = none.
	ImagesShrunk int `json:"imagesShrunk,omitempty"`
	// ImageBytesSaved is the decoded image bytes removed by shrinking.
	ImageBytesSaved int64 `json:"imageBytesSaved,omitempty"`
	// SessionID / ParentSessionID are the opencode session headers
	// (x-opencode-session-id / x-opencode-parent-session-id) when present.
	SessionID       string `json:"sessionId,omitempty"`
	ParentSessionID string `json:"parentSessionId,omitempty"`
	// SentAt is when the answered request went to the provider, after any wait
	// for peak hours or quota. See Sent.
	SentAt time.Time `json:"sentAt,omitzero"`
	// FirstTokenMS is the time from the request start to the first text,
	// reasoning or tool call of a streamed reply (after any pause hold).
	FirstTokenMS int64 `json:"firstTokenMs,omitempty"`
	// GenerationMS is the time from the first to the last token of a streamed
	// reply. Records from before it was measured have none.
	GenerationMS int64 `json:"generationMs,omitempty"`
	// UnseenTokens are output tokens that were not part of the reply:
	// reasoning the provider only counts. They are no measure of speed.
	UnseenTokens int `json:"unseenTokens,omitempty"`
	// SpeedTPS is TPS, for clients that show one request.
	SpeedTPS float64 `json:"speedTps,omitempty"`
	// PausedMS is the time the request was held for peak/pause hours.
	PausedMS int64 `json:"pausedMs,omitempty"`
	// Stream reports whether the client asked for a streamed reply.
	Stream bool `json:"stream,omitempty"`
	// Count is how many requests a summary record stands for (hourly
	// totals, see History). 0 means 1; request-list records never set it.
	Count int `json:"count,omitempty"`
	// Tries are the upstream attempts made for this request (account, status,
	// duration, response ids and error), for the request drill-down.
	Tries []RequestTry `json:"tries,omitempty"`
	// ContextGuard records an estimator cut (or a tighten-and-retry after an
	// upstream context-length 400), when one happened.
	ContextGuard *ContextGuardRecord `json:"contextGuard,omitempty"`
	// ErrorCleared marks a failure from before the operator's "Clear errors"
	// (Store.SetErrorsClearedAt). It is set on the copies the store hands out
	// and never saved; see Failed.
	ErrorCleared bool `json:"-"`
	// hourly marks a summary record built from the hourly totals. It has no
	// ID, latency or session, and is never stored.
	hourly bool
	// hourEnd is the end of the hour a summary record stands for.
	hourEnd time.Time
}

// Sent is when the provider got the request: the time that decides its price
// and the usage window it counts in.
func (r *RequestRecord) Sent() time.Time {
	if r.SentAt.IsZero() {
		return r.Time
	}
	return r.SentAt
}

// Failovers is how often the request went on to another account. A second try
// on the same account is none.
func (r *RequestRecord) Failovers() int {
	n := 0
	for i := 1; i < len(r.Tries); i++ {
		if r.Tries[i].AccountID != r.Tries[i-1].AccountID {
			n++
		}
	}
	return n
}

// StatusClientLeft is the status of a request that ended before its answer
// because the client went away or somebody pressed Cancel. It is neither a
// success nor a failure.
const StatusClientLeft = 499

// FailedStatus reports whether a request with this status failed.
func FailedStatus(code int) bool {
	return (code < 200 || code >= 400) && code != StatusClientLeft
}

// Failed reports a failed request that was not cleared.
// Totals, series, provider windows and health count only these.
func (r *RequestRecord) Failed() bool {
	return !r.ErrorCleared && FailedStatus(r.Status)
}

// Requests is the number of requests the record stands for (Count, 0 = 1).
func (r RequestRecord) Requests() int {
	if r.Count <= 0 {
		return 1
	}
	return r.Count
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
	Reasoning       int    `json:"reasoning,omitempty"` // part of Output, when reported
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
	bodyQ  *bodyQueue
	// Ledger is the durable per-day usage ledger (budgets, local usage
	// windows). It survives restarts and is flushed on Close.
	Ledger *UsageLedger
	// Hours holds the hourly usage totals (usage-hours.jsonl), see History.
	Hours   *HourLog
	dataDir string
	mu      sync.Mutex
	// modeMu serialises SetMode and SetBodiesMax, the two calls that change
	// how the logs are held.
	modeMu sync.Mutex
	// bodiesRetention is the bodies-ring window (zero = DefaultBodiesRetention).
	bodiesRetention time.Duration
	// Throttled state.json writes (see SaveStateThrottled). stateKey is the
	// canonical form of what is on disk (SavedAt cleared); statePending is the
	// newest snapshot not yet written.
	stateKey        []byte
	statePending    []byte
	statePendingKey []byte
	stateLast       time.Time
	stateEvery      time.Duration
	// errorsClearedAt is the "Clear errors" mark in Unix nanoseconds (0 = none).
	errorsClearedAt atomic.Int64

	ratioMu sync.Mutex
	ratios  map[string]float64 // by model (see SetContextRatio)
	// recent is a small in-memory ring of the newest request records (newest
	// first), so /api/state can read them without re-scanning requests.log.
	recentMu sync.RWMutex
	recent   []RequestRecord
}

const recentRingMax = 1000

// The names of the request list and the state in the data folder.
const (
	requestsFileName = "requests.log"
	stateFileName    = "state.json"
)

// DefaultBodiesRetention is how long captured request bodies are kept unless
// settings.bodiesRetentionHours says otherwise (24 h).
const DefaultBodiesRetention = 24 * time.Hour

// New opens (or creates) the store in dataDir. Files: requests.log,
// request_bodies.log, state.json.
func New(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	reqLog, err := NewRequestLog(filepath.Join(dataDir, requestsFileName), DefaultMaxLogBytes)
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
	seed := func() []RequestRecord {
		recs, rerr := reqLog.Recent(0)
		if rerr != nil {
			log.Printf("store: seed usage hours: %v", rerr)
		}
		return recs
	}
	hours, err := openHourLog(filepath.Join(dataDir, hoursFileName), seed, time.Now())
	if err != nil {
		_ = reqLog.Close()
		_ = bodies.Close()
		return nil, err
	}
	st := &Store{Log: reqLog, Bodies: bodies, bodyQ: newBodyQueue(), Ledger: ledger, Hours: hours, dataDir: dataDir, bodiesRetention: DefaultBodiesRetention, stateEvery: normalStateEvery}
	if recs, rerr := reqLog.Recent(recentRingMax); rerr == nil {
		st.recent = recs
	}
	return st, nil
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

// Recent returns up to n newest request records from the in-memory ring. With
// n == 0 (or a request larger than the ring) it falls back to the log.
func (s *Store) Recent(n int) ([]RequestRecord, error) {
	if s == nil {
		return nil, nil
	}
	if n <= 0 {
		if s.Log == nil {
			return nil, nil
		}
		return s.Log.Recent(n)
	}
	s.recentMu.RLock()
	if n <= recentRingMax && len(s.recent) > 0 {
		k := n
		if k > len(s.recent) {
			k = len(s.recent)
		}
		out := append([]RequestRecord(nil), s.recent[:k]...)
		s.recentMu.RUnlock()
		return out, nil
	}
	s.recentMu.RUnlock()
	if s.Log == nil {
		return nil, nil
	}
	return s.Log.Recent(n)
}

func (s *Store) pushRecent(rec RequestRecord) {
	s.recentMu.Lock()
	s.recent = append([]RequestRecord{rec}, s.recent...)
	if len(s.recent) > recentRingMax {
		s.recent = s.recent[:recentRingMax]
	}
	s.recentMu.Unlock()
}

// Flush writes the usage totals and the state that wait for their interval.
func (s *Store) Flush() {
	if s.Ledger != nil {
		if err := s.Ledger.Flush(); err != nil {
			log.Printf("store: usage ledger flush: %v", err)
		}
	}
	if err := s.Hours.Flush(); err != nil {
		log.Printf("store: usage hours flush: %v", err)
	}
	if err := s.flushStatePending(); err != nil {
		log.Printf("store: state flush: %v", err)
	}
}

// Close flushes the ledger and any pending state snapshot, then closes both
// logs. Memory-held log records are not written; they are lost on restart by
// design in low-write mode.
func (s *Store) Close() error {
	s.Flush()
	s.bodyQ.wait()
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
	s.modeMu.Lock()
	defer s.modeMu.Unlock()
	s.mu.Lock()
	cur := s.Bodies
	retention := s.bodiesRetention
	s.mu.Unlock()
	if cur == nil {
		return nil
	}
	if cur.inMemory() {
		// The memory backend has no file to reopen; only the cap changes.
		cur.setMax(max)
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
	// RequestGz is RequestJSON gzip-compressed, as written by AppendBody.
	// Records written before compression carry RequestJSON only. GetBody
	// unpacks it into RequestJSON and clears this field.
	RequestGz []byte `json:"requestGz,omitempty"`
}

// ErrBodyRedacted is returned when a replay is requested for a body whose
// stored copy was redacted.
var ErrBodyRedacted = errors.New("body was redacted; replay unavailable")

// AppendBody writes one captured request body to the bodies ring. The body is
// stored gzip-compressed (RequestGz); GetBody and RecentRaw hand it back plain.
func (s *Store) AppendBody(rec BodyRecord) error {
	if s.Bodies == nil {
		return nil
	}
	gz, err := gzipBytes(rec.RequestJSON)
	if err != nil {
		return err
	}
	stored := rec
	stored.RequestJSON = nil
	stored.RequestGz = gz
	// Bodies never touch the request log; the ring cap + retention are the
	// same trim logic as requests.log.
	err = s.Bodies.AppendRaw(stored)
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
	s.bodyQ.wait()
	var rec BodyRecord
	found := false
	needle := []byte(id)
	err := s.Bodies.Find(func(line []byte) bool {
		if !bytes.Contains(line, needle) {
			return false // cheap: most lines are large and not the one
		}
		rec = BodyRecord{}
		found = json.Unmarshal(line, &rec) == nil && rec.ID == id
		return found
	})
	if err != nil || !found {
		return BodyRecord{}, false
	}
	if len(rec.RequestGz) > 0 {
		raw, err := gunzipBytes(rec.RequestGz)
		if err != nil {
			return BodyRecord{}, false
		}
		rec.RequestJSON, rec.RequestGz = raw, nil
	}
	return rec, true
}

// SaveState writes the snapshot to state.json (atomic rename) at once.
func (s *Store) SaveState(snap StateSnapshot) error {
	snap.ErrorsClearedAt = s.ErrorsClearedAt()
	snap.ContextRatios = s.contextRatios()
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
	if err := s.writeStateFileLocked(data, stateKeyOf(snap)); err != nil {
		return err
	}
	s.statePending = nil
	return nil
}

// writeStateFileLocked writes data to state.json and records key as what is
// now on disk.
func (s *Store) writeStateFileLocked(data, key []byte) error {
	path := filepath.Join(s.dataDir, stateFileName)
	_ = atomicfile.Backup(path)
	if err := atomicfile.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	s.stateKey = key
	s.stateLast = time.Now()
	return nil
}

// stateKeyOf is the canonical form of a snapshot without its SavedAt stamp.
// Two snapshots with the same key differ only in when they were taken.
func stateKeyOf(snap StateSnapshot) []byte {
	snap.SavedAt = time.Time{}
	if snap.Version == 0 {
		snap.Version = 1
	}
	key, err := json.Marshal(snap)
	if err != nil {
		return nil
	}
	return key
}

// LoadState reads the last-known state.json (empty snapshot when absent).
func (s *Store) LoadState() (StateSnapshot, error) {
	var snap StateSnapshot
	path := filepath.Join(s.dataDir, stateFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return snap, nil
		}
		return snap, err
	}
	if err := json.Unmarshal(data, &snap); err != nil {
		// Keep the corrupt file for inspection and try the last good copy.
		aside := fmt.Sprintf("%s.corrupt-%d", path, time.Now().Unix())
		if rerr := os.Rename(path, aside); rerr == nil {
			log.Printf("WARN store: state.json is corrupt (%v); kept as %s", err, aside)
		} else {
			log.Printf("WARN store: state.json is corrupt (%v); could not move it aside: %v", err, rerr)
		}
		if bak, berr := os.ReadFile(path + ".bak"); berr == nil {
			var bsnap StateSnapshot
			if uerr := json.Unmarshal(bak, &bsnap); uerr == nil {
				log.Printf("WARN store: loaded state.json.bak instead")
				snap = bsnap
			} else {
				return snap, fmt.Errorf("corrupt state.json: %w", err)
			}
		} else {
			return snap, fmt.Errorf("corrupt state.json: %w", err)
		}
	}
	s.mu.Lock()
	s.stateKey = stateKeyOf(snap)
	s.mu.Unlock()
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
	max       int64 // file cap in normal mode
	memMax    int64 // memory cap in low-write mode (0 = max)
	retention time.Duration
	f         *os.File
	size      int64
	oldest    time.Time
	lastPrune time.Time
	// mem is true in low-write mode: the content lives in buf and the file is
	// not touched (it stays on disk, unchanged, until the mode goes back).
	mem bool
	buf []byte
	// gen counts the times the file was replaced, so that a clean-up working
	// without the lock notices that its copy is out of date.
	gen int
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
	l.mu.Lock()
	defer l.mu.Unlock()
	if int64(len(data)) > l.capLocked()/2 {
		return ErrRecordTooLarge
	}
	return l.appendLocked(data)
}

// appendLocked adds one complete line. Prune and trim run first when due; the
// file handle is used only in normal mode.
func (l *RequestLog) appendLocked(data []byte) error {
	if !l.mem {
		if err := l.ensureOpenLocked(); err != nil {
			return err
		}
	}
	if l.pruneDueLocked(time.Now()) {
		if err := l.pruneLocked(); err != nil {
			return err
		}
	}
	if l.size+int64(len(data)) > l.capLocked() {
		if err := l.trimLocked(); err != nil {
			return err
		}
	}
	wasEmpty := l.size == 0
	if l.mem {
		l.growLocked(len(data))
		l.buf = append(l.buf, data...)
		l.size = int64(len(l.buf))
	} else {
		n, err := appendWrite(l.f, data)
		if err != nil {
			// A full disk may take a part of the line. The next record would
			// land on the same line and be lost with it.
			_ = l.f.Truncate(l.size)
			return err
		}
		l.size += int64(n)
	}
	if wasEmpty {
		l.oldest = plausibleTime(firstLineTime(data))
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
	if l.mem {
		l.buf, _ = keepLinesInPlace(l.buf, cutoff)
		l.size = int64(len(l.buf))
		l.oldest = plausibleTime(firstLineTime(l.buf))
		return nil
	}
	if l.freshLocked(cutoff) {
		return nil
	}
	data, err := readFile(l.path)
	if err != nil {
		return err
	}
	keep, dropped := keepLinesInPlace(data, cutoff)
	if dropped == 0 {
		// Nothing expired: leave the file alone (no write for a no-op prune).
		l.oldest = plausibleTime(firstLineTime(keep))
		return nil
	}
	return l.rewriteLocked(keep)
}

// freshLocked reports that nothing can be expired: records come in order, and
// the first one is recent.
func (l *RequestLog) freshLocked(cutoff time.Time) bool {
	return l.size == 0 || l.oldest.After(cutoff)
}

// keepLinesInPlace keeps the lines that are not expired (see keepLine), moving
// them to the front of data. It returns the kept prefix and how many lines were
// dropped. Only the buffer it is given is used; no second copy is made.
func keepLinesInPlace(data []byte, cutoff time.Time) ([]byte, int) {
	w, dropped := 0, 0
	for r := 0; r < len(data); {
		next := len(data)
		end := len(data)
		if i := bytes.IndexByte(data[r:], '\n'); i >= 0 {
			end = r + i
			next = end + 1
		}
		line := data[r:end]
		switch {
		case len(line) == 0:
		case keepLine(line, cutoff):
			w += copy(data[w:], data[r:next])
		default:
			dropped++
		}
		r = next
	}
	return data[:w], dropped
}

// keepLine reports whether a record survives retention. A record whose time
// is unknown (zero, or before plausibleYear) is kept: it leaves only through
// the size cap, so a clock that was wrong at boot cannot empty the log.
func keepLine(line []byte, cutoff time.Time) bool {
	t := lineTime(line)
	return plausibleTime(t).IsZero() || t.After(cutoff)
}

// trimLocked rewrites the file keeping only the most recent half of the cap.
func (l *RequestLog) trimLocked() error {
	if l.mem {
		// In place: the newest half moves to the front, so no second buffer
		// is allocated and the cost is paid once per half cap of appends.
		n := copy(l.buf, trimKeep(l.buf, l.capLocked()/2))
		l.buf = l.buf[:n]
		l.size = int64(n)
		l.oldest = plausibleTime(firstLineTime(l.buf))
		return nil
	}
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
	if err := l.writeAtomicLocked(keep); err != nil {
		return err
	}
	return l.reopenLocked(int64(len(keep)), plausibleTime(firstLineTime(keep)))
}

// reopenLocked goes over to the file that was just put in place of the log.
func (l *RequestLog) reopenLocked(size int64, oldest time.Time) error {
	if l.f != nil {
		_ = l.f.Close() // the replaced file
	}
	var err error
	l.f, err = os.OpenFile(l.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		l.f = nil
	}
	l.gen++
	l.size, l.oldest = size, oldest
	return err
}

// writeAtomicLocked replaces the file with keep via a synced temp file and a
// rename. It leaves the handle and the counters alone, so a failure at any
// step leaves the log as it was.
func (l *RequestLog) writeAtomicLocked(keep []byte) error {
	tmp, err := l.newFile(keep)
	if err != nil {
		return err
	}
	return l.replaceWith(tmp)
}

// newFile writes b to a synced temp file next to the log.
func (l *RequestLog) newFile(b []byte) (*os.File, error) {
	tmp, err := os.CreateTemp(filepath.Dir(l.path), filepath.Base(l.path)+".rewrite-*")
	if err != nil {
		return nil, err
	}
	if err = rewriteWrite(tmp, b); err == nil {
		err = tmp.Sync()
	}
	if err != nil {
		dropFile(tmp)
		return nil, err
	}
	return tmp, nil
}

func dropFile(tmp *os.File) {
	_ = tmp.Close()
	_ = os.Remove(tmp.Name())
}

// replaceWith closes tmp and puts it in place of the log. On an error tmp is
// gone and the log is as it was.
func (l *RequestLog) replaceWith(tmp *os.File) error {
	err := tmp.Close()
	if err == nil {
		err = os.Rename(tmp.Name(), l.path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// readAllLines returns all non-empty JSONL lines (newest first, capped at n
// when n > 0).
func (l *RequestLog) readAllLines(n int) ([][]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.readAllLinesLocked(n)
}

// readAllLinesLocked reads from whichever backend is active, newest first.
func (l *RequestLog) readAllLinesLocked(n int) ([][]byte, error) {
	var lines [][]byte
	if l.mem {
		lines = splitLines(l.buf)
	} else {
		f, err := os.Open(l.path)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 64<<20)
		for sc.Scan() {
			lines = append(lines, append([]byte(nil), sc.Bytes()...))
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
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

// splitLines copies the non-empty lines of data.
func splitLines(data []byte) [][]byte {
	var lines [][]byte
	for len(data) > 0 {
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			data = nil
		}
		if len(line) > 0 {
			lines = append(lines, append([]byte(nil), line...))
		}
	}
	return lines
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
		if rec.SpeedTPS == 0 {
			rec.SpeedTPS = rec.TPS() // written by an older version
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
		expandGzBody(m)
		out = append(out, m)
	}
	return out, nil
}

// expandGzBody turns a stored requestGz (base64 of gzip) back into requestJson
// (base64 of the plain body), the shape exports have always had.
func expandGzBody(m map[string]any) {
	g, ok := m["requestGz"].(string)
	if !ok {
		return
	}
	delete(m, "requestGz")
	gz, err := base64.StdEncoding.DecodeString(g)
	if err != nil {
		return
	}
	raw, err := gunzipBytes(gz)
	if err != nil {
		return
	}
	m["requestJson"] = base64.StdEncoding.EncodeToString(raw)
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

// Prune drops entries older than the retention window now. The bodies log can
// be large and a memory card slow, so the file is read and written without the
// lock: requests go on being recorded. What they add meanwhile is copied over
// at the end.
func (l *RequestLog) Prune() error {
	l.mu.Lock()
	cutoff := time.Now().Add(-l.retention)
	if l.mem || l.freshLocked(cutoff) {
		defer l.mu.Unlock()
		return l.pruneLocked()
	}
	l.lastPrune = time.Now()
	size, gen := l.size, l.gen
	l.mu.Unlock()

	data, err := readFile(l.path)
	if err != nil {
		return err
	}
	if int64(len(data)) < size {
		return nil // replaced since
	}
	keep, dropped := keepLinesInPlace(data[:size], cutoff)
	if dropped == 0 {
		return nil
	}
	tmp, err := l.newFile(keep)
	if err != nil {
		return err
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.mem || l.gen != gen || l.f == nil {
		dropFile(tmp) // emptied, trimmed or moved to memory since: next time
		return nil
	}
	added := make([]byte, l.size-size)
	if _, err = l.f.ReadAt(added, size); err == nil {
		_, err = tmp.Write(added)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if err != nil {
		dropFile(tmp)
		return err
	}
	if err := l.replaceWith(tmp); err != nil {
		return err
	}
	first := keep
	if len(first) == 0 {
		first = added
	}
	return l.reopenLocked(int64(len(keep)+len(added)), plausibleTime(firstLineTime(first)))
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
	if l.mem {
		l.buf = nil
		l.size = 0
		l.oldest = time.Time{}
		return nil
	}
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
				guard.Do("store retention", func() {
					if err := s.Prune(); err != nil {
						log.Printf("store: retention prune: %v", err)
					}
				})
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
	s.bodyQ.drop()
	return s.Bodies.Purge()
}
