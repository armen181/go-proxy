package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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

const odSecretKey = "sk-amr-SECRET-do-not-leak"

// fakeODCatalog serves GET /v1/models for the Open-Design link API and counts
// the catalog requests it receives. It rejects any other bearer token.
func fakeODCatalog(t *testing.T, hits *int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+odSecretKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"unauthorized"}}`))
			return
		}
		atomic.AddInt32(hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[
			{"id":"deepseek-v4.1-flash","object":"model","owned_by":"vela"},
			{"id":"open-design/claude-haiku-5.5","object":"model","owned_by":"vela"},
			{"id":"some-unlisted-model","object":"model","owned_by":"vela"}
		]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func buildODModelsAdmin(t *testing.T, link *httptest.Server, accts []config.Account) *httptest.Server {
	t.Helper()
	cfg := config.New()
	cfg.Accounts = accts
	seedTestAdminAuth(t, cfg)
	live := config.NewLiveConfig(cfg)
	client := upstream.New(upstreamtest.NewFakeOpenCode(t).URL)
	reg := accounts.NewRegistry(client, nil)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	od := upstream.NewOpenDesignClientWithClient(link.URL+"/v1", "", &http.Client{})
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
	return ts
}

func stateOf(t *testing.T, ts *httptest.Server) (string, map[string]any) {
	t.Helper()
	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/state status = %d", resp.StatusCode)
	}
	var st map[string]any
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return body, st
}

// TestAdminStateOpenDesignModels checks the openDesignModels mapping: plan
// membership, the published multiplier and prices, null prices for unpriced ids, and no key leakage.
func TestAdminStateOpenDesignModels(t *testing.T) {
	var hits int32
	link := fakeODCatalog(t, &hits)
	ts := buildODModelsAdmin(t, link, []config.Account{
		{ID: "od1", Name: "AMR", Key: odSecretKey, Enabled: true, Provider: config.ProviderOpenDesign},
		{ID: "od2", Name: "Disabled", Key: "sk-amr-other", Enabled: false, Provider: config.ProviderOpenDesign},
	})

	// The catalog refreshes in the background, so the first state read may
	// still be empty (catalogStale). Poll until it lands; no request waits.
	var body string
	var st map[string]any
	for deadline := time.Now().Add(5 * time.Second); ; {
		body, st = stateOf(t, ts)
		if raw, _ := st["openDesignModels"].([]any); len(raw) == 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if strings.Contains(body, odSecretKey) || strings.Contains(body, "sk-amr-other") {
		t.Fatalf("/api/state leaks an Open-Design key")
	}
	raw, ok := st["openDesignModels"].([]any)
	if !ok || len(raw) != 3 {
		t.Fatalf("openDesignModels = %v, want 3 entries", st["openDesignModels"])
	}
	byID := map[string]map[string]any{}
	for _, e := range raw {
		m := e.(map[string]any)
		byID[m["id"].(string)] = m
	}

	flash := byID["deepseek-v4.1-flash"]
	if flash == nil {
		t.Fatalf("deepseek-v4.1-flash missing: %v", byID)
	}
	if _, old := flash["publishedMultiplier"]; old || flash["inGoPlan"] != true || flash["multiplier"] != 0.42 {
		t.Errorf("v4.1 flash plan fields = %v", flash)
	}
	// The provider's published prices, not another provider's table row.
	if flash["priceIn"] != 0.3 || flash["priceOut"] != 1.2 || flash["priceCacheRead"] != 0.006 {
		t.Errorf("v4.1 flash prices = %v / %v / %v, want 0.3 / 1.2 / 0.006", flash["priceIn"], flash["priceOut"], flash["priceCacheRead"])
	}
	if flash["name"] != "DeepSeek V4.1 Flash" {
		t.Errorf("v4.1 flash name = %v", flash["name"])
	}

	haiku := byID["open-design/claude-haiku-5.5"]
	if haiku == nil {
		t.Fatalf("prefixed claude-haiku-5.5 missing: %v", byID)
	}
	if haiku["inGoPlan"] != true || haiku["multiplier"] != float64(4) {
		t.Errorf("haiku plan fields = %v", haiku)
	}
	if haiku["priceIn"] != 0.1 || haiku["priceOut"] != 0.5 {
		t.Errorf("haiku prices = %v / %v, want the published 0.1 / 0.5", haiku["priceIn"], haiku["priceOut"])
	}

	unlisted := byID["some-unlisted-model"]
	if unlisted == nil || unlisted["inGoPlan"] != false {
		t.Errorf("unlisted model = %v, want inGoPlan false", unlisted)
	}
	if v, present := unlisted["priceIn"]; !present || v != nil {
		t.Errorf("unpriced model has priceIn = %v, want null", v)
	}

	// The catalog is cached: a second state read does not hit Open-Design.
	_, _ = stateOf(t, ts)
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Fatalf("catalog requests = %d, want 1 (hourly cache)", n)
	}
}

// TestAdminStateOpenDesignModelsNoAccount: without an enabled open-design
// account the field is an empty list and no request is made.
func TestAdminStateOpenDesignModelsNoAccount(t *testing.T) {
	var hits int32
	link := fakeODCatalog(t, &hits)
	ts := buildODModelsAdmin(t, link, []config.Account{
		{ID: "oc1", Name: "OC", Key: "sk-oc-test", Enabled: true},
	})
	_, st := stateOf(t, ts)
	raw, ok := st["openDesignModels"].([]any)
	if !ok || len(raw) != 0 {
		t.Fatalf("openDesignModels = %v, want empty list", st["openDesignModels"])
	}
	if n := atomic.LoadInt32(&hits); n != 0 {
		t.Fatalf("catalog requests = %d, want 0 without an open-design account", n)
	}
}

// Item 12: "Refresh catalog" (POST /api/actions/refresh-models) also
// force-refreshes the cached Open-Design model list, not only the OpenCode one.
func TestRefreshModelsForcesOpenDesignCatalog(t *testing.T) {
	var hits int32
	link := fakeODCatalog(t, &hits)
	ts := buildODModelsAdmin(t, link, []config.Account{
		{ID: "od1", Name: "AMR", Key: odSecretKey, Enabled: true, Provider: config.ProviderOpenDesign},
	})
	// The first state read only starts the catalog fetch in the background. Wait
	// until its models are there: a refresh that comes while the fetch still runs
	// joins it, and no second request is made.
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, st := stateOf(t, ts); len(st["openDesignModels"].([]any)) > 0 {
			break
		}
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Fatalf("catalog requests after first state read = %d, want 1", n)
	}
	resp := authReq(t, http.MethodPost, ts.URL+"/api/actions/refresh-models", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("refresh-models status = %d: %s", resp.StatusCode, body)
	}
	if n := atomic.LoadInt32(&hits); n != 2 {
		t.Fatalf("catalog requests after refresh-models = %d, want 2 (forced refresh)", n)
	}
}
