package admin

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// tokenFromCreate decodes a POST /api/tokens response and returns its fields.
func createAPIToken(t *testing.T, base, name string) (id, token string) {
	t.Helper()
	resp := authReq(t, http.MethodPost, base+"/api/tokens", testToken, map[string]any{"name": name})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("create status = %d body=%s", resp.StatusCode, b)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	id, _ = out["id"].(string)
	token, _ = out["token"].(string)
	if id == "" || token == "" || out["name"] != name || out["createdAt"] == nil {
		t.Fatalf("create response missing fields: %v", out)
	}
	if !strings.HasPrefix(token, "gpx_") || len(token) < 4+43 {
		t.Fatalf("token %q does not look like gpx_ + 32 random bytes", token)
	}
	return id, token
}

func TestAPITokenCreateUseRevoke(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	id, token := createAPIToken(t, ts.URL, "My phone")

	// The new token authenticates exactly like the admin token.
	ok := authReq(t, http.MethodGet, ts.URL+"/api/state", token, nil)
	ok.Body.Close()
	if ok.StatusCode != http.StatusOK {
		t.Fatalf("device token GET /api/state = %d, want 200", ok.StatusCode)
	}

	// List: metadata only, never the token or its hash.
	resp := authReq(t, http.MethodGet, ts.URL+"/api/tokens", testToken, nil)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d", resp.StatusCode)
	}
	if strings.Contains(string(raw), token) || strings.Contains(string(raw), config.HashAPIToken(token)) {
		t.Fatalf("list leaks token or hash: %s", raw)
	}
	var list []map[string]any
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("list length = %d, want 1", len(list))
	}
	item := list[0]
	for _, k := range []string{"token", "hash", "Hash"} {
		if _, has := item[k]; has {
			t.Fatalf("list item exposes %q: %v", k, item)
		}
	}
	if item["id"] != id || item["name"] != "My phone" || item["prefix"] != token[:8] || item["createdAt"] == nil {
		t.Fatalf("list item = %v", item)
	}
	if item["lastUsedAt"] == nil {
		t.Fatalf("lastUsedAt should be set after a use: %v", item)
	}

	// Revoke → 204, and the token stops working immediately.
	del := authReq(t, http.MethodDelete, ts.URL+"/api/tokens/"+id, testToken, nil)
	del.Body.Close()
	if del.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke status = %d, want 204", del.StatusCode)
	}
	again := authReq(t, http.MethodGet, ts.URL+"/api/state", token, nil)
	again.Body.Close()
	if again.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked token status = %d, want 401", again.StatusCode)
	}
}

func TestAPITokenWrongTokenAndAuthRequired(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	createAPIToken(t, ts.URL, "phone")

	wrong := authReq(t, http.MethodGet, ts.URL+"/api/state", "gpx_not-a-real-token", nil)
	wrong.Body.Close()
	if wrong.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong device token = %d, want 401", wrong.StatusCode)
	}

	// Token management requires some valid credential.
	for _, m := range []struct{ method, path string }{
		{http.MethodGet, "/api/tokens"},
		{http.MethodPost, "/api/tokens"},
		{http.MethodDelete, "/api/tokens/x"},
	} {
		resp := authReq(t, m.method, ts.URL+m.path, "", map[string]any{"name": "x"})
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth = %d, want 401", m.method, m.path, resp.StatusCode)
		}
	}

	bad := authReq(t, http.MethodPost, ts.URL+"/api/tokens", testToken, map[string]any{"name": "   "})
	bad.Body.Close()
	if bad.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty name = %d, want 400", bad.StatusCode)
	}
}

func TestAPITokenHashStoredNotPlaintext(t *testing.T) {
	srv, _, _, _, _, live := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	_, token := createAPIToken(t, ts.URL, "phone")

	stored := live.Get().APITokens
	if len(stored) != 1 {
		t.Fatalf("stored tokens = %d, want 1", len(stored))
	}
	if stored[0].Hash == token || strings.Contains(stored[0].Hash, token) {
		t.Fatalf("plaintext token stored")
	}
	if stored[0].Hash != config.HashAPIToken(token) {
		t.Fatalf("stored hash does not match SHA-256 of token")
	}
}

