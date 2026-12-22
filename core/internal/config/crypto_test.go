package config

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"golang.org/x/crypto/argon2"
)

// TestHashPasswordRoundTrip: HashPassword + VerifyPassword match for the
// correct password and reject wrong ones.
func TestHashPasswordRoundTrip(t *testing.T) {
	hash, salt, err := HashPassword("test-password-1")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if len(hash) != argonKeyLen {
		t.Fatalf("hash length = %d, want %d", len(hash), argonKeyLen)
	}
	if len(salt) != passwordSaltLen {
		t.Fatalf("salt length = %d, want %d", len(salt), passwordSaltLen)
	}
	if !VerifyPassword("test-password-1", hash, salt) {
		t.Fatalf("VerifyPassword rejected the correct password")
	}
	if VerifyPassword("wrong-password", hash, salt) {
		t.Fatalf("VerifyPassword accepted a wrong password")
	}
	if VerifyPassword("", hash, salt) {
		t.Fatalf("VerifyPassword accepted an empty password")
	}
}

// TestHashPasswordDifferentSalts: two hashes of the same password must differ
// (random salts) and both must verify.
func TestHashPasswordDifferentSalts(t *testing.T) {
	h1, s1, err := HashPassword("same-password")
	if err != nil {
		t.Fatalf("HashPassword 1: %v", err)
	}
	h2, s2, err := HashPassword("same-password")
	if err != nil {
		t.Fatalf("HashPassword 2: %v", err)
	}
	if bytes.Equal(h1, h2) {
		t.Fatalf("two hashes of the same password are identical (no random salt)")
	}
	if bytes.Equal(s1, s2) {
		t.Fatalf("two salts are identical")
	}
	if !VerifyPassword("same-password", h1, s1) || !VerifyPassword("same-password", h2, s2) {
		t.Fatalf("hash verification failed for one of the salted hashes")
	}
	// Cross-verify: password against the other hash must fail.
	if VerifyPassword("same-password", h1, s2) {
		t.Fatalf("password verified against mismatched salt+hash")
	}
}

// TestVerifyPasswordMalformed: wrong-length salt/hash are rejected without a
// panic.
func TestVerifyPasswordMalformed(t *testing.T) {
	hash, salt, err := HashPassword("pw")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if VerifyPassword("pw", hash[:8], salt) {
		t.Fatalf("short hash accepted")
	}
	if VerifyPassword("pw", hash, salt[:4]) {
		t.Fatalf("short salt accepted")
	}
	if VerifyPassword("pw", nil, nil) {
		t.Fatalf("nil hash+salt accepted")
	}
}

// TestEnsureAdminAuthCreatesFileAndHash: with no credentials file present,
// EnsureAdminAuth generates admin-credentials.json (username admin + a random
// password) and hashes it into AdminAuth. The stored password verifies.
func TestEnsureAdminAuthCreatesFileAndHash(t *testing.T) {
	dir := t.TempDir()
	cfg := New()
	cfg.Normalize()
	if err := cfg.EnsureAdminAuth(dir); err != nil {
		t.Fatalf("EnsureAdminAuth: %v", err)
	}
	if cfg.AdminAuth == nil {
		t.Fatalf("EnsureAdminAuth did not set AdminAuth")
	}
	if cfg.AdminAuth.Username != "admin" {
		t.Fatalf("username = %q, want %q", cfg.AdminAuth.Username, "admin")
	}
	data, err := os.ReadFile(dir + "/" + AdminCredentialsFile)
	if err != nil {
		t.Fatalf("credentials file not created: %v", err)
	}
	var f adminCredentialsFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("credentials file invalid JSON: %v", err)
	}
	if f.Password != "" {
		t.Fatalf("credentials file stores a plaintext password")
	}
	pw, err := os.ReadFile(dir + "/" + AdminInitialPasswordFile)
	if err != nil {
		t.Fatalf("initial password file: %v", err)
	}
	if !VerifyPassword(strings.TrimSpace(string(pw)), cfg.AdminAuth.PasswordHash, cfg.AdminAuth.Salt) {
		t.Fatalf("file password does not verify against the hash")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config with ensured AdminAuth invalid: %v", err)
	}
}

// TestEnsureAdminAuthReadsExistingFile: an existing credentials file is the
// source of truth — its password is re-hashed into AdminAuth on every call.
func TestEnsureAdminAuthReadsExistingFile(t *testing.T) {
	dir := t.TempDir()
	payload := []byte(`{"username":"operator","password":"s3cret-file-password"}`)
	if err := os.WriteFile(dir+"/"+AdminCredentialsFile, payload, 0o600); err != nil {
		t.Fatalf("write credentials file: %v", err)
	}
	cfg := &Config{}
	if err := cfg.EnsureAdminAuth(dir); err != nil {
		t.Fatalf("EnsureAdminAuth: %v", err)
	}
	if cfg.AdminAuth.Username != "operator" {
		t.Fatalf("username = %q, want operator", cfg.AdminAuth.Username)
	}
	if !VerifyPassword("s3cret-file-password", cfg.AdminAuth.PasswordHash, cfg.AdminAuth.Salt) {
		t.Fatalf("file password does not verify")
	}
}

