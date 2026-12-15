package admin

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/aging"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/upstream/upstreamtest"
	"github.com/goproxy/goproxy-core/internal/users"
	"github.com/goproxy/goproxy-core/internal/vision"
	"github.com/goproxy/goproxy-core/internal/web"
)

const testToken = "test-token-123"

func buildAdmin(t *testing.T) (*Server, *accounts.Registry, *router.Router, *store.Store, *proxy.EventBus, *config.LiveConfig) {
	t.Helper()
	return buildAdminWithClient(t, upstream.New(upstreamtest.NewFakeOpenCode(t).URL))
}

// buildAdminWithClient assembles the admin server against a custom upstream
// client (used by tests that need a mock Zen server for key probes).
// testAdminUsername / testAdminPassword are the credentials the admin test
// helpers seed into AdminAuth (there is no compiled-in default credential; the
// daemon sources it from admin-credentials.json, tests set it explicitly).
const (
	testAdminUsername = "test-admin"
	testAdminPassword = "test-admin-password"
)

// seedTestAdminAuth sets a known username/password on the config so the
// password-login tests have deterministic credentials.
func seedTestAdminAuth(t *testing.T, cfg *config.Config) {
	t.Helper()
	hash, salt, err := config.HashPassword(testAdminPassword)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	cfg.AdminAuth = &config.AdminAuth{Username: testAdminUsername, PasswordHash: hash, Salt: salt}
}

func buildAdminWithClient(t *testing.T, client *upstream.Client) (*Server, *accounts.Registry, *router.Router, *store.Store, *proxy.EventBus, *config.LiveConfig) {
	t.Helper()
	cfg := config.New()
	cfg.Accounts = []config.Account{{ID: "a1", Name: "Work", Key: "sk-abc12345", Enabled: true}}
	seedTestAdminAuth(t, cfg)
	live := config.NewLiveConfig(cfg)

	reg := accounts.NewRegistry(client, nil)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	reg.SetOnChange(func() {
		c := live.Get()
		rtr.Rebuild(reg, c.Routing, c.Settings.SwitchThreshold)
	})

	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	bus := proxy.NewEventBus()
	srv := New(Options{
		Token:    testToken,
		Registry: reg,
		Router:   rtr,
		Client:   client,
		Store:    st,
		Bus:      bus,
		Poller:   nil,
		Live:     live,
		Version:  "test",
	})
	return srv, reg, rtr, st, bus, live
}

// mockZenUsage serves GET /v1/usage with per-key responses so registry.Add /
// updateAccount probes succeed.
func mockZenUsage(t *testing.T, usageByKey map[string]string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/usage", func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		key := strings.TrimPrefix(auth, "Bearer ")
		body, ok := usageByKey[key]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"type":"AuthError","message":"Missing API key."}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// mockZen serves a models catalog plus per-key usage (used by the
// refresh-models tests).
func mockZen(t *testing.T, modelsJSON string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(modelsJSON))
	})
	mux.HandleFunc("/v1/usage", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"usage":{"rolling":{"status":"ok","percent":0,"resetsAt":"2026-08-16T16:47:46.782Z"},"weekly":{"status":"ok","percent":0,"resetsAt":"2026-08-17T00:00:00.782Z"},"monthly":{"status":"ok","percent":10,"resetsAt":"2026-08-25T12:53:38.782Z"}}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

const testModelsJSON = `{"object":"list","data":[
	{"id":"grok-4.5","object":"model"},
	{"id":"gpt-5.6-luna","object":"model"},
	{"id":"minimax-m3","object":"model"},
	{"id":"qwen3.8-max","object":"model"},
	{"id":"qwen3.7-max","object":"model"},
	{"id":"qwen3.7-plus","object":"model"},
	{"id":"qwen3.6-plus","object":"model"},
	{"id":"qwen3.5-plus","object":"model"},
	{"id":"glm-5.3","object":"model"},
	{"id":"kimi-k3","object":"model"},
	{"id":"deepseek-v4-flash","object":"model"},
	{"id":"hy3","object":"model"}
]}`

func authReq(t *testing.T, method, url, token string, body any) *http.Response {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, url, rd)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp
}

func TestAdminTokenRequired(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// No token → 401.
	resp, err := http.Get(ts.URL + "/api/state")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no-token status = %d, want 401", resp.StatusCode)
	}

	// Wrong token → 401.
	resp2 := authReq(t, http.MethodGet, ts.URL+"/api/state", "wrong", nil)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong-token status = %d, want 401", resp2.StatusCode)
	}

	// Correct token → 200.
	resp3 := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("ok-token status = %d, want 200", resp3.StatusCode)
	}
}

// TestAdminWebUIWiring verifies the embedded SPA is mounted on the admin mux:
// non-/api paths serve the web UI, /api/* stays authoritative, and /api
// endpoints still require auth. The web handler is injected via Options.WebUI
// exactly as the daemon does.
func TestAdminWebUIWiring(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)

	// Without WebUI configured the root path must not serve the SPA.
	plain := httptest.NewServer(srv.Handler())
	resp, err := http.Get(plain.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	resp.Body.Close()
	plain.Close()
	if resp.StatusCode == http.StatusOK && strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET / served web UI before WebUI was configured")
	}

	// Wire the web UI in (as the daemon does) and rebuild the handler.
	srv.opts.WebUI = web.Handler()
	srv.handler = srv.routes()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// GET / → 200 html with the placeholder title.
	resp, err = http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET / (web): %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / (web) = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(body), "GoProxy") || !strings.Contains(string(body), "nav-rail") {
		t.Fatalf("GET / (web) body missing app shell markers")
	}

	// /api/state still requires auth even with the SPA mounted.
	resp, err = http.Get(ts.URL + "/api/state")
	if err != nil {
		t.Fatalf("GET /api/state: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/state with WebUI = %d, want 401", resp.StatusCode)
	}

	// And the admin token still succeeds.
	resp = authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated /api/state with WebUI = %d, want 200", resp.StatusCode)
	}
}

func TestAdminStateMasksKeys(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	defer resp.Body.Close()
	var state map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	accts, ok := state["accounts"].([]any)
	if !ok || len(accts) == 0 {
		t.Fatalf("accounts missing: %v", state["accounts"])
	}
	first := accts[0].(map[string]any)
	if _, hasKey := first["key"]; hasKey {
		t.Fatalf("state leaked raw key")
	}
	if first["keyMasked"] != "sk-…2345" {
		t.Fatalf("keyMasked = %v", first["keyMasked"])
	}
	if state["routing"] == nil || state["settings"] == nil {
		t.Fatalf("state missing routing/settings")
	}

	// showKeys=1 exposes the key.
	resp2 := authReq(t, http.MethodGet, ts.URL+"/api/state?showKeys=1", testToken, nil)
	defer resp2.Body.Close()
	var state2 map[string]any
	_ = json.NewDecoder(resp2.Body).Decode(&state2)
	first2 := state2["accounts"].([]any)[0].(map[string]any)
	if first2["key"] != "sk-abc12345" {
		t.Fatalf("showKeys key = %v", first2["key"])
	}
}

func TestAdminAccountsCRUD(t *testing.T) {
	srv, reg, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Create (key is fake; registry.Add probes against the hermetic fake upstream).
	// Instead exercise the update/delete paths on the pre-seeded account.
	resp := authReq(t, http.MethodPut, ts.URL+"/api/accounts", testToken, map[string]any{
		"id": "a1", "name": "Renamed",
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("PUT account status = %d: %s", resp.StatusCode, body)
	}
	a, _ := reg.Get("a1")
	if a.Name != "Renamed" {
		t.Fatalf("name not updated: %v", a.Name)
	}

	// Order.
	resp2 := authReq(t, http.MethodPut, ts.URL+"/api/accounts/order", testToken, map[string]any{"order": []string{"a1"}})
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("PUT order status = %d", resp2.StatusCode)
	}

	// Delete.
	resp3 := authReq(t, http.MethodDelete, ts.URL+"/api/accounts/a1", testToken, nil)
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("DELETE status = %d", resp3.StatusCode)
	}
	if _, ok := reg.Get("a1"); ok {
		t.Fatalf("account not deleted")
	}

	// 404 for missing.
	resp4 := authReq(t, http.MethodGet, ts.URL+"/api/accounts/nope", testToken, nil)
	resp4.Body.Close()
	if resp4.StatusCode != http.StatusNotFound {
		t.Fatalf("missing account status = %d", resp4.StatusCode)
	}
}

func TestAdminRoutingAndSettings(t *testing.T) {
	srv, _, rtr, _, _, live := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// PUT routing rules.
	rules := []config.RoutingRule{{Model: "kimi-k3", Chain: []string{"a1"}}}
	resp := authReq(t, http.MethodPut, ts.URL+"/api/routing", testToken, map[string]any{"rules": rules, "preferred": "a1"})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("PUT routing status = %d: %s", resp.StatusCode, body)
	}
	rs := rtr.Snapshot()
	if len(rs.Rules) != 1 || rs.Rules[0].Model != "kimi-k3" {
		t.Fatalf("rules not applied: %+v", rs.Rules)
	}
	if rs.Preferred != "a1" {
		t.Fatalf("preferred not applied: %v", rs.Preferred)
	}

	// PUT settings.
	resp2 := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{
		"proxyPort": 4999, "adminPort": 4998, "switchThreshold": 0.90, "pollIntervalSec": 30,
	})
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp2.Body)
		t.Fatalf("PUT settings status = %d: %s", resp2.StatusCode, body)
	}
	cfg := live.Get()
	if cfg.Settings.SwitchThreshold != 0.90 || cfg.Settings.ProxyPort != 4999 {
		t.Fatalf("settings not applied: %+v", cfg.Settings)
	}

	// Out-of-range threshold is clamped into [0.50, 1.00] by Normalize.
	resp3 := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{
		"proxyPort": 4999, "adminPort": 4998, "switchThreshold": 2.0, "pollIntervalSec": 30,
	})
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("clamped threshold status = %d, want 200", resp3.StatusCode)
	}
	cfg2 := live.Get()
	if cfg2.Settings.SwitchThreshold != 1.00 {
		t.Fatalf("threshold not clamped to 1.00: %v", cfg2.Settings.SwitchThreshold)
	}
}

