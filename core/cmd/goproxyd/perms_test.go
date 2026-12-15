package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestStartupTightensDataDirTo0700: the data dir is chmod 0700 at startup, and
// a world-readable regular file is reported (not chmod-ed) with a WARN line.
func TestStartupTightensDataDirTo0700(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "goproxy")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	loose := filepath.Join(dir, "requests.log.bak")
	if err := os.WriteFile(loose, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	tight := filepath.Join(dir, "state.json")
	if err := os.WriteFile(tight, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs []string
	logf := func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}

	if err := checkDataDirPerms(dir, logf); err != nil {
		t.Fatalf("checkDataDirPerms: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("data dir mode = %o, want 0700", got)
	}
	fi, err := os.Stat(loose)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o644 {
		t.Fatalf("daemon chmod-ed a file it did not own: mode %o", fi.Mode().Perm())
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "WARN") || !strings.Contains(joined, "requests.log.bak") {
		t.Fatalf("expected a WARN for the 0644 file, got logs: %q", joined)
	}
	if strings.Contains(joined, "state.json") {
		t.Fatalf("0600 file wrongly reported: %q", joined)
	}
}

// TestCheckDataDirPermsMissingDir: a data dir that does not exist yet is not
// an error (the store creates it).
func TestCheckDataDirPermsMissingDir(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")
	if err := checkDataDirPerms(missing, func(string, ...any) {}); err != nil {
		t.Fatalf("missing dir returned error: %v", err)
	}
}
