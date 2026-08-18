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
)

// resultRe is the store's own file pattern: 64-hex stem + ".result".
var resultRe = regexp.MustCompile(`^[0-9a-f]{64}\.result$`)

// State is the tool-result aging retention state: an in-memory sha256 set
// (dedup — same bytes across turns are never re-written) plus the optional
// on-disk store of original results. Nil-safe by design: a nil *State behaves
// like receipts-only mode.
type State struct {
	mu   sync.Mutex
	seen map[string]struct{}
	dir  string
	ttl  int // days; <= 0 = receipts only (no originals persisted)
}

// NewState builds the retention state. When dir != "" and ttlDays > 0 the
// directory is created (0700) on a best-effort basis — failure is logged, not
// fatal (aging must never fail a turn; a non-writable dir degrades to
// receipts-only). The seen set is seeded from existing .result file names.
func NewState(dir string, ttlDays int) *State {
	s := &State{
		seen: map[string]struct{}{},
		dir:  dir,
		ttl:  ttlDays,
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
func (s *State) seedSeen() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !resultRe.MatchString(e.Name()) {
			continue
		}
		s.seen[strings.TrimSuffix(e.Name(), ".result")] = struct{}{}
		if len(s.seen) > seenMax {
			s.evictOldest()
		}
	}
}

// RetentionEnabled reports whether original bytes are persisted.
func (s *State) RetentionEnabled() bool {
	return s != nil && s.dir != "" && s.ttl > 0
}

// MaybeRetain decides whether the aging pass should still proceed with the
// receipt for text and, when retention is ON, stores the original bytes.
// It always returns true: aging must never fail a turn — on write failure the
// original is just not retained (logged) and the receipt still ships.
//
// When retention is OFF (dir "" or ttl <= 0) it returns true immediately with
// zero disk I/O (the default receipts-only mode).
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
	// TTL expiry runs on the next write (doc §3.6: "expiry runs on the next
	// write, not on a timer").
	if s.ttl > 0 {
		s.expireLocked()
	}
	if err := s.writeLocked(hash, text); err != nil {
		// Never fail the turn: proceed with the receipt; the bytes are just
		// not retained.
		log.Printf("aging: retain %s: %v (proceeding with receipt)", hash, err)
		return true
	}
	s.seen[hash] = struct{}{}
	if len(s.seen) > seenMax {
		s.evictOldest()
	}
	return true
}

// writeLocked writes the original atomically: tmp file in the same dir +
// rename (0600), only when the file does not exist yet (dedup even across
// processes). Assumes the caller holds s.mu.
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
	defer os.Remove(tmpName) // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(text); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, name)
}

// expireLocked removes .result files older than ttl days (runs on the next
// write, doc §3.6). Assumes the caller holds s.mu.
func (s *State) expireLocked() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	cutoff := time.Now().AddDate(0, 0, -s.ttl)
	for _, e := range entries {
		if e.IsDir() || !resultRe.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		os.Remove(filepath.Join(s.dir, e.Name()))
		delete(s.seen, strings.TrimSuffix(e.Name(), ".result"))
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
	sort.Strings(hashes)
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
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0, 0, err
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
			s.mu.Unlock()
		}
	}
	return purged, bytes, nil
}

// Stats reports the current retention store usage: matching file count + total
// bytes on disk (0/0 when retention is off).
func (s *State) Stats() (files int, bytes int64) {
	if s == nil || s.dir == "" {
		return 0, 0
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0, 0
	}
	for _, e := range entries {
		if e.IsDir() || !resultRe.MatchString(e.Name()) {
			continue
		}
		if info, err := e.Info(); err == nil {
			files++
			bytes += info.Size()
		}
	}
	return files, bytes
}