func TestAdminRequestsAndRecheck(t *testing.T) {
	srv, _, _, st, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	if err := st.Log.Append(store.RequestRecord{Time: time.Now(), Model: "m", AccountID: "a1", Status: 200, LatencyMS: 5}); err != nil {
		t.Fatalf("append: %v", err)
	}

	resp := authReq(t, http.MethodGet, ts.URL+"/api/requests", testToken, nil)
	defer resp.Body.Close()
	var out struct {
		Requests []store.RequestRecord `json:"requests"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Requests) != 1 || out.Requests[0].AccountID != "a1" {
		t.Fatalf("requests = %+v", out.Requests)
	}

	resp2 := authReq(t, http.MethodPost, ts.URL+"/api/actions/recheck", testToken, nil)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("recheck status = %d", resp2.StatusCode)
	}
}

// buildAdminWithProxy wires the admin server against a proxy server (used by
// the M2 replay tests so POST /api/requests/{id}/replay can forward).
func buildAdminWithProxy(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	cfg := config.New()
	cfg.Accounts = []config.Account{{ID: "a1", Name: "Work", Key: "sk-abc12345", Enabled: true}}
	live := config.NewLiveConfig(cfg)
	client := upstream.New(upstreamtest.NewFakeOpenCode(t).URL)
	reg := accounts.NewRegistry(client, nil)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	reg.SetOnChange(func() {
		c := live.Get()
		rtr.Rebuild(reg, c.Routing, c.Settings.SwitchThreshold)
	})
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	bus := proxy.NewEventBus()
	proxySrv := proxy.New(proxy.Options{
		Accounts: reg, Router: rtr, Client: client, Store: st, Bus: bus, Live: live.Get,
	})
	srv := New(Options{
		Token: testToken, Registry: reg, Router: rtr, Client: client, Store: st,
		Bus: bus, Live: live, Proxy: proxySrv, Version: "test",
	})
	return srv, st
}

// TestAdminRequestBodyNotFound verifies GET /api/requests/{id}/body returns
// 404 for an uncaptured id.
func TestAdminRequestBodyNotFound(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp := authReq(t, http.MethodGet, ts.URL+"/api/requests/nope/body", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", resp.StatusCode, body)
	}
}

// TestAdminRequestBodyAndReplay covers the M2 replay wire path: capture a body
// through the store, fetch it via GET /api/requests/{id}/body, replay it via
// POST /api/requests/{id}/replay, and verify the replay record is returned.
func TestAdminRequestBodyAndReplay(t *testing.T) {
	srv, st := buildAdminWithProxy(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// Seed the bodies log + request log with a captured record.
	id := "req-captured-1"
	if err := st.AppendBody(store.BodyRecord{
		ID: id, Time: time.Now().UTC(), Method: http.MethodPost,
		Path: "/v1/chat/completions", RequestJSON: []byte(`{"model":"kimi-k3"}`),
	}); err != nil {
		t.Fatalf("append body: %v", err)
	}
	if err := st.Log.Append(store.RequestRecord{
		Time: time.Now(), Model: "kimi-k3", UserID: "u1", UserName: "Alice",
		Status: 200, LatencyMS: 5, ID: id, Captured: true,
	}); err != nil {
		t.Fatalf("append: %v", err)
	}

	// GET body.
	resp := authReq(t, http.MethodGet, ts.URL+"/api/requests/"+id+"/body", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("body status = %d: %s", resp.StatusCode, body)
	}
	if body != `{"model":"kimi-k3"}` {
		t.Fatalf("body = %q", body)
	}

	// POST replay → the replayed record summary. The proxy has no usable
	// upstream (the hermetic fake), so the replay may fail upstream — but the
	// endpoint must return the record outcome, not a transport error.
	resp2 := authReq(t, http.MethodPost, ts.URL+"/api/requests/"+id+"/replay", testToken, nil)
	body2 := bodyOf(t, resp2)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("replay status = %d: %s", resp2.StatusCode, body2)
	}
	var out struct {
		OK       bool   `json:"ok"`
		ID       string `json:"id"`
		ReplayID string `json:"replayId"`
		Status   int    `json:"status"`
		Model    string `json:"model"`
	}
	if err := json.Unmarshal([]byte(body2), &out); err != nil {
		t.Fatalf("unmarshal replay: %v", err)
	}
	if out.ReplayID != id {
		t.Fatalf("replayId = %q, want %q", out.ReplayID, id)
	}
	if out.Model != "kimi-k3" {
		t.Fatalf("replay model = %q", out.Model)
	}
	// The replay must be recorded in the request log with ReplayID.
	recs, err := st.Log.Recent(0)
	if err != nil {
		t.Fatalf("recent: %v", err)
	}
	found := false
	for _, r := range recs {
		if r.ReplayID == id {
			found = true
			if r.UserID != "u1" || r.UserName != "Alice" {
				t.Fatalf("replay attribution wrong: %+v", r)
			}
		}
	}
	if !found {
		t.Fatalf("no replay record with ReplayID %q in the log: %+v", id, recs)
	}
}

// TestAdminExportBodies verifies GET /api/export/bodies returns the bodies log
// as JSONL.
func TestAdminExportBodies(t *testing.T) {
	srv, _, _, st, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	if err := st.AppendBody(store.BodyRecord{
		ID: "req-1", Time: time.Now().UTC(), Method: http.MethodPost,
		Path: "/v1/chat/completions", RequestJSON: []byte(`{"model":"m"}`),
	}); err != nil {
		t.Fatalf("append body: %v", err)
	}

	resp := authReq(t, http.MethodGet, ts.URL+"/api/export/bodies", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, `"id":"req-1"`) || !strings.Contains(body, `"requestJson"`) {
		t.Fatalf("export missing body record: %s", body)
	}
}

func TestAdminPauseResume(t *testing.T) {
	srv, _, rtr, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodPost, ts.URL+"/api/actions/pause", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pause status = %d", resp.StatusCode)
	}
	if !rtr.Paused() {
		t.Fatalf("router not paused")
	}
	resp2 := authReq(t, http.MethodPost, ts.URL+"/api/actions/resume", testToken, nil)
	resp2.Body.Close()
	if rtr.Paused() {
		t.Fatalf("router still paused")
	}
}

// TestAdminSSEEvents verifies the SSE stream emits the initial snapshot and
// live events, and that connecting bumps fast-mode detection.
func TestAdminSSEEvents(t *testing.T) {
	srv, _, _, _, bus, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/events", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("content-type = %q", ct)
	}

	// First event must be the state snapshot.
	rd := bufio.NewReader(resp.Body)
	var gotState, gotQuota bool
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		line, err := rd.ReadString('\n')
		if err != nil {
			break
		}
		if strings.HasPrefix(line, "event: state") {
			gotState = true
		}
		if gotState {
			break
		}
	}
	if !gotState {
		t.Fatalf("no initial state event")
	}

	// Publish an event and expect it on the stream.
	bus.Publish(proxy.Event{Type: proxy.EventQuotaUpdated, AccountID: "a1", State: "ok"})
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		line, err := rd.ReadString('\n')
		if err != nil {
			break
		}
		if strings.Contains(line, "quota.updated") {
			gotQuota = true
			break
		}
	}
	if !gotQuota {
		t.Fatalf("no quota.updated event on stream")
	}
}

// TestQuotaStateInSnapshot verifies account quota state surfaces in the state
// snapshot.
func TestQuotaStateInSnapshot(t *testing.T) {
	srv, reg, _, _, _, _ := buildAdmin(t)
	reg.ApplyUsage("a1", quota.Usage{Monthly: quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: time.Now().Add(time.Hour)}})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	defer resp.Body.Close()
	var state map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&state)
	first := state["accounts"].([]any)[0].(map[string]any)
	if first["state"] != "rate-limited" {
		t.Fatalf("state = %v", first["state"])
	}
}

// TestAdminAccountResponsesMaskKeys is a regression test for the raw-key leak:
// every account-shaped admin response must mask the raw key by default and
// expose it only when ?showKeys=1 is passed.
func TestAdminAccountResponsesMaskKeys(t *testing.T) {
	usage := `{"usage":{"rolling":{"status":"ok","percent":0,"resetsAt":"2026-08-16T19:19:12.330Z"},"weekly":{"status":"ok","percent":0,"resetsAt":"2026-08-17T00:00:00.330Z"},"monthly":{"status":"ok","percent":10,"resetsAt":"2026-08-25T12:53:38.330Z"}}}`
	zen := mockZenUsage(t, map[string]string{"sk-new-abcdefgh": usage})
	client := upstream.NewWithClient(zen.URL, &http.Client{})
	srv, _, _, _, _, _ := buildAdminWithClient(t, client)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	raw := "sk-abc12345" // pre-seeded account key
	newRaw := "sk-new-abcdefgh"

	// --- GET /api/accounts/{id} ---
	resp := authReq(t, http.MethodGet, ts.URL+"/api/accounts/a1", testToken, nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET account status = %d", resp.StatusCode)
	}
	if strings.Contains(string(body), raw) {
		t.Fatalf("GET /api/accounts/{id} leaked raw key: %s", body)
	}
	var view map[string]any
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view["keyMasked"] != "sk-…2345" {
		t.Fatalf("keyMasked = %v, want sk-…2345", view["keyMasked"])
	}
	if _, has := view["key"]; has {
		t.Fatalf("key field present without showKeys")
	}

	// showKeys=1 exposes the raw key.
	resp = authReq(t, http.MethodGet, ts.URL+"/api/accounts/a1?showKeys=1", testToken, nil)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), raw) {
		t.Fatalf("GET account showKeys=1 must expose raw key: %s", body)
	}
	view = map[string]any{}
	_ = json.Unmarshal(body, &view)
	if view["key"] != raw {
		t.Fatalf("key = %v, want %s", view["key"], raw)
	}

	// --- PUT /api/accounts (with new key so the probe runs) ---
	resp = authReq(t, http.MethodPut, ts.URL+"/api/accounts", testToken, map[string]any{
		"id": "a1", "key": newRaw,
	})
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT account status = %d: %s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), newRaw) {
		t.Fatalf("PUT /api/accounts leaked raw key: %s", body)
	}
	view = map[string]any{}
	_ = json.Unmarshal(body, &view)
	if view["keyMasked"] != "sk-…efgh" {
		t.Fatalf("PUT keyMasked = %v, want sk-…efgh", view["keyMasked"])
	}
	if _, has := view["key"]; has {
		t.Fatalf("PUT key field present without showKeys")
	}

	resp = authReq(t, http.MethodPut, ts.URL+"/api/accounts?showKeys=1", testToken, map[string]any{
		"id": "a1", "key": newRaw,
	})
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT showKeys status = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), newRaw) {
		t.Fatalf("PUT showKeys=1 must expose raw key: %s", body)
	}

	// --- POST /api/accounts ---
	resp = authReq(t, http.MethodPost, ts.URL+"/api/accounts", testToken, map[string]any{
		"name": "New", "key": newRaw,
	})
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST account status = %d: %s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), newRaw) {
		t.Fatalf("POST /api/accounts leaked raw key: %s", body)
	}
	view = map[string]any{}
	_ = json.Unmarshal(body, &view)
	if view["keyMasked"] != "sk-…efgh" {
		t.Fatalf("POST keyMasked = %v, want sk-…efgh", view["keyMasked"])
	}
	if _, has := view["key"]; has {
		t.Fatalf("POST key field present without showKeys")
	}

	resp = authReq(t, http.MethodPost, ts.URL+"/api/accounts?showKeys=1", testToken, map[string]any{
		"name": "New2", "key": newRaw,
	})
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST showKeys status = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), newRaw) {
		t.Fatalf("POST showKeys=1 must expose raw key: %s", body)
	}
}

// TestAdminStateModelProtocols verifies /api/state carries the per-model
// protocol map (responses | chat | messages) without breaking the flat
// `models` array.
func TestAdminStateModelProtocols(t *testing.T) {
	zen := mockZen(t, testModelsJSON)
	client := upstream.NewWithClient(zen.URL, &http.Client{})
	warmCatalogs(t, client)
	srv, _, _, _, _, _ := buildAdminWithClient(t, client)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	defer resp.Body.Close()
	var state map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		t.Fatalf("decode state: %v", err)
	}

	// Flat models array unchanged.
	models, ok := state["models"].([]any)
	if !ok || len(models) == 0 {
		t.Fatalf("models missing/empty: %v", state["models"])
	}

	// New top-level map with the verified protocols (ARCHITECTURE.md §2.1).
	mp, ok := state["modelProtocols"].(map[string]any)
	if !ok {
		t.Fatalf("modelProtocols missing or not an object: %v", state["modelProtocols"])
	}
	want := map[string]string{
		"grok-4.5":          "responses",
		"gpt-5.6-luna":      "responses",
		"minimax-m3":        "messages",
		"qwen3.8-max":       "messages",
		"qwen3.7-max":       "messages",
		"qwen3.7-plus":      "messages",
		"qwen3.6-plus":      "messages",
		"qwen3.5-plus":      "messages",
		"glm-5.3":           "chat",
		"kimi-k3":           "chat",
		"deepseek-v4-flash": "chat",
		"hy3":               "chat",
	}
	for id, proto := range want {
		if mp[id] != proto {
			t.Errorf("modelProtocols[%q] = %v, want %q", id, mp[id], proto)
		}
	}
	// The flat array and the map agree on the model set.
	for _, id := range models {
		idStr := id.(string)
		if _, ok := mp[idStr]; !ok {
			t.Errorf("model %q missing from modelProtocols", idStr)
		}
	}
}

// TestAdminStateModelCatalog verifies /api/state carries the docs-derived
// modelCatalog (opencode.ai/docs/go): endpoint, SDK package, protocol and all
// price tiers (Peak/Off-Peak etc.), without breaking the flat models /
// modelProtocols / prices fields.
func TestAdminStateModelCatalog(t *testing.T) {
	// Serve the saved docs fixture so the test is deterministic (no network).
	srvDocs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		body, _ := os.ReadFile(filepath.Join("..", "..", "testdata", "go-docs.html"))
		_, _ = w.Write(body)
	}))
	defer srvDocs.Close()

	oldDocs := upstream.DocsURL
	upstream.DocsURL = srvDocs.URL
	upstream.ResetGoDocsCacheForTest()
	defer func() {
		upstream.DocsURL = oldDocs
		upstream.ResetGoDocsCacheForTest()
	}()

	zen := mockZen(t, testModelsJSON)
	client := upstream.NewWithClient(zen.URL, &http.Client{})
	warmCatalogs(t, client)
	srv, _, _, _, _, _ := buildAdminWithClient(t, client)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	defer resp.Body.Close()
	var state map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		t.Fatalf("decode state: %v", err)
	}

	cat, ok := state["modelCatalog"].(map[string]any)
	if !ok {
		t.Fatalf("modelCatalog missing or not an object: %v", state["modelCatalog"])
	}

	// deepseek-v4-flash: two tiers (Off-Peak + Peak) with docs prices.
	flash, ok := cat["deepseek-v4-flash"].(map[string]any)
	if !ok {
		t.Fatalf("modelCatalog[deepseek-v4-flash] missing: %v", cat)
	}
	if flash["sdkPackage"] != "@ai-sdk/openai-compatible" || flash["protocol"] != "chat" {
		t.Fatalf("deepseek-v4-flash sdk/protocol = %v / %v", flash["sdkPackage"], flash["protocol"])
	}
	tiers, ok := flash["tiers"].([]any)
	if !ok || len(tiers) != 2 {
		t.Fatalf("deepseek-v4-flash tiers = %v, want 2", flash["tiers"])
	}
	first := tiers[0].(map[string]any)
	if first["label"] != "Off-Peak" || first["in"] != 0.22 || first["out"] != 0.66 || first["cacheRead"] != 0.007 {
		t.Fatalf("deepseek-v4-flash Off-Peak tier = %v", first)
	}
	second := tiers[1].(map[string]any)
	if second["label"] != "Peak" || second["in"] != 0.44 {
		t.Fatalf("deepseek-v4-flash Peak tier = %v", second)
	}

	// grok-4.5: responses endpoint + @ai-sdk/openai.
	grok, ok := cat["grok-4.5"].(map[string]any)
	if !ok {
		t.Fatalf("modelCatalog[grok-4.5] missing: %v", cat)
	}
	if grok["sdkPackage"] != "@ai-sdk/openai" || grok["protocol"] != "responses" {
		t.Fatalf("grok-4.5 sdk/protocol = %v / %v", grok["sdkPackage"], grok["protocol"])
	}
	if !strings.Contains(grok["endpoint"].(string), "/v1/responses") {
		t.Fatalf("grok-4.5 endpoint = %v", grok["endpoint"])
	}

	// Legacy flat fields still present for wire-compat.
	if _, ok := state["models"]; !ok {
		t.Fatalf("models missing")
	}
	if _, ok := state["modelProtocols"]; !ok {
		t.Fatalf("modelProtocols missing")
	}
	if _, ok := state["prices"]; !ok {
		t.Fatalf("prices missing")
	}
}

// TestAdminStateModelCatalogOffline verifies the fallback: when the docs fetch
// fails (offline), /api/state still serves a modelCatalog built from the flat
// price table — the API never breaks.
func TestAdminStateModelCatalogOffline(t *testing.T) {
	oldDocs := upstream.DocsURL
	upstream.DocsURL = "http://127.0.0.1:1/unreachable"
	upstream.ResetGoDocsCacheForTest()
	defer func() {
		upstream.DocsURL = oldDocs
		upstream.ResetGoDocsCacheForTest()
	}()

	zen := mockZen(t, testModelsJSON)
	client := upstream.NewWithClient(zen.URL, &http.Client{})
	warmCatalogs(t, client)
	srv, _, _, _, _, _ := buildAdminWithClient(t, client)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("offline state status = %d, want 200", resp.StatusCode)
	}
	var state map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	cat, ok := state["modelCatalog"].(map[string]any)
	if !ok || len(cat) == 0 {
		t.Fatalf("offline modelCatalog missing/empty: %v", state["modelCatalog"])
	}
	// Flat-table fallback: deepseek-v4-flash has a single unlabeled tier.
	flash, ok := cat["deepseek-v4-flash"].(map[string]any)
	if !ok {
		t.Fatalf("offline modelCatalog[deepseek-v4-flash] missing")
	}
	tiers, ok := flash["tiers"].([]any)
	if !ok || len(tiers) != 1 {
		t.Fatalf("offline deepseek-v4-flash tiers = %v, want 1", flash["tiers"])
	}
	// Corrected shipped row (Task 30): Command Code GOAT 0.15 / 0.60.
	if tiers[0].(map[string]any)["in"] != 0.15 {
		t.Fatalf("offline deepseek-v4-flash in = %v, want 0.15", tiers[0].(map[string]any)["in"])
	}
}

// TestAdminRefreshCatalog verifies POST /api/actions/refresh-catalog forces a
// docs re-fetch and that the refreshed catalog has tiers.
func TestAdminRefreshCatalog(t *testing.T) {
	srvDocs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		body, _ := os.ReadFile(filepath.Join("..", "..", "testdata", "go-docs.html"))
		_, _ = w.Write(body)
	}))
	defer srvDocs.Close()

	oldDocs := upstream.DocsURL
	upstream.DocsURL = srvDocs.URL
	upstream.ResetGoDocsCacheForTest()
	defer func() {
		upstream.DocsURL = oldDocs
		upstream.ResetGoDocsCacheForTest()
	}()

	zen := mockZen(t, testModelsJSON)
	client := upstream.NewWithClient(zen.URL, &http.Client{})
	srv, _, _, _, _, _ := buildAdminWithClient(t, client)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodPost, ts.URL+"/api/actions/refresh-catalog", testToken, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("refresh-catalog status = %d: %s", resp.StatusCode, body)
	}
	var out struct {
		OK    bool `json:"ok"`
		Count int  `json:"count"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !out.OK || out.Count < 20 {
		t.Fatalf("refresh-catalog result: ok=%v count=%d", out.OK, out.Count)
	}

	// GET (wrong method) → 405.
	resp2 := authReq(t, http.MethodGet, ts.URL+"/api/actions/refresh-catalog", testToken, nil)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET refresh-catalog status = %d, want 405", resp2.StatusCode)
	}
}

