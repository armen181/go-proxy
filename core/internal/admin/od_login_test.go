package admin

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// fakeODControl mimics the Open-Design control plane's device authorization.
type fakeODControl struct {
	mu        sync.Mutex
	starts    int
	tokenHits int
	replies   []string // token replies in order; the last repeats
}

func (f *fakeODControl) server(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/cli/device-authorizations", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.starts++
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"deviceId":"dev-1","deviceSecret":"devsecret-do-not-leak","userCode":"WXYZ-1234","activationUrl":"https://amr.open-design.ai/cli/authorize?code=WXYZ-1234","pollIntervalSeconds":0,"expiresAt":"` +
			time.Now().Add(10*time.Minute).UTC().Format(time.RFC3339) + `"}`))
	})
	mux.HandleFunc("/api/v1/cli/device-authorizations/dev-1/token", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		i := f.tokenHits
		if i >= len(f.replies) {
			i = len(f.replies) - 1
		}
		f.tokenHits++
		reply := f.replies[i]
		f.mu.Unlock()
		_, _ = w.Write([]byte(reply))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeODControl) hits() (starts, tokens int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts, f.tokenHits
}

func buildODLoginAdmin(t *testing.T, ctrl *httptest.Server) (*httptest.Server, *accounts.Registry) {
	t.Helper()
	old := odLoginMinInterval
	odLoginMinInterval = 10 * time.Millisecond
	t.Cleanup(func() { odLoginMinInterval = old })

	cfg := config.New()
	cfg.Accounts = []config.Account{
		{ID: "od1", Name: "od-account", Key: "sk-amr-test", Enabled: true, Provider: config.ProviderOpenDesign},
		{ID: "oc1", Name: "OC", Key: "sk-oc-test", Enabled: true},
	}
	seedTestAdminAuth(t, cfg)
	live := config.NewLiveConfig(cfg)
	client := upstream.New("http://127.0.0.1:1")
	reg := accounts.NewRegistry(client, nil)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	od := upstream.NewOpenDesignClientWithClient("http://127.0.0.1:1/v1", "", &http.Client{})
	if ctrl != nil {
		od.SetControlClient(upstream.NewOpenDesignControlClientWithClient(ctrl.URL, "", &http.Client{}))
	}
	srv := New(Options{
		Token: testToken, Registry: reg, Router: rtr, Client: client, OpenDesign: od,
		Store: st, Bus: proxy.NewEventBus(), Live: live, Version: "test",
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, reg
}

func odLoginCall(t *testing.T, method, url string) (int, map[string]any, string) {
	t.Helper()
	resp := authReq(t, method, url, testToken, nil)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m, string(raw)
}

func waitODState(t *testing.T, url, want string) (map[string]any, string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_, m, raw := odLoginCall(t, http.MethodGet, url)
		if m["state"] == want {
			return m, raw
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, m, raw := odLoginCall(t, http.MethodGet, url)
	t.Fatalf("state = %v, want %s (%s)", m["state"], want, raw)
	return nil, ""
}

func TestODLoginApprovesAndStoresControlKey(t *testing.T) {
	f := &fakeODControl{replies: []string{`{"status":"pending"}`, `{"status":"pending"}`, `{"controlKey":"vela_ctrl_testkey1234567890","runtimeKey":"sk-amr-other"}`}}
	ts, reg := buildODLoginAdmin(t, f.server(t))
	url := ts.URL + "/api/accounts/od1/od-login"

	status, m, raw := odLoginCall(t, http.MethodPost, url)
	if status != 200 || m["state"] != "pending" || m["userCode"] != "WXYZ-1234" ||
		m["activationUrl"] != "https://amr.open-design.ai/cli/authorize?code=WXYZ-1234" {
		t.Fatalf("start: %d %s", status, raw)
	}
	m, raw = waitODState(t, url, "approved")
	if strings.Contains(raw, "devsecret-do-not-leak") || strings.Contains(raw, "vela_ctrl_testkey1234567890") {
		t.Fatalf("secret leaked to the browser: %s", raw)
	}
	if mk, _ := m["controlKeyMasked"].(string); mk == "" {
		t.Fatalf("no masked key in %s", raw)
	}
	acct, _ := reg.Get("od1")
	if acct.ControlKey != "vela_ctrl_testkey1234567890" {
		t.Fatalf("control key not stored: %q", acct.ControlKey)
	}
	if acct.Key != "sk-amr-test" {
		t.Fatalf("runtime key must stay untouched, got %q", acct.Key)
	}
}

func TestODLoginRejectsNonOpenDesignAccount(t *testing.T) {
	f := &fakeODControl{replies: []string{`{}`}}
	ts, _ := buildODLoginAdmin(t, f.server(t))
	if status, _, raw := odLoginCall(t, http.MethodPost, ts.URL+"/api/accounts/oc1/od-login"); status != 400 {
		t.Fatalf("status=%d %s", status, raw)
	}
	if status, _, _ := odLoginCall(t, http.MethodPost, ts.URL+"/api/accounts/nope/od-login"); status != 404 {
		t.Fatalf("unknown id status=%d", status)
	}
	if s, _ := f.hits(); s != 0 {
		t.Fatalf("control plane contacted %d times", s)
	}
}

func TestODLoginWithoutControlPlane(t *testing.T) {
	ts, _ := buildODLoginAdmin(t, nil)
	if status, _, raw := odLoginCall(t, http.MethodPost, ts.URL+"/api/accounts/od1/od-login"); status != 503 {
		t.Fatalf("status=%d %s", status, raw)
	}
}

func TestODLoginDenied(t *testing.T) {
	f := &fakeODControl{replies: []string{`{"status":"denied"}`}}
	ts, reg := buildODLoginAdmin(t, f.server(t))
	url := ts.URL + "/api/accounts/od1/od-login"
	odLoginCall(t, http.MethodPost, url)
	waitODState(t, url, "denied")
	if acct, _ := reg.Get("od1"); acct.ControlKey != "" {
		t.Fatalf("control key set on denial: %q", acct.ControlKey)
	}
}

func TestODLoginCancelStopsPolling(t *testing.T) {
	f := &fakeODControl{replies: []string{`{"status":"pending"}`}}
	ts, _ := buildODLoginAdmin(t, f.server(t))
	url := ts.URL + "/api/accounts/od1/od-login"
	odLoginCall(t, http.MethodPost, url)
	if status, _, raw := odLoginCall(t, http.MethodDelete, url); status != 200 {
		t.Fatalf("cancel: %d %s", status, raw)
	}
	waitODState(t, url, "canceled")
	_, before := f.hits()
	time.Sleep(150 * time.Millisecond)
	if _, after := f.hits(); after > before+1 {
		t.Fatalf("still polling after cancel: %d → %d", before, after)
	}
}

func TestODLoginReusesPendingSession(t *testing.T) {
	f := &fakeODControl{replies: []string{`{"status":"pending"}`}}
	ts, _ := buildODLoginAdmin(t, f.server(t))
	url := ts.URL + "/api/accounts/od1/od-login"
	odLoginCall(t, http.MethodPost, url)
	odLoginCall(t, http.MethodPost, url)
	if s, _ := f.hits(); s != 1 {
		t.Fatalf("device authorizations started = %d, want 1", s)
	}
	odLoginCall(t, http.MethodDelete, url)
}
