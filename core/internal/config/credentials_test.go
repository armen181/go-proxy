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
		if f.Password != "" || strings.Contains(string(data), `"password"`) {
			t.Fatalf("credentials file still stores plaintext: %s", data)
		}
		if len(f.PasswordHash) == 0 || len(f.Salt) == 0 {
			t.Fatalf("credentials file has no hash/salt")
		}
		pw, err := os.ReadFile(filepath.Join(dir, AdminInitialPasswordFile))
		if err != nil {
			t.Fatalf("read initial password: %v", err)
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
