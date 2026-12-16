package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/console"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/users"
)

// countingUpstream answers every request with 500 and counts the hits, so a
// test can prove nothing reached the upstream.
func countingUpstream(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(ts.Close)
	return ts, &hits
}

func newConsoleMountServer(t *testing.T, up *httptest.Server) *Server {
	t.Helper()
	cfg := config.New()
	live := config.NewLiveConfig(cfg)
	return New(Options{
		Client: upstream.New(up.URL),
		Users:  users.NewRegistry(),
		Live:   live.Get,
		Bus:    NewEventBus(),
	})
}

func testConsoleHandler(t *testing.T, u *users.Registry) http.Handler {
	t.Helper()
	clock := time.Now()
	devices := console.NewDeviceStore(u.AddConsoleToken, func() time.Time { return clock })
	return console.NewHandler(console.Deps{Users: u, Devices: devices})
}

// TestConsoleRoutesMountedOnProxy: with a console handler set, /console/* and
// /zen/go/v1/usage reach it (no auth gives its 401 envelope) and never the
// upstream; with none set they 404.
func TestConsoleRoutesMountedOnProxy(t *testing.T) {
	up, hits := countingUpstream(t)
	srv := newConsoleMountServer(t, up)
	ts := setupServer(t, srv)

	get := func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	if code, _ := get("/console/api/orgs"); code != http.StatusNotFound {
		t.Fatalf("without a console handler: status = %d, want 404", code)
	}

	srv.SetConsole(testConsoleHandler(t, users.NewRegistry()))

	code, body := get("/console/api/orgs")
	if code != http.StatusUnauthorized {
		t.Fatalf("/console/api/orgs without auth: status = %d, want 401", code)
	}
	var env map[string]string
	if err := json.Unmarshal([]byte(body), &env); err != nil || env["_tag"] != "Unauthorized" {
		t.Fatalf("/console/api/orgs body = %q, want _tag Unauthorized", body)
	}
	if code, _ := get("/zen/go/v1/usage"); code != http.StatusUnauthorized {
		t.Fatalf("/zen/go/v1/usage without auth: status = %d, want 401", code)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("console paths reached the upstream %d times", n)
	}
}