// TestAdminRefreshCatalogUpstreamFailure verifies 502 when the docs fetch
// fails — the /api/state fallback still keeps serving the flat table.
func TestAdminRefreshCatalogUpstreamFailure(t *testing.T) {
	oldDocs := upstream.DocsURL
	upstream.DocsURL = "http://127.0.0.1:1/unreachable"
	upstream.ResetGoDocsCacheForTest()
	defer func() {
		upstream.DocsURL = oldDocs
		upstream.ResetGoDocsCacheForTest()
	}()

	zen := mockZen(t, testModelsJSON)
	client := upstream.NewWithClient(zen.URL, &http.Client{})
	srv, _, _, _, _, _ := buildAdminWithClient(t, client)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodPost, ts.URL+"/api/actions/refresh-catalog", testToken, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("refresh-catalog failure status = %d, want 502: %s", resp.StatusCode, body)
	}
}

// TestAdminStatePrices verifies /api/state carries the built-in per-model
// price table (Section 12 of ARCHITECTURE.md): known models expose the
// documented fields and unpriced catalog models are absent (the app renders
// "—" for them).
func TestAdminStatePrices(t *testing.T) {
	zen := mockZen(t, testModelsJSON)
	client := upstream.NewWithClient(zen.URL, &http.Client{})
	warmCatalogs(t, client)
	srv, _, _, _, _, _ := buildAdminWithClient(t, client)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	defer resp.Body.Close()
	var state map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		t.Fatalf("decode state: %v", err)
	}

	prices, ok := state["prices"].(map[string]any)
	if !ok {
		t.Fatalf("prices missing or not an object: %v", state["prices"])
	}

	// Known model: grok-4.5 → in 2.00, out 6.00, cacheRead 0.30, u 15.
	grok, ok := prices["grok-4.5"].(map[string]any)
	if !ok {
		t.Fatalf("prices[grok-4.5] missing: %v", prices)
	}
	if grok["in"] != 2.00 || grok["out"] != 6.00 || grok["cacheRead"] != 0.30 || grok["u"] != 15.0 {
		t.Fatalf("prices[grok-4.5] = %v, want in 2.00 out 6.00 cacheRead 0.30 u 15", grok)
	}

	// A model with a cacheWrite tier keeps the field (zero only when unset).
	qwen, ok := prices["qwen3.8-max"].(map[string]any)
	if !ok {
		t.Fatalf("prices[qwen3.8-max] missing: %v", prices)
	}
	if qwen["cacheWrite"] != 2.50 {
		t.Fatalf("prices[qwen3.8-max].cacheWrite = %v, want 2.50", qwen["cacheWrite"])
	}
	// glm-5.3 has no cacheWrite tier → zero.
	if prices["glm-5.3"].(map[string]any)["cacheWrite"] != 0.0 {
		t.Fatalf("prices[glm-5.3].cacheWrite must be 0")
	}

	// Unpriced catalog model is absent from the map.
	if _, ok := prices["qwen3.5-plus"]; ok {
		t.Fatalf("prices must not contain unpriced model qwen3.5-plus")
	}

	// Every catalog model with a documented price appears in the map (models
	// without prices are simply absent).
	for _, m := range state["models"].([]any) {
		id := m.(string)
		if _, has := config.DefaultPriceTable()[id]; has {
			if _, ok := prices[id]; !ok {
				t.Errorf("priced catalog model %q missing from prices", id)
			}
		}
	}
}

