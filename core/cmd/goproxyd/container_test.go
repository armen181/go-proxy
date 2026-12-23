package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// containerEnv clears the secret sources that could leak in from the test
// host, so each case sees only what it sets.
func containerEnv(t *testing.T) {
	t.Helper()
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("GOPROXY_ADMIN_PASSWORD", "")
	t.Setenv("GOPROXY_ADMIN_PASSWORD_FILE", "")
}

func TestSeedContainerAdminWritesFileFromEnv(t *testing.T) {
	containerEnv(t)
	dir := t.TempDir()
	t.Setenv("GOPROXY_ADMIN_PASSWORD", "owner-chosen-pw")
	if err := seedContainerAdmin(dir); err != nil {
		t.Fatalf("seedContainerAdmin: %v", err)
	}
	path := filepath.Join(dir, config.AdminCredentialsFile)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("credentials file not written: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", fi.Mode().Perm())
	}
	cfg := config.New()
	if err := cfg.EnsureAdminAuth(dir); err != nil {
		t.Fatalf("EnsureAdminAuth: %v", err)
	}
	if cfg.AdminAuth.MustChange {
		t.Fatalf("a password chosen by the owner must not force a change")
	}
}

func TestSeedContainerAdminFileWinsOverEnv(t *testing.T) {
	containerEnv(t)
	dir := t.TempDir()
	path := filepath.Join(dir, config.AdminCredentialsFile)
	existing := `{"username":"admin","password":"file-password-1"}`
	if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOPROXY_ADMIN_PASSWORD", "env-password-2")
	if err := seedContainerAdmin(dir); err != nil {
		t.Fatalf("seedContainerAdmin: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != existing {
		t.Fatalf("existing credentials file was changed")
	}
}

func TestSeedContainerAdminMissingPasswordIsOneClearLine(t *testing.T) {
	containerEnv(t)
	dir := t.TempDir()
	err := seedContainerAdmin(dir)
	if err == nil {
		t.Fatalf("first start without a password must fail")
	}
	if !strings.Contains(err.Error(), "GOPROXY_ADMIN_PASSWORD") || strings.Contains(err.Error(), "\n") {
		t.Fatalf("error must name the variable on one line: %q", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, config.AdminCredentialsFile)); statErr == nil {
		t.Fatalf("no credentials file may be written on failure")
	}
}

func TestSeedContainerAdminShortPasswordHidesValue(t *testing.T) {
	containerEnv(t)
	t.Setenv("GOPROXY_ADMIN_PASSWORD", "abc12")
	err := seedContainerAdmin(t.TempDir())
	if err == nil {
		t.Fatalf("a password shorter than 8 characters must fail")
	}
	if !strings.Contains(err.Error(), "8") || strings.Contains(err.Error(), "abc12") {
		t.Fatalf("error %q must state the minimum and must not echo the value", err)
	}
}

func TestSeedContainerAdminReadsPasswordFile(t *testing.T) {
	containerEnv(t)
	dir := t.TempDir()
	pwFile := filepath.Join(dir, "pw")
	if err := os.WriteFile(pwFile, []byte("file-owner-pw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOPROXY_ADMIN_PASSWORD_FILE", pwFile)
	if err := seedContainerAdmin(dir); err != nil {
		t.Fatalf("seedContainerAdmin: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, config.AdminCredentialsFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "file-owner-pw") || !strings.Contains(string(got), "passwordHash") {
		t.Fatalf("credentials file must store only the hash: %s", got)
	}
	cfg := config.New()
	if err := cfg.EnsureAdminAuth(dir); err != nil {
		t.Fatal(err)
	}
	if cfg.AdminAuth.MustChange || !config.VerifyPassword("file-owner-pw", cfg.AdminAuth.PasswordHash, cfg.AdminAuth.Salt) {
		t.Fatalf("password from file not used")
	}
}
