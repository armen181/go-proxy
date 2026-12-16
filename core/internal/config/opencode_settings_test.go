package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpencodeSettingsDefaultsAndValidation(t *testing.T) {
	got := OpencodeSettings{}.Resolved()
	if got.ProviderID != "goproxy" || got.WorkspaceName != "GoProxy" {
		t.Fatalf("Resolved defaults = %q / %q", got.ProviderID, got.WorkspaceName)
	}
	custom := OpencodeSettings{ProviderID: "home-1", WorkspaceName: "Home", PublicURL: "http://192.168.5.144:4880/"}
	if r := custom.Resolved(); r.ProviderID != "home-1" || r.WorkspaceName != "Home" {
		t.Fatalf("Resolved overrode explicit values: %+v", r)
	}
	if r := custom.Resolved(); r.PublicURL != "http://192.168.5.144:4880" {
		t.Fatalf("Resolved PublicURL = %q, want trailing slash stripped", r.PublicURL)
	}

	valid := []OpencodeSettings{
		{},
		{ProviderID: "goproxy-lan", PublicURL: "https://gp.local"},
		{PublicURL: "http://10.0.0.2:4880/"},
		{WorkspaceName: strings.Repeat("w", 64)},
	}
	for i, s := range valid {
		cfg := New()
		cfg.Settings.Opencode = s
		if err := cfg.Validate(); err != nil {
			t.Fatalf("valid case %d rejected: %v", i, err)
		}
	}

	invalid := []OpencodeSettings{
		{ProviderID: "opencode"},
		{ProviderID: "opencode-go"},
		{ProviderID: "Bad_ID"},
		{ProviderID: "-leading"},
		{PublicURL: "ftp://x"},
		{PublicURL: "http://h/p"},
		{PublicURL: "http://"},
		{WorkspaceName: strings.Repeat("w", 65)},
		{Models: make([]string, 501)},
	}
	for i, s := range invalid {
		cfg := New()
		cfg.Settings.Opencode = s
		if err := cfg.Validate(); err == nil {
			t.Fatalf("invalid case %d accepted: %+v", i, s)
		}
	}
}

func TestOldConfigWithoutOpencodeLoads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	raw := `{"version":` + "1" + `,"settings":{"proxyPort":4880,"adminPort":4881},` +
		`"users":[{"id":"user-1","name":"Old","tokenHash":"abc","enabled":true}]}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	cfg, err := Load(path, "")
	if err != nil {
		t.Fatalf("Load old config: %v", err)
	}
	if cfg.Settings.Opencode.ProviderID != "" || cfg.Settings.Opencode.ModelsSet || len(cfg.Settings.Opencode.Models) != 0 {
		t.Fatalf("opencode settings not zero: %+v", cfg.Settings.Opencode)
	}
	if len(cfg.Users) != 1 || len(cfg.Users[0].ConsoleTokens) != 0 {
		t.Fatalf("user console tokens not zero: %+v", cfg.Users)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("old config invalid: %v", err)
	}
}
