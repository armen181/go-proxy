package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHashAPITokenNotEqualToken(t *testing.T) {
	const tok = "gpx_exampletoken"
	h := HashAPIToken(tok)
	if h == tok || strings.Contains(h, tok) {
		t.Fatalf("hash must not expose token: %q", h)
	}
	if h != HashAPIToken(tok) {
		t.Fatalf("hash must be deterministic")
	}
	if len(h) != 64 {
		t.Fatalf("sha256 hex length = %d, want 64", len(h))
	}
}

func TestLiveConfigMatchAPIToken(t *testing.T) {
	cfg := New()
	cfg.APITokens = []APIToken{{ID: "t1", Name: "phone", Hash: HashAPIToken("gpx_good"), CreatedAt: time.Now()}}
	live := NewLiveConfig(cfg)

	if id, ok := live.MatchAPIToken("gpx_good"); !ok || id != "t1" {
		t.Fatalf("MatchAPIToken(good) = %q,%v; want t1,true", id, ok)
	}
	if _, ok := live.MatchAPIToken("gpx_bad"); ok {
		t.Fatalf("wrong token matched")
	}
	if _, ok := live.MatchAPIToken(""); ok {
		t.Fatalf("empty token matched")
	}
}

func TestLiveConfigTouchAPITokenThrottlesPersist(t *testing.T) {
	cfg := New()
	cfg.APITokens = []APIToken{{ID: "t1", Name: "phone", Hash: HashAPIToken("gpx_good")}}
	live := NewLiveConfig(cfg)
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	if !live.TouchAPIToken("t1", base) {
		t.Fatalf("first use must request a persist")
	}
	if live.TouchAPIToken("t1", base.Add(9*time.Minute)) {
		t.Fatalf("use within 10 minutes must not persist")
	}
	if !live.TouchAPIToken("t1", base.Add(10*time.Minute)) {
		t.Fatalf("use after 10 minutes must persist")
	}
	got := live.Get().APITokens[0].LastUsedAt
	if !got.Equal(base.Add(10 * time.Minute)) {
		t.Fatalf("in-memory LastUsedAt = %v, want %v", got, base.Add(10*time.Minute))
	}
}

func TestAPITokensSurviveSaveLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := testConfig()
	cfg.APITokens = []APIToken{{ID: "t1", Name: "phone", Prefix: "gpx_abcd", Hash: HashAPIToken("gpx_good"), CreatedAt: time.Now().UTC().Truncate(time.Second)}}
	if err := cfg.Save(path, "pw"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := Load(path, "pw")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(loaded.APITokens) != 1 || loaded.APITokens[0].Hash != HashAPIToken("gpx_good") {
		t.Fatalf("persisted tokens = %+v", loaded.APITokens)
	}
	if _, ok := NewLiveConfig(loaded).MatchAPIToken("gpx_good"); !ok {
		t.Fatalf("reloaded config does not match token")
	}
}

// A device token unused for more than 90 days stops matching; using it keeps
// it alive, and a brand-new unused token ages from CreatedAt.
func TestAPITokenExpiresAfterIdle90Days(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	tok := "gpx_idle-test"
	cfg := New()
	cfg.APITokens = []APIToken{{
		ID: "t1", Name: "phone", Hash: HashAPIToken(tok),
		CreatedAt: now.Add(-91 * 24 * time.Hour),
	}}
	live := NewLiveConfig(cfg)
	if _, ok := live.MatchAPITokenAt(tok, now); ok {
		t.Fatal("token unused for 91 days still matched")
	}
	// Used 89 days ago: still valid (and CreatedAt is older).
	cfg = New()
	cfg.APITokens = []APIToken{{
		ID: "t1", Name: "phone", Hash: HashAPIToken(tok),
		CreatedAt:  now.Add(-200 * 24 * time.Hour),
		LastUsedAt: now.Add(-89 * 24 * time.Hour),
	}}
	live = NewLiveConfig(cfg)
	if id, ok := live.MatchAPITokenAt(tok, now); !ok || id != "t1" {
		t.Fatalf("token used 89 days ago = %q,%v; want t1,true", id, ok)
	}
	// Last use 91 days ago: expired.
	cfg.APITokens[0].LastUsedAt = now.Add(-91 * 24 * time.Hour)
	live = NewLiveConfig(cfg)
	if _, ok := live.MatchAPITokenAt(tok, now); ok {
		t.Fatal("token last used 91 days ago still matched")
	}
}

// Tokens stored before the readOnly option existed keep write access, and the
// option survives a save and load.
func TestAPITokenReadOnlyStored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := New()
	now := time.Now().UTC()
	cfg.APITokens = []APIToken{
		{ID: "old", Name: "phone", Hash: HashAPIToken("gpx_old-test"), CreatedAt: now},
		{ID: "ro", Name: "display", Hash: HashAPIToken("gpx_ro-test"), CreatedAt: now, ReadOnly: true},
	}
	if err := cfg.Save(path, ""); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(raw), "readOnly"); n != 1 {
		t.Fatalf("readOnly written %d times, want once (omitempty)", n)
	}
	loaded, err := Load(path, "")
	if err != nil {
		t.Fatal(err)
	}
	live := NewLiveConfig(loaded)
	if tok, ok := live.FindAPIToken("gpx_old-test"); !ok || tok.ReadOnly {
		t.Fatalf("old token = %+v %v, want write access", tok, ok)
	}
	if tok, ok := live.FindAPIToken("gpx_ro-test"); !ok || !tok.ReadOnly {
		t.Fatalf("read-only token = %+v %v, want readOnly", tok, ok)
	}
}
