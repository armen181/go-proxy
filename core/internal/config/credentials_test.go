package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEnsureAdminAuthGeneratesRandomPassword: a first start writes a random
// 24-character password (not "admin"), mode 0600, and forces a change.
func TestEnsureAdminAuthGeneratesRandomPassword(t *testing.T) {
	read := func(dir string) (string, os.FileInfo, *Config) {
		cfg := New()
		cfg.Normalize()
		if err := cfg.EnsureAdminAuth(dir); err != nil {
			t.Fatalf("EnsureAdminAuth: %v", err)
		}
		data, err := os.ReadFile(filepath.Join(dir, AdminCredentialsFile))
		if err != nil {
			t.Fatalf("read credentials: %v", err)
		}
		var f adminCredentialsFile
		if err := json.Unmarshal(data, &f); err != nil {
			t.Fatalf("credentials JSON: %v", err)
		}
		if !strings.HasPrefix(f.Password, rollbackPasswordPrefix) {
			t.Fatalf("credentials file still stores plaintext: %s", data)
		}
		if len(f.PasswordHash) == 0 || len(f.Salt) == 0 {
			t.Fatalf("credentials file has no hash/salt")
		}
		pw, err := os.ReadFile(filepath.Join(dir, AdminInitialPasswordFile))
		if err != nil {
			t.Fatalf("read initial password: %v", err)
		}
		if strings.Contains(string(data), strings.TrimSpace(string(pw))) {
			t.Fatalf("credentials file stores the initial password: %s", data)
		}
		fi, err := os.Stat(filepath.Join(dir, AdminCredentialsFile))
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		return strings.TrimSpace(string(pw)), fi, cfg
	}
	p1, fi, cfg := read(t.TempDir())
	p2, _, _ := read(t.TempDir())
	if p1 == p2 {
		t.Fatalf("two first starts produced the same password")
	}
	if len(p1) != 24 || p1 == "admin" {
		t.Fatalf("password %q: want 24 chars and not admin", p1)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", fi.Mode().Perm())
	}
	if !cfg.AdminAuth.MustChange {
		t.Fatalf("first-run credentials must set MustChange")
	}
}