func TestAPITokenSurvivesConfigReload(t *testing.T) {
	cfg := config.New()
	cfg.Accounts = []config.Account{{ID: "a1", Name: "Work", Key: "sk-abc12345", Enabled: true}}
	seedTestAdminAuth(t, cfg)
	live := config.NewLiveConfig(cfg)
	path := filepath.Join(t.TempDir(), "config.json")
	save := func() error { return live.Get().Save(path, "pw") }

	srv := New(Options{Token: testToken, Live: live, Save: save, Version: "test"})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	_, token := createAPIToken(t, ts.URL, "phone")
	ts.Close()

	// Restart: load the persisted config into a fresh server.
	reloaded, err := config.Load(path, "pw")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	srv2 := New(Options{Token: testToken, Live: config.NewLiveConfig(reloaded), Version: "test"})
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()
	resp := authReq(t, http.MethodGet, ts2.URL+"/api/settings", token, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("token after reload = %d, want 200", resp.StatusCode)
	}
}

// Importing a config document (which never carries device tokens: export
// leaves them out) must not revoke the phone's token.
func TestAPITokenSurvivesConfigImport(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	_, token := createAPIToken(t, ts.URL, "My phone")

	exp := authReq(t, http.MethodGet, ts.URL+"/api/export/config?keys=1", testToken, nil)
	doc, _ := io.ReadAll(exp.Body)
	exp.Body.Close()
	if exp.StatusCode != http.StatusOK || strings.Contains(string(doc), "apiTokens") {
		t.Fatalf("export = %d; must not contain device tokens: %s", exp.StatusCode, doc)
	}
	var body map[string]any
	if err := json.Unmarshal(doc, &body); err != nil {
		t.Fatal(err)
	}
	imp := authReq(t, http.MethodPost, ts.URL+"/api/import/config", testToken, body)
	imp.Body.Close()
	if imp.StatusCode != http.StatusOK {
		t.Fatalf("import = %d", imp.StatusCode)
	}
	ok := authReq(t, http.MethodGet, ts.URL+"/api/state", token, nil)
	ok.Body.Close()
	if ok.StatusCode != http.StatusOK {
		t.Fatalf("device token after import = %d, want 200 (import revoked it)", ok.StatusCode)
	}
}

// deviceTokenWrites are changes the phone app makes with its own token.
var deviceTokenWrites = []struct {
	method, path string
	body         any
}{
	{http.MethodPut, "/api/settings", map[string]any{"opencode": map[string]any{"workspaceName": "X"}}},
	{http.MethodPost, "/api/actions/pause", map[string]any{}},
	{http.MethodPost, "/api/actions/resume", map[string]any{}},
	{http.MethodPost, "/api/actions/clear-errors", map[string]any{}},
	{http.MethodPost, "/api/users", map[string]any{"name": "from-phone"}},
	{http.MethodPut, "/api/sessions/ses_phone", map[string]any{"pausePeak": true}},
	{http.MethodPost, "/api/requests/active/r1/resume", nil},
	{http.MethodPost, "/api/requests/active/r1/cancel", nil},
}

// A device token can make changes: the phone app pauses routing, clears
// errors and manages API users with it, without asking for the password.
func TestDeviceTokenCanMakeChanges(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	_, token := createAPIToken(t, ts.URL, "phone")
	for _, c := range deviceTokenWrites {
		resp := authReq(t, c.method, ts.URL+c.path, token, c.body)
		body := bodyOf(t, resp)
		// This fixture has no users, sessions or open requests, so those
		// answer 404 or 503; what counts is that the token is not refused.
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
			t.Errorf("%s %s with a device token = %d %s, want it allowed", c.method, c.path, resp.StatusCode, body)
		}
	}
	resp := authReq(t, http.MethodPost, ts.URL+"/api/actions/pause", token, map[string]any{})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pause with a device token = %d, want 200", resp.StatusCode)
	}
}

