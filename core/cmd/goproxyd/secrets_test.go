package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// captureLog redirects the standard logger for the duration of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	return &buf
}

func writeSecret(t *testing.T, mode os.FileMode, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	// WriteFile applies the umask; force the exact mode for the test.
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestResolveSecretFromFile(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	p := writeSecret(t, 0o600, "tok-test-1\n")
	v, src, err := resolveSecret("admin-token", "", p, "")
	if err != nil || v != "tok-test-1" || src != "file" {
		t.Fatalf("got %q %q %v", v, src, err)
	}
}

func TestResolveSecretRejectsWorldReadableFile(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	p := writeSecret(t, 0o644, "tok-test-2\n")
	_, _, err := resolveSecret("admin-token", "", p, "")
	if err == nil || !strings.Contains(err.Error(), "permissions") {
		t.Fatalf("want permissions error, got %v", err)
	}
}

func TestResolveSecretCredentialsDirWins(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "admin-token"), []byte("tok-test-cred\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	t.Setenv("GOPROXY_ADMIN_TOKEN", "tok-test-env")
	p := writeSecret(t, 0o600, "tok-test-file\n")
	captureLog(t)
	v, src, err := resolveSecret("admin-token", "tok-test-flag", p, "GOPROXY_ADMIN_TOKEN")
	if err != nil || v != "tok-test-cred" || src != "credential" {
		t.Fatalf("got %q %q %v", v, src, err)
	}
}

func TestResolveSecretEnvBeatsFlag(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("GOPROXY_PASSWORD", "pw-test-env")
	captureLog(t)
	v, src, err := resolveSecret("config-password", "pw-test-flag", "", "GOPROXY_PASSWORD")
	if err != nil || v != "pw-test-env" || src != "env" {
		t.Fatalf("got %q %q %v", v, src, err)
	}
}

func TestResolveSecretFlagIsLastAndWarns(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("GOPROXY_ADMIN_TOKEN", "")
	buf := captureLog(t)
	v, src, err := resolveSecret("admin-token", "tok-test-flag", "", "GOPROXY_ADMIN_TOKEN")
	if err != nil || v != "tok-test-flag" || src != "flag" {
		t.Fatalf("got %q %q %v", v, src, err)
	}
	if !strings.Contains(buf.String(), "visible to all local users") {
		t.Fatalf("expected argv warning, log was %q", buf.String())
	}
	// The warning is one-time per secret name.
	buf.Reset()
	if _, _, err := resolveSecret("admin-token", "tok-test-flag", "", ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "visible to all local users") {
		t.Fatalf("warning repeated: %q", buf.String())
	}
}

func TestResolveSecretNothingSet(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	v, src, err := resolveSecret("config-password", "", "", "")
	if err != nil || v != "" || src != "" {
		t.Fatalf("got %q %q %v", v, src, err)
	}
}

// "Encrypt config" leaves the password in <data-dir>/config-password. The
// daemon finds it however it is started; a password given on purpose wins.
func TestResolveConfigPasswordFindsFileInDataDir(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("GOPROXY_PASSWORD", "")
	dir := t.TempDir()
	if pw, err := resolveConfigPassword(dir, "", ""); err != nil || pw != "" {
		t.Fatalf("no file: got %q, %v", pw, err)
	}
	if _, err := config.WriteConfigPassword(dir, "pw-test-datadir"); err != nil {
		t.Fatal(err)
	}
	if pw, err := resolveConfigPassword(dir, "", ""); err != nil || pw != "pw-test-datadir" {
		t.Fatalf("got %q, %v; want the password from the data dir", pw, err)
	}
	if pw, err := resolveConfigPassword(dir, "", writeSecret(t, 0o600, "pw-test-file")); err != nil || pw != "pw-test-file" {
		t.Fatalf("--password-file must win: got %q, %v", pw, err)
	}
	t.Setenv("GOPROXY_PASSWORD", "pw-test-env")
	if pw, err := resolveConfigPassword(dir, "", ""); err != nil || pw != "pw-test-env" {
		t.Fatalf("GOPROXY_PASSWORD must win: got %q, %v", pw, err)
	}
	t.Setenv("GOPROXY_PASSWORD", "")
	if err := os.Chmod(filepath.Join(dir, config.ConfigPasswordFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveConfigPassword(dir, "", ""); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("a readable password file must be refused with the fix: %v", err)
	}
}
