package aging

import (
	"crypto/sha256"
	"encoding/hex"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Retention store (TOOL_RESULT_AGING_REQUIREMENTS.md §3.6): when enabled, the
// original bytes of every aged tool result are parked as one flat file per
// distinct sha256 hash in <dir>/<hash>.result (0600, atomic via tmp+rename).
// The default is receipts only — dir "" / ttlDays 0 keeps the store inert and
// MaybeRetain performs ZERO disk I/O.

const (
	// seenMax is the cap on the in-memory dedup set (hashes of already-stored
	// originals). Over it, the oldest hashes are dropped (a bounded, ~tens of
	// KiB set — the replay-dedup benefit survives restarts via the file names).
	seenMax = 512
	// MaxRetentionFiles is the on-disk retention cap: at this many .result
	// files the store stops accepting new originals (TOOL_RESULT_AGING_
	// REQUIREMENTS.md §2.3, R3.3). Safe failure: eligible results pass through
	// uncompacted-originals — the receipt still ships, never silent loss.
	MaxRetentionFiles = 512
	// MaxRetentionBytes is the on-disk total-bytes cap (512 MiB).
	MaxRetentionBytes = 512 << 20
	// expireInterval bounds how often the expiry scan runs.
	expireInterval = time.Minute
	// staleStageAge is how old an orphaned .stage.* file must be to be removed.
	staleStageAge = time.Hour
)

// resultRe is the store's own file pattern: 64-hex stem + ".result".
var resultRe = regexp.MustCompile(`^[0-9a-f]{64}\.result$`)

// State is the tool-result aging retention state: an in-memory sha256 set
// (dedup — same bytes across turns are never re-written) plus the optional
// on-disk store of original results. Nil-safe by design: a nil *State behaves
// like receipts-only mode.
type State struct {
	mu sync.Mutex
	// seen maps a stored result's hash to when it was stored (mtime for
	// seeded entries). Eviction drops the oldest by this time.
	seen map[string]time.Time
	dir  string
	ttl  int // days; <= 0 = receipts only (no originals persisted)
	// maxFiles / maxBytes are the on-disk caps (R3.3). The defaults are
	// MaxRetentionFiles / MaxRetentionBytes; tests may inject a small byte
	// cap via the maxBytes field.
	maxFiles int
	maxBytes int64
	// lastExpire is when the expiry pass last ran (it runs at most once per
	// expireInterval, not on every write).
	lastExpire time.Time
	// files / bytes are the current store usage, seeded at startup from the
	// directory so the caps are enforced from the first write.
	files int
	bytes int64
	// memMode keeps new originals in memory instead of files (low-write).
	// mem holds them by hash; memOrder is their insertion order, oldest
	// first, and memMax is the byte cap (oldest go first over it).
	memMode  bool
	memMax   int64
	mem      map[string]memEntry
	memOrder []memRef
	memBytes int64
	memSeq   uint64
}

// memEntry is one original kept in memory (memory mode).
type memEntry struct {
	text string
	at   time.Time
	seq  uint64
}

// memRef is an entry of memOrder; seq tells a live entry from a stale one
// for the same hash.
type memRef struct {
	hash string
	seq  uint64
}

// hashRe is a sha256 in hex, the only name Read accepts.
var hashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// NewState builds the retention state. When dir != "" and ttlDays > 0 the
// directory is created (0700) on a best-effort basis — failure is logged, not
// fatal (aging must never fail a turn; a non-writable dir degrades to
// receipts-only). The seen set is seeded from existing .result file names.
func NewState(dir string, ttlDays int) *State {
	s := &State{
		seen:     map[string]time.Time{},
		mem:      map[string]memEntry{},
		dir:      dir,
		ttl:      ttlDays,
		maxFiles: MaxRetentionFiles,
		maxBytes: MaxRetentionBytes,
	}
	if dir == "" || ttlDays <= 0 {
		return s
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("aging: retention dir %s: %v (receipts only)", dir, err)
		s.dir = ""
		s.ttl = 0
		return s
	}
	s.seedSeen()
	return s
}

// seedSeen loads existing .result file names into the seen set so a restart
// does not re-write a distinct result (the replay-dedup survives restarts).
// It also seeds the file-count / total-bytes counters used for the caps.
func (s *State) seedSeen() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !resultRe.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		s.seen[strings.TrimSuffix(e.Name(), ".result")] = info.ModTime()
		s.files++
		s.bytes += info.Size()
		if len(s.seen) > seenMax {
			s.evictOldest()
		}
	}
}

