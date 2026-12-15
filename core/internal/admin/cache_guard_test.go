package admin

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/cachewatch"
)

// blockSession drives a watcher until sessionID is blocked (1 hit, then 10
// misses on a growing history).
func blockSession(t *testing.T, w *cachewatch.Watcher, sessionID string) {
	t.Helper()
	now := time.Now()
	hist := []uint64{1, 2}
	for i := 0; i <= 10; i++ {
		hist = append(hist, uint64(100+i))
		cached := 99_000
		if i > 0 {
			cached = 10_000
		}
		w.Observe(cachewatch.Turn{SessionID: sessionID, AccountID: "a1", Model: "m",
			Client: append([]uint64(nil), hist...), Forwarded: append([]uint64(nil), hist...),
			Status: 200, Input: 100_000 + i*1000, Cached: cached, CacheObserved: true, Time: now.Add(time.Duration(i) * time.Second)})
	}
	if _, b := w.Blocked(sessionID); !b {
		t.Fatal("precondition: session blocked")
	}
}

func buildCacheGuardAdmin(t *testing.T) (*httptest.Server, *cachewatch.Watcher, func() map[string]any) {
	t.Helper()
	srv, _, _, _, _, live := buildAdmin(t)
	w := cachewatch.New(cachewatch.DefaultConfig())
	srv.opts.CacheWatch = w
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	_ = live
	state := func() map[string]any {
		resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
		defer resp.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return m
	}
	return ts, w, state
}

func TestCacheGuardAPIListAndUnblock(t *testing.T) {
	ts, w, state := buildCacheGuardAdmin(t)
	blockSession(t, w, "ses_blocked")

	resp := authReq(t, http.MethodGet, ts.URL+"/api/cache-guard", testToken, nil)
	var list struct {
		Enabled  bool                     `json:"enabled"`
		Sessions []cachewatch.SessionView `json:"sessions"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	if !list.Enabled || len(list.Sessions) == 0 || list.Sessions[0].ID != "ses_blocked" || !list.Sessions[0].Blocked {
		t.Fatalf("list = %+v", list)
	}
	cg, _ := state()["cacheGuard"].(map[string]any)
	if blocked, _ := cg["blocked"].([]any); len(blocked) != 1 {
		t.Fatalf("/api/state cacheGuard = %v", cg)
	}

	resp = authReq(t, http.MethodGet, ts.URL+"/api/cache-guard/sessions/ses_blocked/unblock", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET unblock status = %d", resp.StatusCode)
	}
	resp = authReq(t, http.MethodPost, ts.URL+"/api/cache-guard/sessions/nope/unblock", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown session status = %d", resp.StatusCode)
	}
	resp = authReq(t, http.MethodPost, ts.URL+"/api/cache-guard/sessions/ses_blocked/unblock", testToken, nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unblock status = %d %s", resp.StatusCode, body)
	}
	if _, b := w.Blocked("ses_blocked"); b {
		t.Fatal("still blocked")
	}
	cg, _ = state()["cacheGuard"].(map[string]any)
	if blocked, _ := cg["blocked"].([]any); len(blocked) != 0 {
		t.Fatalf("state still lists blocked sessions: %v", cg)
	}
}

func TestCacheGuardRequiresAuth(t *testing.T) {
	ts, _, _ := buildCacheGuardAdmin(t)
	resp, err := http.Get(ts.URL + "/api/cache-guard")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

func TestSettingsPutAppliesCacheGuardConfig(t *testing.T) {
	ts, w, _ := buildCacheGuardAdmin(t)
	resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{
		"proxyPort": 4880, "adminPort": 4881, "switchThreshold": 0.98, "pollIntervalSec": 60,
		"cacheGuard": map[string]any{"threshold": 3, "window": 5},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT settings status = %d", resp.StatusCode)
	}
	if c := w.Config(); c.Threshold != 3 || c.Window != 5 {
		t.Fatalf("watcher config = %+v", c)
	}
}