// TestAdminRefreshModels verifies POST /api/actions/refresh-models forces an
// upstream refetch (count + models + protocol map) and that a failing
// upstream yields 502.
func TestAdminRefreshModels(t *testing.T) {
	zen := mockZen(t, testModelsJSON)
	client := upstream.NewWithClient(zen.URL, &http.Client{})
	srv, _, _, _, _, _ := buildAdminWithClient(t, client)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodPost, ts.URL+"/api/actions/refresh-models", testToken, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("refresh status = %d: %s", resp.StatusCode, body)
	}
	var out struct {
		OK             bool              `json:"ok"`
		Count          int               `json:"count"`
		Models         []string          `json:"models"`
		ModelProtocols map[string]string `json:"modelProtocols"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !out.OK || out.Count != 12 || len(out.Models) != 12 {
		t.Fatalf("refresh result wrong: ok=%v count=%d models=%d", out.OK, out.Count, len(out.Models))
	}
	if out.ModelProtocols["grok-4.5"] != "responses" || out.ModelProtocols["minimax-m3"] != "messages" {
		t.Fatalf("protocols wrong: %v", out.ModelProtocols)
	}

	// GET (wrong method) → 405.
	resp2 := authReq(t, http.MethodGet, ts.URL+"/api/actions/refresh-models", testToken, nil)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET refresh status = %d, want 405", resp2.StatusCode)
	}
}

// TestAdminRefreshModelsUpstreamFailure verifies 502 when the upstream catalog
// fetch fails.
func TestAdminRefreshModelsUpstreamFailure(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	zen := httptest.NewServer(mux)
	t.Cleanup(zen.Close)
	client := upstream.NewWithClient(zen.URL, &http.Client{})
	srv, _, _, _, _, _ := buildAdminWithClient(t, client)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodPost, ts.URL+"/api/actions/refresh-models", testToken, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("refresh status = %d, want 502: %s", resp.StatusCode, body)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out["ok"] != false {
		t.Fatalf("refresh failure must report ok=false: %v", out)
	}
}

// TestAdminSettingsNotifications verifies the notifications toggle round-trips
// through PUT /api/settings and that an absent field preserves the previous
// value (default ON).
func TestAdminSettingsNotifications(t *testing.T) {
	srv, _, _, _, _, live := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Default is ON.
	state := srv.buildState(false)
	if st := state["settings"].(map[string]any); st["notifications"] != true {
		t.Fatalf("default notifications = %v, want true", st["notifications"])
	}

	// Explicitly disable.
	resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"notifications": false})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("PUT settings status = %d: %s", resp.StatusCode, body)
	}
	if live.Get().Settings.NotificationsEnabled() {
		t.Fatalf("notifications not disabled")
	}

	// Payload without the field preserves the current (disabled) value.
	resp2 := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"switchThreshold": 0.9})
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("PUT settings (no notifications) status = %d", resp2.StatusCode)
	}
	if live.Get().Settings.NotificationsEnabled() {
		t.Fatalf("absent notifications field must preserve previous value")
	}
}

func bodyOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// TestAdminCommandCodeAccountRoundTrip creates a commandcode account through
// the REST API (provider field) and verifies it round-trips through GET.
func TestAdminCommandCodeAccountRoundTrip(t *testing.T) {
	// Mock Command Code gateway: credits + usage summary for probe.
	cmdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/alpha/billing/credits":
			if r.Header.Get("Authorization") != "Bearer sk-cmd" {
				t.Fatalf("auth = %q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"credits":{"belowThreshold":false,"monthlyCredits":60,"purchasedCredits":0,"freeCredits":0},
			  "windowLimits":{"limited":true,"fiveHour":{"used":2,"cap":14,"exceeded":false,"resetAt":1786965931514},
			  "weekly":{"used":2,"cap":35,"exceeded":false,"resetAt":1787552731514}}}`))
		case "/alpha/billing/subscriptions":
			_, _ = w.Write([]byte(`{"success":true,"data":{"status":"active","planId":"individual-goat","currentPeriodEnd":"2026-09-18T18:33:20.000Z"}}`))
		case "/alpha/usage/summary":
			_, _ = w.Write([]byte(`{"totalCost":1.5}`))
		case "/provider/v1/models":
			// Entitlement probe (plan-gated): GOAT-plan credential → 200.
			if r.Header.Get("Authorization") != "Bearer sk-cmd" {
				t.Fatalf("entitlement auth = %q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
		default:
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
	}))
	t.Cleanup(cmdSrv.Close)

	client := upstream.New(upstreamtest.NewFakeOpenCode(t).URL)
	command := upstream.NewCommandClientWithClient(cmdSrv.URL, &http.Client{})

	cfg := config.New()
	live := config.NewLiveConfig(cfg)
	reg := accounts.NewRegistry(client, command)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	bus := proxy.NewEventBus()
	srv := New(Options{
		Token:    testToken,
		Registry: reg,
		Router:   rtr,
		Client:   client,
		Store:    st,
		Bus:      bus,
		Live:     live,
		Version:  "test",
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// POST with provider=commandcode.
	resp := authReq(t, http.MethodPost, ts.URL+"/api/accounts", testToken, map[string]any{
		"name":     "Command",
		"key":      "sk-cmd",
		"enabled":  true,
		"provider": "commandcode",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d: %s", resp.StatusCode, bodyOf(t, resp))
	}
	body := bodyOf(t, resp)
	if !strings.Contains(body, `"provider":"commandcode"`) {
		t.Fatalf("created account lacks provider field: %s", body)
	}
	var id struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(body), &id)

	// GET must show the provider.
	resp2 := authReq(t, http.MethodGet, ts.URL+"/api/accounts/"+id.ID, testToken, nil)
	body2 := bodyOf(t, resp2)
	if !strings.Contains(body2, `"provider":"commandcode"`) {
		t.Fatalf("GET account lacks provider field: %s", body2)
	}
	// State snapshot too.
	resp3 := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	body3 := bodyOf(t, resp3)
	if !strings.Contains(body3, `"provider":"commandcode"`) {
		t.Fatalf("state lacks provider field: %s", body3)
	}
}

// TestAdminStateNoApiAccess verifies a commandcode account whose entitlement
// probe answers plan-gated (403 upgrade_required) surfaces noApiAccess in
// /api/state (and GET account), without being marked invalid.
func TestAdminStateNoApiAccess(t *testing.T) {
	cmdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/alpha/billing/credits":
			_, _ = w.Write([]byte(`{"credits":{"belowThreshold":false,"monthlyCredits":60,"purchasedCredits":0,"freeCredits":0},
			  "windowLimits":{"limited":true,"fiveHour":{"used":2,"cap":14,"exceeded":false,"resetAt":1786965931514},
			  "weekly":{"used":2,"cap":35,"exceeded":false,"resetAt":1787552731514}}}`))
		case "/alpha/billing/subscriptions":
			_, _ = w.Write([]byte(`{"success":true,"data":{"status":"active","planId":"individual-goat","currentPeriodEnd":"2026-09-18T18:33:20.000Z"}}`))
		case "/alpha/usage/summary":
			_, _ = w.Write([]byte(`{"totalCost":1.5}`))
		case "/provider/v1/models":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"type":"upgrade_required","message":"Your Go plan doesn't include API access"}}`))
		default:
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
	}))
	t.Cleanup(cmdSrv.Close)

	client := upstream.New(upstreamtest.NewFakeOpenCode(t).URL)
	command := upstream.NewCommandClientWithClient(cmdSrv.URL, &http.Client{})

	cfg := config.New()
	live := config.NewLiveConfig(cfg)
	reg := accounts.NewRegistry(client, command)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	bus := proxy.NewEventBus()
	srv := New(Options{
		Token:    testToken,
		Registry: reg,
		Router:   rtr,
		Client:   client,
		Command:  command,
		Store:    st,
		Bus:      bus,
		Live:     live,
		Version:  "test",
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp := authReq(t, http.MethodPost, ts.URL+"/api/accounts", testToken, map[string]any{
		"name": "GoPlan", "key": "sk-go-plan", "enabled": true, "provider": "commandcode",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d: %s", resp.StatusCode, bodyOf(t, resp))
	}
	created := bodyOf(t, resp)
	if !strings.Contains(created, `"noApiAccess":true`) {
		t.Fatalf("created account lacks noApiAccess: %s", created)
	}
	if strings.Contains(created, `"invalid":true`) {
		t.Fatalf("plan-gated account must not be invalid: %s", created)
	}
	var id struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(created), &id)

	// /api/state must surface it too.
	resp2 := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	body2 := bodyOf(t, resp2)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("state status = %d", resp2.StatusCode)
	}
	if !strings.Contains(body2, `"noApiAccess":true`) {
		t.Fatalf("state lacks noApiAccess: %.400s", body2)
	}
	if strings.Contains(body2, `"invalid":true`) {
		t.Fatalf("state flags plan-gated account invalid: %.400s", body2)
	}

	// GET account (single) too.
	resp3 := authReq(t, http.MethodGet, ts.URL+"/api/accounts/"+id.ID, testToken, nil)
	body3 := bodyOf(t, resp3)
	if !strings.Contains(body3, `"noApiAccess":true`) {
		t.Fatalf("GET account lacks noApiAccess: %s", body3)
	}
}

// TestAdminStateCommandCatalog verifies /api/state ships the full Command Code
// catalog (slug → display name) when a command client is configured, and omits
// the field (null) when it is not.
func TestAdminStateCommandCatalog(t *testing.T) {
	// With a command client.
	command := upstream.NewCommandClient("https://example.invalid")
	cfg := config.New()
	live := config.NewLiveConfig(cfg)
	reg := accounts.NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), command)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	bus := proxy.NewEventBus()
	srv := New(Options{
		Token:    testToken,
		Registry: reg,
		Router:   rtr,
		Client:   upstream.New(upstreamtest.NewFakeOpenCode(t).URL),
		Command:  command,
		Store:    st,
		Bus:      bus,
		Live:     live,
		Version:  "test",
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var state map[string]any
	if err := json.Unmarshal([]byte(body), &state); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	cc, ok := state["commandCatalog"].([]any)
	if !ok || len(cc) == 0 {
		t.Fatalf("commandCatalog missing or empty: %v", state["commandCatalog"])
	}
	first := cc[0].(map[string]any)
	if first["slug"] == "" || first["name"] == "" {
		t.Fatalf("commandCatalog entry incomplete: %v", first)
	}
	// The known catalog must contain the deepseek pair with GOAT prices.
	found := false
	for _, e := range cc {
		m := e.(map[string]any)
		if m["slug"] == "deepseek/deepseek-v4-flash" && m["name"] == "DeepSeek V4 Flash" {
			found = true
			if m["input"] != 0.15 || m["output"] != 0.60 {
				t.Fatalf("deepseek-v4-flash GOAT price wrong: %v", m)
			}
			if m["monthly"] != float64(60) {
				t.Fatalf("deepseek-v4-flash GOAT monthly = %v, want 60", m["monthly"])
			}
			if m["peakInput"] != 0.30 || m["peakOutput"] != 1.20 {
				t.Fatalf("deepseek-v4-flash peak rates wrong: %v", m)
			}
		}
	}
	if !found {
		t.Fatalf("deepseek/deepseek-v4-flash missing from commandCatalog: %v", cc)
	}
	// GOAT catalog count (only GOAT-plan models are supported).
	if len(cc) != 39 {
		t.Fatalf("commandCatalog count = %d, want 39 (GOAT only)", len(cc))
	}
}

// TestAdminStateVision verifies the Phase A vision surface of /api/state:
// commandCatalog entries carry vision, the top-level visionModels map is
// merged from both providers keyed by normalized bare id, and the resolved
// visionBridge snapshot ships enabled/engine/effort/local/engines.
func TestAdminStateVision(t *testing.T) {
	command := upstream.NewCommandClient("https://example.invalid")
	cfg := config.New()
	cfg.Settings.VisionBridge = &config.VisionBridgeSettings{
		Enabled: true, Engine: "acct-luna", Effort: "low",
		Local: &config.LocalVision{BaseURL: "http://127.0.0.1:11434/v1", Model: "qwen2.5vl:3b"},
	}
	live := config.NewLiveConfig(cfg)
	reg := accounts.NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), command)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	bus := proxy.NewEventBus()
	srv := New(Options{
		Token:    testToken,
		Registry: reg,
		Router:   rtr,
		Client:   upstream.New(upstreamtest.NewFakeOpenCode(t).URL),
		Command:  command,
		Store:    st,
		Bus:      bus,
		Live:     live,
		Version:  "test",
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var state map[string]any
	if err := json.Unmarshal([]byte(body), &state); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// commandCatalog entries carry the vision flag.
	cc, ok := state["commandCatalog"].([]any)
	if !ok || len(cc) == 0 {
		t.Fatalf("commandCatalog missing or empty")
	}
	luna, found := false, false
	for _, e := range cc {
		m := e.(map[string]any)
		if m["slug"] == "gpt-5.6-luna" {
			found = true
			if m["vision"] != true {
				t.Fatalf("gpt-5.6-luna vision = %v, want true (documented vision model)", m["vision"])
			}
		}
		if m["slug"] == "deepseek/deepseek-v4-flash" {
			luna = true
			if v, has := m["vision"]; has && v == true {
				t.Fatalf("deepseek-v4-flash must not be vision-capable")
			}
		}
	}
	if !found || !luna {
		t.Fatalf("expected luna + deepseek entries in commandCatalog")
	}

	// Top-level visionModels: merged, keyed by normalized bare id.
	vm, ok := state["visionModels"].(map[string]any)
	if !ok || vm["gpt56luna"] != true {
		t.Fatalf("visionModels missing normalized gpt56luna entry: %v", state["visionModels"])
	}
	if _, has := vm["deepseekv4flash"]; has {
		t.Fatalf("visionModels must not contain text-only deepseek-v4-flash")
	}

	// visionBridge snapshot.
	vb, ok := state["visionBridge"].(map[string]any)
	if !ok {
		t.Fatalf("visionBridge snapshot missing")
	}
	if vb["enabled"] != true || vb["engine"] != "acct-luna" || vb["effort"] != "low" {
		t.Fatalf("visionBridge snapshot wrong: %v", vb)
	}
	local, ok := vb["local"].(map[string]any)
	if !ok || local["baseUrl"] != "http://127.0.0.1:11434/v1" || local["model"] != "qwen2.5vl:3b" {
		t.Fatalf("visionBridge local wrong: %v", vb["local"])
	}
	if engines, ok := vb["engines"].([]any); !ok || len(engines) != 0 {
		t.Fatalf("Phase A engines must be empty, got %v", vb["engines"])
	}
}

// TestAdminStateVisionDisabled verifies the visionBridge snapshot defaults for
// a config with no vision block (nil → never configured, off).
func TestAdminStateVisionDisabled(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	state := srv.buildState(false)
	vb, ok := state["visionBridge"].(map[string]any)
	if !ok {
		t.Fatalf("visionBridge snapshot missing")
	}
	if vb["enabled"] != false {
		t.Fatalf("unconfigured bridge must ship enabled=false: %v", vb)
	}
	if vb["engine"] != "" || vb["effort"] != "" || vb["local"] != nil {
		t.Fatalf("unconfigured bridge must ship empty engine/effort/local: %v", vb)
	}
}

// TestAdminStateVisionPinError verifies the pinError surface of /api/state
// (R3.2): a pinned engine that does not resolve ships a non-empty pinError so
// the operator sees the misconfiguration; a resolvable pin ships no error.
func TestAdminStateVisionPinError(t *testing.T) {
	command := upstream.NewCommandClient("https://example.invalid")
	cfg := config.New()
	cfg.Settings.VisionBridge = &config.VisionBridgeSettings{
		Enabled: true, Engine: "acct-ghost", Effort: "low",
	}
	live := config.NewLiveConfig(cfg)
	reg := accounts.NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), command)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	bus := proxy.NewEventBus()
	vb := vision.NewBridge(vision.Options{
		Enabled:  true,
		Engine:   "acct-ghost",
		Effort:   "low",
		Accounts: reg,
		VisionCapable: func(bare string) bool {
			return upstream.NormalizeModelName(bare) == "gpt56luna"
		},
	})
	srv := New(Options{
		Token:    testToken,
		Registry: reg,
		Router:   rtr,
		Client:   upstream.New(upstreamtest.NewFakeOpenCode(t).URL),
		Command:  command,
		Store:    st,
		Bus:      bus,
		Live:     live,
		Version:  "test",
		Vision:   vb,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var state map[string]any
	if err := json.Unmarshal([]byte(body), &state); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	vbs, ok := state["visionBridge"].(map[string]any)
	if !ok {
		t.Fatalf("visionBridge snapshot missing")
	}
	pe, _ := vbs["pinError"].(string)
	if pe == "" {
		t.Fatalf("bogus pin must ship a non-empty pinError, got %q", pe)
	}
	if !strings.Contains(pe, "acct-ghost") {
		t.Fatalf("pinError must name the pin, got %q", pe)
	}
}

// TestAdminStateNoCommandCatalog verifies /api/state keeps commandCatalog null
// when no command client is wired (older/headless setups).
func TestAdminStateNoCommandCatalog(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var state map[string]any
	if err := json.Unmarshal([]byte(body), &state); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if v, ok := state["commandCatalog"]; ok && v != nil {
		t.Fatalf("commandCatalog should be null without a command client, got %v", v)
	}
}

// buildAdminWithUsers wires an admin server with a user registry.
func buildAdminWithUsers(t *testing.T) (*Server, *users.Registry) {
	t.Helper()
	cfg := config.New()
	live := config.NewLiveConfig(cfg)
	reg := accounts.NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	reg.ApplyConfig(cfg)
	userReg := users.NewRegistry()
	userReg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	bus := proxy.NewEventBus()
	srv := New(Options{
		Token:    testToken,
		Registry: reg,
		Router:   rtr,
		Client:   upstream.New(upstreamtest.NewFakeOpenCode(t).URL),
		Users:    userReg,
		Store:    st,
		Bus:      bus,
		Live:     live,
		Version:  "test",
		Save:     func() error { return nil },
	})
	return srv, userReg
}

// TestAdminUsersCRUD covers user creation (token returned once), listing,
// update, regenerate, delete via the REST API.
func TestAdminUsersCRUD(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// Create — token must be returned once.
	resp := authReq(t, http.MethodPost, ts.URL+"/api/users", testToken, map[string]any{
		"name": "Alice",
	})
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status %d: %s", resp.StatusCode, body)
	}
	var created struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if created.ID == "" || created.Token == "" {
		t.Fatalf("create response missing id/token: %s", body)
	}

	// List — the token must NOT be present.
	resp = authReq(t, http.MethodGet, ts.URL+"/api/users", testToken, nil)
	body = bodyOf(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("list status %d", resp.StatusCode)
	}
	if strings.Contains(body, created.Token) {
		t.Fatalf("token leaked in list: %s", body)
	}

	// The user must appear in /api/state too (the app's snapshot refresh
	// would otherwise clobber the optimistic UI update → user "disappears").
	resp = authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	stateBody := bodyOf(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("state status %d", resp.StatusCode)
	}
	if !strings.Contains(stateBody, `"name":"Alice"`) {
		t.Fatalf("created user missing from /api/state: %.400s", stateBody)
	}

	// Update (disable).
	resp = authReq(t, http.MethodPatch, ts.URL+"/api/users/"+created.ID, testToken, map[string]any{
		"enabled": false,
	})
	body = bodyOf(t, resp)
	if resp.StatusCode != 200 || strings.Contains(body, `"enabled":true`) {
		t.Fatalf("disable failed: %d %s", resp.StatusCode, body)
	}

	// Regenerate token.
	resp = authReq(t, http.MethodPost, ts.URL+"/api/users/"+created.ID+"/regenerate-token", testToken, nil)
	body = bodyOf(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("regenerate status %d: %s", resp.StatusCode, body)
	}
	var regen struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal([]byte(body), &regen)
	if regen.Token == "" || regen.Token == created.Token {
		t.Fatalf("regenerate token wrong: %s", body)
	}

	// Delete.
	resp = authReq(t, http.MethodDelete, ts.URL+"/api/users/"+created.ID, testToken, nil)
	body = bodyOf(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("delete status %d: %s", resp.StatusCode, body)
	}
	resp = authReq(t, http.MethodGet, ts.URL+"/api/users/"+created.ID, testToken, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("get after delete status %d", resp.StatusCode)
	}
	_ = bodyOf(t, resp)
}

// TestAdminUsersMonthlyBudget covers the monthlyBudget wire path: create with
// a budget, update it (nil keeps the current value), and presence in the
// /api/users list and /api/state snapshot.
func TestAdminUsersMonthlyBudget(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// Create with a monthly budget.
	resp := authReq(t, http.MethodPost, ts.URL+"/api/users", testToken, map[string]any{
		"name": "Budgeted", "monthlyBudget": 25.0,
	})
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status %d: %s", resp.StatusCode, body)
	}
	var created struct {
		ID            string  `json:"id"`
		MonthlyBudget float64 `json:"monthlyBudget"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if created.MonthlyBudget != 25.0 {
		t.Fatalf("created monthlyBudget = %v, want 25", created.MonthlyBudget)
	}

	// Create without a budget defaults to 0.
	resp = authReq(t, http.MethodPost, ts.URL+"/api/users", testToken, map[string]any{
		"name": "Free",
	})
	body = bodyOf(t, resp)
	var free struct {
		MonthlyBudget float64 `json:"monthlyBudget"`
	}
	_ = json.Unmarshal([]byte(body), &free)
	if free.MonthlyBudget != 0 {
		t.Fatalf("default monthlyBudget = %v, want 0", free.MonthlyBudget)
	}

	// List includes the budget.
	resp = authReq(t, http.MethodGet, ts.URL+"/api/users", testToken, nil)
	body = bodyOf(t, resp)
	var list struct {
		Users []struct {
			ID            string  `json:"id"`
			MonthlyBudget float64 `json:"monthlyBudget"`
		} `json:"users"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	for _, u := range list.Users {
		if u.ID == created.ID && u.MonthlyBudget != 25.0 {
			t.Fatalf("list budget = %v, want 25", u.MonthlyBudget)
		}
	}

	// /api/state snapshot carries it too.
	resp = authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	body = bodyOf(t, resp)
	if !strings.Contains(body, `"id":"`+created.ID+`"`) || !strings.Contains(body, `"monthlyBudget":25`) {
		t.Fatalf("state missing budgeted user: %.800s", body)
	}

	// PATCH updates the budget; absent field keeps the current value.
	resp = authReq(t, http.MethodPatch, ts.URL+"/api/users/"+created.ID, testToken, map[string]any{
		"monthlyBudget": 40.0,
	})
	body = bodyOf(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, `"monthlyBudget":40`) {
		t.Fatalf("patch budget failed: %d %s", resp.StatusCode, body)
	}
	resp = authReq(t, http.MethodPatch, ts.URL+"/api/users/"+created.ID, testToken, map[string]any{
		"enabled": true,
	})
	body = bodyOf(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, `"monthlyBudget":40`) {
		t.Fatalf("patch without budget clobbered it: %d %s", resp.StatusCode, body)
	}
}

// TestAdminStatsOverlaysMonthlyBudget verifies /api/stats per-user rows carry
// the user's monthly budget overlaid from the users registry.
func TestAdminStatsOverlaysMonthlyBudget(t *testing.T) {
	srv, userReg := buildAdminWithUsers(t)
	// Give u1 a budget in the registry.
	u1, _ := userReg.Get("u1")
	if u1.ID == "" {
		u, _, err := userReg.Create("Alice", true, 30.0, 0, 0, nil, nil)
		if err != nil {
			t.Fatalf("create u1: %v", err)
		}
		u1 = u
	}
	// Ensure u1 exists in the registry with the budget.
	if _, err := userReg.Update(u1.ID, nil, nil, float64Ptr(30.0), nil, nil, nil, nil); err != nil {
		t.Fatalf("set budget: %v", err)
	}

	// Seed the log with one request for u1 carrying an estimated cost.
	if err := srv.opts.Store.Log.Append(store.RequestRecord{
		Time: time.Now().Add(-time.Minute), Model: "deepseek-v4-flash", UserID: u1.ID,
		UserName: "Alice", Status: 200, LatencyMS: 10, EstimatedCost: 2.5,
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp := authReq(t, http.MethodGet, ts.URL+"/api/stats?hours=24", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("stats status %d: %s", resp.StatusCode, body)
	}
	var out struct {
		Stats store.Stats `json:"stats"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	us := out.Stats.PerUser[u1.ID]
	if us == nil {
		t.Fatalf("perUser[%s] missing", u1.ID)
	}
	if us.EstimatedCost != 2.5 {
		t.Fatalf("estimatedCost = %v, want 2.5", us.EstimatedCost)
	}
	if us.MonthlyBudget != 30.0 {
		t.Fatalf("monthlyBudget = %v, want 30", us.MonthlyBudget)
	}
}

