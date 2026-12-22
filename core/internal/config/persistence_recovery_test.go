package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A corrupt config is kept aside and the last good .bak is loaded instead.
func TestLoadCorruptConfigFallsBackToBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	first := New()
	first.Accounts = []Account{{ID: "a1", Name: "one", Key: "sk-test-1", Enabled: true}}
	if err := first.Save(path, ""); err != nil {
		t.Fatal(err)
	}
	second := New()
	second.Accounts = []Account{{ID: "a2", Name: "two", Key: "sk-test-2", Enabled: true}}
	if err := second.Save(path, ""); err != nil {
		t.Fatal(err)
	}
	// Corrupt the main file. .bak holds the first config.
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path, "")
	if err != nil {
		t.Fatalf("Load from backup: %v", err)
	}
	if len(got.Accounts) != 1 || got.Accounts[0].ID != "a1" {
		t.Fatalf("loaded %+v, want backup (a1)", got.Accounts)
	}
	matches, _ := filepath.Glob(path + ".corrupt-*")
	if len(matches) != 1 {
		t.Fatalf("corrupt config files = %v, want one kept aside", matches)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("corrupt config was not moved aside")
	}
}

// A wrong password must not move the config aside or fall back.
func TestLoadWrongPasswordDoesNotTouchFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cfg := New()
	if err := cfg.Save(path, "correct-password"); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, "wrong-password"); err == nil {
		t.Fatal("wrong password loaded")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("config file touched on wrong password: %v", err)
	}
	matches, _ := filepath.Glob(path + ".corrupt-*")
	if len(matches) != 0 {
		t.Fatalf("wrong password moved config aside: %v", matches)
	}
}

// Saves keep timestamped snapshots (last five) plus the .bak and stamp the
// writer version.
func TestSaveKeepsVersionedSnapshotsAndWrittenBy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	oldVer := BuildVersion
	BuildVersion = "9.9.9"
	t.Cleanup(func() { BuildVersion = oldVer })
	for i := 0; i < 7; i++ {
		c := New()
		c.Accounts = []Account{{ID: "a", Name: string(rune('a' + i)), Key: "sk-test-k", Enabled: true}}
		if err := c.Save(path, ""); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"writtenBy":"9.9.9"`) {
		t.Fatalf("writtenBy not stamped: %s", raw)
	}
	snaps, _ := filepath.Glob(path + ".bak-*")
	if len(snaps) != 5 {
		t.Fatalf("versioned snapshots = %d, want 5", len(snaps))
	}
	if _, err := os.Stat(path + ".bak"); err != nil {
		t.Fatalf("latest .bak missing: %v", err)
	}
}

func TestVersionNewer(t *testing.T) {
	if !versionNewer("1.2.0", "1.1.9") || versionNewer("1.1.9", "1.2.0") || versionNewer("dev", "1.0.0") {
		t.Fatal("version comparison wrong")
	}
}
