package config

import (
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
