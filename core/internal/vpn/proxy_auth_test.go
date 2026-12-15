package vpn

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestVPNProxyURLCarriesCredentialsButLogsRedacted: the tunnel URL handed to
// the transport carries the per-container secret. Logs see only RedactURL.
// Lookup uses cached status and never calls docker.
func TestVPNProxyURLCarriesCredentialsButLogsRedacted(t *testing.T) {
	dir := t.TempDir()
	m := NewDockerManager(dir, nil)
	m.SetExecFn(func(ctx context.Context, args ...string) ([]byte, error) {
		t.Errorf("ProxyURLForAccount must not call docker, got %v", args)
		return nil, nil
	})
	const secret = "0123456789abcdef-test-secret"
	if err := os.MkdirAll(filepath.Join(dir, "acct-s"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "acct-s", proxySecretFile), []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.status["acct-s"] = &Status{AccountID: "acct-s", Enabled: true, Connected: true,
		ProxyURL: "http://127.0.0.1:32770", ProxyPort: 32770}

	u, ok := m.ProxyURLForAccount("acct-s")
	if !ok || u == nil {
		t.Fatalf("ProxyURLForAccount not ok")
	}
	if u.User == nil {
		t.Fatalf("proxy URL has no credentials")
	}
	if pw, _ := u.User.Password(); pw != secret {
		t.Fatalf("proxy password mismatch")
	}
	red := RedactURL(u)
	if strings.Contains(red, secret) {
		t.Fatalf("RedactURL leaked the secret: %s", red)
	}
	if !strings.Contains(red, "xxxxx") {
		t.Fatalf("RedactURL = %q, want xxxxx placeholder", red)
	}
}

// TestVPNProxyWithoutSecretIsUnavailable: a tunnel without its secret is not
// handed out, so nothing reaches an unauthenticated proxy.
func TestVPNProxyWithoutSecretIsUnavailable(t *testing.T) {
	dir := t.TempDir()
	m := NewDockerManager(dir, nil)
	m.status["acct-n"] = &Status{AccountID: "acct-n", Enabled: true, Connected: true,
		ProxyURL: "http://127.0.0.1:32771", ProxyPort: 32771}
	if _, ok := m.ProxyURLForAccount("acct-n"); ok {
		t.Fatalf("tunnel without secret must not be returned")
	}
}

// TestEnsureProxySecretReuseAndPerms: the secret is created 0600, reused on
// later calls, and reported as pre-existing so a container created before
// authentication existed gets recreated.
func TestEnsureProxySecretReuseAndPerms(t *testing.T) {
	dir := t.TempDir()
	s1, existed, err := ensureProxySecret(dir)
	if err != nil || existed || len(s1) < 32 {
		t.Fatalf("first ensure: secret=%q existed=%v err=%v", s1, existed, err)
	}
	fi, err := os.Stat(filepath.Join(dir, proxySecretFile))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("secret perms = %v, want 0600", fi.Mode().Perm())
	}
	s2, existed, err := ensureProxySecret(dir)
	if err != nil || !existed || s2 != s1 {
		t.Fatalf("second ensure: same=%v existed=%v err=%v", s2 == s1, existed, err)
	}
}