// TestExistingDefaultPasswordForcedToChange: a credentials file that still
// holds the default password is forced into a change.
func TestExistingDefaultPasswordForcedToChange(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, AdminCredentialsFile), []byte(`{"username":"admin","password":"admin"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := New()
	cfg.Normalize()
	if err := cfg.EnsureAdminAuth(dir); err != nil {
		t.Fatalf("EnsureAdminAuth: %v", err)
	}
	if !cfg.AdminAuth.MustChange {
		t.Fatalf("default password must set MustChange")
	}
}

// TestExistingCustomPasswordNotForcedToChange: an upgraded install with a
// user-chosen password is not forced into a change (Review Focus #1).
func TestExistingCustomPasswordNotForcedToChange(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, AdminCredentialsFile), []byte(`{"username":"admin","password":"my-own-long-password"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := New()
	cfg.Normalize()
	if err := cfg.EnsureAdminAuth(dir); err != nil {
		t.Fatalf("EnsureAdminAuth: %v", err)
	}
	if cfg.AdminAuth.MustChange {
		t.Fatalf("custom password must not set MustChange")
	}
}

// A legacy plaintext file is migrated to hash-only with a backup, preserving
// the password and the custom-password (no forced change) behavior.
func TestLegacyPlaintextCredentialsMigrateToHashOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, AdminCredentialsFile)
	if err := os.WriteFile(path, []byte(`{"username":"admin","password":"old-plaintext-pw"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := New()
	cfg.Normalize()
	if err := cfg.EnsureAdminAuth(dir); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "old-plaintext-pw") {
		t.Fatalf("plaintext remained in %s", raw)
	}
	if !VerifyPassword("old-plaintext-pw", cfg.AdminAuth.PasswordHash, cfg.AdminAuth.Salt) {
		t.Fatal("migrated password does not verify")
	}
	bak, err := os.ReadFile(path + ".bak")
	if err != nil || !strings.Contains(string(bak), "old-plaintext-pw") {
		t.Fatalf("legacy backup missing: %v %q", err, bak)
	}
}

// oldVersionLogin is what GoProxy up to 7113dfb does with the credentials
// file: it needs a plaintext username and password and refuses to start
// without them. It returns the login that version would accept.
func oldVersionLogin(t *testing.T, dir string) (username, password string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, AdminCredentialsFile))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(f.Username) == "" || f.Password == "" {
		t.Fatalf("the old version refuses this file: %s", data)
	}
	return f.Username, f.Password
}

func ensureAuth(t *testing.T, dir string) *AdminAuth {
	t.Helper()
	cfg := New()
	if err := cfg.EnsureAdminAuth(dir); err != nil {
		t.Fatalf("EnsureAdminAuth: %v", err)
	}
	return cfg.AdminAuth
}

// After an upgrade the old version must still start on the same files: the
// owner's rollback swaps only the binary. The value it finds is random, never
// the real password, and it is no login for this version.
func TestMigratedCredentialsStillStartTheOldVersion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, AdminCredentialsFile)
	if err := os.WriteFile(path, []byte(`{"username":"owner","password":"old-plaintext-pw"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ensureAuth(t, dir)
	user, rollback := oldVersionLogin(t, dir)
	if user != "owner" || rollback == "old-plaintext-pw" || !strings.HasPrefix(rollback, rollbackPasswordPrefix) {
		t.Fatalf("old version would log in as %q / %q", user, rollback)
	}
	migrated, _ := os.ReadFile(path)

	// Later starts read the hash: same login, nothing rewritten, .bak kept.
	aa := ensureAuth(t, dir)
	if !VerifyPassword("old-plaintext-pw", aa.PasswordHash, aa.Salt) || VerifyPassword(rollback, aa.PasswordHash, aa.Salt) {
		t.Fatal("the rollback value changed the login of this version")
	}
	if again, _ := os.ReadFile(path); string(again) != string(migrated) {
		t.Fatalf("a normal start rewrote the file:\n%s\n%s", migrated, again)
	}
	if bak, _ := os.ReadFile(path + ".bak"); !strings.Contains(string(bak), "old-plaintext-pw") {
		t.Fatalf(".bak no longer holds the file from before the migration: %s", bak)
	}
}

// Every file this version writes itself keeps the same promise.
func TestNewCredentialsStartTheOldVersion(t *testing.T) {
	first, changed := t.TempDir(), t.TempDir()
	ensureAuth(t, first)
	oldVersionLogin(t, first)
	if err := WriteAdminCredentials(changed, "owner", "a-new-long-password"); err != nil {
		t.Fatal(err)
	}
	if _, pw := oldVersionLogin(t, changed); strings.Contains(pw, "a-new-long-password") {
		t.Fatal("the new password was stored in plaintext")
	}
	if aa := ensureAuth(t, changed); !VerifyPassword("a-new-long-password", aa.PasswordHash, aa.Salt) {
		t.Fatal("the changed password does not verify")
	}
}

// A password typed into the file by hand wins over the stored hash.
func TestHandEditedPasswordReplacesHash(t *testing.T) {
	dir := t.TempDir()
	ensureAuth(t, dir)
	path := filepath.Join(dir, AdminCredentialsFile)
	_, rollback := oldVersionLogin(t, dir)
	data, _ := os.ReadFile(path)
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), rollback, "typed-by-the-owner", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if aa := ensureAuth(t, dir); !VerifyPassword("typed-by-the-owner", aa.PasswordHash, aa.Salt) {
		t.Fatal("the hand-edited password was ignored")
	}
	if raw, _ := os.ReadFile(path); strings.Contains(string(raw), "typed-by-the-owner") {
		t.Fatalf("plaintext remained in %s", raw)
	}
}

// The plaintext .bak is only useful until the password changes.
func TestPasswordChangeRemovesPlaintextBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, AdminCredentialsFile)
	if err := os.WriteFile(path, []byte(`{"username":"admin","password":"old-plaintext-pw"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ensureAuth(t, dir)
	if err := WriteAdminCredentials(dir, "admin", "a-new-long-password"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("the old plaintext password is still on disk: %v", err)
	}
}
