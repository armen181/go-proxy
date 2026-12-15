package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/goproxy/goproxy-core/internal/quota"
)

// TestPreflightPathEscapesWorkspace: a workspace id is one path segment; a
// slash or space in it must be escaped, not add path segments.
func TestPreflightPathEscapesWorkspace(t *testing.T) {
	var mu sync.Mutex
	var preflightPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/workspaces/current":
			_, _ = w.Write([]byte(`{"activeWorkspaceId":"ws/a b"}`))
		default:
			mu.Lock()
			preflightPath = r.URL.EscapedPath()
			mu.Unlock()
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()
	c := NewOpenDesignControlClientWithClient(srv.URL, "", &http.Client{})
	if _, err := c.UsageFor(context.Background(), quota.AccountRef{ID: "a1", ControlKey: "vela_ctrl_test"}); err != nil {
		t.Fatalf("UsageFor: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := "/api/v1/workspaces/ws%2Fa%20b/billing/preflight"; preflightPath != want {
		t.Fatalf("preflight escaped path = %q, want %q", preflightPath, want)
	}
}

// TestControlDefaultKeyMarkedShared: a reading taken with the operator fallback
// key is marked Shared; one taken with the account's own control key is not.
func TestControlDefaultKeyMarkedShared(t *testing.T) {
	srv := newControlTestServer(t)
	c := NewOpenDesignControlClientWithClient(srv.URL, "vela_ctrl_default", &http.Client{})

	u, err := c.UsageFor(context.Background(), quota.AccountRef{ID: "a1", Key: "sk-amr-runtime"})
	if err != nil || u.Control == nil || !u.Control.Shared {
		t.Fatalf("fallback reading Shared = %v (err %v), want true", u.Control != nil && u.Control.Shared, err)
	}
	own, err := c.UsageFor(context.Background(), quota.AccountRef{ID: "a2", Key: "sk-amr-runtime", ControlKey: "vela_ctrl_own"})
	if err != nil || own.Control == nil || own.Control.Shared {
		t.Fatalf("own-key reading Shared must be false (err %v)", err)
	}
}

// TestControlReadingCachedFor60s: a successful reading is reused for the same
// control key within 60 s; no further control-plane requests are made.
func TestControlReadingCachedFor60s(t *testing.T) {
	srv := newControlTestServer(t)
	c := NewOpenDesignControlClientWithClient(srv.URL, "", &http.Client{})
	ref := quota.AccountRef{ID: "a1", Key: "sk-amr-runtime", ControlKey: "vela_ctrl_cache"}
	if _, err := c.UsageFor(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	after := len(srv.paths)
	if _, err := c.UsageFor(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	if len(srv.paths) != after {
		t.Fatalf("second reading made %d control requests, want 0 (60 s cache)", len(srv.paths)-after)
	}
}