// TestAdminUsersRateLimits covers the rpm/tpm wire path: create with limits,
// update them (absent field keeps the current value), and presence in the
// /api/users list.
func TestAdminUsersRateLimits(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// Create with rate limits.
	resp := authReq(t, http.MethodPost, ts.URL+"/api/users", testToken, map[string]any{
		"name": "Limited", "rpm": 10, "tpm": 10000,
	})
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status %d: %s", resp.StatusCode, body)
	}
	var created struct {
		ID  string `json:"id"`
		RPM int    `json:"rpm"`
		TPM int    `json:"tpm"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if created.RPM != 10 || created.TPM != 10000 {
		t.Fatalf("created rpm/tpm = %d/%d, want 10/10000", created.RPM, created.TPM)
	}

	// Create without limits defaults to 0.
	resp = authReq(t, http.MethodPost, ts.URL+"/api/users", testToken, map[string]any{
		"name": "Free",
	})
	body = bodyOf(t, resp)
	var free struct {
		RPM int `json:"rpm"`
		TPM int `json:"tpm"`
	}
	_ = json.Unmarshal([]byte(body), &free)
	if free.RPM != 0 || free.TPM != 0 {
		t.Fatalf("default rpm/tpm = %d/%d, want 0/0", free.RPM, free.TPM)
	}

	// List includes the limits.
	resp = authReq(t, http.MethodGet, ts.URL+"/api/users", testToken, nil)
	body = bodyOf(t, resp)
	if !strings.Contains(body, `"rpm":10`) || !strings.Contains(body, `"tpm":10000`) {
		t.Fatalf("list missing limits: %.800s", body)
	}

	// PATCH updates the limits.
	resp = authReq(t, http.MethodPatch, ts.URL+"/api/users/"+created.ID, testToken, map[string]any{
		"rpm": 20, "tpm": 20000,
	})
	body = bodyOf(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, `"rpm":20`) || !strings.Contains(body, `"tpm":20000`) {
		t.Fatalf("patch limits failed: %d %s", resp.StatusCode, body)
	}

	// Absent fields keep the current values.
	resp = authReq(t, http.MethodPatch, ts.URL+"/api/users/"+created.ID, testToken, map[string]any{
		"enabled": true,
	})
	body = bodyOf(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, `"rpm":20`) || !strings.Contains(body, `"tpm":20000`) {
		t.Fatalf("patch without limits clobbered them: %d %s", resp.StatusCode, body)
	}
}

func float64Ptr(f float64) *float64 { return &f }

// TestAdminUsersModelAccess covers the allowedModels/deniedModels wire path:
// create with lists, update them (absent fields keep the current value), and
// presence in the /api/users list and /api/state snapshot.
func TestAdminUsersModelAccess(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// Create with model lists.
	resp := authReq(t, http.MethodPost, ts.URL+"/api/users", testToken, map[string]any{
		"name": "Restricted", "allowedModels": []string{"deepseek-v4-flash"},
		"deniedModels": []string{"gpt-5.6-luna"},
	})
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status %d: %s", resp.StatusCode, body)
	}
	var created struct {
		ID            string   `json:"id"`
		AllowedModels []string `json:"allowedModels"`
		DeniedModels  []string `json:"deniedModels"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if created.ID == "" {
		t.Fatalf("create missing id: %s", body)
	}
	if len(created.AllowedModels) != 1 || created.AllowedModels[0] != "deepseek-v4-flash" {
		t.Fatalf("created allowedModels = %v", created.AllowedModels)
	}
	if len(created.DeniedModels) != 1 || created.DeniedModels[0] != "gpt-5.6-luna" {
		t.Fatalf("created deniedModels = %v", created.DeniedModels)
	}

	// Create without lists defaults to empty (all allowed).
	resp = authReq(t, http.MethodPost, ts.URL+"/api/users", testToken, map[string]any{
		"name": "Free",
	})
	body = bodyOf(t, resp)
	var free struct {
		AllowedModels []string `json:"allowedModels"`
		DeniedModels  []string `json:"deniedModels"`
	}
	_ = json.Unmarshal([]byte(body), &free)
	if len(free.AllowedModels) != 0 || len(free.DeniedModels) != 0 {
		t.Fatalf("default lists = %+v / %+v", free.AllowedModels, free.DeniedModels)
	}

	// List includes the lists.
	resp = authReq(t, http.MethodGet, ts.URL+"/api/users", testToken, nil)
	body = bodyOf(t, resp)
	if !strings.Contains(body, `"allowedModels":["deepseek-v4-flash"]`) || !strings.Contains(body, `"deniedModels":["gpt-5.6-luna"]`) {
		t.Fatalf("list missing model lists: %.800s", body)
	}

	// /api/state snapshot carries them too.
	resp = authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	body = bodyOf(t, resp)
	if !strings.Contains(body, `"id":"`+created.ID+`"`) || !strings.Contains(body, `"allowedModels":["deepseek-v4-flash"]`) {
		t.Fatalf("state missing restricted user: %.800s", body)
	}

	// PATCH replaces the lists.
	resp = authReq(t, http.MethodPatch, ts.URL+"/api/users/"+created.ID, testToken, map[string]any{
		"allowedModels": []string{"kimi-k3"},
		"deniedModels":  []string{},
	})
	body = bodyOf(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, `"allowedModels":["kimi-k3"]`) {
		t.Fatalf("patch lists failed: %d %s", resp.StatusCode, body)
	}
	var patched struct {
		AllowedModels []string `json:"allowedModels"`
		DeniedModels  []string `json:"deniedModels"`
	}
	_ = json.Unmarshal([]byte(body), &patched)
	if len(patched.DeniedModels) != 0 {
		t.Fatalf("patch deniedModels = %v, want empty", patched.DeniedModels)
	}

	// Absent fields keep the current values.
	resp = authReq(t, http.MethodPatch, ts.URL+"/api/users/"+created.ID, testToken, map[string]any{
		"enabled": true,
	})
	body = bodyOf(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, `"allowedModels":["kimi-k3"]`) {
		t.Fatalf("patch without lists clobbered them: %d %s", resp.StatusCode, body)
	}

	// Clearing a list via an explicit empty array works.
	resp = authReq(t, http.MethodPatch, ts.URL+"/api/users/"+created.ID, testToken, map[string]any{
		"allowedModels": []string{},
	})
	body = bodyOf(t, resp)
	var cleared struct {
		AllowedModels []string `json:"allowedModels"`
	}
	_ = json.Unmarshal([]byte(body), &cleared)
	if len(cleared.AllowedModels) != 0 {
		t.Fatalf("cleared allowedModels = %v, want empty", cleared.AllowedModels)
	}
}

