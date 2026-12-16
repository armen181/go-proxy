package aging

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// TestStateReceiptsOnlyZeroIO: with dir "" / ttl 0 the state does no writes
// and MaybeRetain always returns true.
func TestStateReceiptsOnlyZeroIO(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "retained-tool-results")
	s := NewState("", 0)
	if s.RetentionEnabled() {
		t.Fatalf("receipts-only state must not report retention enabled")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("receipts-only state must not create a directory")
	}
	big := strings.Repeat("y", 40<<10)
	if !s.MaybeRetain(big) {
		t.Fatalf("MaybeRetain must return true in receipts-only mode")
	}
	if f, b := s.Stats(); f != 0 || b != 0 {
		t.Fatalf("receipts-only stats = %d files, %d bytes", f, b)
	}
	if p, b, err := s.Purge(false); err != nil || p != 0 || b != 0 {
		t.Fatalf("receipts-only purge = %d/%d/%v", p, b, err)
	}
}

// TestStateRetentionWritesOncePerDistinctHash: 30 identical replays → 1 file.
func TestStateRetentionWritesOncePerDistinctHash(t *testing.T) {
	s := NewState(filepath.Join(t.TempDir(), "retained-tool-results"), 7)
	if !s.RetentionEnabled() {
		t.Fatalf("retention must be enabled")
	}
	big := strings.Repeat("z", 40<<10)
	for i := 0; i < 30; i++ {
		if !s.MaybeRetain(big) {
			t.Fatalf("MaybeRetain(%d) returned false", i)
		}
	}
	// 30 identical → exactly 1 file.
	files, bytes := s.Stats()
	if files != 1 {
		t.Fatalf("files = %d, want 1 (dedup)", files)
	}
	if bytes != int64(len(big)) {
		t.Fatalf("bytes = %d, want %d", bytes, len(big))
	}
	name := hashOf(big) + ".result"
	if _, err := os.Stat(filepath.Join(s.dir, name)); err != nil {
		t.Fatalf("expected file %s: %v", name, err)
	}
	// A different result → second file.
	if !s.MaybeRetain(big + "!") {
		t.Fatalf("distinct result not retained")
	}
	if files, _ := s.Stats(); files != 2 {
		t.Fatalf("files = %d, want 2 after distinct write", files)
	}
}

// TestStateAtomicWriteMode: files are 0600, written atomically (no stray
// .stage files).
func TestStateAtomicWriteMode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "retained-tool-results")
	s := NewState(dir, 7)
	big := strings.Repeat("w", 40<<10)
	if !s.MaybeRetain(big) {
		t.Fatalf("MaybeRetain returned false")
	}
	full := filepath.Join(dir, hashOf(big)+".result")
	info, err := os.Stat(full)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("mode = %o, want 600", perm)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".stage.") {
			t.Fatalf("stray staging file left behind: %s", e.Name())
		}
	}
	if dirInfo, _ := os.Stat(dir); dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %o, want 700", dirInfo.Mode().Perm())
	}
}

// TestStateWriteFailureReturnsFalse: a non-writable dir means retention is ON
// but the original cannot be parked — the caller must forward the request
// UNAGED (R3.8), so MaybeRetain returns false (never fails the turn itself).
func TestStateWriteFailureReturnsFalse(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root: permission checks are bypassed")
	}
	dir := filepath.Join(t.TempDir(), "ro")
	if err := os.MkdirAll(dir, 0o500); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	s := NewState(dir, 7)
	if s.MaybeRetain(strings.Repeat("v", 40<<10)) {
		t.Fatalf("MaybeRetain must return false when the write fails (caller forwards unaged)")
	}
	if f, _ := s.Stats(); f != 0 {
		t.Fatalf("write failure must not produce files, got %d", f)
	}
}

