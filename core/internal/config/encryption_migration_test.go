package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Turning encryption on over an existing plaintext config must load it,
// write an encrypted file, and keep the plaintext as a backup.
func TestLoadOrCreateMigratesPlaintextToEncrypted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cfg := New()
	cfg.Accounts = []Account{{ID: "a1", Name: "one", Key: "sk-test-migrate", Enabled: true}}
	if err := cfg.Save(path, ""); err != nil {
		t.Fatal(err)
	}
	plain, _ := os.ReadFile(path)
	if !strings.Contains(string(plain), "sk-test-migrate") {
		t.Fatal("test fixture is not plaintext")
	}
	got, created, err := LoadOrCreate(path, "correct horse battery staple")
	if err != nil {
		t.Fatalf("LoadOrCreate with password: %v", err)
	}
	if created {
		t.Fatal("existing config reported as created")
	}
	if len(got.Accounts) != 1 || got.Accounts[0].Key != "sk-test-migrate" {
		t.Fatalf("migrated config lost accounts: %+v", got.Accounts)
	}
	enc, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(enc), "sk-test-migrate") || !strings.Contains(string(enc), `"kdf":"argon2id"`) {
		t.Fatalf("config is not encrypted after migration")
	}
	bak, err := os.ReadFile(path + ".bak")
	if err != nil || !strings.Contains(string(bak), "sk-test-migrate") {
		t.Fatalf("plaintext backup missing: %v", err)
	}
	if _, err := Load(path, "correct horse battery staple"); err != nil {
		t.Fatalf("encrypted config does not load: %v", err)
	}
}