// TestNormalizePreservesExistingAdminAuth: Normalize must not touch an
// existing AdminAuth (credentials are managed via EnsureAdminAuth / the
// credentials file, not Normalize).
func TestNormalizePreservesExistingAdminAuth(t *testing.T) {
	hash, salt, err := HashPassword("new-password")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	cfg := &Config{AdminAuth: &AdminAuth{
		Username:     "changed-user",
		PasswordHash: hash,
		Salt:         salt,
	}}
	cfg.Normalize()
	if cfg.AdminAuth == nil {
		t.Fatalf("Normalize dropped the existing AdminAuth")
	}
	if cfg.AdminAuth.Username != "changed-user" {
		t.Fatalf("existing username overwritten: %q", cfg.AdminAuth.Username)
	}
	if !VerifyPassword("new-password", cfg.AdminAuth.PasswordHash, cfg.AdminAuth.Salt) {
		t.Fatalf("existing password hash was overwritten")
	}
}

// TestAdminAuthValidate: non-empty username + 32-byte hash + 16-byte salt are
// required when AdminAuth is set; nil AdminAuth is fine.
func TestAdminAuthValidate(t *testing.T) {
	hash, salt, err := HashPassword("pw")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	valid := func(aa *AdminAuth) error {
		cfg := New()
		cfg.AdminAuth = aa
		return cfg.Validate()
	}
	if err := valid(&AdminAuth{Username: "u", PasswordHash: hash, Salt: salt}); err != nil {
		t.Fatalf("valid AdminAuth rejected: %v", err)
	}
	if err := valid(nil); err != nil {
		t.Fatalf("nil AdminAuth rejected: %v", err)
	}
	for name, aa := range map[string]*AdminAuth{
		"empty username": {Username: " ", PasswordHash: hash, Salt: salt},
		"short hash":     {Username: "u", PasswordHash: hash[:8], Salt: salt},
		"long hash":      {Username: "u", PasswordHash: append(append([]byte(nil), hash...), 0), Salt: salt},
		"short salt":     {Username: "u", PasswordHash: hash, Salt: salt[:8]},
		"long salt":      {Username: "u", PasswordHash: hash, Salt: append(append([]byte(nil), salt...), 0)},
		"nil hash":       {Username: "u", PasswordHash: nil, Salt: salt},
		"nil salt":       {Username: "u", PasswordHash: hash, Salt: nil},
	} {
		if err := valid(aa); err == nil {
			t.Fatalf("%s: invalid AdminAuth accepted", name)
		}
	}
}