// TestStatePurgeReportFirst: dry-run counts, real purge deletes only matching
// .result files.
func TestStatePurgeReportFirst(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "retained-tool-results")
	s := NewState(dir, 7)
	big := strings.Repeat("u", 40<<10)
	other := strings.Repeat("t", 20<<10)
	s.MaybeRetain(big)
	s.MaybeRetain(other)
	// A foreign file must never be touched.
	foreign := filepath.Join(dir, "not-a-store-file.txt")
	if err := os.WriteFile(foreign, []byte("mine"), 0o600); err != nil {
		t.Fatalf("write foreign: %v", err)
	}
	// Non-matching .result (bad hash length) is also not ours.
	badName := filepath.Join(dir, "abc.result")
	if err := os.WriteFile(badName, []byte("x"), 0o600); err != nil {
		t.Fatalf("write bad: %v", err)
	}

	// Dry run: counts but does not delete.
	purged, bytes, err := s.Purge(true)
	if err != nil || purged != 2 || bytes != int64(len(big))+int64(len(other)) {
		t.Fatalf("dry-run purge = %d files, %d bytes, %v; want 2, %d", purged, bytes, err, len(big)+len(other))
	}
	if f, _ := s.Stats(); f != 2 {
		t.Fatalf("dry run must not delete: files = %d, want 2", f)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatalf("dry run touched a foreign file")
	}

	// Real purge: deletes only store-owned files.
	purged, bytes, err = s.Purge(false)
	if err != nil || purged != 2 {
		t.Fatalf("purge = %d files, %d bytes, %v", purged, bytes, err)
	}
	if f, _ := s.Stats(); f != 0 {
		t.Fatalf("files after purge = %d, want 0", f)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatalf("foreign file deleted by purge")
	}
	if _, err := os.Stat(badName); err != nil {
		t.Fatalf("non-matching .result deleted by purge")
	}
	// Re-purge after delete reports 0/0.
	if p, b, err := s.Purge(false); err != nil || p != 0 || b != 0 {
		t.Fatalf("re-purge = %d/%d/%v, want 0/0", p, b, err)
	}
}

// TestStateSeenCapped: the seen set is bounded — beyond seenMax distinct
// writes, the oldest hashes are dropped (files remain, dedup for those drops
// off). The on-disk store is separately capped at MaxRetentionFiles (R3.3), so
// with 512 files on disk a new distinct result is NOT written (the cap is
// checked before the write, and it also gates the seen set).
func TestStateSeenCapped(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "retained-tool-results")
	s := NewState(dir, 7)
	// Write seenMax distinct results (each small — the state has no size
	// floor; the policy does).
	for i := 0; i < seenMax; i++ {
		if !s.MaybeRetain(strings.Repeat("a", 100) + itoa(i)) {
			t.Fatalf("MaybeRetain(%d) returned false", i)
		}
	}
	if len(s.seen) != seenMax {
		t.Fatalf("seen set = %d, want %d", len(s.seen), seenMax)
	}
	if files, _ := s.Stats(); files != seenMax {
		t.Fatalf("files = %d, want %d", files, seenMax)
	}
	// At the on-disk file cap (512 = seenMax) a NEW distinct result is
	// refused: returns false (the caller forwards it uncompacted — R3.3), no
	// file is written and it is not added to seen.
	if s.MaybeRetain(strings.Repeat("b", 100) + "distinct-new") {
		t.Fatalf("MaybeRetain at cap must return false (forward uncompacted)")
	}
	if files, _ := s.Stats(); files != seenMax {
		t.Fatalf("files at cap = %d, want %d (no new file)", files, seenMax)
	}
	if len(s.seen) != seenMax {
		t.Fatalf("seen at cap = %d, want %d", len(s.seen), seenMax)
	}
	// A hash that IS in the seen set is still a dedup hit at the cap (no
	// file write, returns true).
	if !s.MaybeRetain(strings.Repeat("a", 100) + itoa(0)) {
		t.Fatalf("dedup hit at cap must still return true")
	}
	if files, _ := s.Stats(); files != seenMax {
		t.Fatalf("files after dedup hit = %d, want %d", files, seenMax)
	}
}

// TestStateFileCap: filling the store past MaxRetentionFiles refuses new
// originals — no new file is written, the receipt path still succeeds, and a
// later attempt re-checks (not added to seen).
func TestStateFileCap(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "retained-tool-results")
	s := NewState(dir, 7)
	// Fill to the cap.
	for i := 0; i < MaxRetentionFiles; i++ {
		if !s.MaybeRetain(strings.Repeat("f", 64) + itoa(i)) {
			t.Fatalf("MaybeRetain(%d) returned false", i)
		}
	}
	if files, _ := s.Stats(); files != MaxRetentionFiles {
		t.Fatalf("files = %d, want %d", files, MaxRetentionFiles)
	}
	// One more distinct result: refused — no new file, returns false so the
	// caller forwards it uncompacted (R3.3).
	if s.MaybeRetain(strings.Repeat("g", 64) + "one-more") {
		t.Fatalf("MaybeRetain past the file cap must return false")
	}
	if files, _ := s.Stats(); files != MaxRetentionFiles {
		t.Fatalf("files past cap = %d, want %d", files, MaxRetentionFiles)
	}
}