// A token created with readOnly: true reads and opens the live stream; every
// change answers 403, also making itself a token that can write.
func TestReadOnlyDeviceToken(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	resp := authReq(t, http.MethodPost, ts.URL+"/api/tokens", testToken, map[string]any{"name": "wall display", "readOnly": true})
	var created struct {
		Token    string `json:"token"`
		ReadOnly bool   `json:"readOnly"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || !created.ReadOnly {
		t.Fatalf("create read-only token = %d readOnly %v, want 201 true", resp.StatusCode, created.ReadOnly)
	}

	resp = authReq(t, http.MethodGet, ts.URL+"/api/state", created.Token, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/state = %d, want 200", resp.StatusCode)
	}
	resp = authReq(t, http.MethodPost, ts.URL+"/api/auth/sse-ticket", created.Token, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/auth/sse-ticket = %d, want 200 (needed for EventSource)", resp.StatusCode)
	}
	writes := append(deviceTokenWrites[:len(deviceTokenWrites):len(deviceTokenWrites)], struct {
		method, path string
		body         any
	}{http.MethodPost, "/api/tokens", map[string]any{"name": "escalate"}})
	for _, c := range writes {
		resp := authReq(t, c.method, ts.URL+c.path, created.Token, c.body)
		body := bodyOf(t, resp)
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "read-only") {
			t.Errorf("%s %s with a read-only token = %d %s, want 403 read-only", c.method, c.path, resp.StatusCode, body)
		}
	}

	// The list says which tokens are read-only.
	createAPIToken(t, ts.URL, "phone")
	resp = authReq(t, http.MethodGet, ts.URL+"/api/tokens", testToken, nil)
	var list []struct {
		Name     string `json:"name"`
		ReadOnly bool   `json:"readOnly"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(list) != 2 || !list[0].ReadOnly || list[1].ReadOnly {
		t.Fatalf("token list = %+v, want the first read-only and the second not", list)
	}
}

// Raw keys need a web login whose admin password was entered in the last 10
// minutes; a device token never gets them, and verify-password refreshes the
// check after the window.
func TestProviderKeysNeedRecentWebPassword(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	clk := &fakeClock{t: time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)}
	srv.sessions.clock = clk.Now
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	_, device := createAPIToken(t, ts.URL, "phone")
	for _, path := range []string{"/api/state?showKeys=1", "/api/export/config?keys=1"} {
		resp := authReq(t, http.MethodGet, ts.URL+path, device, nil)
		body := bodyOf(t, resp)
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "web login required") {
			t.Fatalf("%s with device token = %d %s, want 403 web login required", path, resp.StatusCode, body)
		}
		resp = authReq(t, http.MethodGet, ts.URL+path, testToken, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s with operator token = %d, want 200", path, resp.StatusCode)
		}
	}

	sess := srv.sessions.createSession(false)
	srv.sessions.markPassword(sess)
	resp := authReq(t, http.MethodGet, ts.URL+"/api/state?showKeys=1", sess, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("fresh web session showKeys = %d, want 200", resp.StatusCode)
	}
	clk.Advance(11 * time.Minute)
	for _, path := range []string{"/api/state?showKeys=1", "/api/export/config?keys=1"} {
		resp = authReq(t, http.MethodGet, ts.URL+path, sess, nil)
		body := bodyOf(t, resp)
		if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "password required") {
			t.Fatalf("stale web session %s = %d %s, want 401 password required", path, resp.StatusCode, body)
		}
	}
	resp = authReq(t, http.MethodPost, ts.URL+"/api/auth/verify-password", sess, map[string]any{"password": "wrong"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong verify password = %d, want 401", resp.StatusCode)
	}
	resp = authReq(t, http.MethodPost, ts.URL+"/api/auth/verify-password", sess, map[string]any{"password": testAdminPassword})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("verify password = %d, want 200", resp.StatusCode)
	}
	for _, path := range []string{"/api/state?showKeys=1", "/api/export/config?keys=1"} {
		resp = authReq(t, http.MethodGet, ts.URL+path, sess, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s after verify = %d, want 200", path, resp.StatusCode)
		}
	}
}

// An expired device token (90 unused days) gets 401 like a revoked one.
func TestDeviceTokenExpiresAfter90IdleDays(t *testing.T) {
	srv, _, _, _, _, live := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	_, token := createAPIToken(t, ts.URL, "phone")
	if _, err := live.Update(func(c *config.Config) error {
		for i := range c.APITokens {
			c.APITokens[i].CreatedAt = time.Now().Add(-100 * 24 * time.Hour)
			c.APITokens[i].LastUsedAt = time.Time{}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", token, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired device token = %d, want 401", resp.StatusCode)
	}
}