// RetentionEnabled reports whether original bytes are persisted.
func (s *State) RetentionEnabled() bool {
	return s != nil && s.dir != "" && s.ttl > 0
}

// MaybeRetain decides whether the aging pass should proceed with the receipt
// for text and, when retention is ON, stores the original bytes.
//
// Returns true when it is safe to ship the receipt: retention is OFF (default
// receipts-only mode — zero disk I/O), the original was already retained
// (dedup), or it was just written successfully. Returns FALSE when retention
// is ON but the write failed or the store is at cap — the caller must then
// forward the request UNAGED, because shipping the receipt would destroy the
// only copy of the original with nothing retained (R3.3/R3.8: an eligible
// result passes through uncompacted rather than being silently lost).
func (s *State) MaybeRetain(text string) bool {
	if s == nil || !s.RetentionEnabled() {
		return true
	}
	sum := sha256.Sum256([]byte(text))
	hash := hex.EncodeToString(sum[:])

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.seen[hash]; ok {
		return true // already stored — dedup, no write
	}
	if _, ok := s.mem[hash]; ok {
		return true // already in memory — dedup
	}
	// TTL expiry runs on the next write (doc §3.6: "expiry runs on the next
	// write, not on a timer") — BEFORE the cap check so expired files free
	// space (the store self-drains at the caps, §2.3).
	if s.ttl > 0 && time.Since(s.lastExpire) >= expireInterval {
		s.expireLocked()
	}
	if s.memMode {
		return s.retainMemLocked(hash, text)
	}
	if s.atCapLocked() {
		log.Printf("aging: retention at cap (%d files / %d bytes): not retaining %d-byte result (forwarding unaged)",
			s.files, s.bytes, len(text))
		return false // at cap: caller forwards uncompacted
	}
	if err := s.writeLocked(hash, text); err != nil {
		log.Printf("aging: retain %s: %v (forwarding unaged)", hash, err)
		return false // write failure: caller forwards uncompacted
	}
	s.seen[hash] = time.Now()
	if len(s.seen) > seenMax {
		s.evictOldest()
	}
	return true
}

// retainMemLocked keeps one original in memory (memory mode). It is never
// added to seen: seen means "on disk", and a memory entry may be evicted.
// Over the byte cap the oldest in-memory originals go first; an original
// larger than the whole cap cannot be kept, so the caller forwards unaged.
func (s *State) retainMemLocked(hash, text string) bool {
	size := int64(len(text))
	if size > s.memMax {
		log.Printf("aging: result of %d bytes is over the memory cap (%d): forwarding unaged", size, s.memMax)
		return false
	}
	s.memSeq++
	s.mem[hash] = memEntry{text: text, at: time.Now(), seq: s.memSeq}
	s.memOrder = append(s.memOrder, memRef{hash: hash, seq: s.memSeq})
	s.memBytes += size
	s.evictMemLocked()
	return true
}

// evictMemLocked drops the oldest in-memory originals while the memory holds
// more than memMax bytes or more than MaxRetentionFiles entries.
func (s *State) evictMemLocked() {
	for len(s.memOrder) > 0 && (s.memBytes > s.memMax || len(s.mem) > MaxRetentionFiles) {
		ref := s.memOrder[0]
		s.memOrder = s.memOrder[1:]
		if e, ok := s.mem[ref.hash]; ok && e.seq == ref.seq {
			s.memBytes -= int64(len(e.text))
			delete(s.mem, ref.hash)
		}
	}
	if len(s.memOrder) == 0 {
		s.memOrder = nil
	}
}

