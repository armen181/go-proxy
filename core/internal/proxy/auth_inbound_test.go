package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/users"
)

// newAuthServer builds a proxy with no upstream (every test here is decided
// before any upstream call) and one enabled API user, returning its key.
func newAuthServer(t *testing.T, settings config.Settings, bind string) (*Server, *users.Registry, string, string) {
	t.Helper()
	cfg := config.New()
	cfg.Settings = settings
	live := config.NewLiveConfig(cfg)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	userReg := users.NewRegistry()
	u, key, err := userReg.Create("alice", true, 0, 0, 0, nil, nil)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	s := New(Options{Users: userReg, Store: st, Router: router.New(), Live: live.Get, ProxyBind: bind})
	return s, userReg, u.ID, key
}

// proxyReq builds a request that passes netguard (loopback Host).
func proxyReq(method, path, body string) *http.Request {
	req := httptest.NewRequest(method, "http://127.0.0.1:4880"+path, strings.NewReader(body))
	req.Host = "127.0.0.1:4880"
	return req
}

func TestUserKeyAcceptedViaBearerAndXAPIKey(t *testing.T) {
	s, _, uid, key := newAuthServer(t, config.Settings{}, "127.0.0.1")
	bearer := proxyReq(http.MethodPost, "/v1/messages", "{}")
	bearer.Header.Set("Authorization", "Bearer "+key)
	res, ok := s.authorize(bearer)
	if !ok || res.UserID != uid || res.ViaProxyToken {
		t.Fatalf("bearer user key: ok=%v res=%+v", ok, res)
	}
	xkey := proxyReq(http.MethodPost, "/v1/messages", "{}")
	xkey.Header.Set("x-api-key", key)
	res, ok = s.authorize(xkey)
	if !ok || res.UserID != uid {
		t.Fatalf("x-api-key user key: ok=%v res=%+v", ok, res)
	}
}

func TestProxyRequiresAuthWhenUsersExist(t *testing.T) {
	s, _, _, _ := newAuthServer(t, config.Settings{}, "127.0.0.1")
	rec := httptest.NewRecorder()
	// Client is nil: reaching the upstream would panic, so a 401 proves the
	// gate runs first.
	s.Handler().ServeHTTP(rec, proxyReq(http.MethodPost, "/v1/messages", `{"model":"x"}`))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, proxyReq(http.MethodGet, "/v1/models", ""))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/v1/models status = %d, want 401", rec.Code)
	}
}

func TestDisabledUserTokenRejected(t *testing.T) {
	s, userReg, uid, key := newAuthServer(t, config.Settings{ProxyToken: "sk-test-proxy"}, "127.0.0.1")
	off := false
	if _, err := userReg.Update(uid, nil, &off, nil, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	req := proxyReq(http.MethodPost, "/v1/responses", "{}")
	req.Header.Set("Authorization", "Bearer "+key)
	if _, ok := s.authorize(req); ok {
		t.Fatalf("disabled user's key accepted")
	}
	req = proxyReq(http.MethodPost, "/v1/responses", "{}")
	req.Header.Set("Authorization", "Bearer sk-test-proxy")
	if res, ok := s.authorize(req); !ok || !res.ViaProxyToken {
		t.Fatalf("proxyToken rejected: ok=%v res=%+v", ok, res)
	}
}

func TestUserKeyAcceptedWhenProxyTokenSet(t *testing.T) {
	s, _, uid, key := newAuthServer(t, config.Settings{ProxyToken: "sk-test-proxy"}, "127.0.0.1")
	req := proxyReq(http.MethodPost, "/v1/responses", "{}")
	req.Header.Set("Authorization", "Bearer "+key)
	if res, ok := s.authorize(req); !ok || res.UserID != uid {
		t.Fatalf("user key with proxyToken set: ok=%v res=%+v", ok, res)
	}
	req = proxyReq(http.MethodPost, "/v1/responses", "{}")
	req.Header.Set("Authorization", "Bearer sk-test-wrong")
	if _, ok := s.authorize(req); ok {
		t.Fatalf("wrong key accepted")
	}
}

type failOnRead struct{ t *testing.T }

func (f failOnRead) Read([]byte) (int, error) {
	f.t.Error("body read before authorization")
	return 0, http.ErrBodyReadAfterClose
}
func (f failOnRead) Close() error { return nil }

func TestProxyTokenCheckedBeforeBodyRead(t *testing.T) {
	s, _, _, _ := newAuthServer(t, config.Settings{ProxyToken: "sk-test-proxy"}, "127.0.0.1")
	req := proxyReq(http.MethodPost, "/v1/messages", "")
	req.Body = failOnRead{t}
	req.Header.Set("x-api-key", "sk-test-wrong")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestHealthzStaysOpenWhenAuthRequired(t *testing.T) {
	s, _, _, _ := newAuthServer(t, config.Settings{ProxyToken: "sk-test-proxy"}, "0.0.0.0")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, proxyReq(http.MethodGet, "/healthz", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", rec.Code)
	}
}

func TestNoAuthRequiredOnLoopbackWithoutTokenOrUsers(t *testing.T) {
	cfg := config.New()
	live := config.NewLiveConfig(cfg)
	s := New(Options{Router: router.New(), Live: live.Get, ProxyBind: "127.0.0.1"})
	if _, ok := s.authorize(proxyReq(http.MethodPost, "/v1/messages", "{}")); !ok {
		t.Fatalf("anonymous loopback request rejected without any auth configured")
	}
	s2 := New(Options{Router: router.New(), Live: live.Get, ProxyBind: "0.0.0.0"})
	if _, ok := s2.authorize(proxyReq(http.MethodPost, "/v1/messages", "{}")); ok {
		t.Fatalf("anonymous request accepted on a non-loopback bind")
	}
}

func TestProxyGuardRejectsForeignHost(t *testing.T) {
	s, _, _, _ := newAuthServer(t, config.Settings{}, "127.0.0.1")
	req := proxyReq(http.MethodGet, "/healthz", "")
	req.Host = "evil.example:4880"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMisdirectedRequest {
		t.Fatalf("status = %d, want 421", rec.Code)
	}
}
