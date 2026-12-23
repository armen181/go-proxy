package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	if kept, _ := os.ReadFile(matches[0]); string(kept) != "{not json" {
		t.Fatalf("the damaged file was not kept: %q", kept)
	}
	// The good copy is in place again, whatever happens before the next save.
	restored, _ := os.ReadFile(path)
	if bak, _ := os.ReadFile(path + ".bak"); len(bak) == 0 || string(restored) != string(bak) {
		t.Fatalf("config.json was not restored from .bak: %q", restored)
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
	if !VersionNewer("1.2.0", "1.1.9") || VersionNewer("1.1.9", "1.2.0") || VersionNewer("dev", "1.0.0") {
		t.Fatal("version comparison wrong")
	}
}

func saveAccounts(t *testing.T, path, password string, names ...string) {
	t.Helper()
	for _, name := range names {
		c := New()
		c.Accounts = []Account{{ID: name, Name: name, Key: "sk-test-" + name, Enabled: true}}
		if err := c.Save(path, password); err != nil {
			t.Fatal(err)
		}
	}
}

func truncateFile(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data[:len(data)/2], 0o600); err != nil {
		t.Fatal(err)
	}
}

// A torn encrypted config is damaged, not "plaintext": the encrypted .bak is
// opened with the password and nothing is replaced with an empty config.
func TestTornEncryptedConfigRestoresBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	saveAccounts(t, path, "pw-test", "a1", "a2")
	truncateFile(t, path)
	for start := 1; start <= 2; start++ {
		cfg, created, err := LoadOrCreate(path, "pw-test")
		if err != nil || created {
			t.Fatalf("start %d: created=%v err=%v", start, created, err)
		}
		if len(cfg.Accounts) != 1 || cfg.Accounts[0].ID != "a1" {
			t.Fatalf("start %d: accounts %+v, want the ones from .bak", start, cfg.Accounts)
		}
		if err := cfg.Save(path, "pw-test"); err != nil {
			t.Fatal(err)
		}
	}
}

// The first damaged file after "Encrypt config" has a plaintext .bak.
func TestTornEncryptedConfigRestoresPlaintextBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	saveAccounts(t, path, "", "a1")
	saveAccounts(t, path, "pw-test", "a1")
	truncateFile(t, path)
	cfg, _, err := LoadOrCreate(path, "pw-test")
	if err != nil || len(cfg.Accounts) != 1 {
		t.Fatalf("got %+v, %v", cfg, err)
	}
}

// Without a usable .bak every start stops with the same clear message, and no
// file is changed: an empty config would push the good snapshots out.
func TestDamagedConfigWithoutBackupNeverBecomesEmpty(t *testing.T) {
	for _, password := range []string{"", "pw-test"} {
		path := filepath.Join(t.TempDir(), "config.json")
		saveAccounts(t, path, password, "a1", "a2", "a3", "a4")
		truncateFile(t, path)
		truncateFile(t, path+".bak")
		snaps, _ := filepath.Glob(path + ".bak-*")
		truncateFile(t, snaps[len(snaps)-1]) // same moment, same damage
		before := dirContent(t, filepath.Dir(path))
		for start := 1; start <= 2; start++ {
			_, _, err := LoadOrCreate(path, password)
			if err == nil {
				t.Fatalf("start %d: a damaged config was replaced", start)
			}
			if !strings.Contains(err.Error(), "cp -p '"+snaps[1]+"' '"+path+"'") {
				t.Fatalf("start %d: the error does not name the newest good copy: %v", start, err)
			}
			if after := dirContent(t, filepath.Dir(path)); after != before {
				t.Fatalf("start %d changed the files:\n%s\n%s", start, before, after)
			}
		}
	}
}

// A missing config.json next to backups is not a first start.
func TestMissingConfigWithCopiesIsNotCreated(t *testing.T) {
	for _, copyName := range []string{".bak", ".bak-20260101-000000.000000000", ".corrupt-1"} {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path+copyName, []byte(`{"accounts":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		_, created, err := LoadOrCreate(path, "")
		if err == nil || created || !strings.Contains(err.Error(), "move config.json") {
			t.Fatalf("%s: created=%v err=%v", copyName, created, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s: an empty config was written", copyName)
		}
	}
}

// Saves that change nothing write nothing, also when each write would differ
// because of a new salt, and the last use of a token is not worth a snapshot.
func TestUnchangedSavesKeepSnapshots(t *testing.T) {
	for _, password := range []string{"", "pw-test"} {
		path := filepath.Join(t.TempDir(), "config.json")
		saveAccounts(t, path, password, "a1", "a2", "a3")
		cfg, err := Load(path, password)
		if err != nil {
			t.Fatal(err)
		}
		cfg.APITokens = []APIToken{{ID: "t1", Name: "phone", Hash: "h"}}
		if err := cfg.Save(path, password); err != nil {
			t.Fatal(err)
		}
		before := dirContent(t, filepath.Dir(path))
		for i := 0; i < 6; i++ {
			// A restart: nothing is remembered, and the file is loaded first.
			saveMu.Lock()
			delete(lastSaved, path)
			saveMu.Unlock()
			if cfg, err = Load(path, password); err != nil {
				t.Fatal(err)
			}
			if err := cfg.Save(path, password); err != nil {
				t.Fatal(err)
			}
		}
		if after := dirContent(t, filepath.Dir(path)); after != before {
			t.Fatalf("saving the same config changed the files:\n%s\n%s", before, after)
		}
		snaps, _ := filepath.Glob(path + ".bak*")
		for i := 0; i < 6; i++ {
			cfg.APITokens[0].LastUsedAt = time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC)
			if err := cfg.Save(path, password); err != nil {
				t.Fatal(err)
			}
		}
		if again, _ := filepath.Glob(path + ".bak*"); strings.Join(again, " ") != strings.Join(snaps, " ") {
			t.Fatalf("token use replaced the snapshots:\n%v\n%v", snaps, again)
		}
		if got, err := Load(path, password); err != nil || got.APITokens[0].LastUsedAt.Minute() != 5 {
			t.Fatalf("the last use was not saved: %+v, %v", got, err)
		}
		// Real changes still make one, and a file changed by hand is replaced.
		saveAccounts(t, path, password, "a4")
		if again, _ := filepath.Glob(path + ".bak*"); strings.Join(again, " ") == strings.Join(snaps, " ") {
			t.Fatal("a real change made no snapshot")
		}
		if err := os.WriteFile(path, []byte(`{}`), 0o644); err != nil {
			t.Fatal(err)
		}
		saveAccounts(t, path, password, "a4")
		if got, err := Load(path, password); err != nil || len(got.Accounts) != 1 {
			t.Fatalf("the file on disk was not replaced: %+v, %v", got, err)
		}
	}
}

// A config that others can read is written again even when nothing changed.
func TestUnchangedSaveTightensPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	saveAccounts(t, path, "", "a1")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	saveAccounts(t, path, "", "a1")
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", fi.Mode().Perm())
	}
}

// dirContent lists the files of dir with their contents.
func dirContent(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, e := range entries {
		data, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		b.WriteString(e.Name() + "=" + hashID(string(data)) + "\n")
	}
	return b.String()
}
