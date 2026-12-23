package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// ledgerFileName is the durable ledger inside the data dir.
const ledgerFileName = "usage-ledger.json"

// ledgerFlushNormal and ledgerFlushLowWrite bound how often the flusher may
// rewrite the ledger. Close always flushes, so a crash loses at most this long.
const (
	ledgerFlushNormal   = 60 * time.Second
	ledgerFlushLowWrite = 30 * time.Minute
)

const (
	// ledgerRetainDays is how many UTC days are kept on load and flush.
	ledgerRetainDays = 400
	ledgerDayLayout  = "2006-01-02"
)

// LedgerKey is one accounting bucket: a UTC day, user, account and model.
type LedgerKey struct {
	Day       string // "2006-01-02", UTC
	UserID    string
	AccountID string
	Model     string
}

// LedgerValue is the sum of the requests in one bucket.
type LedgerValue struct {
	Requests   int64   `json:"requests"`
	Input      int64   `json:"input"`
	Output     int64   `json:"output"`
	CacheRead  int64   `json:"cacheRead"`
	CacheWrite int64   `json:"cacheWrite"`
	Cost       float64 `json:"cost"`
}

// LedgerTotals is the sum of a range of buckets.
type LedgerTotals struct {
	Requests   int64   `json:"requests"`
	Input      int64   `json:"input"`
	Output     int64   `json:"output"`
	CacheRead  int64   `json:"cacheRead"`
	CacheWrite int64   `json:"cacheWrite"`
	Cost       float64 `json:"cost"`
}

// UsageLedger is the durable, day-bucketed accounting that budgets and the
// local usage windows read. Unlike the request log (a 5 MB ring of about two
// to four days) it keeps every request until its day is 400 days old, so
// monthly budgets never depend on the ring.
type UsageLedger struct {
	mu        sync.Mutex
	path      string // "" = in-memory only
	entries   map[LedgerKey]*LedgerValue
	dirty     bool
	lastFlush time.Time
	writeMu   sync.Mutex // one write of the file at a time; taken before mu
	// flushEvery is how often the store's flusher may rewrite the file (see
	// SetFlushInterval). Close always flushes.
	flushEvery time.Duration
}

// NewUsageLedger returns an empty in-memory ledger (never persisted).
func NewUsageLedger() *UsageLedger {
	return &UsageLedger{entries: map[LedgerKey]*LedgerValue{}, flushEvery: ledgerFlushNormal, lastFlush: time.Now()}
}

// SetFlushInterval sets how often a dirty ledger is written by the flusher.
// Add never writes; Close always does.
func (l *UsageLedger) SetFlushInterval(d time.Duration) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.flushEvery = d
	l.mu.Unlock()
}

// ledgerFile is the on-disk shape: a flat list, so keys need no custom JSON.
type ledgerFile struct {
	Version int           `json:"version"`
	Entries []ledgerEntry `json:"entries"`
}

type ledgerEntry struct {
	Day       string `json:"day"`
	UserID    string `json:"userId,omitempty"`
	AccountID string `json:"accountId,omitempty"`
	Model     string `json:"model,omitempty"`
	LedgerValue
}

// OpenLedger loads the ledger at path (created on the first Flush). A missing
// file yields an empty ledger; a malformed file is an error so the caller can
// decide what to do without silently losing the budget history. An empty
// path returns an in-memory ledger.
func OpenLedger(path string) (*UsageLedger, error) {
	l := NewUsageLedger()
	if path == "" {
		return l, nil
	}
	l.path = path
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	var f ledgerFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("usage ledger %s: %w", path, err)
	}
	cutoff := ledgerCutoffDay(time.Now())
	for _, e := range f.Entries {
		if e.Day < cutoff {
			continue
		}
		k := LedgerKey{Day: e.Day, UserID: e.UserID, AccountID: e.AccountID, Model: e.Model}
		v := e.LedgerValue
		l.entries[k] = &v
	}
	return l, nil
}

// ledgerCutoffDay is the oldest UTC day kept.
func ledgerCutoffDay(now time.Time) string {
	return now.UTC().AddDate(0, 0, -ledgerRetainDays).Format(ledgerDayLayout)
}

