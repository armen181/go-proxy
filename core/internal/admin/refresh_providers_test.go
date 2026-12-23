package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// commandGatewayFake serves its model list to the key sk-test-cc only. A
// request to a model is a real, paid one, which a refresh must never send.
func commandGatewayFake(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-test-cc" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"Model/provider not recognized"}}`))
			return
		}
		if r.URL.Path != "/provider/v1/models" {
			t.Errorf("the refresh sent %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"zai-org/GLM-5.4"},{"id":"typesafe/jev"}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// buildRefreshAdmin assembles the admin server with an OpenCode mock, an
// Open-Design catalog link and a Command Code gateway client.
func buildRefreshAdmin(t *testing.T, accts []config.Account, cmdURL string) *httptest.Server {
	t.Helper()
	zen := mockZen(t, testModelsJSON)
	client := upstream.NewWithClient(zen.URL, &http.Client{})
	var hits int32
	link := fakeODCatalog(t, &hits)
	cfg := config.New()
	cfg.Accounts = accts
	seedTestAdminAuth(t, cfg)
	live := config.NewLiveConfig(cfg)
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
		Command:    upstream.NewCommandClientWithClient(cmdURL, &http.Client{}),
		Store:      st,
		Bus:        proxy.NewEventBus(),
		Live:       live,
		Version:    "test",
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

type refreshReply struct {
	OK       bool `json:"ok"`
	OpenCode struct {
		Models int    `json:"models"`
		Stale  bool   `json:"stale"`
		Error  string `json:"error"`
	} `json:"opencode"`
	OpenDesign struct {
		Models int    `json:"models"`
		Error  string `json:"error"`
	} `json:"open-design"`
	CommandCode struct {
		Models int    `json:"models"`
		Error  string `json:"error"`
	} `json:"commandcode"`
}

func postRefresh(t *testing.T, ts *httptest.Server) (int, refreshReply) {
	t.Helper()
	resp := authReq(t, http.MethodPost, ts.URL+"/api/actions/refresh-models", testToken, nil)
	defer resp.Body.Close()
	var out refreshReply
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// TestRefreshModelsRefreshesAllProviders: one POST refreshes OpenCode,
// Open-Design and Command Code and reports each provider's own result.
func TestRefreshModelsRefreshesAllProviders(t *testing.T) {
	gw := commandGatewayFake(t)
	ts := buildRefreshAdmin(t, []config.Account{
		{ID: "a1", Name: "Work", Key: "sk-abc12345", Enabled: true},
		{ID: "od1", Name: "AMR", Key: odSecretKey, Enabled: true, Provider: config.ProviderOpenDesign},
		{ID: "cc1", Name: "GOAT", Key: "sk-test-cc", Enabled: true, Provider: config.ProviderCommandCode},
	}, gw.URL)
	status, out := postRefresh(t, ts)
	if status != http.StatusOK || !out.OK {
		t.Fatalf("refresh status=%d ok=%v", status, out.OK)
	}
	if out.OpenCode.Models == 0 || out.OpenCode.Error != "" {
		t.Fatalf("opencode = %+v", out.OpenCode)
	}
	if out.OpenDesign.Models == 0 || out.OpenDesign.Error != "" {
		t.Fatalf("open-design = %+v", out.OpenDesign)
	}
	if out.CommandCode.Models != 1 || out.CommandCode.Error != "" {
		t.Fatalf("commandcode = %+v", out.CommandCode)
	}
}

// TestRefreshModelsReportsMissingAndFailedProviders: a provider with no enabled
// account, or whose key is refused, reports an error on its own entry without
// failing the whole refresh.
func TestRefreshModelsReportsMissingAndFailedProviders(t *testing.T) {
	gw := commandGatewayFake(t)
	ts := buildRefreshAdmin(t, []config.Account{
		{ID: "a1", Name: "Work", Key: "sk-abc12345", Enabled: true},
		{ID: "cc1", Name: "GOAT", Key: "sk-test-bad", Enabled: true, Provider: config.ProviderCommandCode},
	}, gw.URL)
	status, out := postRefresh(t, ts)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (only OpenCode failure is 502)", status)
	}
	if out.CommandCode.Error == "" || out.CommandCode.Models != 0 {
		t.Fatalf("refused commandcode key must report an error and no models: %+v", out.CommandCode)
	}
	if out.OpenDesign.Error == "" {
		t.Fatalf("open-design with no account must report an error: %+v", out.OpenDesign)
	}
}
