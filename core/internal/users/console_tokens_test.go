package users

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

func newConsoleUser(t *testing.T) (*Registry, string, string) {
	t.Helper()
	reg := NewRegistry()
	u, token, err := reg.Create("Alice", true, 0, 0, 0, nil, nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return reg, u.ID, token
}

func TestConsoleTokenAuthenticates(t *testing.T) {
	reg, id, main := newConsoleUser(t)
	access, refresh, err := reg.AddConsoleToken(id, "192.168.1.20")
	if err != nil {
		t.Fatalf("AddConsoleToken: %v", err)
	}
	if access == "" || refresh == "" || access == refresh {
		t.Fatalf("expected distinct non-empty access and refresh tokens")
	}
	if got := reg.ByToken(access); got != id {
		t.Fatalf("ByToken(access) = %q, want %q", got, id)
	}
	if got := reg.ByToken(main); got != id {
		t.Fatalf("main token stopped working: %q", got)
	}
	if got := reg.ByToken(refresh); got != "" {
		t.Fatalf("refresh token must not authenticate on the API, got %q", got)
	}
	if n := reg.ConsoleTokenCount(id); n != 1 {
		t.Fatalf("ConsoleTokenCount = %d, want 1", n)
	}
}

func TestRefreshKeepsOldTokensValid(t *testing.T) {
	reg, id, _ := newConsoleUser(t)
	access, refresh, err := reg.AddConsoleToken(id, "pc")
	if err != nil {
		t.Fatalf("AddConsoleToken: %v", err)
	}
	newAccess, newRefresh, userID, err := reg.RefreshConsoleToken(refresh)
	if err != nil {
		t.Fatalf("RefreshConsoleToken: %v", err)
	}
	if userID != id {
		t.Fatalf("userID = %q, want %q", userID, id)
	}
	if reg.ByToken(newAccess) != id {
		t.Fatalf("new access token does not authenticate")
	}
	if reg.ByToken(access) != id {
		t.Fatalf("old access token was revoked by refresh")
	}
	if _, _, _, err := reg.RefreshConsoleToken(newRefresh); err != nil {
		t.Fatalf("new refresh token rejected: %v", err)
	}
}

func TestConsoleTokensCappedAtEight(t *testing.T) {
	reg, id, _ := newConsoleUser(t)
	var access []string
	for i := 0; i < 10; i++ {
		a, _, err := reg.AddConsoleToken(id, "pc")
		if err != nil {
			t.Fatalf("AddConsoleToken %d: %v", i, err)
		}
		access = append(access, a)
	}
	if n := reg.ConsoleTokenCount(id); n != MaxConsoleTokens {
		t.Fatalf("ConsoleTokenCount = %d, want %d", n, MaxConsoleTokens)
	}
	for i := 0; i < 2; i++ {
		if got := reg.ByToken(access[i]); got != "" {
			t.Fatalf("evicted access token %d still authenticates", i)
		}
	}
	for i := 2; i < 10; i++ {
		if got := reg.ByToken(access[i]); got != id {
			t.Fatalf("recent access token %d does not authenticate", i)
		}
	}
}

func TestClearConsoleTokensRevokes(t *testing.T) {
	reg, id, _ := newConsoleUser(t)
	access, refresh, err := reg.AddConsoleToken(id, "pc")
	if err != nil {
		t.Fatalf("AddConsoleToken: %v", err)
	}
	if err := reg.ClearConsoleTokens(id); err != nil {
		t.Fatalf("ClearConsoleTokens: %v", err)
	}
	if got := reg.ByToken(access); got != "" {
		t.Fatalf("cleared access token still authenticates")
	}
	if _, _, _, err := reg.RefreshConsoleToken(refresh); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("refresh after clear = %v, want ErrInvalidGrant", err)
	}
	if n := reg.ConsoleTokenCount(id); n != 0 {
		t.Fatalf("ConsoleTokenCount after clear = %d", n)
	}
	if err := reg.ClearConsoleTokens("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("clear unknown user = %v, want ErrNotFound", err)
	}
}

func TestRefreshUnknownIsInvalidGrant(t *testing.T) {
	reg, id, _ := newConsoleUser(t)
	if _, _, err := reg.AddConsoleToken(id, "pc"); err != nil {
		t.Fatalf("AddConsoleToken: %v", err)
	}
	if _, _, _, err := reg.RefreshConsoleToken("not-a-real-refresh"); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("unknown refresh = %v, want ErrInvalidGrant", err)
	}
	if _, _, _, err := reg.RefreshConsoleToken(""); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("empty refresh = %v, want ErrInvalidGrant", err)
	}
}

func TestDisabledUserConsoleTokenRejected(t *testing.T) {
	reg, id, _ := newConsoleUser(t)
	access, refresh, err := reg.AddConsoleToken(id, "pc")
	if err != nil {
		t.Fatalf("AddConsoleToken: %v", err)
	}
	off := false
	if _, err := reg.Update(id, nil, &off, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if got := reg.ByToken(access); got != "" {
		t.Fatalf("disabled user's console token authenticates")
	}
	if _, _, _, err := reg.RefreshConsoleToken(refresh); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("refresh for disabled user = %v, want ErrInvalidGrant", err)
	}
}

func TestConsoleTokensSurviveConfigRoundTrip(t *testing.T) {
	reg, id, _ := newConsoleUser(t)
	access, refresh, err := reg.AddConsoleToken(id, "192.168.1.20")
	if err != nil {
		t.Fatalf("AddConsoleToken: %v", err)
	}
	users := reg.ConfigUsers()
	raw, err := json.Marshal(users)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), access) || strings.Contains(string(raw), refresh) {
		t.Fatalf("persisted config contains a plaintext console token")
	}
	if !strings.Contains(string(raw), HashToken(access)) {
		t.Fatalf("persisted config lacks the access token hash")
	}

	cfg := &config.Config{Users: users}
	reg2 := NewRegistry()
	reg2.ApplyConfig(cfg)
	if got := reg2.ByToken(access); got != id {
		t.Fatalf("after ApplyConfig ByToken(access) = %q, want %q", got, id)
	}
	if _, _, _, err := reg2.RefreshConsoleToken(refresh); err != nil {
		t.Fatalf("after ApplyConfig refresh rejected: %v", err)
	}
}

func TestDeleteDropsConsoleTokens(t *testing.T) {
	reg, id, _ := newConsoleUser(t)
	access, _, err := reg.AddConsoleToken(id, "pc")
	if err != nil {
		t.Fatalf("AddConsoleToken: %v", err)
	}
	if err := reg.Delete(id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := reg.ByToken(access); got != "" {
		t.Fatalf("deleted user's console token still authenticates")
	}
}

func TestFindByName(t *testing.T) {
	reg, id, _ := newConsoleUser(t)
	if u, ok := reg.FindByName("Alice"); !ok || u.ID != id {
		t.Fatalf("FindByName(Alice) = %+v, %v", u, ok)
	}
	if _, ok := reg.FindByName("Bob"); ok {
		t.Fatalf("FindByName(Bob) found a user")
	}
}
