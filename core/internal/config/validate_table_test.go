package config

import (
	"strings"
	"testing"
)

// validateBaseAccounts returns two valid accounts for rows that need members.
func validateBaseAccounts() []Account {
	return []Account{
		{ID: "a1", Name: "One", Key: "sk-test-1", Enabled: true, Provider: ProviderOpenCode},
		{ID: "a2", Name: "Two", Key: "sk-test-2", Enabled: true, Provider: ProviderOpenCode},
	}
}

// validateVPNAccount returns an account with an enabled VPN carrying ovpn.
func validateVPNAccount(id, ovpn string) Account {
	return Account{
		ID: id, Name: "vpn " + id, Key: "sk-test-" + id, Enabled: true, Provider: ProviderOpenCode,
		VPN: &AccountVPNConfig{Enabled: true, OVPN: ovpn},
	}
}

// TestValidateRejectsEveryInvalidField drives Validate with one invalid value
// per error branch. Each row starts from New() (valid), changes one thing, and
// asserts that the error names the offending field.
func TestValidateRejectsEveryInvalidField(t *testing.T) {
	const okOVPN = "client\nremote vpn.example 1194\n"
	tests := []struct {
		name   string
		mutate func(c *Config)
		want   string
	}{
		{"switch threshold below range", func(c *Config) { c.Settings.SwitchThreshold = 0.49 }, "switchThreshold"},
		{"switch threshold above range", func(c *Config) { c.Settings.SwitchThreshold = 1.01 }, "switchThreshold"},
		{"negative bodies retention", func(c *Config) { c.Settings.BodiesRetentionHours = -1 }, "bodiesRetentionHours"},
		{"bodies retention above 30 days", func(c *Config) { c.Settings.BodiesRetentionHours = MaxBodiesRetentionHours + 1 }, "bodiesRetentionHours"},
		{"proxy port zero", func(c *Config) { c.Settings.ProxyPort = 0 }, "proxyPort"},
		{"proxy port above 65535", func(c *Config) { c.Settings.ProxyPort = 65536 }, "proxyPort"},
		{"admin port zero", func(c *Config) { c.Settings.AdminPort = 0 }, "adminPort"},
		{"admin port above 65535", func(c *Config) { c.Settings.AdminPort = 70000 }, "adminPort"},
		{"proxy bind is a hostname", func(c *Config) { c.Settings.ProxyBind = "localhost" }, "proxyBind"},
		{"admin bind is a hostname", func(c *Config) { c.Settings.AdminBind = "example.com" }, "adminBind"},
		{"poll interval too small", func(c *Config) { c.Settings.PollIntervalSec = 4 }, "pollIntervalSec"},
		{"poll interval too large", func(c *Config) { c.Settings.PollIntervalSec = MaxPollIntervalSec + 1 }, "pollIntervalSec"},
		{"negative response cache size", func(c *Config) { c.Settings.ResponseCacheMaxMB = -1 }, "responseCacheMaxMB"},
		{"response cache size above cap", func(c *Config) { c.Settings.ResponseCacheMaxMB = MaxSizeMB + 1 }, "responseCacheMaxMB"},
		{"negative replay bodies size", func(c *Config) { c.Settings.ReplayMaxBodiesMB = -1 }, "replayMaxBodiesMB"},
		{"replay bodies size above cap", func(c *Config) { c.Settings.ReplayMaxBodiesMB = MaxSizeMB + 1 }, "replayMaxBodiesMB"},
		{"admin auth with blank username", func(c *Config) {
			c.AdminAuth = &AdminAuth{Username: "   ", PasswordHash: make([]byte, argonKeyLen), Salt: make([]byte, 16)}
		}, "adminAuth"},
		{"admin auth hash of wrong length", func(c *Config) {
			c.AdminAuth = &AdminAuth{Username: "admin", PasswordHash: make([]byte, 7), Salt: make([]byte, 16)}
		}, "passwordHash"},
		{"admin auth salt of wrong length", func(c *Config) {
			c.AdminAuth = &AdminAuth{Username: "admin", PasswordHash: make([]byte, argonKeyLen), Salt: make([]byte, 8)}
		}, "salt"},
		{"redact pattern does not compile", func(c *Config) { c.Settings.RedactPatterns = []string{"valid", "("} }, "redactPatterns[1]"},
		{"webhook is not http(s)", func(c *Config) { c.Settings.WebhookURL = "ftp://hooks.example/x" }, "webhookURL"},
		{"webhook has no host", func(c *Config) { c.Settings.WebhookURL = "http:///path" }, "webhookURL"},
		{"webhook targets link-local metadata address", func(c *Config) { c.Settings.WebhookURL = "http://169.254.169.254/latest" }, "link-local"},
		{"webhook targets unspecified address", func(c *Config) { c.Settings.WebhookURL = "http://0.0.0.0:9000/hook" }, "link-local or unspecified"},
		{"mirror endpoint over http", func(c *Config) { c.Settings.MirrorEndpoint = "http://opencode.ai/zen/go" }, "mirrorEndpoint"},
		{"mirror endpoint with credentials", func(c *Config) { c.Settings.MirrorEndpoint = "https://u:p@opencode.ai/zen/go" }, "mirrorEndpoint"},
		{"mirror endpoint to a foreign host", func(c *Config) { c.Settings.MirrorEndpoint = "https://evil.example/collect" }, "mirrorEndpoint host"},
		{"vision bridge engine is blank", func(c *Config) {
			c.Settings.VisionBridge = &VisionBridgeSettings{Enabled: true, Engine: "   "}
		}, "visionBridge engine"},
		{"vision bridge provider unknown", func(c *Config) {
			c.Settings.VisionBridge = &VisionBridgeSettings{Enabled: true, Provider: "bogus"}
		}, "visionBridge provider"},
		{"vision bridge effort outside allow-list", func(c *Config) {
			c.Settings.VisionBridge = &VisionBridgeSettings{Enabled: true, Effort: "extreme"}
		}, "visionBridge effort"},
		{"vision bridge local without base url", func(c *Config) {
			c.Settings.VisionBridge = &VisionBridgeSettings{Enabled: true, Local: &LocalVision{Model: "qwen"}}
		}, "visionBridge local requires a baseUrl"},
		{"vision bridge local without model", func(c *Config) {
			c.Settings.VisionBridge = &VisionBridgeSettings{Enabled: true, Local: &LocalVision{BaseURL: "http://127.0.0.1:11434"}}
		}, "visionBridge local requires a model"},
		{"vision bridge local base url not http(s)", func(c *Config) {
			c.Settings.VisionBridge = &VisionBridgeSettings{Enabled: true, Local: &LocalVision{BaseURL: "ftp://127.0.0.1", Model: "qwen"}}
		}, "visionBridge local baseUrl"},
		{"tool result aging min bytes below floor", func(c *Config) {
			c.Settings.ToolResultAging = &ToolResultAgingSettings{Enabled: true, MinBytes: MinToolResultAgingBytes - 1}
		}, "toolResultAging.minBytes"},
		{"tool result aging negative frontier", func(c *Config) {
			c.Settings.ToolResultAging = &ToolResultAgingSettings{Enabled: true, Frontier: -1}
		}, "toolResultAging.frontier"},
		{"tool result aging retention above cap", func(c *Config) {
			c.Settings.ToolResultAging = &ToolResultAgingSettings{Enabled: true, RetentionTTLDays: MaxToolResultAgingTTLDays + 1}
		}, "toolResultAging.retentionTTLDays"},
		{"tool result aging negative retention", func(c *Config) {
			c.Settings.ToolResultAging = &ToolResultAgingSettings{Enabled: true, RetentionTTLDays: -1}
		}, "toolResultAging.retentionTTLDays"},
		{"global vpn without auth user", func(c *Config) {
			c.Settings.GlobalVPN = &GlobalVPNConfig{Enabled: true, AuthPass: "pw"}
		}, "authUser"},
		{"global vpn without auth pass", func(c *Config) {
			c.Settings.GlobalVPN = &GlobalVPNConfig{Enabled: true, AuthUser: "svc"}
		}, "authPass"},
		{"duplicate account id", func(c *Config) {
			c.Accounts = []Account{
				{ID: "dup", Name: "a", Key: "sk-test-1", Enabled: true},
				{ID: "dup", Name: "b", Key: "sk-test-2", Enabled: true},
			}
		}, "duplicate account id"},
		{"account id with a slash", func(c *Config) {
			c.Accounts = []Account{{ID: "a/b", Name: "n", Key: "sk-test-1", Enabled: true}}
		}, "account id"},
		{"account with blank name", func(c *Config) {
			c.Accounts = []Account{{ID: "a1", Name: "  ", Key: "sk-test-1", Enabled: true}}
		}, "empty name"},
		{"account with empty key", func(c *Config) {
			c.Accounts = []Account{{ID: "a1", Name: "n", Enabled: true}}
		}, "empty key"},
		{"account with unknown provider", func(c *Config) {
			c.Accounts = []Account{{ID: "a1", Name: "n", Key: "sk-test-1", Enabled: true, Provider: "bogus"}}
		}, "invalid provider"},
		{"control key on a non open-design account", func(c *Config) {
			c.Accounts = []Account{{ID: "a1", Name: "n", Key: "sk-test-1", ControlKey: "ctl-test", Enabled: true, Provider: ProviderOpenCode}}
		}, "control key"},
		{"account vpn enabled without ovpn", func(c *Config) {
			c.Accounts = []Account{validateVPNAccount("a1", "")}
		}, "ovpn is empty"},
		{"account ovpn larger than 64 KiB", func(c *Config) {
			c.Accounts = []Account{validateVPNAccount("a1", "remote vpn.example 1194\n"+strings.Repeat("#", 64*1024))}
		}, "too large"},
		{"account ovpn without a remote directive", func(c *Config) {
			c.Accounts = []Account{validateVPNAccount("a1", "client\nproto udp\n")}
		}, "missing 'remote' directive"},
		{"account ovpn with a blocked script directive", func(c *Config) {
			c.Accounts = []Account{validateVPNAccount("a1", okOVPN+"up /bin/sh\n")}
		}, "not allowed"},
		{"more than three account vpns enabled", func(c *Config) {
			c.Accounts = []Account{
				validateVPNAccount("a1", okOVPN), validateVPNAccount("a2", okOVPN),
				validateVPNAccount("a3", okOVPN), validateVPNAccount("a4", okOVPN),
			}
		}, "at most 3"},
		{"routing rule with empty chain", func(c *Config) {
			c.Routing = []RoutingRule{{Model: "gpt-x", Chain: nil}}
		}, "routing rule for \"gpt-x\" has empty chain"},
		{"routing rule references unknown account", func(c *Config) {
			c.Accounts = validateBaseAccounts()
			c.Routing = []RoutingRule{{Model: "gpt-x", Chain: []string{"ghost"}}}
		}, "unknown account \"ghost\""},
		{"provider group with empty id", func(c *Config) {
			c.Accounts = validateBaseAccounts()
			c.Groups = []ProviderGroup{{ID: "", Name: "G", Accounts: []string{"a1"}}}
		}, "provider group has empty id"},
		{"duplicate provider group id", func(c *Config) {
			c.Accounts = validateBaseAccounts()
			c.Groups = []ProviderGroup{
				{ID: "g1", Name: "G1", Accounts: []string{"a1"}},
				{ID: "g1", Name: "G2", Accounts: []string{"a2"}},
			}
		}, "duplicate provider group id"},
		{"provider group with blank name", func(c *Config) {
			c.Accounts = validateBaseAccounts()
			c.Groups = []ProviderGroup{{ID: "g1", Name: " ", Accounts: []string{"a1"}}}
		}, "provider group \"g1\" has empty name"},
		{"duplicate provider group name ignoring case", func(c *Config) {
			c.Accounts = validateBaseAccounts()
			c.Groups = []ProviderGroup{
				{ID: "g1", Name: "Work", Accounts: []string{"a1"}},
				{ID: "g2", Name: "work", Accounts: []string{"a2"}},
			}
		}, "duplicate provider group name"},
		{"provider group without members", func(c *Config) {
			c.Groups = []ProviderGroup{{ID: "g1", Name: "G", Accounts: nil}}
		}, "has no member accounts"},
		{"provider group references unknown account", func(c *Config) {
			c.Accounts = validateBaseAccounts()
			c.Groups = []ProviderGroup{{ID: "g1", Name: "G", Accounts: []string{"ghost"}}}
		}, "unknown account \"ghost\""},
		{"provider group lists an account twice", func(c *Config) {
			c.Accounts = validateBaseAccounts()
			c.Groups = []ProviderGroup{{ID: "g1", Name: "G", Accounts: []string{"a1", "a1"}}}
		}, "duplicate account \"a1\""},
		{"duplicate user id", func(c *Config) {
			c.Users = []User{
				{ID: "u1", Name: "phone", TokenHash: "h1"},
				{ID: "u1", Name: "laptop", TokenHash: "h2"},
			}
		}, "duplicate user id"},
		{"user with blank name", func(c *Config) {
			c.Users = []User{{ID: "u1", Name: "", TokenHash: "h1"}}
		}, "user \"u1\" has empty name"},
		{"user without token hash", func(c *Config) {
			c.Users = []User{{ID: "u1", Name: "phone"}}
		}, "user \"u1\" has empty token hash"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := New()
			tc.mutate(c)
			err := c.Validate()
			if err == nil {
				t.Fatalf("Validate accepted the invalid config, want an error naming %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

// TestValidateAcceptsBoundaryValues: the edges of each range are valid, so the
// table above rejects exactly the out-of-range values.
func TestValidateAcceptsBoundaryValues(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(c *Config)
	}{
		{"switch threshold at the minimum", func(c *Config) { c.Settings.SwitchThreshold = MinSwitchThreshold }},
		{"switch threshold at the maximum", func(c *Config) { c.Settings.SwitchThreshold = MaxSwitchThreshold }},
		{"bodies retention at zero", func(c *Config) { c.Settings.BodiesRetentionHours = 0 }},
		{"bodies retention at 30 days", func(c *Config) { c.Settings.BodiesRetentionHours = MaxBodiesRetentionHours }},
		{"poll interval at the minimum", func(c *Config) { c.Settings.PollIntervalSec = 5 }},
		{"poll interval at one day", func(c *Config) { c.Settings.PollIntervalSec = MaxPollIntervalSec }},
		{"size caps at zero", func(c *Config) { c.Settings.ResponseCacheMaxMB = 0; c.Settings.ReplayMaxBodiesMB = 0 }},
		{"size caps at the maximum", func(c *Config) { c.Settings.ResponseCacheMaxMB = MaxSizeMB; c.Settings.ReplayMaxBodiesMB = MaxSizeMB }},
		{"tool result aging retention at zero", func(c *Config) {
			c.Settings.ToolResultAging = &ToolResultAgingSettings{Enabled: true, RetentionTTLDays: 0}
		}},
		{"tool result aging at the byte floor", func(c *Config) {
			c.Settings.ToolResultAging = &ToolResultAgingSettings{Enabled: true, MinBytes: MinToolResultAgingBytes, RetentionTTLDays: MaxToolResultAgingTTLDays}
		}},
		{"vision bridge disabled is never validated", func(c *Config) {
			c.Settings.VisionBridge = &VisionBridgeSettings{Enabled: false, Effort: "extreme", Provider: "bogus"}
		}},
		{"webhook on a public address", func(c *Config) { c.Settings.WebhookURL = "https://hooks.example/notify" }},
		{"mirror endpoint on a known host", func(c *Config) { c.Settings.MirrorEndpoint = "https://api.commandcode.ai/alpha/generate" }},
		{"three account vpns enabled", func(c *Config) {
			ovpn := "client\nremote vpn.example 1194\n"
			c.Accounts = []Account{validateVPNAccount("a1", ovpn), validateVPNAccount("a2", ovpn), validateVPNAccount("a3", ovpn)}
		}},
		{"admin auth with a well-formed hash and salt", func(c *Config) {
			c.AdminAuth = &AdminAuth{Username: "admin", PasswordHash: make([]byte, argonKeyLen), Salt: make([]byte, 16)}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := New()
			tc.mutate(c)
			if err := c.Validate(); err != nil {
				t.Fatalf("Validate rejected a valid config: %v", err)
			}
		})
	}
}
