package config

import (
	"encoding/json"
	"testing"
)

func TestValidateRejectsMirrorEndpointHTTPOrForeignHost(t *testing.T) {
	bad := []string{
		"http://opencode.ai/zen/go",
		"https://evil.example/collect",
		"https://u:p@opencode.ai/zen/go",
		"ftp://opencode.ai/x",
	}
	for _, raw := range bad {
		c := New()
		c.Settings.MirrorEndpoint = raw
		if err := c.Validate(); err == nil {
			t.Errorf("mirrorEndpoint %q accepted, want rejection", raw)
		}
	}
	good := []string{
		"",
		"https://opencode.ai/zen/go",
		"https://api.commandcode.ai/alpha/generate",
		"https://amr-link.open-design.ai/v1",
	}
	for _, raw := range good {
		c := New()
		c.Settings.MirrorEndpoint = raw
		if err := c.Validate(); err != nil {
			t.Errorf("mirrorEndpoint %q rejected: %v", raw, err)
		}
	}
}

func TestValidateRejectsOVPNScriptDirectives(t *testing.T) {
	base := "client\nremote vpn.example 1194\n"
	bad := []string{
		"up /bin/sh",
		"UP /bin/sh",
		"  down /bin/sh",
		"script-security 2",
		"script-security 3",
		"plugin x.so",
		"route-up /tmp/x",
		"tls-verify /tmp/x",
		"client-connect /tmp/x",
	}
	for _, d := range bad {
		c := accountWithOVPN(base + d + "\n")
		if err := c.Validate(); err == nil {
			t.Errorf("ovpn directive %q accepted, want rejection", d)
		}
	}
	for _, ok := range []string{"script-security 1", "auth-user-pass", "remote-cert-tls server"} {
		c := accountWithOVPN(base + ok + "\n")
		if err := c.Validate(); err != nil {
			t.Errorf("ovpn directive %q rejected: %v", ok, err)
		}
	}
}

func TestValidateRejectsAccountIDTraversal(t *testing.T) {
	for _, id := range []string{"../../x", "a/b", "", "has space", "a.b"} {
		c := New()
		c.Accounts = []Account{{ID: id, Name: "n", Key: "sk-test-1", Enabled: true}}
		if err := c.Validate(); err == nil {
			t.Errorf("account id %q accepted, want rejection", id)
		}
	}
	c := New()
	c.Accounts = []Account{{ID: "acct-416793", Name: "n", Key: "sk-test-1", Enabled: true}, {ID: "od1", Name: "m", Key: "sk-test-2", Enabled: true}}
	if err := c.Validate(); err != nil {
		t.Fatalf("legacy ids rejected: %v", err)
	}
}

// TestExportShapedConfigRoundTripsValidation round-trips a document shaped like
// the current export (routing, settings with redacted secrets, prices, accounts
// with keys, users without token hashes, groups) through Normalize+Validate.
func TestExportShapedConfigRoundTripsValidation(t *testing.T) {
	doc := `{
	  "version": 1,
	  "routing": [],
	  "settings": {"proxyPort": 4880, "adminPort": 4881, "switchThreshold": 0.9,
	    "pollIntervalSec": 30, "proxyBind": "127.0.0.1", "adminBind": "127.0.0.1",
	    "globalVpn": {"enabled": false, "authUser": "svc"}},
	  "accounts": [{"id": "acct-416793", "name": "Work", "key": "sk-test-1", "enabled": true, "provider": "opencode"}],
	  "users": [{"id": "u1", "name": "phone", "enabled": true}],
	  "exportedAt": "2026-12-16T00:00:00Z",
	  "keysIncluded": true
	}`
	var c Config
	if err := json.Unmarshal([]byte(doc), &c); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	c.Normalize()
	// Users without token hashes are dropped by Normalize (sanitized export).
	if err := c.Validate(); err != nil {
		t.Fatalf("export-shaped document rejected: %v", err)
	}
}

func accountWithOVPN(ovpn string) *Config {
	c := New()
	c.Accounts = []Account{{
		ID: "acct-1", Name: "n", Key: "sk-test-1", Enabled: true, Provider: ProviderOpenCode,
		VPN: &AccountVPNConfig{Enabled: true, OVPN: ovpn},
	}}
	return c
}
