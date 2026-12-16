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
	"github.com/goproxy/goproxy-core/internal/console"
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/mcp"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/upstream/upstreamtest"
	"github.com/goproxy/goproxy-core/internal/users"
)

// TestEmptyListsAreArrays pins that every list answer of the admin API is a
// JSON array when the store is empty: "[]", never "null". Each case names
// the path of the list inside the answer ("" when the answer is the list).
func TestEmptyListsAreArrays(t *testing.T) {
	cfg := config.New()
	live := config.NewLiveConfig(cfg)
	reg := accounts.NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	reg.ApplyConfig(cfg)
	userReg := users.NewRegistry()
	userReg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	ms := machines.New(machines.Options{Live: live, Comment: "goproxy@test"})
	h := mcp.NewHandler(mcp.Deps{
		Enabled:  func() bool { return true },
		Lookup:   func(string) (mcp.Caller, bool) { return mcp.Caller{}, false },
		Machines: ms,
	})
	devices := console.NewDeviceStore(userReg.AddConsoleToken, time.Now)
	full := New(Options{Token: testToken, Registry: reg, Router: rtr, Client: upstream.New(upstreamtest.NewFakeOpenCode(t).URL),
		Users: userReg, Store: st, Bus: proxy.NewEventBus(), Live: live, Machines: ms, MCP: h, Devices: devices,
		Version: "test", Save: func() error { return nil }})

	cases := []struct {
		path  string
		lists []string // dotted paths; "" means the whole answer is the list
	}{
		{"/api/requests", []string{"requests"}},
		{"/api/routing", []string{"rules", "order"}},
		{"/api/groups", []string{"groups"}},
		{"/api/tokens", []string{""}},
		{"/api/accounts", []string{""}},
		{"/api/sessions", []string{"sessions"}},
		{"/api/cache-guard", []string{"sessions"}},
		{"/api/stats/failed", []string{"failed", "groups"}},
		{"/api/stats/timeseries", []string{"timeseries.models", "timeseries.buckets"}},
		{"/api/stats/series", []string{"series.buckets"}},
		{"/api/logs", []string{"lines"}},
		{"/api/users", []string{"users"}},
		{"/api/machines", []string{"machines"}},
		{"/api/mcp", []string{"keys"}},
		{"/api/opencode/signins", []string{"pending"}},
	}
	ts := httptest.NewServer(full.Handler())
	defer ts.Close()
	for _, c := range cases {
		resp := authReq(t, http.MethodGet, ts.URL+c.path, testToken, nil)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: status %d: %s", c.path, resp.StatusCode, b)
			continue
		}
		var doc any
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Errorf("%s: %v", c.path, err)
			continue
		}
		for _, p := range c.lists {
			v := doc
			if p != "" {
				for _, seg := range strings.Split(p, ".") {
					m, ok := v.(map[string]any)
					if !ok {
						t.Errorf("%s: %q: no object at %q in %s", c.path, p, seg, b)
						v = nil
						break
					}
					v = m[seg]
				}
			}
			if _, isList := v.([]any); !isList {
				t.Errorf("%s: list %q is %#v, want []: %s", c.path, p, v, b)
			}
		}
	}
}