// TestAdminStats verifies /api/stats aggregates the request log content-free.
func TestAdminStats(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	// Seed the request log directly.
	recs := []store.RequestRecord{
		{Time: time.Now().Add(-time.Minute), Model: "deepseek-v4-flash", UserID: "u1", UserName: "Alice",
			Status: 200, LatencyMS: 100, Tokens: store.Tokens{Input: 100, Output: 50}},
		{Time: time.Now().Add(-30 * time.Second), Model: "deepseek-v4-flash", UserID: "u1", UserName: "Alice",
			Status: 200, LatencyMS: 200, Tokens: store.Tokens{Input: 200, Output: 100}},
		{Time: time.Now().Add(-10 * time.Second), Model: "glm-5.2", UserID: "u2", UserName: "Bob",
			Status: 429, LatencyMS: 50, Tokens: store.Tokens{Input: 50, Output: 25}},
	}
	for _, rec := range recs {
		if err := srv.opts.Store.Log.Append(rec); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp := authReq(t, http.MethodGet, ts.URL+"/api/stats?hours=24", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("stats status %d: %s", resp.StatusCode, body)
	}
	var out struct {
		Stats store.Stats `json:"stats"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Stats.TotalRequests != 3 {
		t.Fatalf("total requests = %d", out.Stats.TotalRequests)
	}
	if out.Stats.PerUser["u1"] == nil || out.Stats.PerUser["u1"].Requests != 2 {
		t.Fatalf("perUser u1 = %+v", out.Stats.PerUser["u1"])
	}
	if out.Stats.PerModel["deepseek-v4-flash"] == nil {
		t.Fatalf("perModel flash missing")
	}
	if out.Stats.PerUserModel["u1"] == nil || out.Stats.PerUserModel["u1"]["deepseek-v4-flash\x00"] == nil {
		t.Fatalf("perUserModel u1 flash missing")
	}
	// No content in the response (no prompt bodies).
	if strings.Contains(body, "content") && !strings.Contains(body, "content-free") {
		// 'content' can appear in model ids? None of ours contain it. Be safe:
		if strings.Contains(body, `"content"`) {
			t.Fatalf("stats leaked content field: %s", body)
		}
	}
}

// TestAdminStatsTimeseries verifies /api/stats/timeseries returns per-user
// token buckets filtered by model.
func TestAdminStatsTimeseries(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	recs := []store.RequestRecord{
		{Time: time.Now().Add(-10 * time.Minute), Model: "deepseek-v4-flash", UserID: "u1", UserName: "Alice",
			Provider: "opencode", Status: 200, Tokens: store.Tokens{Input: 100, Output: 20, Cached: 500}},
		{Time: time.Now().Add(-5 * time.Minute), Model: "glm-5.2", UserID: "u1", UserName: "Alice",
			Provider: "commandcode", Status: 200, Tokens: store.Tokens{Input: 50, Output: 10}},
		{Time: time.Now().Add(-time.Minute), Model: "deepseek-v4-flash", UserID: "u2", UserName: "Bob",
			Provider: "opencode", Status: 200, Tokens: store.Tokens{Input: 5, Output: 5}},
	}
	for _, rec := range recs {
		if err := srv.opts.Store.Log.Append(rec); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// u1, all models.
	resp := authReq(t, http.MethodGet, ts.URL+"/api/stats/timeseries?userId=u1&hours=24&bucket=5m", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	var out struct {
		TS store.UserTimeSeries `json:"timeseries"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.TS.UserName != "Alice" {
		t.Fatalf("userName = %q", out.TS.UserName)
	}
	if len(out.TS.Models) != 2 {
		t.Fatalf("models = %v", out.TS.Models)
	}
	var allIn int
	for _, b := range out.TS.Buckets {
		allIn += b.Input
	}
	if len(out.TS.Buckets) < 1 || allIn != 150 {
		t.Fatalf("buckets = %+v (input total %d)", out.TS.Buckets, allIn)
	}

	// Filter by model: only deepseek for u1 (input 100).
	resp = authReq(t, http.MethodGet, ts.URL+"/api/stats/timeseries?userId=u1&model=deepseek-v4-flash&hours=24&bucket=5m", testToken, nil)
	body = bodyOf(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("filtered status %d", resp.StatusCode)
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("unmarshal filtered: %v", err)
	}
	var inTotal int
	for _, b := range out.TS.Buckets {
		inTotal += b.Input
	}
	if inTotal != 100 {
		t.Fatalf("filtered input = %d, want 100", inTotal)
	}
}

// TestAdminExportConfig verifies GET /api/export/config: keys are omitted by
// default, included with ?keys=1, and user token hashes are never exported.
func TestAdminExportConfig(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	live := srv.opts.Live
	// Seed an account into the live config (buildAdminWithUsers starts empty).
	if _, err := live.Update(func(c *config.Config) error {
		c.Accounts = []config.Account{{ID: "a1", Name: "Work", Key: "sk-abc12345", Enabled: true}}
		return nil
	}); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	// Seed a user with a token hash (registry + live config, mirroring what
	// the daemon's saveConfig wiring does at runtime).
	if _, _, err := srv.opts.Users.Create("Alice", true, 30.0, 10, 10000, nil, nil); err != nil {
		t.Fatalf("create user: %v", err)
	}
	if _, err := live.Update(func(c *config.Config) error {
		c.Users = srv.opts.Users.ConfigUsers()
		return nil
	}); err != nil {
		t.Fatalf("sync users: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// Default export: keys omitted.
	resp := authReq(t, http.MethodGet, ts.URL+"/api/export/config", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export status = %d: %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("content-type = %q", ct)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "goproxy-config.json") {
		t.Fatalf("content-disposition = %q", cd)
	}
	if strings.Contains(body, "sk-abc12345") {
		t.Fatalf("export leaked account key without ?keys=1: %s", body)
	}
	if strings.Contains(body, "tokenHash") {
		t.Fatalf("export leaked user tokenHash: %s", body)
	}
	var view exportConfigView
	if err := json.Unmarshal([]byte(body), &view); err != nil {
		t.Fatalf("unmarshal export: %v", err)
	}
	if len(view.Accounts) != 1 || view.Accounts[0].ID != "a1" || view.Accounts[0].Key != "" {
		t.Fatalf("export accounts = %+v", view.Accounts)
	}
	if len(view.Users) != 1 || view.Users[0].Name != "Alice" {
		t.Fatalf("export users = %+v", view.Users)
	}
	if view.Users[0].MonthlyBudget != 30.0 || view.Users[0].RPM != 10 || view.Users[0].TPM != 10000 {
		t.Fatalf("export user fields lost: %+v", view.Users[0])
	}
	if len(view.Prices) == 0 {
		t.Fatalf("export prices empty")
	}

	// keys=1 includes the raw key.
	resp2 := authReq(t, http.MethodGet, ts.URL+"/api/export/config?keys=1", testToken, nil)
	body2 := bodyOf(t, resp2)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("export keys status = %d", resp2.StatusCode)
	}
	if !strings.Contains(body2, "sk-abc12345") {
		t.Fatalf("export with ?keys=1 must include the key: %s", body2)
	}
	if strings.Contains(body2, "tokenHash") {
		t.Fatalf("export keys=1 still leaked user tokenHash: %s", body2)
	}

	// The live config is unchanged by exports.
	if got := live.Get().Accounts[0].Key; got != "sk-abc12345" {
		t.Fatalf("live key changed by export: %q", got)
	}
}

// TestAdminImportConfig verifies POST /api/import/config: a valid config
// replaces the live config (accounts appear in /api/state), invalid configs are
// rejected with 400, and accounts with empty keys are rejected.
func TestAdminImportConfig(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	live := srv.opts.Live
	if _, err := live.Update(func(c *config.Config) error {
		c.Accounts = []config.Account{{ID: "a1", Name: "Work", Key: "sk-abc12345", Enabled: true}}
		return nil
	}); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// Round-trip: export with keys, tweak the name, import back.
	resp := authReq(t, http.MethodGet, ts.URL+"/api/export/config?keys=1", testToken, nil)
	exportBody := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export status = %d: %s", resp.StatusCode, exportBody)
	}
	var incoming config.Config
	if err := json.Unmarshal([]byte(exportBody), &incoming); err != nil {
		t.Fatalf("unmarshal export: %v", err)
	}
	incoming.Accounts[0].Name = "Imported"
	incoming.Accounts = append(incoming.Accounts, config.Account{ID: "b2", Name: "Second", Key: "sk-second-123", Enabled: true})
	incoming.Routing = []config.RoutingRule{{Model: "kimi-k3", Chain: []string{"b2", "a1"}}}

	resp2 := authReq(t, http.MethodPost, ts.URL+"/api/import/config", testToken, incoming)
	body2 := bodyOf(t, resp2)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("import status = %d: %s", resp2.StatusCode, body2)
	}
	if !strings.Contains(body2, `"ok":true`) {
		t.Fatalf("import must return ok=true: %s", body2)
	}

	// The live config reflects the import.
	cfg := live.Get()
	if len(cfg.Accounts) != 2 || cfg.Accounts[0].Name != "Imported" {
		t.Fatalf("live accounts after import = %+v", cfg.Accounts)
	}
	if cfg.Routing[0].Model != "kimi-k3" || cfg.Routing[0].Chain[0] != "b2" {
		t.Fatalf("live routing after import = %+v", cfg.Routing)
	}

	// The registry + router reflect the import (accounts appear in /api/state).
	resp3 := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	stateBody := bodyOf(t, resp3)
	if !strings.Contains(stateBody, `"name":"Imported"`) || !strings.Contains(stateBody, `"name":"Second"`) {
		t.Fatalf("imported accounts missing from state: %.600s", stateBody)
	}
	rs := srv.opts.Router.Snapshot()
	if len(rs.Rules) != 1 || rs.Rules[0].Chain[0] != "b2" {
		t.Fatalf("router not rebuilt after import: %+v", rs.Rules)
	}

	// Invalid config (empty account name) → 400.
	bad := config.Config{
		Version:  1,
		Accounts: []config.Account{{ID: "x1", Name: "", Key: "sk-x", Enabled: true}},
		Settings: config.DefaultSettings(),
	}
	resp4 := authReq(t, http.MethodPost, ts.URL+"/api/import/config", testToken, bad)
	body4 := bodyOf(t, resp4)
	if resp4.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid import status = %d, want 400: %s", resp4.StatusCode, body4)
	}

	// Empty-key account → 400.
	noKey := config.Config{
		Version:  1,
		Accounts: []config.Account{{ID: "x1", Name: "NoKey", Key: "", Enabled: true}},
		Settings: config.DefaultSettings(),
	}
	resp5 := authReq(t, http.MethodPost, ts.URL+"/api/import/config", testToken, noKey)
	body5 := bodyOf(t, resp5)
	if resp5.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty-key import status = %d, want 400: %s", resp5.StatusCode, body5)
	}
	if !strings.Contains(body5, "empty key") {
		t.Fatalf("empty-key rejection message missing: %s", body5)
	}

	// Malformed JSON body → 400.
	resp6 := authReq(t, http.MethodPost, ts.URL+"/api/import/config", testToken, "not-json")
	body6 := bodyOf(t, resp6)
	if resp6.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed import status = %d, want 400: %s", resp6.StatusCode, body6)
	}
}

// TestAdminImportConfigPreservesState verifies a failed import (invalid config)
// does not mutate the live config.
func TestAdminImportConfigPreservesState(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	live := srv.opts.Live
	if _, err := live.Update(func(c *config.Config) error {
		c.Accounts = []config.Account{{ID: "a1", Name: "Work", Key: "sk-abc12345", Enabled: true}}
		return nil
	}); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	before := live.Get().Accounts[0].Name
	bad := config.Config{
		Version:  1,
		Accounts: []config.Account{{ID: "x1", Name: "", Key: "sk-x", Enabled: true}}, // empty name → invalid
		Routing:  []config.RoutingRule{{Model: "kimi-k3", Chain: []string{"x1"}}},
		Settings: config.DefaultSettings(),
	}
	resp := authReq(t, http.MethodPost, ts.URL+"/api/import/config", testToken, bad)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid import status = %d, want 400", resp.StatusCode)
	}
	if got := live.Get().Accounts[0].Name; got != before {
		t.Fatalf("failed import mutated live config: %q → %q", before, got)
	}
}

// TestAdminExportRequests verifies GET /api/export/requests returns the seeded
// log as JSONL with a download attachment header.
func TestAdminExportRequests(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	recs := []store.RequestRecord{
		{Time: time.Now().Add(-2 * time.Minute), Model: "kimi-k3", AccountID: "a1", Provider: "opencode", Status: 200, LatencyMS: 12, Tokens: store.Tokens{Input: 10, Output: 5}},
		{Time: time.Now().Add(-time.Minute), Model: "deepseek-v4-flash", AccountID: "a1", Status: 429, LatencyMS: 3, Error: "limited"},
	}
	for _, rec := range recs {
		if err := srv.opts.Store.Log.Append(rec); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp := authReq(t, http.MethodGet, ts.URL+"/api/export/requests", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export status = %d: %s", resp.StatusCode, body)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "goproxy-requests.jsonl") {
		t.Fatalf("content-disposition = %q", cd)
	}
	// JSONL: two lines, newest first (the 429 record is newer).
	lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("export lines = %d, want 2: %s", len(lines), body)
	}
	var first, second store.RequestRecord
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("line 1 not JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("line 2 not JSON: %v", err)
	}
	if first.Status != 429 || second.Status != 200 {
		t.Fatalf("export order wrong: first=%+v second=%+v", first, second)
	}
	if !strings.Contains(body, `"model":"deepseek-v4-flash"`) {
		t.Fatalf("export missing record payload: %s", body)
	}

	// ?n=1 caps the export to the newest record.
	resp2 := authReq(t, http.MethodGet, ts.URL+"/api/export/requests?n=1", testToken, nil)
	body2 := bodyOf(t, resp2)
	lines2 := strings.Split(strings.TrimRight(body2, "\n"), "\n")
	if len(lines2) != 1 {
		t.Fatalf("n=1 export lines = %d, want 1", len(lines2))
	}
}

