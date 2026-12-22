package sessions

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A corrupt sessions.json is kept aside and the last good .bak is loaded.
func TestSessionsCorruptFallsBackToBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.json")
	r := New(path)
	r.Observe(Request{ID: "s1", Time: time.Now()})
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	r.SetTitle("s1", "first")
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	r2 := New(path)
	if !r2.Known("s1") {
		t.Fatal("sessions from backup not loaded")
	}
	matches, _ := filepath.Glob(path + ".corrupt-*")
	if len(matches) != 1 {
		t.Fatalf("corrupt sessions files = %v, want one kept aside", matches)
	}
}
