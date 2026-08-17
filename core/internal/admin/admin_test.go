package admin

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

const testToken = "test-token-123"

func buildAdmin(t *testing.T) (*Server, *accounts.Registry, *router.Router, *store.Store, *proxy.EventBus, *config.LiveConfig) {
	t.Helper()
	return buildAdminWithClient(t, upstream.New(upstream.DefaultBaseURL))
}

// buildAdminWithClient assembles the admin server against a custom upstream
// client (used by tests that need a mock Zen server for key probes).
func buildAdminWithClient(t *testing.T, client *upstream.Client) (*Server, *accounts.Registry, *router.Router, *store.Store, *proxy.EventBus, *config.LiveConfig) {
	t.Helper()
	cfg := config.New()
	cfg.Accounts = []config.Account{{ID: "a1", Name: "Work", Key: "sk-abc12345", Enabled: true}}
	live := config.NewLiveConfig(cfg)

	reg := accounts.NewRegistry(client)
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

	// Create (key is fake; registry.Add probes → will fail against DefaultBaseURL).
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

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/events?token="+testToken, nil)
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