// memLiveLocked returns the live in-memory entries, oldest first.
func (s *State) memLiveLocked() []memRef {
	live := make([]memRef, 0, len(s.mem))
	for _, ref := range s.memOrder {
		if e, ok := s.mem[ref.hash]; ok && e.seq == ref.seq {
			live = append(live, ref)
		}
	}
	return live
}

// clearMemLocked empties the in-memory originals.
func (s *State) clearMemLocked() {
	s.mem = map[string]memEntry{}
	s.memOrder = nil
	s.memBytes = 0
}

// SetMemoryMode chooses where new originals go. On: nothing is written; new
// originals stay in memory, at most maxBytes (oldest out first). Off: the
// in-memory originals are written back as files in the usual format, within
// the usual caps; the rest are dropped and logged. Originals already on disk
// stay readable and deduplicated in both modes.
func (s *State) SetMemoryMode(on bool, maxBytes int64) {
	if s == nil {
		return
	}
	if maxBytes < 0 {
		maxBytes = 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if on {
		s.memMode = true
		s.memMax = maxBytes
		s.evictMemLocked()
		return
	}
	if !s.memMode {
		return
	}
	s.memMode = false
	if s.dir == "" {
		s.clearMemLocked()
		return
	}
	written, dropped := 0, 0
	for _, ref := range s.memLiveLocked() {
		e := s.mem[ref.hash]
		if s.atCapLocked() {
			dropped++
			continue
		}
		if err := s.writeLocked(ref.hash, e.text); err != nil {
			dropped++
			continue
		}
		s.seen[ref.hash] = e.at
		written++
	}
	s.clearMemLocked()
	if len(s.seen) > seenMax {
		s.evictOldest()
	}
	if dropped > 0 {
		log.Printf("aging: leaving memory mode: wrote %d originals, dropped %d (caps or write errors)", written, dropped)
	}
}

// Read returns a retained original by its sha256 (hex, as the receipt
// prints it). It serves in-memory originals and files on disk.
func (s *State) Read(hash string) (string, bool) {
	if s == nil || s.dir == "" || !hashRe.MatchString(hash) {
		return "", false
	}
	s.mu.Lock()
	if e, ok := s.mem[hash]; ok {
		s.mu.Unlock()
		return e.text, true
	}
	dir := s.dir
	s.mu.Unlock()
	b, err := os.ReadFile(filepath.Join(dir, hash+".result"))
	if err != nil {
		return "", false
	}
	return string(b), true
}

// atCapLocked reports whether the on-disk store has reached a retention cap
// (file count or total bytes). Assumes the caller holds s.mu.
func (s *State) atCapLocked() bool {
	return s.files >= s.maxFiles || s.bytes >= s.maxBytes
}

// writeLocked writes the original atomically: tmp file in the same dir +
// rename (0600), only when the file does not exist yet (dedup even across
// processes), and updates the usage counters. Assumes the caller holds s.mu.
func (s *State) writeLocked(hash, text string) error {
	name := filepath.Join(s.dir, hash+".result")
	if _, err := os.Stat(name); err == nil {
		return nil // already on disk (seeded from a previous process)
	}
	tmp, err := os.CreateTemp(s.dir, "."+hash+".stage.*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(text); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, name); err != nil {
		return err
	}
	s.files++
	s.bytes += int64(len(text))
	return nil
}

// expireLocked removes .result files older than ttl days (runs on the next
// write, doc §3.6). It also drops them from the seen set and the usage
// counters. Assumes the caller holds s.mu.
func (s *State) expireLocked() {
	s.lastExpire = time.Now()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	cutoff := s.lastExpire.AddDate(0, 0, -s.ttl)
	staleStage := s.lastExpire.Add(-staleStageAge)
	for h, e := range s.mem {
		if e.at.Before(cutoff) {
			s.memBytes -= int64(len(e.text))
			delete(s.mem, h)
		}
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		// Orphaned stage files (a write that crashed before its rename) are
		// never counted; drop them once they are an hour old.
		if strings.HasPrefix(e.Name(), ".") && strings.Contains(e.Name(), ".stage.") {
			if info, err := e.Info(); err == nil && info.ModTime().Before(staleStage) {
				_ = os.Remove(filepath.Join(s.dir, e.Name()))
			}
			continue
		}
		if !resultRe.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if os.Remove(filepath.Join(s.dir, e.Name())) == nil {
			delete(s.seen, strings.TrimSuffix(e.Name(), ".result"))
			s.files--
			s.bytes -= info.Size()
		}
	}
}

// evictOldest drops the oldest seen hashes until the set fits seenMax (the
// dedup set is bounded; a replayed result after eviction costs one rewrite,
// never data loss). Assumes the caller holds s.mu.
func (s *State) evictOldest() {
	hashes := make([]string, 0, len(s.seen))
	for h := range s.seen {
		hashes = append(hashes, h)
	}
	sort.Slice(hashes, func(i, j int) bool {
		ti, tj := s.seen[hashes[i]], s.seen[hashes[j]]
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return hashes[i] < hashes[j]
	})
	over := len(hashes) - seenMax
	for i := 0; i < over; i++ {
		delete(s.seen, hashes[i])
	}
}

// Purge reports (dryRun) or performs (actual) deletion of retained originals.
// It only touches files matching the store's own naming (64-hex .result), so
// somebody else's files in the directory are never harmed.
func (s *State) Purge(dryRun bool) (purged int, bytes int64, err error) {
	if s == nil || s.dir == "" {
		return 0, 0, nil
	}
	s.mu.Lock()
	for _, e := range s.mem {
		purged++
		bytes += int64(len(e.text))
	}
	if !dryRun {
		s.clearMemLocked()
	}
	s.mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return purged, bytes, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !resultRe.MatchString(e.Name()) {
			continue
		}
		names = append(names, e.Name())
	}
	for _, name := range names {
		full := filepath.Join(s.dir, name)
		info, err := os.Stat(full)
		if err != nil {
			continue
		}
		bytes += info.Size()
		purged++
		if !dryRun {
			if err := os.Remove(full); err != nil {
				return purged, bytes, err
			}
			s.mu.Lock()
			delete(s.seen, strings.TrimSuffix(name, ".result"))
			s.files--
			s.bytes -= info.Size()
			s.mu.Unlock()
		}
	}
	return purged, bytes, nil
}

// Stats reports the current retention store usage: matching file count + total
// bytes on disk (0/0 when retention is off). The counters are kept in sync
// with every write/expiry/purge and seeded at startup, so this is cheap; when
// the directory was changed out-of-band (a foreign process removed files) the
// counts are recomputed once to stay truthful.
func (s *State) Stats() (files int, bytes int64) {
	if s == nil || s.dir == "" {
		return 0, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.files == 0 && s.bytes == 0 && len(s.mem) == 0 {
		// Nothing written through this instance: recompute from disk so a
		// freshly-seeded-but-empty or externally-modified dir is reflected.
		var f int
		var b int64
		entries, err := os.ReadDir(s.dir)
		if err == nil {
			for _, e := range entries {
				if e.IsDir() || !resultRe.MatchString(e.Name()) {
					continue
				}
				if info, err := e.Info(); err == nil {
					f++
					b += info.Size()
				}
			}
		}
		s.files, s.bytes = f, b
	}
	return s.files + len(s.mem), s.bytes + s.memBytes
}