// TestStateByteCap: a store at the total-bytes cap refuses new originals.
// maxBytes is a test-only injectable; the production default is 512 MiB.
func TestStateByteCap(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "retained-tool-results")
	s := NewState(dir, 7)
	// Inject a small byte cap: 2 × (4 KiB + suffix) results fit, the 3rd does
	// not.
	s.maxBytes = 8 << 10
	wantBytes := int64(0)
	for i := 0; i < 2; i++ {
		text := strings.Repeat("h", 4<<10) + itoa(i)
		if !s.MaybeRetain(text) {
			t.Fatalf("MaybeRetain(%d) returned false", i)
		}
		wantBytes += int64(len(text))
	}
	files, bytes := s.Stats()
	if files != 2 || bytes != wantBytes {
		t.Fatalf("usage = %d files / %d bytes, want 2 / %d", files, bytes, wantBytes)
	}
	// Third distinct result crosses the byte cap: refused — returns false so
	// the caller forwards it uncompacted (R3.3).
	if s.MaybeRetain(strings.Repeat("i", 4<<10) + "one-more") {
		t.Fatalf("MaybeRetain past the byte cap must return false")
	}
	if files, bytes = s.Stats(); files != 2 || bytes != wantBytes {
		t.Fatalf("usage past cap = %d files / %d bytes, want 2 / %d", files, bytes, wantBytes)
	}
	// A hash already in seen is still a dedup hit at the cap (no re-check).
	if !s.MaybeRetain(strings.Repeat("h", 4<<10) + "0") {
		t.Fatalf("dedup hit at the byte cap must still return true")
	}
	if files, _ = s.Stats(); files != 2 {
		t.Fatalf("files after dedup hit = %d, want 2", files)
	}
}

// TestStateSeedSeenFromDisk: a fresh state over an existing dir does not
// re-write an existing distinct result.
func TestStateSeedSeenFromDisk(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "retained-tool-results")
	first := NewState(dir, 7)
	big := strings.Repeat("s", 40<<10)
	first.MaybeRetain(big)
	first.MaybeRetain(big + "2")

	second := NewState(dir, 7)
	if !second.MaybeRetain(big) {
		t.Fatalf("re-retain after restart returned false")
	}
	if f, _ := second.Stats(); f != 2 {
		t.Fatalf("restart dedup failed: files = %d, want 2", f)
	}
}

// TestStateTTLExpiry: files older than the TTL are removed on the next write.
func TestStateTTLExpiry(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "retained-tool-results")
	s := NewState(dir, 1)
	a := strings.Repeat("r", 40<<10)
	if !s.MaybeRetain(a) {
		t.Fatalf("retain a failed")
	}
	old := filepath.Join(dir, hashOf(a)+".result")
	// Age the file beyond the 1-day TTL.
	past := time.Now().AddDate(0, 0, -2)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	// Expiry runs at most once a minute; the first write above used up that
	// slot, so the next expiry pass is due a minute later.
	s.mu.Lock()
	s.lastExpire = time.Time{}
	s.mu.Unlock()
	// The next write triggers expiry.
	if !s.MaybeRetain(strings.Repeat("q", 40<<10)) {
		t.Fatalf("retain b failed")
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("expired file still present")
	}
	if f, _ := s.Stats(); f != 1 {
		t.Fatalf("files after expiry = %d, want 1 (only the new one)", f)
	}
}

