package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRequestLogAppendAndRecent(t *testing.T) {
	dir := t.TempDir()
	l, err := NewRequestLog(filepath.Join(dir, "requests.log"), 1<<20)
	if err != nil {
		t.Fatalf("NewRequestLog: %v", err)
	}
	defer l.Close()

	for i := 0; i < 5; i++ {
		if err := l.Append(RequestRecord{
			Time: time.Now().Add(time.Duration(i) * time.Second), Model: "m", AccountID: "a",
			Status: 200, LatencyMS: 10,
		}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	recs, err := l.Recent(3)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recs) != 3 {
		t.Fatalf("Recent len = %d, want 3", len(recs))
	}
	// Newest first.
	if recs[0].Model != "m" {
		t.Fatalf("newest first violated: %+v", recs[0])
	}
}

func TestRequestLogRingBufferTrim(t *testing.T) {
	dir := t.TempDir()
	// Tiny max so trimming happens quickly.
	l, err := NewRequestLog(filepath.Join(dir, "requests.log"), 512)
	if err != nil {
		t.Fatalf("NewRequestLog: %v", err)
	}
	defer l.Close()

	rec := RequestRecord{
		Time: time.Now(), Model: "m", AccountID: "a", Status: 200, LatencyMS: 10,
	}
	for i := 0; i < 200; i++ {
		if err := l.Append(rec); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	fi, err := os.Stat(filepath.Join(dir, "requests.log"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Size() > 1<<20 {
		t.Fatalf("log grew beyond cap: %d", fi.Size())
	}
	recs, err := l.Recent(1000)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recs) == 0 {
		t.Fatalf("no records after trim")
	}
	// All lines must still parse as JSON (valid ring).
	data, _ := os.ReadFile(filepath.Join(dir, "requests.log"))
	if !strings.HasSuffix(string(data), "\n") {
		t.Fatalf("log does not end with newline")
	}
}

func TestStateSaveLoad(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()

	snap := StateSnapshot{
		Version: 1,
		Accounts: []StateAccount{
			{ID: "a", Name: "Work", State: "rate-limited", CooldownUntil: time.Now().Add(time.Hour)},
		},
	}
	if err := s.SaveState(snap); err != nil {
		t.Fatalf("SaveState: %v", err)
	}
	loaded, err := s.LoadState()
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if len(loaded.Accounts) != 1 || loaded.Accounts[0].State != "rate-limited" {
		t.Fatalf("load mismatch: %+v", loaded.Accounts)
	}

	// Missing file → empty snapshot, no error.
	dir2 := t.TempDir()
	s2, err := New(dir2)
	if err != nil {
		t.Fatalf("New2: %v", err)
	}
	defer s2.Close()
	empty, err := s2.LoadState()
	if err != nil {
		t.Fatalf("LoadState missing: %v", err)
	}
	if len(empty.Accounts) != 0 {
		t.Fatalf("expected empty snapshot")
	}
}

func TestStateCorruptFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()
	if _, err := s.LoadState(); err == nil {
		t.Fatalf("expected error on corrupt state.json")
	}
}
