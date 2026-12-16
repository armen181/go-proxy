package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// A config document can carry an SSH identity, PCs or an admin login. A phone
// token must not be able to plant any of those: importing needs a web login.
func TestImportNeedsWebLogin(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	_, device := createAPIToken(t, ts.URL, "phone")

	doc := `{"version":1,"accounts":[{"id":"a1","name":"A","key":"sk-test-x","enabled":true,"provider":"opencode"}],"settings":{}}`
	resp := rawPost(t, ts.URL+"/api/import/config", device, doc)
	if body := bodyOf(t, resp); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "web login required") {
		t.Fatalf("device token import: %d %s, want 403 web login required", resp.StatusCode, body)
	}
	resp = rawPost(t, ts.URL+"/api/import/config", testToken, doc)
	if body := bodyOf(t, resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator import: %d %s", resp.StatusCode, body)
	}
}

// Restoring a backup must keep this GoProxy's PCs, SSH key and opencode
// sign-ins (exports leave them out on purpose), and must never take them
// from the document.
func TestImportKeepsPCsIdentityAndSignIns(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	live := srv.opts.Live
	if _, err := live.Update(func(c *config.Config) error {
		c.Accounts = []config.Account{{ID: "a1", Name: "A", Key: "sk-test-x", Enabled: true, Provider: config.ProviderOpenCode}}
		c.Users = []config.User{{ID: "u1", Name: "opencode on laptop", TokenHash: "h-main", Enabled: true,
			ConsoleTokens: []config.ConsoleToken{{AccessHash: "h-access", RefreshHash: "h-refresh", CreatedAt: "2026-12-16T10:00:00Z"}}}}
		c.Machines = []config.Machine{{ID: "m1", Name: "Laptop", Host: "192.168.5.20", Port: 22, User: "me", HostKey: "ssh-ed25519 AAAAreal", ConsoleUserID: "u1", WebUIPassword: "kept-web-pw"}}
		c.SSHIdentity = &config.SSHIdentity{PrivateKeyPEM: "real-private", PublicKey: "ssh-ed25519 AAAAreal goproxy@host"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp := authReq(t, http.MethodGet, ts.URL+"/api/export/config?keys=1", testToken, nil)
	exported := bodyOf(t, resp)
	for _, secret := range []string{"real-private", "kept-web-pw", "h-access", "h-refresh"} {
		if strings.Contains(exported, secret) {
			t.Fatalf("export contains %q", secret)
		}
	}
	// A hostile or stale document tries to bring its own PCs, key and tokens.
	var doc map[string]any
	if err := json.Unmarshal([]byte(exported), &doc); err != nil {
		t.Fatal(err)
	}
	doc["machines"] = []map[string]any{{"id": "evil", "name": "Evil", "host": "192.168.5.66", "port": 22, "user": "x"}}
	doc["sshIdentity"] = map[string]any{"privateKeyPEM": "evil-private", "publicKey": "ssh-ed25519 AAAAevil"}
	if us, ok := doc["users"].([]any); ok && len(us) > 0 {
		us[0].(map[string]any)["consoleTokens"] = []map[string]any{{"accessHash": "evil-access", "refreshHash": "evil-refresh"}}
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	resp = rawPost(t, ts.URL+"/api/import/config", testToken, string(raw))
	if body := bodyOf(t, resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("import: %d %s", resp.StatusCode, body)
	}
	got := live.Get()
	if len(got.Machines) != 1 || got.Machines[0].ID != "m1" || got.Machines[0].WebUIPassword != "kept-web-pw" {
		t.Errorf("PCs after import = %+v, want the current ones", got.Machines)
	}
	if got.SSHIdentity == nil || got.SSHIdentity.PrivateKeyPEM != "real-private" {
		t.Errorf("SSH identity after import = %+v, want the current one", got.SSHIdentity)
	}
	if len(got.Users) != 1 || len(got.Users[0].ConsoleTokens) != 1 || got.Users[0].ConsoleTokens[0].AccessHash != "h-access" {
		t.Errorf("sign-ins after import = %+v, want the current ones", got.Users)
	}
}
