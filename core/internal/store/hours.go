package store

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// hoursFileName holds the hourly usage totals inside the data dir.
const hoursFileName = "usage-hours.jsonl"

// hoursCompactBytes: a file larger than this is rewritten with one row per key,
// at the start and while running (see flushLocked). Rows older than
// ledgerRetainDays are dropped at the same time.
var hoursCompactBytes int64 = 1 << 20

// HourKey is one hourly accounting bucket: a UTC hour and the user, account,
// provider and model that served it. Hour is Unix seconds, so the key compares
// by value.
type HourKey struct {
	Hour      int64
	UserID    string
	UserName  string
	AccountID string
	Provider  string
	Model     string
}

// HourValue is the sum of the requests in one hourly bucket. Failed counts the
// requests that are failures by the same rule as ErrorRequests.
type HourValue struct {
	Requests   int64
	Failed     int64
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
	Cost       float64
}

// hourLine is one appended line of usage-hours.jsonl. Each line holds the
// change of one key since the previous flush; loading sums the lines.
type hourLine struct {
	Hour       time.Time `json:"hour"`
	UserID     string    `json:"userId,omitempty"`
	UserName   string    `json:"userName,omitempty"`
	AccountID  string    `json:"accountId,omitempty"`
	Provider   string    `json:"provider,omitempty"`
	Model      string    `json:"model,omitempty"`
	Requests   int64     `json:"requests"`
	Failed     int64     `json:"failed,omitempty"`
	Input      int64     `json:"input,omitempty"`
	Output     int64     `json:"output,omitempty"`
	CacheRead  int64     `json:"cacheRead,omitempty"`
	CacheWrite int64     `json:"cacheWrite,omitempty"`
	Cost       float64   `json:"cost,omitempty"`
}

// HourLog keeps hourly usage totals. rows holds everything loaded or added
// since open; pending holds what was added since the last flush and is the only
// part written. A kill loses at most pending.
type HourLog struct {
	mu         sync.Mutex
	path       string
	rows       map[HourKey]*HourValue
	pending    map[HourKey]*HourValue
	needNL     bool // the file ends in a torn line: start a new line before appending
	flushEvery time.Duration
	lastFlush  time.Time
	size       int64                                   // of the file, and
	compacted  int64                                   // after it was last written anew
	write      func(f *os.File, b []byte) (int, error) // tests only; nil writes to f
}

// hoursFlushNormal and hoursFlushLowWrite bound how often the flusher appends
// (the same intervals as the usage ledger). Close always flushes.
const (
	hoursFlushNormal   = ledgerFlushNormal
	hoursFlushLowWrite = ledgerFlushLowWrite
)

// hourDelta returns the key and the one-request change a record adds. Records
// without a plausible time are skipped.
func hourDelta(rec RequestRecord) (HourKey, HourValue, bool) {
	t := plausibleTime(rec.Time)
	if t.IsZero() {
		return HourKey{}, HourValue{}, false
	}
	key := HourKey{
		Hour:      t.UTC().Truncate(time.Hour).Unix(),
		UserID:    rec.UserID,
		UserName:  rec.UserName,
		AccountID: rec.AccountID,
		Provider:  rec.Provider,
		Model:     rec.Model,
	}
	val := HourValue{
		Requests:   int64(rec.Requests()),
		Input:      int64(rec.Tokens.Input),
		Output:     int64(rec.Tokens.Output),
		CacheRead:  int64(rec.Tokens.Cached),
		CacheWrite: int64(rec.Tokens.CacheWrite),
		Cost:       rec.EstimatedCost,
	}
	if FailedStatus(rec.Status) {
		val.Failed = val.Requests
	}
	return key, val, true
}

func (v *HourValue) add(o HourValue) {
	v.Requests += o.Requests
	v.Failed += o.Failed
	v.Input += o.Input
	v.Output += o.Output
	v.CacheRead += o.CacheRead
	v.CacheWrite += o.CacheWrite
	v.Cost += o.Cost
}

