package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/upstream"
)

// slowUpstream returns an httptest server whose handler stalls for up to 5 s
// (or until release is closed, whichever is first) before answering. It lets
// a test prove that a request never waits on it. The handler is released at
// test end so no goroutine stays blocked.
func slowUpstream(t *testing.T, release <-chan struct{}, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestStateDoesNotBlockOnUpstream: GET /api/state must answer from cached
// catalogs even when the model endpoint and the docs page are slow. The
// catalogs are stale (persisted boot copy), so the old code refreshed them
// inline and waited for the 5 s upstream.
func TestStateDoesNotBlockOnUpstream(t *testing.T) {
	// release is closed in a cleanup registered after the servers, so it runs
	// first (cleanups are LIFO) and no handler is left blocking Close.
	release := make(chan struct{})

	// Stale boot catalog: the persisted copy the daemon loads at startup.
	dataDir := t.TempDir()
	// The request starts a background catalog refresh that writes into
	// dataDir once the slow upstream answers, at cleanup. Wait for it before
	// dataDir is removed (cleanups run last in, first out), or the removal
	// races with the write ("directory not empty").
	var srv *Server
	t.Cleanup(func() {
		if srv != nil {
			srv.refresh.wait()
		}
	})
	if err := os.MkdirAll(filepath.Join(dataDir, "catalog"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "catalog", "opencode.json"), []byte(testModelsJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	slowDocs := slowUpstream(t, release, "<html></html>")
	oldDocs := upstream.DocsURL()
	upstream.SetDocsURL(slowDocs.URL)
	upstream.ResetGoDocsCacheForTest()
	t.Cleanup(func() {
		upstream.SetDocsURL(oldDocs)
		upstream.ResetGoDocsCacheForTest()
	})

	zen := slowUpstream(t, release, testModelsJSON)
	t.Cleanup(func() { close(release) })
	client := upstream.NewWithClient(zen.URL, &http.Client{})
	client.SetCatalogDir(dataDir)
	srv, _, _, _, _, _ = buildAdminWithClient(t, client)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	start := time.Now()
	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	elapsed := time.Since(start)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("state status = %d, want 200", resp.StatusCode)
	}
	t.Logf("GET /api/state took %v with stale catalogs and 5s upstream", elapsed)
	if elapsed > 200*time.Millisecond {
		t.Fatalf("GET /api/state took %v, want < 200ms (it waited on upstream)", elapsed)
	}
}

// TestStateServesStaleWithFlag: the stale boot catalog is served as-is and
// the response says so with catalogStale=true, so the UI can mark it.
func TestStateServesStaleWithFlag(t *testing.T) {
	dataDir := t.TempDir()
	// The request starts a background catalog refresh that writes into
	// dataDir once the slow upstream answers, at cleanup. Wait for it before
	// dataDir is removed (cleanups run last in, first out), or the removal
	// races with the write ("directory not empty").
	var srv *Server
	t.Cleanup(func() {
		if srv != nil {
			srv.refresh.wait()
		}
	})
	if err := os.MkdirAll(filepath.Join(dataDir, "catalog"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "catalog", "opencode.json"), []byte(testModelsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	zen := slowUpstream(t, release, testModelsJSON)
	t.Cleanup(func() { close(release) })
	client := upstream.NewWithClient(zen.URL, &http.Client{})
	client.SetCatalogDir(dataDir)
	srv, _, _, _, _, _ = buildAdminWithClient(t, client)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	defer resp.Body.Close()
	var state map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if state["catalogStale"] != true {
		t.Fatalf("catalogStale = %v, want true", state["catalogStale"])
	}
	if ids, _ := state["models"].([]any); len(ids) == 0 {
		t.Fatalf("stale catalog not served: models empty")
	}
}

// TestBgRefreshAtMostOneInFlight: a second start for a key that is still
// running is a no-op; a different key runs on its own.
func TestBgRefreshAtMostOneInFlight(t *testing.T) {
	var b bgRefresh
	block := make(chan struct{})
	var runs atomic.Int32
	started := make(chan struct{}, 4)
	fn := func() {
		runs.Add(1)
		started <- struct{}{}
		<-block
	}
	b.start("k", fn)
	<-started
	b.start("k", fn) // still in flight: must not start
	b.start("other", fn)
	<-started
	if got := runs.Load(); got != 2 {
		t.Fatalf("runs while in flight = %d, want 2 (one per key)", got)
	}
	close(block)
	// Once the first run ends, the key can start again.
	deadline := time.Now().Add(2 * time.Second)
	for {
		b.mu.Lock()
		idle := !b.running["k"]
		b.mu.Unlock()
		if idle || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	b.start("k", fn)
	<-started
	if got := runs.Load(); got != 3 {
		t.Fatalf("runs after key freed = %d, want 3", got)
	}
}

// warmCatalogs fills the upstream caches synchronously, the way the daemon's
// boot cache does, so a test's first /api/state sees populated catalogs. Errors
// are ignored: a failed warm-up is the offline case the test is about.
func warmCatalogs(t *testing.T, client *upstream.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = client.Models(ctx)
	_, _ = client.GoDocs(ctx)
}
