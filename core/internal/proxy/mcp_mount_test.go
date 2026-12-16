//go:build !windows

package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/users"
)

// TestMCPRouteMountedOnProxy: /mcp is 404 until SetMCP installs the handler,
// and an MCP key is refused on the inference paths even when auth is not
// required (a loopback listener with no API users).
func TestMCPRouteMountedOnProxy(t *testing.T) {
	live := config.NewLiveConfig(config.New())
	s := New(Options{Live: live.Get, Users: users.NewRegistry(), Bus: NewEventBus()})

	post := func(path, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		req.Host = "127.0.0.1:4880"
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}

	if rec := post("/mcp", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("before SetMCP: %d, want 404", rec.Code)
	}
	s.SetMCP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("mounted " + r.Method))
	}))
	rec := post("/mcp", "Bearer gpm_anything")
	if rec.Code != http.StatusTeapot || !strings.Contains(rec.Body.String(), "mounted POST") {
		t.Fatalf("after SetMCP: %d %q", rec.Code, rec.Body.String())
	}

	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		rec := post(path, "Bearer gpm_"+strings.Repeat("k", 43))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("MCP key on %s: %d, want 401", path, rec.Code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Host = "127.0.0.1:4880"
	req.Header.Set("Authorization", "Bearer gpm_"+strings.Repeat("k", 43))
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("MCP key on /v1/models: %d, want 401", rec.Code)
	}
}