// minus returns v - o with every field clamped at zero. Failed never exceeds
// Requests. It is the part of a bucket the request list does not hold.
func (v HourValue) minus(o HourValue) HourValue {
	clamp := func(a, b int64) int64 {
		if a-b < 0 {
			return 0
		}
		return a - b
	}
	d := HourValue{
		Requests:   clamp(v.Requests, o.Requests),
		Failed:     clamp(v.Failed, o.Failed),
		Input:      clamp(v.Input, o.Input),
		Output:     clamp(v.Output, o.Output),
		CacheRead:  clamp(v.CacheRead, o.CacheRead),
		CacheWrite: clamp(v.CacheWrite, o.CacheWrite),
		Cost:       v.Cost - o.Cost,
	}
	if d.Cost < 0 {
		d.Cost = 0
	}
	if d.Failed > d.Requests {
		d.Failed = d.Requests
	}
	return d
}

// openHourLog loads the hourly totals at path. When the file does not exist
// (first start after the update) it is seeded once from seed(), then written.
// A torn or corrupt line is skipped; rows dated before the retention window or
// before plausibleYear are skipped too. The file is compacted once when it is
// over hoursCompactBytes or holds stale rows.
func openHourLog(path string, seed func() []RequestRecord, now time.Time) (*HourLog, error) {
	h := &HourLog{
		path:       path,
		rows:       map[HourKey]*HourValue{},
		pending:    map[HourKey]*HourValue{},
		flushEvery: hoursFlushNormal,
		lastFlush:  now,
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		for _, rec := range seed() {
			if key, val, ok := hourDelta(rec); ok {
				h.addLocked(key, val)
			}
		}
		if err := h.flushLocked(now); err != nil {
			return nil, err
		}
		return h, nil
	}
	if err != nil {
		return nil, err
	}
	cutoff := now.UTC().AddDate(0, 0, -ledgerRetainDays).Unix()
	stale := false
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var ln hourLine
		if err := json.Unmarshal(line, &ln); err != nil {
			continue // a torn line after a power cut, or a corrupt one
		}
		hour := plausibleTime(ln.Hour)
		if hour.IsZero() {
			continue
		}
		if hour.Unix() < cutoff {
			stale = true
			continue
		}
		key := HourKey{Hour: hour.UTC().Truncate(time.Hour).Unix(), UserID: ln.UserID, UserName: ln.UserName,
			AccountID: ln.AccountID, Provider: ln.Provider, Model: ln.Model}
		// Loaded lines are already on disk: they go to rows only, never pending.
		v := h.rows[key]
		if v == nil {
			v = &HourValue{}
			h.rows[key] = v
		}
		v.add(HourValue{Requests: ln.Requests, Failed: ln.Failed, Input: ln.Input, Output: ln.Output,
			CacheRead: ln.CacheRead, CacheWrite: ln.CacheWrite, Cost: ln.Cost})
	}
	if stale || int64(len(data)) > hoursCompactBytes {
		err := h.compactLocked(now)
		if err == nil {
			return h, nil
		}
		// A full disk must not keep GoProxy down: the rows are loaded, and the
		// file is still good.
		log.Printf("WARN store: %s stays as it is: %v", filepath.Base(path), err)
	}
	h.size = int64(len(data))
	h.needNL = len(data) > 0 && data[len(data)-1] != '\n'
	return h, nil
}

// compactLocked rewrites the file with one line per row and without the rows
// past the retention window. Pending rows are in rows, too.
func (h *HourLog) compactLocked(now time.Time) error {
	cutoff := now.UTC().AddDate(0, 0, -ledgerRetainDays).Unix()
	for k := range h.rows {
		if k.Hour < cutoff {
			delete(h.rows, k)
		}
	}
	data := h.encodeRowsLocked()
	if err := writeFileAtomic(h.path, data); err != nil {
		return err
	}
	h.size, h.compacted = int64(len(data)), int64(len(data))
	h.pending, h.needNL, h.lastFlush = map[HourKey]*HourValue{}, false, now
	return nil
}

