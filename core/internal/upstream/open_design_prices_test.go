package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/pricing"
)

// publicPriceServer serves Open-Design's public price list and fails the test
// when a request carries a credential.
func publicPriceServer(t *testing.T, status *atomic.Int32, body *atomic.Value) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/public/model-prices" || r.Method != http.MethodGet {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		for _, h := range []string{"Authorization", "x-api-key", "Cookie"} {
			if r.Header.Get(h) != "" {
				t.Errorf("the public price list was asked with a %s header", h)
			}
		}
		hits.Add(1)
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { _, _ = pricing.SetOpenDesignPrices(nil) })
	return srv, &hits
}

func odPriceIn(t *testing.T, model string) float64 {
	t.Helper()
	p, ok := pricing.OpenDesignPriceFor(model)
	if !ok {
		t.Fatalf("no price for %s", model)
	}
	return p.In
}

const odPriceBody = `{"data":[{"model":"deepseek-v4.1-flash-1214","pricing":{"unit":"1m_tokens","currency":"USD","input":0.25,"output":1,"cacheRead":0.005}}]}`

// The price list is public: it is read without the control key, kept on disk
// for the next start, and asked again only when it is old or forced.
func TestOpenDesignPricesRefreshWithoutAKey(t *testing.T) {
	var status atomic.Int32
	var body atomic.Value
	status.Store(200)
	body.Store(odPriceBody)
	srv, hits := publicPriceServer(t, &status, &body)
	dir := t.TempDir()
	newClient := func() *OpenDesignClient {
		c := NewOpenDesignClientWithClient(srv.URL+"/v1", "sk-test-runtime", srv.Client())
		c.SetControlClient(NewOpenDesignControlClientWithClient(srv.URL, "test-control-key", srv.Client()))
		c.SetCatalogDir(dir)
		return c
	}
	c := newClient()
	if got := odPriceIn(t, "deepseek-v4.1-flash-1214"); got != 0.3 {
		t.Fatalf("shipped price = %v, want 0.3", got)
	}
	if err := c.RefreshPrices(context.Background(), time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := odPriceIn(t, "deepseek-v4.1-flash-1214"); got != 0.25 {
		t.Fatalf("live price = %v, want 0.25", got)
	}
	if err := c.RefreshPrices(context.Background(), time.Hour); err != nil || hits.Load() != 1 {
		t.Fatalf("a fresh list was asked again: err %v, %d requests", err, hits.Load())
	}
	if err := c.RefreshPrices(context.Background(), 0); err != nil || hits.Load() != 2 {
		t.Fatalf("a forced refresh: err %v, %d requests, want 2", err, hits.Load())
	}

	// The next start uses the kept copy before any request.
	_, _ = pricing.SetOpenDesignPrices(nil)
	newClient()
	if got := odPriceIn(t, "deepseek-v4.1-flash-1214"); got != 0.25 || hits.Load() != 2 {
		t.Fatalf("after a restart: price %v (%d requests), want the kept 0.25", got, hits.Load())
	}
}

// A failed or unusable answer keeps the last prices and the kept copy.
func TestOpenDesignPricesKeepTheLastGoodList(t *testing.T) {
	var status atomic.Int32
	var body atomic.Value
	status.Store(200)
	body.Store(odPriceBody)
	srv, _ := publicPriceServer(t, &status, &body)
	dir := t.TempDir()
	c := NewOpenDesignClientWithClient(srv.URL+"/v1", "", srv.Client())
	c.SetControlClient(NewOpenDesignControlClientWithClient(srv.URL, "", srv.Client()))
	c.SetCatalogDir(dir)
	if err := c.RefreshPrices(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct {
		status int32
		body   string
	}{{500, odPriceBody}, {200, ""}, {200, "<html>"}, {200, `{"data":[]}`}} {
		status.Store(bad.status)
		body.Store(bad.body)
		if err := c.RefreshPrices(context.Background(), 0); err == nil {
			t.Errorf("answer %d %q was accepted", bad.status, bad.body)
		}
		if got := odPriceIn(t, "deepseek-v4.1-flash-1214"); got != 0.25 {
			t.Errorf("answer %d %q changed the price to %v", bad.status, bad.body, got)
		}
	}
	kept, err := os.ReadFile(filepath.Join(dir, "catalog", "open-design-prices.json"))
	if err != nil || string(kept) != odPriceBody {
		t.Errorf("kept copy = %q, %v; want the last good answer", kept, err)
	}
}

// Without a control-plane client there is nothing to ask.
func TestOpenDesignPricesWithoutControlClient(t *testing.T) {
	c := NewOpenDesignClientWithClient("http://127.0.0.1:1/v1", "", http.DefaultClient)
	if err := c.RefreshPrices(context.Background(), 0); err != nil {
		t.Fatalf("RefreshPrices without a control client = %v, want nil", err)
	}
}

// The daemon asks only while an Open-Design account exists, and once per TTL.
func TestOpenDesignPricesWatch(t *testing.T) {
	var status atomic.Int32
	var body atomic.Value
	status.Store(200)
	body.Store(odPriceBody)
	srv, hits := publicPriceServer(t, &status, &body)
	c := NewOpenDesignClientWithClient(srv.URL+"/v1", "", srv.Client())
	c.SetControlClient(NewOpenDesignControlClientWithClient(srv.URL, "", srv.Client()))
	var active atomic.Bool
	var looks atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.WatchPrices(ctx, time.Millisecond, func() bool { looks.Add(1); return active.Load() })
	}()
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	waitFor("three looks without an account", func() bool { return looks.Load() >= 3 })
	if hits.Load() != 0 {
		t.Errorf("%d requests without an Open-Design account, want 0", hits.Load())
	}
	active.Store(true)
	waitFor("the first read", func() bool { return hits.Load() == 1 })
	seen := looks.Load()
	waitFor("three more looks", func() bool { return looks.Load() >= seen+3 })
	if hits.Load() != 1 {
		t.Errorf("%d requests inside the TTL, want 1", hits.Load())
	}
	cancel()
	waitFor("the watcher to stop", func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
}
