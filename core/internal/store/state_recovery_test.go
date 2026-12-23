package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A corrupt state.json is kept aside and state.json.bak is used instead.
func TestLoadStateFallsBackToBackup(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	first := StateSnapshot{Version: 1, Paused: false}
	if err := s.SaveState(first); err != nil {
		t.Fatal(err)
	}
	second := StateSnapshot{Version: 1, Paused: true}
	if err := s.SaveState(second); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte("{torn"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadState()
	if err != nil {
		t.Fatalf("LoadState from backup: %v", err)
	}
	if got.Paused {
		t.Fatalf("loaded %+v, want backup (Paused false)", got)
	}
	matches, _ := filepath.Glob(path + ".corrupt-*")
	if len(matches) != 1 {
		t.Fatalf("corrupt state files = %v, want one kept aside", matches)
	}
	// No leftover temp files from the atomic write.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("temp file left: %s", e.Name())
		}
	}
}

// Without any backup a corrupt state returns an error (the daemon logs it and
// starts empty instead of silently dropping it).
func TestLoadStateCorruptWithoutBackupErrors(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{torn"), 0o600); err != nil {
		t.Fatal(err)
	}
	// SaveState is not called, but New may have created a state or not; ensure
	// the backup is absent.
	_ = os.Remove(filepath.Join(dir, "state.json.bak"))
	if _, err := s.LoadState(); err == nil {
		t.Fatal("corrupt state without backup did not error")
	}
}
