package config

import (
	"bytes"
	"testing"
)

// TestHashPasswordRoundTrip: HashPassword + VerifyPassword match for the
// correct password and reject wrong ones.
func TestHashPasswordRoundTrip(t *testing.T) {
	hash, salt, err := HashPassword("AaRrMm$$882552")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if len(hash) != argonKeyLen {
		t.Fatalf("hash length = %d, want %d", len(hash), argonKeyLen)
	}
	if len(salt) != passwordSaltLen {
		t.Fatalf("salt length = %d, want %d", len(salt), passwordSaltLen)
	}
	if !VerifyPassword("AaRrMm$$882552", hash, salt) {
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

// TestNormalizeSeedsDefaultAdminAuth: a fresh/legacy config gets the default
// login (username Armen, password AaRrMm$$882552 verifiable via the stored
// hash+salt).
func TestNormalizeSeedsDefaultAdminAuth(t *testing.T) {
	cfg := &Config{}
	cfg.Normalize()
	if cfg.AdminAuth == nil {
		t.Fatalf("Normalize did not seed the default AdminAuth")
	}
	if cfg.AdminAuth.Username != DefaultAdminUsername {
		t.Fatalf("default username = %q, want %q", cfg.AdminAuth.Username, DefaultAdminUsername)
	}
	if !VerifyPassword(DefaultAdminPassword, cfg.AdminAuth.PasswordHash, cfg.AdminAuth.Salt) {
		t.Fatalf("default password does not verify against the seeded hash")
	}
	// Config with a pre-existing AdminAuth (changed password) must survive a
	// re-Normalize.
	if err := cfg.Validate(); err != nil {
		t.Fatalf("normalized default config invalid: %v", err)
	}
}

// TestNormalizePreservesExistingAdminAuth: an existing AdminAuth (e.g. a user
// changed the password) must NOT be overwritten by Normalize.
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
	if VerifyPassword(DefaultAdminPassword, cfg.AdminAuth.PasswordHash, cfg.AdminAuth.Salt) {
		t.Fatalf("existing hash now matches the default password (overwritten)")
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
	dir := t.TempDir()
	path := dir + "/config.json"
	if err := cfg.Save(path, "pw"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := Load(path, "pw")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.AdminAuth == nil || loaded.AdminAuth.Username != DefaultAdminUsername {
		t.Fatalf("AdminAuth lost on round-trip: %+v", loaded.AdminAuth)
	}
	if !VerifyPassword(DefaultAdminPassword, loaded.AdminAuth.PasswordHash, loaded.AdminAuth.Salt) {
		t.Fatalf("password no longer verifies after round-trip")
	}
}
