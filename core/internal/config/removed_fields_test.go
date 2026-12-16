package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// legacyRemovedFieldsJSON is a config.json written before the mirror, response
// cache and webhook settings were removed. The redaction fields are kept: they
// still load and stay in force.
const legacyRemovedFieldsJSON = `{
  "accounts": [{"id": "a1", "name": "one", "key": "sk-test-1", "enabled": true}],
  "settings": {
    "responseCache": true,
    "responseCacheMaxMB": 32,
    "mirrorEnabled": true,
    "mirrorAccountId": "a1",
    "mirrorModelOverride": "grok-4.5",
    "mirrorEndpoint": "https://opencode.ai/zen/go",
    "webhookURL": "https://hooks.example.invalid/goproxy",
    "webhookSecret": "whsec-test",
    "webhookEvents": ["all.limited"],
    "redactEnabled": true,
    "redactPatterns": ["secret-[0-9]+"],
    "redactReplacement": "[X]",
    "captureBodies": true
  }
}`

// removedSettingKeys are the settings keys that no longer exist. A save must
// drop them.
var removedSettingKeys = []string{
	"responseCache", "responseCacheMaxMB",
	"mirrorEnabled", "mirrorAccountId", "mirrorModelOverride", "mirrorEndpoint",
	"webhookURL", "webhookSecret", "webhookEvents",
}

func TestLegacyRemovedFieldsLoadAndAreDroppedOnSave(t *testing.T) {
	for _, pw := range []string{"", "legacy-pw-test"} {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		data, err := Marshal(json.RawMessage(legacyRemovedFieldsJSON), pw)
		if err != nil {
			t.Fatalf("encode legacy config (pw=%q): %v", pw, err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}

		cfg, err := Load(path, pw)
		if err != nil {
			t.Fatalf("legacy config must load (pw=%q): %v", pw, err)
		}
		if len(cfg.Accounts) != 1 || cfg.Accounts[0].ID != "a1" {
			t.Fatalf("accounts lost: %+v", cfg.Accounts)
		}
		if !cfg.Settings.CaptureBodies {
			t.Fatalf("captureBodies lost")
		}
		if len(cfg.Settings.RedactPatterns) != 1 || cfg.Settings.RedactPatterns[0] != "secret-[0-9]+" ||
			cfg.Settings.RedactReplacement != "[X]" || !cfg.Settings.RedactEnabled {
			t.Fatalf("redaction settings must still be honoured: %+v", cfg.Settings)
		}

		if err := cfg.Save(path, pw); err != nil {
			t.Fatalf("save of a legacy config must not fail (pw=%q): %v", pw, err)
		}
		saved, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Settings map[string]json.RawMessage `json:"settings"`
		}
		if err := Unmarshal(saved, pw, &doc); err != nil {
			t.Fatalf("saved config unreadable (pw=%q): %v", pw, err)
		}
		for _, key := range removedSettingKeys {
			if _, ok := doc.Settings[key]; ok {
				t.Fatalf("save kept removed key %q (pw=%q)", key, pw)
			}
		}
		if _, ok := doc.Settings["redactPatterns"]; !ok {
			t.Fatalf("save dropped redactPatterns (pw=%q)", pw)
		}
		if pw == "" && strings.Contains(string(saved), "webhook") {
			t.Fatalf("plaintext save still mentions webhook")
		}
	}
}
