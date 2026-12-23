package store

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func hook[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func ids(t *testing.T, l *RequestLog) string {
	t.Helper()
	recs, err := l.Recent(100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range recs {
		out = append(out, r.ID)
	}
	return strings.Join(out, " ")
}

// On a full disk only a part of a record may be written. That part goes, so
// the next record does not land on the same line and get lost with it.
func TestHalfWrittenRecordDoesNotEatTheNext(t *testing.T) {
	l, err := NewRequestLog(filepath.Join(t.TempDir(), "requests.log"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	add := func(id string) error { return l.Append(RequestRecord{ID: id, Time: time.Now(), Model: "m"}) }
	if err := add("one"); err != nil {
		t.Fatal(err)
	}
	full := true
	orig := appendWrite
	hook(t, &appendWrite, func(f *os.File, b []byte) (int, error) {
		if !full {
			return orig(f, b)
		}
		n, _ := orig(f, b[:20])
		return n, syscall.ENOSPC
	})
	if add("two") == nil {
		t.Fatal("the full disk was not reported")
	}
	full = false
	if err := add("three"); err != nil {
		t.Fatal(err)
	}
	if got := ids(t, l); got != "three one" {
		t.Errorf("records = %q", got)
	}
}

// The hourly clean-up of a log with nothing expired reads no file, and while it
// rewrites one, requests go on being recorded.
func TestPruneDoesNotHoldUpRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "request_bodies.log")
	l, err := NewRequestLogWithRetention(path, 1<<20, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	add := func(id string, age time.Duration) {
		t.Helper()
		if err := l.Append(RequestRecord{ID: id, Time: time.Now().Add(-age), Model: "m"}); err != nil {
			t.Fatal(err)
		}
	}
	reads := 0
	origRead := readFile
	hook(t, &readFile, func(name string) ([]byte, error) { reads++; return origRead(name) })
	add("a", 50*time.Minute)
	if err := l.Prune(); err != nil || reads != 0 {
		t.Errorf("fresh log: %v, read %d times", err, reads)
	}
	add("b", 0)
	l.SetRetention(30 * time.Minute)

	writing, goOn := make(chan struct{}), make(chan struct{})
	origWrite := rewriteWrite
	hook(t, &rewriteWrite, func(f *os.File, b []byte) error { close(writing); <-goOn; return origWrite(f, b) })
	pruned := make(chan error, 1)
	go func() { pruned <- l.Prune() }()
	<-writing
	added := make(chan struct{})
	go func() { add("c", 0); close(added) }()
	select {
	case <-added:
	case <-time.After(2 * time.Second):
		t.Error("the record waits for the clean-up")
	}
	close(goOn)
	if err := <-pruned; err != nil {
		t.Fatal(err)
	}
	<-added
	add("d", 0)
	if got := ids(t, l); got != "d c b" {
		t.Errorf("records = %q", got)
	}
	st, err := os.Stat(path)
	if err != nil || st.Size() != l.size {
		t.Errorf("size: file %d, counted %d (%v)", st.Size(), l.size, err)
	}
	if left, _ := filepath.Glob(path + ".rewrite-*"); len(left) != 0 {
		t.Errorf("left over: %v", left)
	}
}

// A log that was emptied during its clean-up stays empty.
func TestPurgeDuringPrune(t *testing.T) {
	path := filepath.Join(t.TempDir(), "request_bodies.log")
	l, err := NewRequestLogWithRetention(path, 1<<20, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for _, r := range []RequestRecord{{ID: "old", Time: time.Now().Add(-2 * time.Hour)}, {ID: "secret", Time: time.Now()}} {
		if err := l.Append(r); err != nil {
			t.Fatal(err)
		}
	}
	first := true
	orig := rewriteWrite
	hook(t, &rewriteWrite, func(f *os.File, b []byte) error {
		if first {
			first = false
			if err := l.Purge(); err != nil {
				t.Error(err)
			}
		}
		return orig(f, b)
	})
	if err := l.Prune(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); len(b) != 0 || l.size != 0 {
		t.Errorf("%d bytes are back (counted %d)", len(b), l.size)
	}
	if left, _ := filepath.Glob(path + ".rewrite-*"); len(left) != 0 {
		t.Errorf("left over: %v", left)
	}
}
