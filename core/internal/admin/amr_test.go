package admin

import (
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
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/upstream/upstreamtest"
)

// The verbatim AMR link error bodies (see /tmp/opencode/amr-final/REPORT.md).
const (
	amrConcurrencyBody = `{"error":{"code":"tier_limit_exceeded","message":"[code=tier_limit_exceeded] membership concurrency limit exceeded: 11/10 resets 2026-10-13T16:16:30Z","type":"tier_limit_exceeded"}}`
	amrTierBody        = `{"error":{"code":"tier_request_kind_not_entitled","message":"[code=tier_request_kind_not_entitled] membership tier \"go\" is not entitled to use this model for chat_completions: go 用户默认禁用全部模型（兜底规则）","type":"tier_request_kind_not_entitled"}}`
)

// fakeAMRLink serves just enough of the link API for the probe: the full
// catalog, a universal concurrency rejection for streaming bursts and the
// entitlement error for a disabled model.
func fakeAMRLink(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/models":
			assertQuery(t, r, "all", "true")
			assertQuery(t, r, "include_internal", "true")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-v4.1-flash","enabled":true},{"id":"claude-opus-5","enabled":false}]}`))
		case r.URL.Path == "/v1/chat/completions":
			var body struct {
				Model  string `json:"model"`
				Stream bool   `json:"stream"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Stream {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(amrConcurrencyBody))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(amrTierBody))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func assertQuery(t *testing.T, r *http.Request, key, want string) {
	t.Helper()
	if got := r.URL.Query().Get(key); got != want {
		t.Errorf("probe catalog query %s = %q, want %q", key, got, want)
	}
}

// buildAMRAdmin assembles an admin server with one open-design + one opencode
// account. link may be nil (open-design client not wired).
func buildAMRAdmin(t *testing.T, link *httptest.Server) (*store.Store, *httptest.Server) {
	t.Helper()
	cfg := config.New()
	cfg.Accounts = []config.Account{
		{ID: "od1", Name: "AMR", Key: "sk-amr-test", Enabled: true, Provider: config.ProviderOpenDesign},
		{ID: "oc1", Name: "OC", Key: "sk-oc-test", Enabled: true},
	}
	seedTestAdminAuth(t, cfg)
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

	var od *upstream.OpenDesignClient
	if link != nil {
		od = upstream.NewOpenDesignClientWithClient(link.URL+"/v1", "", &http.Client{})
	}
	srv := New(Options{
		Token:      testToken,
		Registry:   reg,
		Router:     rtr,
		Client:     client,
		OpenDesign: od,
		Store:      st,
		Bus:        proxy.NewEventBus(),
		Live:       live,
		Version:    "test",
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return st, ts
}

// TestAdminAMRProbeHandler covers POST /api/accounts/{id}/amr-probe: auth,
// provider gating, unknown ids, method checks and the JSON result passthrough.
func TestAdminAMRProbeHandler(t *testing.T) {
	link := fakeAMRLink(t)
	_, ts := buildAMRAdmin(t, link)

	// No token → 401.
	resp, err := http.Post(ts.URL+"/api/accounts/od1/amr-probe", "application/json", nil)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no-token status = %d, want 401", resp.StatusCode)
	}

	// Non-open-design account → 400.
	resp = authReq(t, http.MethodPost, ts.URL+"/api/accounts/oc1/amr-probe", testToken, nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "open-design") {
		t.Fatalf("opencode probe status/body = %d %s, want 400 mentioning open-design", resp.StatusCode, body)
	}

	// Unknown account → 404.
	resp = authReq(t, http.MethodPost, ts.URL+"/api/accounts/nope/amr-probe", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown account status = %d, want 404", resp.StatusCode)
	}

	// Wrong method → 405.
	resp = authReq(t, http.MethodGet, ts.URL+"/api/accounts/od1/amr-probe", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", resp.StatusCode)
	}

	// Happy path: the probe result is passed through as JSON.
	resp = authReq(t, http.MethodPost, ts.URL+"/api/accounts/od1/amr-probe", testToken, nil)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("probe status = %d (%s), want 200", resp.StatusCode, raw)
	}
	var res upstream.LimitProbeResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode probe result: %v (%s)", err, raw)
	}
	if res.Tier != "go" || res.ConcurrencyUsed != 11 || res.ConcurrencyLimit != 10 ||
		res.ConcurrencyResetsAt != "2026-10-13T16:16:30Z" ||
		res.ProbeRequests != 12 || res.LimitedCount != 12 || res.OKCount != 0 ||
		res.ModelsEnabled != 1 || res.ModelsTotal != 2 {
		t.Fatalf("probe result = %s", raw)
	}
}

// TestAdminAMRProbeNotConfigured: without an open-design client wired the
// action answers 503 (and never panics).
func TestAdminAMRProbeNotConfigured(t *testing.T) {
	_, ts := buildAMRAdmin(t, nil)
	resp := authReq(t, http.MethodPost, ts.URL+"/api/accounts/od1/amr-probe", testToken, nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "not configured") {
		t.Fatalf("status/body = %d %s, want 503 not configured", resp.StatusCode, body)
	}
}

// TestAdminStateLocalUsage: GET /api/state carries the locally tracked usage
// windows for open-design accounts (and only for them).
func TestAdminStateLocalUsage(t *testing.T) {
	st, ts := buildAMRAdmin(t, nil)
	now := time.Now().UTC()
	seeds := []store.RequestRecord{
		{Time: now.Add(-time.Hour), AccountID: "od1", Provider: "open-design", Model: "deepseek-v4.1-flash", Status: 200,
			Tokens: store.Tokens{Input: 100, Output: 50, Total: 150}},
		{Time: now.Add(-6 * time.Hour), AccountID: "od1", Provider: "open-design", Model: "deepseek-v4.1-flash", Status: 200,
			Tokens: store.Tokens{Input: 10, Output: 5, Total: 15}},
		{Time: now.Add(-8 * 24 * time.Hour), AccountID: "od1", Provider: "open-design", Model: "deepseek-v4.1-flash", Status: 200,
			Tokens: store.Tokens{Input: 1, Output: 1, Total: 2}},
		{Time: now.Add(-time.Minute), AccountID: "oc1", Provider: "opencode", Model: "glm-5.3", Status: 200,
			Tokens: store.Tokens{Input: 999, Output: 999, Total: 1998}},
	}
	for _, rec := range seeds {
		if err := st.Log.Append(rec); err != nil {
			t.Fatalf("append seed: %v", err)
		}
	}

	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("state status = %d", resp.StatusCode)
	}
	var snap struct {
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	byID := map[string]map[string]any{}
	for _, a := range snap.Accounts {
		id, _ := a["id"].(string)
		byID[id] = a
	}

	lu, ok := byID["od1"]["localUsage"].(map[string]any)
	if !ok {
		t.Fatalf("od1 has no localUsage: %+v", byID["od1"])
	}
	window := func(name string) map[string]any {
		w, _ := lu[name].(map[string]any)
		if w == nil {
			t.Fatalf("localUsage.%s missing: %+v", name, lu)
		}
		return w
	}
	check := func(name string, wantReq, wantTotal int) {
		w := window(name)
		if int(w["requests"].(float64)) != wantReq || int(w["totalTokens"].(float64)) != wantTotal {
			t.Fatalf("localUsage.%s = %+v, want %d req / %d tok", name, w, wantReq, wantTotal)
		}
	}
	check("window5h", 1, 150)
	check("window7d", 2, 165)
	check("window30d", 3, 167)
	if w := window("window5h"); int(w["promptTokens"].(float64)) != 100 || int(w["completionTokens"].(float64)) != 50 {
		t.Fatalf("window5h prompt/completion = %+v", w)
	}

	if _, present := byID["oc1"]["localUsage"]; present {
		t.Fatalf("oc1 must not carry localUsage: %+v", byID["oc1"])
	}
}
