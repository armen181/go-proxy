package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestAppendDoesNotReadFileWhenFresh: appends within the retention window on a
// ring under its cap must not re-read the whole file (the old code re-read the
// file on every append once it passed 64 KB).
func TestAppendDoesNotReadFileWhenFresh(t *testing.T) {
	dir := t.TempDir()
	l, err := NewRequestLog(filepath.Join(dir, "requests.log"), 5<<20)
	if err != nil {
		t.Fatalf("NewRequestLog: %v", err)
	}
	defer l.Close()

	var reads int
	orig := readFile
	readFile = func(name string) ([]byte, error) {
		reads++
		return orig(name)
	}
	defer func() { readFile = orig }()

	rec := RequestRecord{Time: time.Now(), Model: "m", Status: 200, Tokens: Tokens{Input: 100, Output: 50}}
	for i := 0; i < 1000; i++ {
		if err := l.Append(rec); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	if reads != 0 {
		t.Fatalf("fresh appends read the whole file %d times, want 0", reads)
	}
}

// TestAppendRecoversAfterRewriteFailure: a ring rewrite that fails (ENOSPC)
// must not leave logging dead. The next append must succeed and be readable.
func TestAppendRecoversAfterRewriteFailure(t *testing.T) {
	dir := t.TempDir()
	l, err := NewRequestLog(filepath.Join(dir, "requests.log"), 512)
	if err != nil {
		t.Fatalf("NewRequestLog: %v", err)
	}
	defer l.Close()

	failed := false
	orig := rewriteWrite
	rewriteWrite = func(f *os.File, b []byte) error {
		if !failed {
			failed = true
			return syscall.ENOSPC
		}
		return orig(f, b)
	}
	defer func() { rewriteWrite = orig }()

	rec := RequestRecord{Time: time.Now(), Model: "m", Status: 200, LatencyMS: 10}
	var sawErr error
	for i := 0; i < 50; i++ {
		if err := l.Append(rec); err != nil {
			sawErr = err
			break
		}
	}
	if !failed || !errors.Is(sawErr, syscall.ENOSPC) {
		t.Fatalf("injected ENOSPC not observed (failed=%v err=%v)", failed, sawErr)
	}
	last := RequestRecord{Time: time.Now(), Model: "after-failure", Status: 200}
	if err := l.Append(last); err != nil {
		t.Fatalf("append after rewrite failure: %v", err)
	}
	recs, err := l.Recent(1)
	if err != nil || len(recs) != 1 || recs[0].Model != "after-failure" {
		t.Fatalf("Recent(1) after recovery = %+v, err=%v", recs, err)
	}
}

// TestTrimWithOversizedRecordStaysBounded: a record larger than half the cap
// is refused (ErrRecordTooLarge) instead of thrashing the ring, and the file
// stays within the cap.
func TestTrimWithOversizedRecordStaysBounded(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "requests.log")
	l, err := NewRequestLog(path, 4096)
	if err != nil {
		t.Fatalf("NewRequestLog: %v", err)
	}
	defer l.Close()

	big := BodyRecord{ID: "big", Time: time.Now(), RequestJSON: []byte(strings.Repeat("x", 6<<10))}
	if err := l.AppendRaw(big); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("oversized append err = %v, want ErrRecordTooLarge", err)
	}
	small := RequestRecord{Time: time.Now(), Model: strings.Repeat("m", 40), Status: 200}
	for i := 0; i < 20; i++ {
		if err := l.Append(small); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Size() > 4196 {
		t.Fatalf("ring grew beyond cap: %d bytes", fi.Size())
	}
}

// TestOpenRepairsTornTail: a log whose last line has no newline (crash mid
// write) is truncated to its last complete line on open. Complete records
// survive, and the next append starts on a fresh line.
func TestOpenRepairsTornTail(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "testdata", "requests_torn.log"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	path := filepath.Join(t.TempDir(), "requests.log")
	if err := os.WriteFile(path, src, 0o600); err != nil {
		t.Fatalf("write copy: %v", err)
	}
	l, err := NewRequestLog(path, 1<<20)
	if err != nil {
		t.Fatalf("NewRequestLog: %v", err)
	}
	defer l.Close()

	recs, err := l.Recent(0)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recs) != 3 || recs[0].Model != "m3" || recs[2].Model != "m1" {
		t.Fatalf("complete records after repair = %+v, want m3,m2,m1", recs)
	}
	if err := l.Append(RequestRecord{Time: time.Now(), Model: "m5", Status: 200}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("line count = %d, want 4: %q", len(lines), data)
	}
	for i, ln := range lines {
		var v map[string]any
		if err := json.Unmarshal([]byte(ln), &v); err != nil {
			t.Fatalf("line %d does not parse after repair: %v", i, err)
		}
	}
}

// BenchmarkAppendLargeRing: 1000 appends onto a 60 MB ring that is within its
// retention window. Target: well under 200 ms total.
func BenchmarkAppendLargeRing(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "requests.log")
	line := []byte(`{"time":"` + time.Now().UTC().Format(time.RFC3339Nano) + `","model":"m","status":200,"latencyMs":10,"tokens":{"input":100,"output":50,"total":150,"reported":true}}` + "\n")
	var buf []byte
	for len(buf) < 60<<20 {
		buf = append(buf, line...)
	}
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		b.Fatalf("seed: %v", err)
	}
	rec := RequestRecord{Time: time.Now(), Model: "m", Status: 200, LatencyMS: 10}
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		l, err := NewRequestLog(path, 64<<20)
		if err != nil {
			b.Fatalf("open: %v", err)
		}
		b.StartTimer()
		start := time.Now()
		for j := 0; j < 1000; j++ {
			if err := l.Append(rec); err != nil {
				b.Fatalf("append: %v", err)
			}
		}
		if d := time.Since(start); d > 200*time.Millisecond {
			b.Logf("1000 appends took %v (target < 200ms)", d)
		}
		b.StopTimer()
		l.Close()
		b.StartTimer()
	}
}
