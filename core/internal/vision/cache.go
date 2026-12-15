package vision

import (
	"os"
	"strings"
	"sync"
	"time"
)

// The evidence record cache (VISION_BRIDGE_REQUIREMENTS.md §4.4): one record
// per image accumulating readings per question; bounded by entry count + total
// bytes with LRU eviction and a 1h TTL. A cache hit never replays one
// account's spend for another — the key includes the engine account.
const (
	cacheMaxEntries = 128
	cacheMaxBytes   = 8 << 20 // 8 MB
	cacheTTL        = time.Hour
	cacheSBCEntries = 32
	cacheSBCBytes   = 2 << 20 // 2 MB in SBC/low-RAM mode
)

// reading is one cached evidence transcript for a question.
type reading struct {
	evidence string
	at       time.Time
}

// record is the accumulated readings for one (image, engine, account).
type record struct {
	readings map[string]reading // question → reading
	lastUse  time.Time
}

// RecordCache is a bounded, TTL'd, LRU-evicted cache of vision evidence. The
// cache key is (engine, effort, account, image-url, question) — a hit never
// replays one account's spend for another.
type RecordCache struct {
	mu      sync.Mutex
	entries map[string]*record // cacheKey → record (see keyFor)
	order   []string           // LRU order (front = oldest)
	bytes   int
	now     func() time.Time // injectable clock (tests)
	// inflight dedups concurrent identical reads (key → shared entry).
	inflight map[string]*inflightEntry
}

// inflightEntry carries an in-flight read's completion signal + result.
type inflightEntry struct {
	done   chan struct{}
	result string
}

// NewRecordCache builds an empty cache.
func NewRecordCache() *RecordCache {
	return &RecordCache{
		entries:  map[string]*record{},
		inflight: map[string]*inflightEntry{},
		now:      time.Now,
	}
}

// keyFor renders the full cache key: engine + effort + account + url +
// question. A cache hit must never replay one account's spend for another.
func keyFor(engineModel, effort, accountID, imageURL, question string) string {
	return strings.Join([]string{engineModel, effort, accountID, imageURL, question}, "\x00")
}

// Get returns the cached evidence for the key, "" when absent or expired.
func (c *RecordCache) Get(engineModel, effort, accountID, imageURL, question string) string {
	if c == nil {
		return ""
	}
	key := keyFor(engineModel, effort, accountID, imageURL, question)
	c.mu.Lock()
	defer c.mu.Unlock()
	rec, ok := c.entries[key]
	if !ok {
		return ""
	}
	cutoff := c.now().Add(-cacheTTL)
	rd, ok := rec.readings[question]
	if ok && !rd.at.Before(cutoff) {
		rec.lastUse = c.now()
		c.touch(key)
		return rd.evidence
	}
	// Expired or unknown question: drop every expired reading (their bytes
	// are released) and drop the record once it holds nothing.
	for q, r := range rec.readings {
		if r.at.Before(cutoff) {
			delete(rec.readings, q)
			c.bytes -= len(r.evidence)
		}
	}
	if len(rec.readings) == 0 {
		delete(c.entries, key)
		c.removeOrder(key)
	}
	return ""
}

// Put stores evidence for a key (replacing the same question's reading).
func (c *RecordCache) Put(engineModel, effort, accountID, imageURL, question, evidence string) {
	if c == nil || evidence == "" {
		return
	}
	key := keyFor(engineModel, effort, accountID, imageURL, question)
	c.mu.Lock()
	defer c.mu.Unlock()
	rec, ok := c.entries[key]
	if !ok {
		rec = &record{readings: map[string]reading{}}
		c.entries[key] = rec
		c.order = append(c.order, key)
	}
	if old, ok := rec.readings[question]; ok {
		c.bytes -= len(old.evidence)
	}
	rec.readings[question] = reading{evidence: evidence, at: c.now()}
	rec.lastUse = c.now()
	c.bytes += len(evidence)
	c.touch(key)
	c.evictLocked()
}

// Stats returns (entries, bytes) for the admin snapshot.
func (c *RecordCache) Stats() (entries, bytes int) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries), c.bytes
}

// touch moves key to the back of the LRU order.
func (c *RecordCache) touch(key string) {
	c.removeOrder(key)
	c.order = append(c.order, key)
}

// removeOrder removes key from the order slice.
func (c *RecordCache) removeOrder(key string) {
	for i, u := range c.order {
		if u == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			return
		}
	}
}

// cacheCaps returns the effective entry/byte caps (SBC-aware).
func cacheCaps() (int, int) {
	if v := strings.TrimSpace(os.Getenv("GOMEMLIMIT")); v != "" {
		return cacheSBCEntries, cacheSBCBytes
	}
	if v := strings.TrimSpace(os.Getenv("GOPROXY_SBC")); v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes") {
		return cacheSBCEntries, cacheSBCBytes
	}
	return cacheMaxEntries, cacheMaxBytes
}

// evictLocked drops the oldest records until under both caps. Expired entries
// are also dropped (TTL runs on access/put, not a timer).
func (c *RecordCache) evictLocked() {
	cutoff := c.now().Add(-cacheTTL)
	// Drop expired records entirely.
	for key, rec := range c.entries {
		kept := false
		for q, rd := range rec.readings {
			if rd.at.After(cutoff) {
				kept = true
			} else {
				c.bytes -= len(rd.evidence)
				delete(rec.readings, q)
			}
		}
		if !kept {
			delete(c.entries, key)
			c.removeOrder(key)
		}
	}
	maxEntries, maxBytes := cacheCaps()
	// LRU eviction until under the caps.
	for (len(c.entries) > maxEntries || c.bytes > maxBytes) && len(c.order) > 0 {
		key := c.order[0]
		rec := c.entries[key]
		if rec == nil {
			c.order = c.order[1:]
			continue
		}
		for _, rd := range rec.readings {
			c.bytes -= len(rd.evidence)
		}
		delete(c.entries, key)
		c.order = c.order[1:]
	}
}

// ReadOrWait returns (ent, isLeader): the leader performs the read and signals
// completion; waiters block on the entry then read its result. Returns
// (nil, false) when a read is already in flight for the key.
func (c *RecordCache) ReadOrWait(engineModel, effort, accountID, imageURL, question string) (*inflightEntry, bool) {
	if c == nil {
		return nil, false
	}
	key := keyFor(engineModel, effort, accountID, imageURL, question)
	c.mu.Lock()
	defer c.mu.Unlock()
	if ent, ok := c.inflight[key]; ok {
		return ent, false
	}
	ent := &inflightEntry{done: make(chan struct{})}
	c.inflight[key] = ent
	return ent, true
}

// WaitResult blocks until the in-flight read completes and returns its result.
// The waiter keeps the entry pointer (result is set before done closes), so it
// works even after Finish removes the entry from the map.
func (c *RecordCache) WaitResult(ent *inflightEntry) string {
	if ent == nil {
		return ""
	}
	<-ent.done
	return ent.result
}

// Finish resolves an in-flight read: the leader records the result (or empty
// on failure), signals waiters, and removes the entry.
func (c *RecordCache) Finish(engineModel, effort, accountID, imageURL, question, evidence string) {
	if c == nil {
		return
	}
	key := keyFor(engineModel, effort, accountID, imageURL, question)
	c.mu.Lock()
	ent, ok := c.inflight[key]
	if ok {
		delete(c.inflight, key)
	}
	if ok {
		ent.result = evidence
		close(ent.done)
	}
	c.mu.Unlock()
}
