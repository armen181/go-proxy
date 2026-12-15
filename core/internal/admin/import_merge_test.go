package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// TestImportRoundTripPreservesSecretsUsersGroups: an export with keys imports
// back without losing proxy/webhook secrets, groups, user token hashes or the
// account VPN credentials.
func TestImportRoundTripPreservesSecretsUsersGroups(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	live := srv.opts.Live
	if _, err := live.Update(func(c *config.Config) error {
		c.Settings.ProxyToken = "tok-test-rt"
		c.Settings.WebhookURL = "https://hooks.example.test/x"
		c.Settings.WebhookSecret = "whsec-test-rt"
		c.Settings.GlobalVPN = &config.GlobalVPNConfig{Enabled: true, AuthUser: "svc-user", AuthPass: "svc-pass-rt"}
		c.Accounts = []config.Account{{
			ID: "acct-1", Name: "Work", Key: "sk-test-rt", Enabled: true, Provider: config.ProviderOpenCode,
			VPN: &config.AccountVPNConfig{Enabled: true, OVPN: "client\nremote vpn.example 1194\n", AuthUser: "u", AuthPass: "p-rt"},
		}}
		c.Groups = []config.ProviderGroup{{ID: "g1", Name: "Team", Accounts: []string{"acct-1"}}}
		c.Users = []config.User{{ID: "u1", Name: "Phone", TokenHash: "hash-test-rt", Enabled: true}}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp := authReq(t, http.MethodGet, ts.URL+"/api/export/config?keys=1", testToken, nil)
	exported := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export: %d %s", resp.StatusCode, exported)
	}
	if strings.Contains(exported, "tok-test-rt") || strings.Contains(exported, "whsec-test-rt") || strings.Contains(exported, "svc-pass-rt") {
		t.Fatalf("export leaked a secret: %s", exported)
	}
	resp2 := rawPost(t, ts.URL+"/api/import/config", testToken, exported)
	body2 := bodyOf(t, resp2)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("import: %d %s", resp2.StatusCode, body2)
	}
	got := live.Get()
	if got.Settings.ProxyToken != "tok-test-rt" || got.Settings.WebhookSecret != "whsec-test-rt" {
		t.Fatalf("secrets lost on import: proxy=%q webhook=%q", got.Settings.ProxyToken, got.Settings.WebhookSecret)
	}
	if got.Settings.GlobalVPN == nil || got.Settings.GlobalVPN.AuthPass != "svc-pass-rt" {
		t.Fatalf("globalVpn credentials lost on import: %+v", got.Settings.GlobalVPN)
	}
	if len(got.Groups) != 1 || got.Groups[0].ID != "g1" {
		t.Fatalf("groups lost on import: %+v", got.Groups)
	}
	if len(got.Users) != 1 || got.Users[0].TokenHash != "hash-test-rt" {
		t.Fatalf("user token hash lost on import: %+v", got.Users)
	}
	if a := got.Accounts[0]; a.Key != "sk-test-rt" || a.VPN == nil || a.VPN.AuthPass != "p-rt" || a.VPN.OVPN == "" {
		t.Fatalf("account secrets lost on import: %+v", a)
	}
}

// TestImportWithoutKeysKeepsCurrentCredentials: an export made with keys=0
// (the default) imports into the same install without losing account keys or
// VPN credentials.
func TestImportWithoutKeysKeepsCurrentCredentials(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	live := srv.opts.Live
	if _, err := live.Update(func(c *config.Config) error {
		c.Accounts = []config.Account{{
			ID: "acct-2", Name: "Home", Key: "sk-test-nokeys", Enabled: true, Provider: config.ProviderOpenCode,
			VPN: &config.AccountVPNConfig{Enabled: true, OVPN: "client\nremote vpn.example 1194\n", AuthUser: "u", AuthPass: "p-nokeys"},
		}}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	resp := authReq(t, http.MethodGet, ts.URL+"/api/export/config", testToken, nil)
	exported := bodyOf(t, resp)
	if strings.Contains(exported, "p-nokeys") || strings.Contains(exported, "sk-test-nokeys") {
		t.Fatalf("keys=0 export leaked credentials: %s", exported)
	}
	resp2 := rawPost(t, ts.URL+"/api/import/config", testToken, exported)
	body2 := bodyOf(t, resp2)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("import of keys=0 export: %d %s", resp2.StatusCode, body2)
	}
	a := live.Get().Accounts[0]
	if a.Key != "sk-test-nokeys" || a.VPN == nil || a.VPN.AuthPass != "p-nokeys" || a.VPN.OVPN == "" {
		t.Fatalf("credentials lost: %+v vpn=%+v", a, a.VPN)
	}
}

func TestImportIgnoresAdminAuthWithoutFlag(t *testing.T) {
	cur := config.New()
	cur.AdminAuth = &config.AdminAuth{Username: "owner", PasswordHash: make([]byte, 32), Salt: make([]byte, 16)}
	in := config.New()
	in.AdminAuth = &config.AdminAuth{Username: "attacker", PasswordHash: make([]byte, 32), Salt: make([]byte, 16)}
	out := mergeImported(cur, in, false)
	if out.AdminAuth == nil || out.AdminAuth.Username != "owner" {
		t.Fatalf("adminAuth replaced without replaceAdminAuth: %+v", out.AdminAuth)
	}
	in2 := config.New()
	in2.AdminAuth = &config.AdminAuth{Username: "attacker", PasswordHash: make([]byte, 32), Salt: make([]byte, 16)}
	out = mergeImported(cur, in2, true)
	if out.AdminAuth.Username != "attacker" {
		t.Fatalf("adminAuth not replaced with replaceAdminAuth")
	}
}

// rawPost sends body verbatim (authReq would JSON-encode a string).
func rawPost(t *testing.T, url, token, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	return resp
}