// TestAdminAuthRoundTripThroughConfig: the AdminAuth survives a Save/Load
// round-trip (encrypted) with the hash/salt intact.
func TestAdminAuthRoundTripThroughConfig(t *testing.T) {
	cfg := New()
	cfg.Normalize()
	const pw = "round-trip-password"
	hash, salt, err := HashPassword(pw)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	cfg.AdminAuth = &AdminAuth{Username: "rt-user", PasswordHash: hash, Salt: salt}
	dir := t.TempDir()
	path := dir + "/config.json"
	if err := cfg.Save(path, "pw"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := Load(path, "pw")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.AdminAuth == nil || loaded.AdminAuth.Username != "rt-user" {
		t.Fatalf("AdminAuth lost on round-trip: %+v", loaded.AdminAuth)
	}
	if !VerifyPassword(pw, loaded.AdminAuth.PasswordHash, loaded.AdminAuth.Salt) {
		t.Fatalf("password no longer verifies after round-trip")
	}
}

// legacyEnvelopeForTest reproduces the envelope written by the pre-v2 code
// (kdf argon2id, version 1, Argon2id t=1, no AAD). It is kept independent of
// the production Marshal so the back-compat test cannot drift with it.
func legacyEnvelopeForTest(t *testing.T, v any, password string) []byte {
	t.Helper()
	plain, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		t.Fatal(err)
	}
	key := argon2.IDKey([]byte(password), salt, 1, 64*1024, 4, 32)
	defer clear(key)
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	sealed := gcm.Seal(nil, nonce, plain, nil)
	out, err := json.Marshal(map[string]any{
		"kdf": "argon2id", "version": 1,
		"salt": salt, "nonce": nonce, "data": sealed,
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// mutateEnvelopeForTest decodes an envelope, applies mutate and re-encodes it.
func mutateEnvelopeForTest(t *testing.T, data []byte, mutate func(m map[string]any)) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	mutate(m)
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("encode envelope: %v", err)
	}
	return out
}

type envelopePayloadForTest struct {
	Name  string   `json:"name"`
	Keys  []string `json:"keys"`
	Count int      `json:"count"`
}

// TestMarshalRecordsArgonParams: a new envelope is v2 and stores the Argon2id
// cost parameters it was sealed with.
func TestMarshalRecordsArgonParams(t *testing.T) {
	data, err := Marshal(envelopePayloadForTest{Name: "x"}, "pw")
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if m["v"] != float64(2) {
		t.Fatalf("v = %v, want 2", m["v"])
	}
	if m["t"] != float64(3) {
		t.Fatalf("t = %v, want 3", m["t"])
	}
	if m["m"] != float64(65536) {
		t.Fatalf("m = %v, want 65536", m["m"])
	}
	if m["p"] != float64(argonThreads) {
		t.Fatalf("p = %v, want %d", m["p"], argonThreads)
	}
	var got envelopePayloadForTest
	if err := Unmarshal(data, "pw", &got); err != nil {
		t.Fatalf("Unmarshal v2: %v", err)
	}
	if got.Name != "x" {
		t.Fatalf("round trip lost payload: %+v", got)
	}
}

// TestUnmarshalLegacyEnvelopeNoParams: an envelope written by the pre-change
// code (t=1, no stored parameters, no AAD) still decrypts.
func TestUnmarshalLegacyEnvelopeNoParams(t *testing.T) {
	want := envelopePayloadForTest{Name: "legacy", Keys: []string{"a", "b"}, Count: 7}
	data := legacyEnvelopeForTest(t, want, "old-pw")
	var got envelopePayloadForTest
	if err := Unmarshal(data, "old-pw", &got); err != nil {
		t.Fatalf("legacy envelope rejected: %v", err)
	}
	if got.Name != want.Name || got.Count != want.Count || len(got.Keys) != 2 {
		t.Fatalf("legacy payload mismatch: %+v", got)
	}
	if err := Unmarshal(data, "wrong", &got); err == nil {
		t.Fatalf("legacy envelope decrypted with a wrong password")
	}
}

// TestLegacyEnvelopeUpgradesToV2OnSave: a legacy file loads, and the next
// Marshal of the same payload writes v2.
func TestLegacyEnvelopeUpgradesToV2OnSave(t *testing.T) {
	data := legacyEnvelopeForTest(t, envelopePayloadForTest{Name: "up"}, "pw")
	var got envelopePayloadForTest
	if err := Unmarshal(data, "pw", &got); err != nil {
		t.Fatalf("Unmarshal legacy: %v", err)
	}
	upgraded, err := Marshal(got, "pw")
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(upgraded, &m); err != nil {
		t.Fatal(err)
	}
	if m["v"] != float64(2) {
		t.Fatalf("re-saved envelope v = %v, want 2", m["v"])
	}
}

// TestUnmarshalRejectsBadVersion: an unknown envelope version is an error.
func TestUnmarshalRejectsBadVersion(t *testing.T) {
	data, err := Marshal(envelopePayloadForTest{}, "pw")
	if err != nil {
		t.Fatal(err)
	}
	bad := mutateEnvelopeForTest(t, data, func(m map[string]any) { m["v"] = float64(9) })
	var got envelopePayloadForTest
	if err := Unmarshal(bad, "pw", &got); err == nil {
		t.Fatalf("envelope with v=9 accepted")
	}
}

// TestUnmarshalRejectsShortSalt: salts shorter than 16 bytes are rejected.
func TestUnmarshalRejectsShortSalt(t *testing.T) {
	data, err := Marshal(envelopePayloadForTest{}, "pw")
	if err != nil {
		t.Fatal(err)
	}
	bad := mutateEnvelopeForTest(t, data, func(m map[string]any) {
		m["salt"] = b64(make([]byte, 8))
	})
	var got envelopePayloadForTest
	if err := Unmarshal(bad, "pw", &got); err == nil {
		t.Fatalf("envelope with an 8-byte salt accepted")
	}
}

// TestUnmarshalRejectsWeakParams: t<1 and m<8192 are rejected.
func TestUnmarshalRejectsWeakParams(t *testing.T) {
	data, err := Marshal(envelopePayloadForTest{}, "pw")
	if err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(m map[string]any){
		"t=0":    func(m map[string]any) { m["t"] = float64(0) },
		"m=1024": func(m map[string]any) { m["m"] = float64(1024) },
	} {
		bad := mutateEnvelopeForTest(t, data, mut)
		var got envelopePayloadForTest
		if err := Unmarshal(bad, "pw", &got); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

// TestEnvelopeAADBindsParams: changing a stored Argon2 parameter in the JSON
// makes decryption fail (the parameters are bound as GCM additional data).
func TestEnvelopeAADBindsParams(t *testing.T) {
	data, err := Marshal(envelopePayloadForTest{Name: "aad"}, "pw")
	if err != nil {
		t.Fatal(err)
	}
	tampered := mutateEnvelopeForTest(t, data, func(m map[string]any) { m["t"] = float64(4) })
	var got envelopePayloadForTest
	if err := Unmarshal(tampered, "pw", &got); err == nil {
		t.Fatalf("envelope with a tampered t decrypted")
	}
}
