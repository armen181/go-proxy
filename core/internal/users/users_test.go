package users

import (
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

func TestRegistryCRUDAndTokens(t *testing.T) {
	reg := NewRegistry()

	// Create returns the plaintext token once.
	u, token, err := reg.Create("Alice", true)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if u.Name != "Alice" || !u.Enabled {
		t.Fatalf("created user wrong: %+v", u)
	}
	if len(token) != 64 {
		t.Fatalf("token length = %d, want 64", len(token))
	}
	if u.TokenHash != HashToken(token) {
		t.Fatalf("runtime token hash mismatch (should hold the hash)")
	}

	// The stored hash matches.
	got, ok := reg.Get(u.ID)
	if !ok {
		t.Fatalf("get missing")
	}
	if got.TokenHash != HashToken(token) {
		t.Fatalf("stored hash mismatch")
	}

	// ByToken resolves the presented token.
	if id := reg.ByToken(token); id != u.ID {
		t.Fatalf("ByToken = %q, want %q", id, u.ID)
	}
	// Unknown token → "".
	if id := reg.ByToken("nope"); id != "" {
		t.Fatalf("ByToken(unknown) = %q", id)
	}

	// Update toggles enabled.
	if _, err := reg.Update(u.ID, nil, boolPtr(false)); err != nil {
		t.Fatalf("update: %v", err)
	}
	if id := reg.ByToken(token); id != "" {
		t.Fatalf("disabled user still resolves: %q", id)
	}
	upd, _ := reg.Get(u.ID)
	if upd.Enabled {
		t.Fatalf("update did not disable")
	}

	// Regenerate invalidates the old token.
	// (Re-enable first — the user was disabled above.)
	if _, err := reg.Update(u.ID, nil, boolPtr(true)); err != nil {
		t.Fatalf("re-enable: %v", err)
	}
	newTok, err := reg.RegenerateToken(u.ID)
	if err != nil {
		t.Fatalf("regenerate: %v", err)
	}
	if newTok == token {
		t.Fatalf("regenerated token identical")
	}
	if id := reg.ByToken(token); id != "" {
		t.Fatalf("old token still valid after regenerate")
	}
	if id := reg.ByToken(newTok); id != u.ID {
		t.Fatalf("new token not resolved")
	}

	// Delete removes.
	if err := reg.Delete(u.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok := reg.Get(u.ID); ok {
		t.Fatalf("user still present after delete")
	}
	if id := reg.ByToken(newTok); id != "" {
		t.Fatalf("deleted user token still resolves")
	}
}

func TestRegistryApplyConfig(t *testing.T) {
	cfg := config.New()
	cfg.Users = []config.User{
		{ID: "u1", Name: "Bob", TokenHash: HashToken("tok-bob"), Enabled: true, CreatedAt: time.Now().UTC().Format(time.RFC3339)},
	}
	reg := NewRegistry()
	reg.ApplyConfig(cfg)

	if reg.Count() != 1 {
		t.Fatalf("count = %d", reg.Count())
	}
	if id := reg.ByToken("tok-bob"); id != "u1" {
		t.Fatalf("ByToken = %q", id)
	}
	out := reg.ConfigUsers()
	if len(out) != 1 || out[0].TokenHash == "" {
		t.Fatalf("ConfigUsers wrong: %+v", out)
	}
}

func boolPtr(b bool) *bool { return &b }
