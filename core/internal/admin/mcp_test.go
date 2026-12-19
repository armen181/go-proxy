//go:build !windows

package admin

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/mcp"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
)

const testDeviceToken = "gpx_device-test-token-1"

type mcpFixture struct {
	t     *testing.T
	ts    *httptest.Server
	live  *config.LiveConfig
	svc   *machines.Service
	h     *mcp.Handler
	clock *fakeClock
	pc    string
}

func newMCPFixture(t *testing.T) *mcpFixture {
	t.Helper()
	cfg := config.New()
	seedTestAdminAuth(t, cfg)
	live := config.NewLiveConfig(cfg)
	ms := machines.New(machines.Options{Live: live, Comment: "goproxy@test"})
	h := mcp.NewHandler(mcp.Deps{
		Enabled: func() bool { m := live.Get().Settings.MCP; return m != nil && m.Enabled },
		Lookup: func(tok string) (mcp.Caller, bool) {
			k, ok := live.MatchMCPKey(tok)
			return mcp.Caller{KeyID: k.ID, Name: k.Name, Machines: k.Machines, AllMachines: k.AllMachines}, ok
		},
		Machines: ms,
	})
	srv := New(Options{Token: testToken, Live: live, Bus: proxy.NewEventBus(), Machines: ms, MCP: h, Registry: accounts.NewRegistry(nil, nil), Version: "test"})
	clk := &fakeClock{t: time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)}
	srv.sessions.clock = clk.Now
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	f := &mcpFixture{t: t, ts: ts, live: live, svc: ms, h: h, clock: clk}

	if _, err := live.Update(func(c *config.Config) error {
		c.APITokens = append(c.APITokens, config.APIToken{ID: "d1", Name: "phone", Hash: config.HashAPIToken(testDeviceToken)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ssh := sshtest.Start(t, sshtest.Options{Password: testMachinePassword})
	host, portStr, _ := net.SplitHostPort(ssh.Addr)
	port, _ := strconv.Atoi(portStr)
	v, err := ms.Add(context.Background(), "Office", host, port, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if err := ms.ConfirmHostKey(v.ID, v.PendingKey.Fingerprint); err != nil {
		t.Fatal(err)
	}
	if err := ms.InstallKey(context.Background(), v.ID, testMachinePassword); err != nil {
		t.Fatal(err)
	}
	f.pc = v.ID
	return f
}

// do sends one request and decodes the JSON answer (nil when there is none).
func (f *mcpFixture) do(method, path, token string, body any) (int, map[string]any, []byte) {
	f.t.Helper()
	resp := authReq(f.t, method, f.ts.URL+path, token, body)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp.StatusCode, out, raw
}

// session logs in with the password and returns the web session token.
func (f *mcpFixture) session() string {
	f.t.Helper()
	_, out, _ := f.do(http.MethodPost, "/api/auth/login", "",
		map[string]any{"username": testAdminUsername, "password": testAdminPassword})
	tok, _ := out["session"].(string)
	if tok == "" {
		f.t.Fatalf("login gave no session: %v", out)
	}
	return tok
}

func (f *mcpFixture) keys() []config.MCPKey {
	return f.live.Get().MCPKeys
}

func TestMCPRoutesNeedWebLogin(t *testing.T) {
	f := newMCPFixture(t)
	if code, _, _ := f.do(http.MethodGet, "/api/mcp", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", code)
	}
	if code, _, _ := f.do(http.MethodGet, "/api/mcp", testDeviceToken, nil); code != http.StatusForbidden {
		t.Fatalf("device token GET: %d, want 403", code)
	}
	if code, _, _ := f.do(http.MethodPost, "/api/mcp/keys", testDeviceToken,
		map[string]any{"name": "x", "machines": []string{}}); code != http.StatusForbidden {
		t.Fatalf("device token create: %d, want 403", code)
	}
	if code, _, _ := f.do(http.MethodPut, "/api/mcp", testDeviceToken, map[string]any{"enabled": true}); code != http.StatusForbidden {
		t.Fatalf("device token switch: %d, want 403", code)
	}
	// An MCP key is good for /mcp only, never for the admin API.
	if _, err := f.live.Update(func(c *config.Config) error {
		c.MCPKeys = append(c.MCPKeys, config.MCPKey{ID: "k", Name: "k", Hash: config.HashMCPKey("gpm_admin-refused")})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := f.do(http.MethodGet, "/api/mcp", "gpm_admin-refused", nil); code != http.StatusUnauthorized {
		t.Fatalf("MCP key on /api: %d, want 401", code)
	}
	if code, _, _ := f.do(http.MethodGet, "/api/state", "gpm_admin-refused", nil); code != http.StatusUnauthorized {
		t.Fatalf("MCP key on /api/state: %d, want 401", code)
	}
}

func TestMCPSwitchNeedsPasswordOnlyWhenOn(t *testing.T) {
	f := newMCPFixture(t)
	sess := f.session()
	f.clock.Advance(11 * time.Minute)
	if code, _, _ := f.do(http.MethodPut, "/api/mcp", sess, map[string]any{"enabled": true}); code != http.StatusUnauthorized {
		t.Fatalf("on without password: %d", code)
	}
	if code, _, _ := f.do(http.MethodPut, "/api/mcp", sess, map[string]any{"enabled": true, "password": "wrong"}); code != http.StatusUnauthorized {
		t.Fatalf("on with wrong password: %d", code)
	}
	code, out, _ := f.do(http.MethodPut, "/api/mcp", sess, map[string]any{"enabled": true, "password": testAdminPassword})
	if code != http.StatusOK || out["enabled"] != true {
		t.Fatalf("on with password: %d %v", code, out)
	}
	// Switching off does not ask for the password.
	f.clock.Advance(time.Hour)
	code, out, _ = f.do(http.MethodPut, "/api/mcp", sess, map[string]any{"enabled": false})
	if code != http.StatusOK || out["enabled"] != false {
		t.Fatalf("off: %d %v", code, out)
	}
	if code, _, _ := f.do(http.MethodPut, "/api/mcp", sess, map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("missing enabled: %d", code)
	}
}

func TestMCPCreateKeyShownOnceAndPassword(t *testing.T) {
	f := newMCPFixture(t)
	sess := f.session()
	f.clock.Advance(11 * time.Minute)
	body := map[string]any{"name": "laptop", "machines": []string{f.pc}}
	if code, _, _ := f.do(http.MethodPost, "/api/mcp/keys", sess, body); code != http.StatusUnauthorized {
		t.Fatalf("stale session, no password: %d", code)
	}
	body["password"] = testAdminPassword
	code, out, _ := f.do(http.MethodPost, "/api/mcp/keys", sess, body)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	key, _ := out["key"].(string)
	if !strings.HasPrefix(key, "gpm_") || len(key) < 40 {
		t.Fatalf("key = %q", key)
	}
	stored := f.keys()
	if len(stored) != 1 || stored[0].Hash != config.HashMCPKey(key) || stored[0].Hash == key {
		t.Fatalf("stored = %+v", stored)
	}
	// Listing never shows the key or its hash.
	_, _, raw := f.do(http.MethodGet, "/api/mcp", sess, nil)
	if strings.Contains(string(raw), key) || strings.Contains(string(raw), stored[0].Hash) {
		t.Fatal("key or hash shown again")
	}
	if !strings.Contains(string(raw), `"name":"laptop"`) {
		t.Fatalf("list = %s", raw)
	}
}

func TestMCPCreateKeyRefusals(t *testing.T) {
	f := newMCPFixture(t)
	for name, body := range map[string]map[string]any{
		"empty name": {"name": "  ", "machines": []string{}},
		"long name":  {"name": strings.Repeat("n", 65), "machines": []string{}},
		"unknown PC": {"name": "a", "machines": []string{"nope"}},
		"PC twice":   {"name": "a", "machines": []string{f.pc, f.pc}},
	} {
		if code, _, _ := f.do(http.MethodPost, "/api/mcp/keys", testToken, body); code != http.StatusBadRequest {
			t.Fatalf("%s: %d, want 400", name, code)
		}
	}
	if code, _, _ := f.do(http.MethodPost, "/api/mcp/keys", testToken, map[string]any{"name": "a", "machines": []string{}}); code != http.StatusCreated {
		t.Fatalf("first key: %d", code)
	}
	if code, _, _ := f.do(http.MethodPost, "/api/mcp/keys", testToken, map[string]any{"name": "a", "machines": []string{}}); code != http.StatusBadRequest {
		t.Fatalf("duplicate name: %d", code)
	}
}

func TestMCPAddingPCNeedsPasswordRemovingDoesNot(t *testing.T) {
	f := newMCPFixture(t)
	code, out, _ := f.do(http.MethodPost, "/api/mcp/keys", testToken, map[string]any{"name": "laptop", "machines": []string{}})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	id := out["id"].(string)
	sess := f.session()
	f.clock.Advance(11 * time.Minute)
	if code, _, _ := f.do(http.MethodPatch, "/api/mcp/keys/"+id, sess, map[string]any{"machines": []string{f.pc}}); code != http.StatusUnauthorized {
		t.Fatalf("add PC, stale: %d", code)
	}
	code, _, _ = f.do(http.MethodPatch, "/api/mcp/keys/"+id, sess, map[string]any{"machines": []string{f.pc}, "password": testAdminPassword})
	if code != http.StatusOK || len(f.keys()[0].Machines) != 1 {
		t.Fatalf("add PC with password: %d %+v", code, f.keys())
	}
	f.clock.Advance(time.Hour)
	if code, _, _ := f.do(http.MethodPatch, "/api/mcp/keys/"+id, sess, map[string]any{"machines": []string{}}); code != http.StatusOK {
		t.Fatalf("remove PC, stale: %d", code)
	}
	if code, _, _ := f.do(http.MethodPatch, "/api/mcp/keys/"+id, sess, map[string]any{"name": "phone"}); code != http.StatusOK || f.keys()[0].Name != "phone" {
		t.Fatalf("rename: %d", code)
	}
	if code, _, _ := f.do(http.MethodPatch, "/api/mcp/keys/nope", sess, map[string]any{"name": "x"}); code != http.StatusNotFound {
		t.Fatalf("unknown key: %d", code)
	}
}

func TestMCPDeleteKey(t *testing.T) {
	f := newMCPFixture(t)
	_, out, _ := f.do(http.MethodPost, "/api/mcp/keys", testToken, map[string]any{"name": "laptop", "machines": []string{f.pc}})
	id := out["id"].(string)
	if code, _, _ := f.do(http.MethodDelete, "/api/mcp/keys/"+id, testToken, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if len(f.keys()) != 0 {
		t.Fatal("key still stored")
	}
}

func TestMCPRemovingPCTakesItFromKeys(t *testing.T) {
	f := newMCPFixture(t)
	if code, _, _ := f.do(http.MethodPost, "/api/mcp/keys", testToken, map[string]any{"name": "laptop", "machines": []string{f.pc}}); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	if code, _, _ := f.do(http.MethodDelete, "/api/machines/"+f.pc, testToken, nil); code != http.StatusNoContent {
		t.Fatalf("remove PC: %d", code)
	}
	if got := f.keys(); len(got) != 1 || len(got[0].Machines) != 0 {
		t.Fatalf("key after PC removal = %+v", got)
	}
}

func TestMCPImportNeverChangesIt(t *testing.T) {
	cur := config.New()
	cur.Machines = []config.Machine{{ID: "m1", Name: "A", Host: "a", Port: 22, User: "u"}}
	cur.MCPKeys = []config.MCPKey{{ID: "k1", Name: "laptop", Hash: config.HashMCPKey("gpm_real"), Machines: []string{"m1"}}}
	cur.Settings.MCP = &config.MCPSettings{Enabled: false}

	in := config.New()
	in.MCPKeys = []config.MCPKey{{ID: "evil", Name: "evil", Hash: config.HashMCPKey("gpm_evil"), Machines: []string{"m1"}}}
	in.Settings.MCP = &config.MCPSettings{Enabled: true}

	got := mergeImported(cur, in, false)
	if len(got.MCPKeys) != 1 || got.MCPKeys[0].ID != "k1" || got.MCPKeys[0].Hash != config.HashMCPKey("gpm_real") {
		t.Fatalf("import changed the keys: %+v", got.MCPKeys)
	}
	if got.Settings.MCP == nil || got.Settings.MCP.Enabled {
		t.Fatalf("import changed the switch: %+v", got.Settings.MCP)
	}
	// The result does not share the keys' machine lists with the current config.
	got.MCPKeys[0].Machines[0] = "changed"
	if cur.MCPKeys[0].Machines[0] != "m1" {
		t.Fatal("merged keys share memory with the current config")
	}
}

func TestMCPExportLeavesOutKeysAndSwitch(t *testing.T) {
	f := newMCPFixture(t)
	if code, _, _ := f.do(http.MethodPost, "/api/mcp/keys", testToken, map[string]any{"name": "laptop", "machines": []string{f.pc}}); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	hash := f.keys()[0].Hash
	for _, path := range []string{"/api/export/config", "/api/export/config?keys=1"} {
		_, _, raw := f.do(http.MethodGet, path, testToken, nil)
		s := string(raw)
		if strings.Contains(s, "mcpKeys") || strings.Contains(s, hash) || strings.Contains(s, `"mcp"`) {
			t.Fatalf("%s carries MCP state", path)
		}
	}
}

func TestMCPDeviceSeesNoCommandText(t *testing.T) {
	f := newMCPFixture(t)
	if _, err := f.svc.RunCommand(context.Background(), f.pc, machines.Actor{ID: "laptop", Name: "laptop"}, "echo SECRETCMD", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	find := func(token string) string {
		_, out, _ := f.do(http.MethodGet, "/api/machines/"+f.pc, token, nil)
		acts, _ := out["activity"].([]any)
		for _, a := range acts {
			m := a.(map[string]any)
			if m["action"] == "Command by laptop" {
				d, _ := m["detail"].(string)
				return d
			}
		}
		f.t.Fatal("no command activity")
		return ""
	}
	if d := find(testToken); !strings.Contains(d, "SECRETCMD") {
		t.Fatalf("operator detail = %q", d)
	}
	if d := find(testDeviceToken); d != "" {
		t.Fatalf("device token sees the command: %q", d)
	}
}

func TestMCPStateURL(t *testing.T) {
	f := newMCPFixture(t)
	_, out, _ := f.do(http.MethodGet, "/api/mcp", testToken, nil)
	if out["url"] != "http://127.0.0.1:4880/mcp" {
		t.Fatalf("url = %v", out["url"])
	}
	if _, err := f.live.Update(func(c *config.Config) error {
		c.Settings.Opencode.PublicURL = "http://mypc.lan/"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, out, _ = f.do(http.MethodGet, "/api/mcp", testToken, nil)
	if out["url"] != "http://mypc.lan/mcp" {
		t.Fatalf("url with publicURL = %v", out["url"])
	}
}

// TestMCPSettingsPatchKeepsSwitch: the settings PUT merges over the current
// settings; a key in the body cannot change the MCP switch.
func TestMCPSettingsPatchKeepsSwitch(t *testing.T) {
	cur := config.DefaultSettings()
	cur.MCP = &config.MCPSettings{Enabled: false}
	patch := map[string]json.RawMessage{
		"mcp":             json.RawMessage(`{"enabled":true}`),
		"pollIntervalSec": json.RawMessage(`30`),
	}
	next, _, err := applySettingsPatch(cur, patch)
	if err != nil {
		t.Fatal(err)
	}
	if next.MCP == nil || next.MCP.Enabled {
		t.Fatalf("MCP switch changed by a settings PUT: %+v", next.MCP)
	}
	if next.PollIntervalSec != 30 {
		t.Fatal("the rest of the patch was lost")
	}
	cur.MCP = nil
	next, _, _ = applySettingsPatch(cur, patch)
	if next.MCP != nil {
		t.Fatal("a missing switch was created by a settings PUT")
	}
}