// Memory mode: no file is created or changed; reads and dedup still work.
func TestMemoryModeWritesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "retained-tool-results")
	s := NewState(dir, 7)
	s.SetMemoryMode(true, 10<<20)
	var texts []string
	for i := 0; i < 20; i++ {
		txt := strings.Repeat(string(rune('a'+i)), 2000)
		texts = append(texts, txt)
		if !s.MaybeRetain(txt) {
			t.Fatalf("MaybeRetain(%d) = false in memory mode", i)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("memory mode wrote %d files", len(entries))
	}
	for _, txt := range texts {
		got, ok := s.Read(hashOf(txt))
		if !ok || got != txt {
			t.Fatalf("Read of an in-memory result failed")
		}
	}
	if _, ok := s.Read("not-a-hash"); ok {
		t.Fatal("Read must reject a non-hash name")
	}
}

// Over the memory cap the oldest in-memory results go first.
func TestMemoryModeEvictsOldestFirst(t *testing.T) {
	s := NewState(filepath.Join(t.TempDir(), "r"), 7)
	s.SetMemoryMode(true, 3500)
	var texts []string
	for i := 0; i < 5; i++ {
		txt := strings.Repeat(string(rune('a'+i)), 1000)
		texts = append(texts, txt)
		if !s.MaybeRetain(txt) {
			t.Fatalf("MaybeRetain(%d) = false", i)
		}
	}
	for i, txt := range texts {
		_, ok := s.Read(hashOf(txt))
		if want := i >= 2; ok != want {
			t.Fatalf("result %d present=%v, want %v", i, ok, want)
		}
	}
	if s.memBytes > 3500 {
		t.Fatalf("memBytes=%d over cap", s.memBytes)
	}
}

// A result larger than the whole memory cap cannot be kept: the caller must
// forward it unaged, like a failed write.
func TestMemoryModeTooBigForMemory(t *testing.T) {
	s := NewState(filepath.Join(t.TempDir(), "r"), 7)
	s.SetMemoryMode(true, 100)
	if s.MaybeRetain(strings.Repeat("q", 1000)) {
		t.Fatal("a result over the memory cap must return false")
	}
}

// Results on disk stay readable in memory mode; dedup sees them too.
func TestMemoryModeReadsDiskAndDedups(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r")
	s := NewState(dir, 7)
	disk := strings.Repeat("d", 5000)
	if !s.MaybeRetain(disk) {
		t.Fatal("normal write failed")
	}
	s.SetMemoryMode(true, 1<<20)
	if got, ok := s.Read(hashOf(disk)); !ok || got != disk {
		t.Fatal("result on disk not readable in memory mode")
	}
	for i := 0; i < 5; i++ {
		if !s.MaybeRetain(disk) {
			t.Fatal("dedup of a disk result failed in memory mode")
		}
	}
	if s.memBytes != 0 {
		t.Fatalf("a disk result was copied into memory: %d bytes", s.memBytes)
	}
}

// Switching back to files writes the memory content in the existing format
// and respects the file caps.
func TestMemoryModeOffWritesBack(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r")
	s := NewState(dir, 7)
	s.SetMemoryMode(true, 1<<20)
	var texts []string
	for i := 0; i < 3; i++ {
		txt := strings.Repeat(string(rune('k'+i)), 3000)
		texts = append(texts, txt)
		s.MaybeRetain(txt)
	}
	s.maxFiles = 2
	s.SetMemoryMode(false, 0)
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Fatalf("write-back wrote %d files, want 2 (file cap)", len(entries))
	}
	for _, txt := range texts[:2] {
		b, err := os.ReadFile(filepath.Join(dir, hashOf(txt)+".result"))
		if err != nil || string(b) != txt {
			t.Fatalf("written-back file differs: %v", err)
		}
		if info, _ := os.Stat(filepath.Join(dir, hashOf(txt)+".result")); info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
		}
	}
	if s.memBytes != 0 || len(s.mem) != 0 {
		t.Fatal("memory not cleared after switching off")
	}
	if !s.MaybeRetain(texts[0]) {
		t.Fatal("dedup after switching off failed")
	}
}

// Purge in memory mode clears memory too.
func TestMemoryModePurgeClearsMemory(t *testing.T) {
	s := NewState(filepath.Join(t.TempDir(), "r"), 7)
	s.SetMemoryMode(true, 1<<20)
	s.MaybeRetain(strings.Repeat("p", 4000))
	if n, _, err := s.Purge(false); err != nil || n != 1 {
		t.Fatalf("purge = %d, %v", n, err)
	}
	if f, b := s.Stats(); f != 0 || b != 0 {
		t.Fatalf("stats after purge = %d/%d", f, b)
	}
}