// Add folds one finished request into its bucket. The bucket uses the
// request's time in UTC. Records without a time are ignored.
func (l *UsageLedger) Add(rec RequestRecord) {
	if l == nil || rec.Time.IsZero() {
		return
	}
	k := LedgerKey{
		Day:       rec.Time.UTC().Format(ledgerDayLayout),
		UserID:    rec.UserID,
		AccountID: rec.AccountID,
		Model:     rec.Model,
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	v := l.entries[k]
	if v == nil {
		v = &LedgerValue{}
		l.entries[k] = v
	}
	v.Requests++
	v.Input += int64(rec.Tokens.Input)
	v.Output += int64(rec.Tokens.Output)
	v.CacheRead += int64(rec.Tokens.Cached)
	v.CacheWrite += int64(rec.Tokens.CacheWrite)
	v.Cost += rec.EstimatedCost
	l.dirty = true
}

// MonthSpend is the estimated USD spent by userID in the UTC calendar month
// containing now.
func (l *UsageLedger) MonthSpend(userID string, now time.Time) float64 {
	if l == nil {
		return 0
	}
	month := now.UTC().Format("2006-01")
	l.mu.Lock()
	defer l.mu.Unlock()
	var spent float64
	for k, v := range l.entries {
		if k.UserID == userID && len(k.Day) >= 7 && k.Day[:7] == month {
			spent += v.Cost
		}
	}
	return spent
}

// Range sums the buckets whose UTC day lies between the UTC days of from and
// to (both inclusive) and that pass filter (nil keeps all). Granularity is one
// day: a window that starts mid-day includes that whole day.
func (l *UsageLedger) Range(from, to time.Time, filter func(userID, accountID, model string) bool) LedgerTotals {
	var t LedgerTotals
	if l == nil {
		return t
	}
	lo := from.UTC().Format(ledgerDayLayout)
	hi := to.UTC().Format(ledgerDayLayout)
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, v := range l.entries {
		if k.Day < lo || k.Day > hi {
			continue
		}
		if filter != nil && !filter(k.UserID, k.AccountID, k.Model) {
			continue
		}
		t.Requests += v.Requests
		t.Input += v.Input
		t.Output += v.Output
		t.CacheRead += v.CacheRead
		t.CacheWrite += v.CacheWrite
		t.Cost += v.Cost
	}
	return t
}

// AccountWindow sums one account's buckets over the trailing days ending at
// now, day-aligned (see Range).
func (l *UsageLedger) AccountWindow(accountID string, now time.Time, window time.Duration) LocalUsageWindow {
	t := l.Range(now.Add(-window), now, func(_, acct, _ string) bool { return acct == accountID })
	return LocalUsageWindow{
		Requests:         int(t.Requests),
		PromptTokens:     int(t.Input),
		CompletionTokens: int(t.Output),
		TotalTokens:      int(t.Input + t.Output),
	}
}

// flushIfDue writes the ledger when it is dirty and the flush interval has
// passed since the last write. Called by the store's flusher.
func (l *UsageLedger) flushIfDue(now time.Time) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	due := l.dirty && now.Sub(l.lastFlush) >= l.flushEvery
	l.mu.Unlock()
	if !due {
		return nil
	}
	return l.Flush()
}

// Flush writes the ledger to its file (atomically, owner-only). A no-op for an
// in-memory ledger or when nothing changed.
func (l *UsageLedger) Flush() error {
	if l == nil {
		return nil
	}
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	f, dirty := l.takeDirty()
	if !dirty {
		return nil
	}
	// Written without l.mu: every request that ends needs it, and the disk may
	// be slow.
	sort.Slice(f.Entries, func(i, j int) bool {
		a, b := f.Entries[i], f.Entries[j]
		if a.Day != b.Day {
			return a.Day < b.Day
		}
		if a.UserID != b.UserID {
			return a.UserID < b.UserID
		}
		if a.AccountID != b.AccountID {
			return a.AccountID < b.AccountID
		}
		return a.Model < b.Model
	})
	data, err := json.Marshal(f)
	if err == nil {
		err = ledgerWrite(l.path, data)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		l.dirty = true
		return err
	}
	l.lastFlush = time.Now()
	return nil
}

// ledgerWrite writes the ledger's file; tests replace it.
var ledgerWrite = writeFileAtomic

// takeDirty copies the entries for the file and marks them as written. Days
// past the retention window are dropped here too, so the file stays bounded.
func (l *UsageLedger) takeDirty() (ledgerFile, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.path == "" || !l.dirty {
		return ledgerFile{}, false
	}
	l.dirty = false
	cutoff := ledgerCutoffDay(time.Now())
	f := ledgerFile{Version: 1}
	for k, v := range l.entries {
		if k.Day < cutoff {
			delete(l.entries, k)
			continue
		}
		f.Entries = append(f.Entries, ledgerEntry{Day: k.Day, UserID: k.UserID, AccountID: k.AccountID, Model: k.Model, LedgerValue: *v})
	}
	return f, true
}

// writeFileAtomic writes data to a temp file in the same directory, syncs it,
// then renames it over path.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // no-op once renamed
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