func (h *HourLog) addLocked(key HourKey, val HourValue) {
	addTo := func(m map[HourKey]*HourValue) {
		v := m[key]
		if v == nil {
			v = &HourValue{}
			m[key] = v
		}
		v.add(val)
	}
	addTo(h.rows)
	addTo(h.pending)
}

// add folds one finished record into the hourly totals. Nil-safe.
func (h *HourLog) add(rec RequestRecord) {
	if h == nil {
		return
	}
	key, val, ok := hourDelta(rec)
	if !ok {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.addLocked(key, val)
}

// setFlushInterval sets how often flushIfDue appends. Nil-safe.
func (h *HourLog) setFlushInterval(d time.Duration) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.flushEvery = d
	h.mu.Unlock()
}

// flushIfDue appends the pending changes when the interval has passed.
func (h *HourLog) flushIfDue(now time.Time) error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.pending) == 0 || now.Sub(h.lastFlush) < h.flushEvery {
		return nil
	}
	return h.flushLocked(now)
}

// Flush appends the pending changes now. Nil-safe; a no-op with nothing pending.
func (h *HourLog) Flush() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.flushLocked(time.Now())
}

// flushLocked appends one line per pending key and clears pending on success.
// On failure pending is kept and the next write starts on a fresh line.
func (h *HourLog) flushLocked(now time.Time) error {
	if len(h.pending) == 0 {
		return nil
	}
	// Every flush adds a line per active model. The file is written anew when
	// it has grown to several times what it needs.
	if h.size > hoursCompactBytes && h.size > 4*h.compacted {
		if err := h.compactLocked(now); err == nil {
			return nil
		}
		h.compacted = h.size // no room now: append, and try again much later
	}
	var buf bytes.Buffer
	if h.needNL {
		buf.WriteByte('\n')
	}
	for key, val := range h.pending {
		data, err := json.Marshal(lineFor(key, *val))
		if err != nil {
			return err
		}
		buf.Write(data)
		buf.WriteByte('\n')
	}
	f, err := os.OpenFile(h.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	write := h.write
	if write == nil {
		write = func(f *os.File, b []byte) (int, error) { return f.Write(b) }
	}
	_, werr := write(f, buf.Bytes())
	if werr == nil {
		werr = f.Sync()
	}
	if werr != nil {
		// Take back what landed: the next flush writes all of it again, and
		// loading sums the lines.
		_ = f.Truncate(fi.Size())
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		h.needNL = true
		return werr
	}
	h.needNL = false
	h.size += int64(buf.Len())
	h.pending = map[HourKey]*HourValue{}
	h.lastFlush = now
	return nil
}

func lineFor(key HourKey, val HourValue) hourLine {
	return hourLine{
		Hour: time.Unix(key.Hour, 0).UTC(), UserID: key.UserID, UserName: key.UserName,
		AccountID: key.AccountID, Provider: key.Provider, Model: key.Model,
		Requests: val.Requests, Failed: val.Failed, Input: val.Input, Output: val.Output,
		CacheRead: val.CacheRead, CacheWrite: val.CacheWrite, Cost: val.Cost,
	}
}

// encodeRowsLocked is the file content with one line per row, in key order.
func (h *HourLog) encodeRowsLocked() []byte {
	keys := make([]HourKey, 0, len(h.rows))
	for k := range h.rows {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.Hour != b.Hour {
			return a.Hour < b.Hour
		}
		if a.UserID != b.UserID {
			return a.UserID < b.UserID
		}
		if a.AccountID != b.AccountID {
			return a.AccountID < b.AccountID
		}
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		return a.Model < b.Model
	})
	var buf bytes.Buffer
	for _, k := range keys {
		data, _ := json.Marshal(lineFor(k, *h.rows[k]))
		buf.Write(data)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

// residual returns one summary record for each hourly bucket's share that the
// request list does not hold (bucket total minus the list's own part of the
// same bucket). held is built from the whole list, not only the window, so an
// hour is never counted twice. A bucket is included when its hour overlaps the
// window (it ends after since); its unlisted share has no known minute, so the
// whole share is attributed to that hour. Newest first.
func (h *HourLog) residual(since time.Time, held map[HourKey]HourValue) []RequestRecord {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []RequestRecord
	for key, row := range h.rows {
		start := time.Unix(key.Hour, 0).UTC()
		if !since.IsZero() && !start.Add(time.Hour).After(since) {
			continue
		}
		for _, r := range summaryRecords(key, row.minus(held[key])) {
			// An hour that began before the window is shown at its start, so
			// that the statistics, which filter by time, keep it.
			if r.Time.Before(since) {
				r.Time = since.UTC()
			}
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out
}

// summaryRecords turns a bucket's unlisted share into at most two summary
// records: successes (status 200) and failures (status 500). Tokens and cost
// go on the first one (failed requests normally carry none). Nothing is
// emitted for an empty share.
func summaryRecords(key HourKey, d HourValue) []RequestRecord {
	if d.Requests <= 0 {
		return nil
	}
	base := RequestRecord{
		Time: time.Unix(key.Hour, 0).UTC(), Model: key.Model, AccountID: key.AccountID,
		Provider: key.Provider, UserID: key.UserID, UserName: key.UserName, hourly: true,
		hourEnd: time.Unix(key.Hour, 0).UTC().Add(time.Hour),
	}
	tok := Tokens{Input: int(d.Input), Output: int(d.Output), Cached: int(d.CacheRead),
		CacheWrite: int(d.CacheWrite), Total: int(d.Input + d.Output)}
	var out []RequestRecord
	if ok := d.Requests - d.Failed; ok > 0 {
		r := base
		r.Status, r.Count, r.Tokens, r.EstimatedCost = 200, int(ok), tok, d.Cost
		out = append(out, r)
	}
	if d.Failed > 0 {
		r := base
		r.Status, r.Count = 500, int(d.Failed)
		if len(out) == 0 {
			r.Tokens, r.EstimatedCost = tok, d.Cost
		}
		out = append(out, r)
	}
	return out
}

// mergeNewestFirst merges two newest-first slices into one, in one pass.
func mergeNewestFirst(a, b []RequestRecord) []RequestRecord {
	out := make([]RequestRecord, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if b[j].Time.After(a[i].Time) {
			out = append(out, b[j])
			j++
		} else {
			out = append(out, a[i])
			i++
		}
	}
	out = append(out, a[i:]...)
	return append(out, b[j:]...)
}

// RecordRequest is the one place a finished request is written: the request
// log, the usage ledger and the hourly totals. Callers cannot forget one of them.
func (s *Store) RecordRequest(rec RequestRecord) error {
	var err error
	if s.Log != nil {
		err = s.Log.Append(rec)
	}
	s.pushRecent(rec)
	s.Ledger.Add(rec)
	s.Hours.add(rec)
	return err
}

// History is the request list (newest first) plus one summary record per
// hourly bucket share that the list does not hold. Use it for totals, series
// and provider windows; single-request views keep using the request list.
func (s *Store) History() []RequestRecord { return s.HistorySince(time.Time{}) }

// HistorySince is History limited to a window: list records with Time >= since,
// and summaries of every hour that overlaps the window. Zero means all.
func (s *Store) HistorySince(since time.Time) []RequestRecord {
	var list []RequestRecord
	if s.Log != nil {
		recs, err := s.Log.Recent(0)
		if err != nil {
			log.Printf("store: history: read request log: %v", err)
		} else {
			list = recs
		}
	}
	held := make(map[HourKey]HourValue)
	out := make([]RequestRecord, 0, len(list))
	for i := range list {
		if key, val, ok := hourDelta(list[i]); ok {
			v := held[key]
			v.add(val)
			held[key] = v
		}
		if !since.IsZero() && list[i].Time.Before(since) {
			continue
		}
		out = append(out, list[i])
	}
	merged := mergeNewestFirst(out, s.Hours.residual(since, held))
	s.MarkCleared(merged)
	return merged
}