// TestAdminExportStats verifies GET /api/export/stats.json returns the full
// content-free stats snapshot.
func TestAdminExportStats(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	if err := srv.opts.Store.Log.Append(store.RequestRecord{
		Time: time.Now().Add(-time.Minute), Model: "deepseek-v4-flash", UserID: "u1", UserName: "Alice",
		Status: 200, LatencyMS: 100, Tokens: store.Tokens{Input: 100, Output: 50},
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp := authReq(t, http.MethodGet, ts.URL+"/api/export/stats.json", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stats export status = %d: %s", resp.StatusCode, body)
	}
	var out struct {
		Stats store.Stats `json:"stats"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Stats.TotalRequests != 1 || out.Stats.TotalTokens != 150 {
		t.Fatalf("stats export = %+v", out.Stats)
	}
}

// TestAdminMetrics verifies GET /api/metrics: it is auth-gated, serves the
// Prometheus text exposition format, and reflects the seeded request log plus
// the account registry.
func TestAdminMetrics(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	recs := []store.RequestRecord{
		{Time: time.Now().Add(-time.Minute), Model: "kimi-k3", Provider: "opencode", UserID: "u1",
			Status: 200, LatencyMS: 12, Tokens: store.Tokens{Input: 10, Output: 5}, EstimatedCost: 0.001,
			CacheHit: true},
		{Time: time.Now().Add(-30 * time.Second), Model: "deepseek-v4-flash", Provider: "opencode", UserID: "u2",
			Status: 429, LatencyMS: 300, Tokens: store.Tokens{Input: 7, Output: 3}, ReplayID: "req-1"},
	}
	for _, rec := range recs {
		if err := srv.opts.Store.Log.Append(rec); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// No auth → 401.
	resp := authReq(t, http.MethodGet, ts.URL+"/api/metrics", "wrong", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("metrics without token status = %d, want 401", resp.StatusCode)
	}

	// Correct token → 200 with the Prometheus content type.
	resp = authReq(t, http.MethodGet, ts.URL+"/api/metrics", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics status = %d: %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/plain") {
		t.Fatalf("metrics content-type = %q", ct)
	}

	// Key lines.
	for _, want := range []string{
		"# TYPE goproxy_requests_total counter",
		"# TYPE goproxy_latency_ms histogram",
		`goproxy_requests_total{model="kimi-k3",provider="opencode",status_class="2xx"} 1`,
		`goproxy_requests_total{model="deepseek-v4-flash",provider="opencode",status_class="4xx"} 1`,
		`goproxy_requests_total{user="u1"} 1`,
		`goproxy_requests_total{user="u2"} 1`,
		"goproxy_tokens_input_total 17",
		"goproxy_tokens_output_total 8",
		"goproxy_errors_total 1",
		"goproxy_cache_hits_total 1",
		"goproxy_replays_total 1",
		"goproxy_latency_ms_sum 312",
		"goproxy_latency_ms_count 2",
		"goproxy_up 1",
		"goproxy_active_accounts 1",
		`goproxy_account_state{account="Work",state="unknown"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics body missing %q:\n%s", want, body)
		}
	}

	// The state snapshot exposes the metrics path without leaking the token.
	resp = authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	stateBody := bodyOf(t, resp)
	var state map[string]any
	if err := json.Unmarshal([]byte(stateBody), &state); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if state["metricsPath"] != "/api/metrics" {
		t.Errorf("state metricsPath = %v", state["metricsPath"])
	}
	if strings.Contains(stateBody, "token=") {
		t.Errorf("state leaked a token in a URL: %s", stateBody)
	}
}

// TestAdminMetricsScrapeAuth verifies scrapers authenticate with the
// Authorization header; a ?token= query is not accepted.
func TestAdminMetricsScrapeAuth(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	if resp, err := http.Get(ts.URL + "/api/metrics?token=" + testToken); err != nil {
		t.Fatalf("GET: %v", err)
	} else if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("query-token scrape status = %d, want 401", resp.StatusCode)
	} else {
		resp.Body.Close()
	}

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/metrics", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("scrape status = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "goproxy_up 1") {
		t.Errorf("scrape body missing goproxy_up: %s", body)
	}
}

// TestAdminSettingsRedaction verifies the M4 redaction settings flow through
// /api/state and round-trip via PUT /api/settings (enabled, patterns,
// replacement), and that an invalid pattern is rejected.
func TestAdminSettingsRedaction(t *testing.T) {
	srv, _, _, _, _, live := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// Defaults in /api/state: off, empty patterns, default replacement.
	state := srv.buildState(false)
	st := state["settings"].(map[string]any)
	if st["redactEnabled"] != false {
		t.Fatalf("default redactEnabled = %v, want false", st["redactEnabled"])
	}
	if st["redactReplacement"] != "[REDACTED]" {
		t.Fatalf("default redactReplacement = %v", st["redactReplacement"])
	}

	// PUT the full redaction config.
	resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{
		"redactEnabled":     true,
		"redactPatterns":    []string{`secret-.*`},
		"redactReplacement": "***",
	})
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT settings status = %d: %s", resp.StatusCode, body)
	}
	cfg := live.Get()
	if !cfg.Settings.RedactEnabled || cfg.Settings.RedactReplacement != "***" ||
		len(cfg.Settings.RedactPatterns) != 1 || cfg.Settings.RedactPatterns[0] != `secret-.*` {
		t.Fatalf("M4 settings not applied: %+v", cfg.Settings)
	}

	// The response body carries the new settings.
	if !strings.Contains(body, `"redactEnabled":true`) || !strings.Contains(body, `"redactReplacement":"***"`) {
		t.Fatalf("PUT response missing redaction fields: %s", body)
	}

	// /api/state reflects the change.
	state = srv.buildState(false)
	st = state["settings"].(map[string]any)
	if st["redactEnabled"] != true || st["redactReplacement"] != "***" {
		t.Fatalf("state redaction = %v", st)
	}
	patternsAny := st["redactPatterns"]
	patterns, ok := patternsAny.([]string)
	if !ok {
		if asAny, ok2 := patternsAny.([]any); ok2 {
			patterns = make([]string, len(asAny))
			for i := range asAny {
				patterns[i] = asAny[i].(string)
			}
			ok = true
		}
	}
	if !ok || len(patterns) != 1 || patterns[0] != "secret-.*" {
		t.Fatalf("state redactPatterns = %v", st["redactPatterns"])
	}

	// Invalid RE2 pattern is rejected by Validate.
	resp2 := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{
		"redactPatterns": []string{`[unclosed`},
	})
	body2 := bodyOf(t, resp2)
	if resp2.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid pattern status = %d, want 400: %s", resp2.StatusCode, body2)
	}
}

// webhookRecorder captures webhook POSTs from the admin integration tests.
type webhookRecorder struct {
	mu      sync.Mutex
	posts   []webhookPost
	handler http.Handler
}

type webhookPost struct {
	headers http.Header
	body    map[string]any
}

func newWebhookRecorder(t *testing.T) *webhookRecorder {
	t.Helper()
	r := &webhookRecorder{}
	r.handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		p := webhookPost{headers: req.Header.Clone()}
		if err := json.NewDecoder(req.Body).Decode(&p.body); err != nil {
			p.body = map[string]any{"_decode_error": err.Error()}
		}
		r.posts = append(r.posts, p)
		w.WriteHeader(http.StatusOK)
	})
	return r
}

func (r *webhookRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.posts)
}

func (r *webhookRecorder) wait(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if r.count() >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("webhook posts = %d, want >= %d", r.count(), n)
}

// TestWebhookFiresOnAllLimited verifies the full M5 integration path: a
// configured webhook receives all.limited events with the correct headers,
// and a settings PUT rebuilds the notifier so the new URL is used.
func TestWebhookFiresOnAllLimited(t *testing.T) {
	rec := newWebhookRecorder(t)
	hookSrv := httptest.NewServer(rec.handler)
	t.Cleanup(hookSrv.Close)

	srv, _, _, _, bus, _ := buildAdmin(t)

	// Configure the webhook via PUT /api/settings (rebuilds the notifier).
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{
		"webhookURL":    hookSrv.URL,
		"webhookSecret": "whsec-123",
	})
	if body := bodyOf(t, resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT settings status = %d: %s", resp.StatusCode, body)
	}

	// all.limited fires a webhook with the right payload + headers.
	bus.Publish(proxy.Event{
		Type:      proxy.EventAllLimited,
		AccountID: "",
		Message:   "all accounts limited: window exhausted",
	})
	rec.wait(t, 1)
	p := rec.posts[0]
	if p.body["event"] != "all.limited" {
		t.Fatalf("event = %v, want all.limited", p.body["event"])
	}
	if p.body["message"] != "all accounts limited: window exhausted" {
		t.Fatalf("message = %v", p.body["message"])
	}
	if p.headers.Get("X-Webhook-Secret") != "whsec-123" {
		t.Fatalf("secret header = %q", p.headers.Get("X-Webhook-Secret"))
	}
	if p.headers.Get("User-Agent") != "goproxy/1.0" {
		t.Fatalf("user-agent = %q", p.headers.Get("User-Agent"))
	}

	// /api/state ships webhookURL + webhookSecretSet (never the secret).
	state := srv.buildState(false)
	st := state["settings"].(map[string]any)
	if st["webhookURL"] != hookSrv.URL {
		t.Fatalf("state webhookURL = %v", st["webhookURL"])
	}
	if st["webhookSecretSet"] != true {
		t.Fatalf("state webhookSecretSet = %v, want true", st["webhookSecretSet"])
	}
	if st["webhookEvents"] == nil {
		t.Fatalf("state webhookEvents missing")
	}
	if _, leaks := st["webhookSecret"]; leaks {
		t.Fatalf("state must never expose webhookSecret")
	}
	// GET /api/settings — secrets (proxyToken/webhookSecret) are redacted and
	// must NOT round-trip; non-secret fields do.
	respS := authReq(t, http.MethodGet, ts.URL+"/api/settings", testToken, nil)
	defer respS.Body.Close()
	var settingsOut config.Settings
	if err := json.NewDecoder(respS.Body).Decode(&settingsOut); err != nil {
		t.Fatalf("decode settings: %v", err)
	}
	if settingsOut.WebhookURL != hookSrv.URL {
		t.Fatalf("settings round-trip webhookURL: %+v", settingsOut)
	}
	if settingsOut.WebhookSecret != "" {
		t.Fatalf("GET /api/settings leaked webhookSecret: %+v", settingsOut)
	}

	// Settings change → notifier rebuilt → new URL used.
	rec2 := newWebhookRecorder(t)
	hookSrv2 := httptest.NewServer(rec2.handler)
	t.Cleanup(hookSrv2.Close)
	resp2 := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{
		"webhookURL":    hookSrv2.URL,
		"webhookSecret": "whsec-456",
	})
	if body := bodyOf(t, resp2); resp2.StatusCode != http.StatusOK {
		t.Fatalf("PUT settings #2 status = %d: %s", resp2.StatusCode, body)
	}
	bus.Publish(proxy.Event{Type: proxy.EventAllLimited, Message: "again"})
	rec2.wait(t, 1)
	if p := rec2.posts[0]; p.headers.Get("X-Webhook-Secret") != "whsec-456" {
		t.Fatalf("new secret header = %q", p.headers.Get("X-Webhook-Secret"))
	}
	// The old URL must not receive the new event (notifier was rebuilt).
	// Barrier: a later event that the live notifier must post. Events are
	// handled in publish order, so once it arrives the stale notifier has had
	// its chance to post to the old URL.
	bus.Publish(proxy.Event{Type: proxy.EventAllLimited, AccountID: "barrier", Message: "after"})
	rec2.wait(t, 2)
	if rec.count() != 1 {
		t.Fatalf("old webhook received %d posts, want 1 (stale notifier must not linger)", rec.count())
	}
}

// TestWebhookNotFiredForIrrelevantEvents verifies filtering: events that are
// not in the configured list never reach the webhook endpoint.
func TestWebhookNotFiredForIrrelevantEvents(t *testing.T) {
	rec := newWebhookRecorder(t)
	hookSrv := httptest.NewServer(rec.handler)
	t.Cleanup(hookSrv.Close)

	srv, _, _, _, bus, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// Configure: only all.limited + account.state.
	resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{
		"webhookURL":    hookSrv.URL,
		"webhookEvents": []string{"all.limited", "account.state"},
	})
	if body := bodyOf(t, resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT settings status = %d: %s", resp.StatusCode, body)
	}

	// Irrelevant events: request.done, route.changed, models.refreshed and
	// account.state with a benign state must NOT fire.
	bus.Publish(proxy.Event{Type: proxy.EventRequestDone})
	bus.Publish(proxy.Event{Type: proxy.EventRouteChanged})
	bus.Publish(proxy.Event{Type: proxy.EventModelsRefreshed})
	bus.Publish(proxy.Event{Type: proxy.EventAccountState, AccountID: "a1", State: "ok"})
	bus.Publish(proxy.Event{Type: proxy.EventAccountState, AccountID: "a1", State: "near-limit"})

	// A rate-limited transition DOES fire. It is the barrier for the irrelevant
	// events above: they were published first, so if any had fired, it would
	// be posted before this one and posts[0] would not be rate-limited.
	bus.Publish(proxy.Event{Type: proxy.EventAccountState, AccountID: "a1", State: "rate-limited"})
	rec.wait(t, 1)
	if got := rec.count(); got != 1 {
		t.Fatalf("webhooks fired = %d, want exactly 1 (only the rate-limited transition)", got)
	}
	if p := rec.posts[0]; p.body["state"] != "rate-limited" {
		t.Fatalf("state = %v, want rate-limited", p.body["state"])
	}
}

// TestWebhookStateShipsSecretSet verifies /api/state's webhook fields are
// correct before any settings PUT (defaults) and after one.
func TestWebhookStateShipsSecretSet(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	state := srv.buildState(false)
	st := state["settings"].(map[string]any)
	// Defaults: no URL, no secret, empty events.
	if st["webhookURL"] != "" {
		t.Fatalf("default webhookURL = %v", st["webhookURL"])
	}
	if st["webhookSecretSet"] != false {
		t.Fatalf("default webhookSecretSet = %v", st["webhookSecretSet"])
	}
	if _, leaks := st["webhookSecret"]; leaks {
		t.Fatalf("default state must not expose webhookSecret")
	}
	events, _ := st["webhookEvents"].([]string)
	if len(events) != 0 {
		t.Fatalf("default webhookEvents = %v, want empty", events)
	}
}

// TestAdminToolResultAgingStateAndPurge covers the aging observability
// surface: /api/state ships a toolResultAging block, the purge action is
// report-first without ?yes=1 and deletes only .result files with it, and
// 400s when retention isn't wired.
func TestAdminToolResultAgingStateAndPurge(t *testing.T) {
	// Retention store with one retained original.
	retDir := t.TempDir()
	st := aging.NewState(retDir, 7)
	if !st.MaybeRetain(strings.Repeat("x", 100)) {
		t.Fatalf("retain refused")
	}
	if !st.MaybeRetain("different content " + strings.Repeat("y", 100)) {
		t.Fatalf("retain 2 refused")
	}
	// Duplicate → dedup, still 2 files.
	st.MaybeRetain(strings.Repeat("x", 100))

	cfg := config.New()
	cfg.Settings.ToolResultAging = &config.ToolResultAgingSettings{
		Enabled: true, MinBytes: 32768, Frontier: 4, RetentionTTLDays: 7,
	}
	live := config.NewLiveConfig(cfg)
	reg := accounts.NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	store2, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	defer store2.Close()

	srv := New(Options{
		Token: testToken, Registry: reg, Router: rtr,
		Client: upstream.New(upstreamtest.NewFakeOpenCode(t).URL), Store: store2,
		Live: live, Aging: st, Version: "test",
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// /api/state ships the block.
	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	defer resp.Body.Close()
	var state map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		t.Fatalf("decode: %v", err)
	}
	ta, ok := state["toolResultAging"].(map[string]any)
	if !ok {
		t.Fatalf("toolResultAging missing: %v", state["toolResultAging"])
	}
	if ta["enabled"] != true || ta["retentionTtlDays"] != float64(7) {
		t.Fatalf("toolResultAging = %v", ta)
	}
	if ta["retentionFiles"] != float64(2) {
		t.Fatalf("retentionFiles = %v, want 2", ta["retentionFiles"])
	}

	// Dry-run purge: counts, deletes nothing.
	resp = authReq(t, http.MethodPost, ts.URL+"/api/actions/aging/purge", testToken, nil)
	defer resp.Body.Close()
	var dry struct {
		OK     bool `json:"ok"`
		DryRun bool `json:"dryRun"`
		Purged int  `json:"purged"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&dry); err != nil {
		t.Fatalf("decode dry: %v", err)
	}
	if !dry.OK || !dry.DryRun || dry.Purged != 2 {
		t.Fatalf("dry-run = %+v", dry)
	}
	if n, _ := st.Stats(); n != 2 {
		t.Fatalf("files after dry-run = %d, want 2", n)
	}

	// Real purge: deletes the .result files.
	resp = authReq(t, http.MethodPost, ts.URL+"/api/actions/aging/purge?yes=1", testToken, nil)
	defer resp.Body.Close()
	var purged struct {
		OK     bool `json:"ok"`
		DryRun bool `json:"dryRun"`
		Purged int  `json:"purged"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&purged); err != nil {
		t.Fatalf("decode purge: %v", err)
	}
	if !purged.OK || purged.DryRun || purged.Purged != 2 {
		t.Fatalf("purge = %+v", purged)
	}
	if n, _ := st.Stats(); n != 0 {
		t.Fatalf("files after purge = %d, want 0", n)
	}
}

// TestAdminToolResultAgingPurgeDisabled: no Aging state → 400.
func TestAdminToolResultAgingPurgeDisabled(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp := authReq(t, http.MethodPost, ts.URL+"/api/actions/aging/purge", testToken, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

// --- Provider groups (admin API) ---

func TestAdminGroupsCRUD(t *testing.T) {
	srv, _, rtr, _, _, live := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Create.
	resp := authReq(t, http.MethodPost, ts.URL+"/api/groups", testToken, map[string]any{
		"name": "Pool", "accounts": []string{"a1"}, "models": []string{"deepseek-v4-flash"}, "enabled": true,
	})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST group status = %d: %s", resp.StatusCode, body)
	}
	var created config.ProviderGroup
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("unmarshal group: %v", err)
	}
	if created.ID == "" || created.Name != "Pool" || len(created.Accounts) != 1 {
		t.Fatalf("created group mismatch: %+v", created)
	}
	// Router snapshot picked it up live.
	if rtr.GroupCount() != 1 {
		t.Fatalf("router group count = %d, want 1", rtr.GroupCount())
	}
	// Routing through the group resolves to the member account.
	if cands := rtr.Candidates("deepseek-v4-flash"); len(cands) != 1 || cands[0] != "a1" {
		t.Fatalf("group candidates = %v, want [a1]", cands)
	}
	// /api/state exposes the group.
	resp = authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	stateBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(stateBody), `"name":"Pool"`) || !strings.Contains(string(stateBody), `"groups"`) {
		t.Fatalf("state missing groups block: %.300s", stateBody)
	}

	// Update: rename + change members.
	resp = authReq(t, http.MethodPut, ts.URL+"/api/groups", testToken, map[string]any{
		"id": created.ID, "name": "Renamed", "accounts": []string{"a1"}, "models": nil, "enabled": false,
	})
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT group status = %d: %s", resp.StatusCode, body)
	}
	g, ok := live.Get().GroupByID(created.ID)
	if !ok || g.Name != "Renamed" || g.Enabled {
		t.Fatalf("group not updated: %+v", g)
	}
	// Disabled group is skipped in routing.
	if cands := rtr.Candidates("deepseek-v4-flash"); len(cands) != 0 {
		t.Fatalf("disabled group candidates = %v, want empty", cands)
	}

	// Pause the group, then PUT again WITHOUT the paused field (legacy UI
	// payloads): the pause must survive the edit instead of silently
	// un-pausing. An explicit paused:false must still clear it.
	resp = authReq(t, http.MethodPost, ts.URL+"/api/groups", testToken, map[string]any{
		"name": "Paused", "accounts": []string{"a1"}, "enabled": true,
	})
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST paused-group status = %d: %s", resp.StatusCode, body)
	}
	var pg config.ProviderGroup
	if err := json.Unmarshal(body, &pg); err != nil {
		t.Fatalf("unmarshal paused group: %v", err)
	}
	resp = authReq(t, http.MethodPut, ts.URL+"/api/groups", testToken, map[string]any{
		"id": pg.ID, "name": "Paused", "accounts": []string{"a1"}, "enabled": true, "paused": true,
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT paused=true status = %d", resp.StatusCode)
	}
	if g, ok := live.Get().GroupByID(pg.ID); !ok || !g.Paused {
		t.Fatalf("group not paused: %+v", g)
	}
	resp = authReq(t, http.MethodPut, ts.URL+"/api/groups", testToken, map[string]any{
		"id": pg.ID, "name": "Paused-renamed", "accounts": []string{"a1"}, "enabled": true,
	})
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT without paused status = %d: %s", resp.StatusCode, body)
	}
	if g, ok := live.Get().GroupByID(pg.ID); !ok || !g.Paused || g.Name != "Paused-renamed" {
		t.Fatalf("paused not preserved on edit: %+v", g)
	}
	resp = authReq(t, http.MethodPut, ts.URL+"/api/groups", testToken, map[string]any{
		"id": pg.ID, "name": "Paused-renamed", "accounts": []string{"a1"}, "enabled": true, "paused": false,
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT paused=false status = %d", resp.StatusCode)
	}
	if g, ok := live.Get().GroupByID(pg.ID); !ok || g.Paused {
		t.Fatalf("explicit paused=false did not clear pause: %+v", g)
	}
	resp = authReq(t, http.MethodDelete, ts.URL+"/api/groups/"+pg.ID, testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE paused group status = %d", resp.StatusCode)
	}

	// GET /api/groups/{id}.
	resp = authReq(t, http.MethodGet, ts.URL+"/api/groups/"+created.ID, testToken, nil)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET group status = %d", resp.StatusCode)
	}

	// Delete.
	resp = authReq(t, http.MethodDelete, ts.URL+"/api/groups/"+created.ID, testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE group status = %d", resp.StatusCode)
	}
	if rtr.GroupCount() != 0 {
		t.Fatalf("router group count after delete = %d, want 0", rtr.GroupCount())
	}
	// 404 for missing.
	resp = authReq(t, http.MethodGet, ts.URL+"/api/groups/nope", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing group status = %d", resp.StatusCode)
	}
}

func TestAdminGroupsValidation(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Unknown member account rejected.
	resp := authReq(t, http.MethodPost, ts.URL+"/api/groups", testToken, map[string]any{
		"name": "Bad", "accounts": []string{"ghost"}, "enabled": true,
	})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST bad group status = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "unknown account") {
		t.Fatalf("expected unknown-account error, got: %s", body)
	}

	// Duplicate name rejected.
	resp = authReq(t, http.MethodPost, ts.URL+"/api/groups", testToken, map[string]any{
		"name": "Dup", "accounts": []string{"a1"}, "enabled": true,
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("first group: %d", resp.StatusCode)
	}
	resp = authReq(t, http.MethodPost, ts.URL+"/api/groups", testToken, map[string]any{
		"name": "Dup", "accounts": []string{"a1"}, "enabled": true,
	})
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "already in use") {
		t.Fatalf("duplicate name status = %d: %s", resp.StatusCode, body)
	}
}

// TestAccountViewControlKeySource: the account view reports the control-key
// source without ever exposing the key.
func TestAccountViewControlKeySource(t *testing.T) {
	srv, reg, _, _, _, live := buildAdmin(t)
	acct := reg.AddKnown("od1", "sk-amr-runtime", true, config.ProviderOpenDesign)
	entry := "vela_ctrl_entry_secret"
	if _, err := reg.Update(acct.ID, accounts.UpdatePatch{ControlKey: &entry}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got, _ := reg.Get(acct.ID)
	v := srv.accountView(got, false)
	if !v.ControlKeySet || v.ControlKeySource != "entry" {
		t.Fatalf("view = %+v, want control key from entry", v)
	}
	if v.ControlKeyMasked == entry || v.ControlKeyMasked == "" {
		t.Fatalf("masked = %q, want a mask, not the raw key", v.ControlKeyMasked)
	}

	// Clear the entry; the operator fallback becomes the source.
	empty := ""
	if _, err := reg.Update(acct.ID, accounts.UpdatePatch{ControlKey: &empty}); err != nil {
		t.Fatalf("Update clear: %v", err)
	}
	if _, err := live.Update(func(c *config.Config) error {
		c.OpenDesignControlKey = "vela_ctrl_env_secret"
		return nil
	}); err != nil {
		t.Fatalf("live update: %v", err)
	}
	got, _ = reg.Get(acct.ID)
	v = srv.accountView(got, false)
	if !v.ControlKeySet || v.ControlKeySource != "env" {
		t.Fatalf("view = %+v, want control key from env", v)
	}

	// No key anywhere → not set, no source.
	if _, err := live.Update(func(c *config.Config) error {
		c.OpenDesignControlKey = ""
		return nil
	}); err != nil {
		t.Fatalf("live update: %v", err)
	}
	got, _ = reg.Get(acct.ID)
	v = srv.accountView(got, false)
	if v.ControlKeySet || v.ControlKeySource != "" {
		t.Fatalf("view = %+v, want no control key", v)
	}
}
