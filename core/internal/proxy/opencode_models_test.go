package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/pricing"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

const opencodeTestModels = `{"object":"list","data":[
	{"id":"text-embedding-3-large","object":"model"},
	{"id":"kimi-k3","object":"model"},
	{"id":"deepseek-v4-flash","object":"model"}
]}`

func opencodeModelsServer(t *testing.T, hits *atomic.Int64) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(opencodeTestModels))
	}))
	t.Cleanup(ts.Close)
	return ts
}

// TestOpencodeModelsOrderAndIds: OpenCode ids come first as bare ids, embedding
// models are skipped, Command Code ids carry the commandcode/ prefix, and the
// context window comes from the shared facts table.
func TestOpencodeModelsOrderAndIds(t *testing.T) {
	var hits atomic.Int64
	up := opencodeModelsServer(t, &hits)
	cfg := config.New()
	live := config.NewLiveConfig(cfg)
	srv := New(Options{
		Client:  upstream.New(up.URL),
		Command: upstream.NewCommandClient(""),
		Live:    live.Get,
		Bus:     NewEventBus(),
	})

	models := srv.OpencodeModels(context.Background())
	if len(models) == 0 {
		t.Fatal("no models")
	}
	var ids []string
	for _, m := range models {
		ids = append(ids, m.ID)
		if strings.Contains(m.ID, "embed") {
			t.Fatalf("embedding model %q not skipped", m.ID)
		}
		if !m.Tools {
			t.Fatalf("model %q: Tools = false, want true", m.ID)
		}
	}
	if ids[0] != "kimi-k3" || ids[1] != "deepseek-v4-flash" {
		t.Fatalf("opencode block = %v, want bare ids in catalog order first", ids[:2])
	}
	seenCC := false
	for _, id := range ids[2:] {
		if !strings.HasPrefix(id, "commandcode/") {
			t.Fatalf("id %q after the opencode block is not commandcode/…", id)
		}
		seenCC = true
	}
	if !seenCC {
		t.Fatal("no commandcode/ models")
	}
	for _, m := range models {
		if m.ID == "deepseek-v4-flash" {
			if m.Context != 1000000 {
				t.Fatalf("deepseek-v4-flash context = %d, want 1000000 from facts", m.Context)
			}
			if row, ok := pricing.Table(nil)[m.ID]; ok && (m.InputUSD != row.In || m.OutputUSD != row.Out) {
				t.Fatalf("deepseek-v4-flash prices = %v/%v, want the Models page table", m.InputUSD, m.OutputUSD)
			}
		}
	}
}

// TestOpencodeModelsMemoized: a fresh list is served from memory; a stale one
// is returned at once while one background rebuild refreshes it.
func TestOpencodeModelsMemoized(t *testing.T) {
	var hits atomic.Int64
	up := opencodeModelsServer(t, &hits)
	cfg := config.New()
	live := config.NewLiveConfig(cfg)
	srv := New(Options{Client: upstream.New(up.URL), Live: live.Get, Bus: NewEventBus()})

	first := srv.OpencodeModels(context.Background())
	if len(first) == 0 {
		t.Fatal("first call returned nothing")
	}
	before := hits.Load()
	_ = srv.OpencodeModels(context.Background())
	if hits.Load() != before {
		t.Fatal("a fresh memo must not touch the upstream")
	}

	srv.ocModels.mu.Lock()
	srv.ocModels.at = time.Now().Add(-opencodeModelsTTL - time.Minute)
	srv.ocModels.mu.Unlock()

	start := time.Now()
	stale := srv.OpencodeModels(context.Background())
	if time.Since(start) > time.Second {
		t.Fatal("stale call blocked on the network")
	}
	if len(stale) != len(first) {
		t.Fatalf("stale call returned %d models, want the old %d", len(stale), len(first))
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		srv.ocModels.mu.Lock()
		fresh := time.Since(srv.ocModels.at) < opencodeModelsTTL && srv.ocModels.inflight == nil
		srv.ocModels.mu.Unlock()
		if fresh {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background rebuild did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestOpencodeModelsFirstBuildIgnoresCallerCancel: a first call whose request
// context is already cancelled must not cache an empty list. The next call
// still sees the catalog.
func TestOpencodeModelsFirstBuildIgnoresCallerCancel(t *testing.T) {
	var hits atomic.Int64
	up := opencodeModelsServer(t, &hits)
	live := config.NewLiveConfig(config.New())
	srv := New(Options{Client: upstream.New(up.URL), Live: live.Get, Bus: NewEventBus()})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = srv.OpencodeModels(ctx)

	if got := srv.OpencodeModels(context.Background()); len(got) == 0 {
		t.Fatal("a cancelled first build was cached as an empty list")
	}
}

// TestOpencodeModelsFailedFetchIsNotFresh: a catalog that fails on the first
// build must not be stored as fresh. The next call retries and gets the list.
func TestOpencodeModelsFailedFetchIsNotFresh(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(opencodeTestModels))
	}))
	t.Cleanup(ts.Close)
	live := config.NewLiveConfig(config.New())
	srv := New(Options{Client: upstream.New(ts.URL), Live: live.Get, Bus: NewEventBus()})

	if got := srv.OpencodeModels(context.Background()); len(got) != 0 {
		t.Fatalf("failed fetch returned %d models, want 0", len(got))
	}
	// The upstream catalog store backs off for a minute after a failure; a
	// fresh client stands in for the retry that follows that window.
	fail.Store(false)
	srv.opts.Client = upstream.New(ts.URL)
	if got := srv.OpencodeModels(context.Background()); len(got) == 0 {
		t.Fatal("failed fetch was stored as fresh; the next call did not retry")
	}
}

// The list and its prices are the providers' own, also when nobody has the web
// UI open: Command Code's list is read when it is due, with an enabled key.
func TestOpencodeModelsUseTheLiveLists(t *testing.T) {
	var lists atomic.Int64
	cc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/provider/v1/models" || r.Header.Get("Authorization") != "Bearer sk-test-on" {
			t.Errorf("%s %s with %s", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		lists.Add(1)
		_, _ = w.Write([]byte(`{"data":[{"id":"zai-org/GLM-5.4"}]}`))
	}))
	defer cc.Close()
	zen := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"new-model","cost":{"text":{"input":{"price":7,"cache":{"read":0.7}},"output":{"price":9}}}}]}`))
	}))
	defer zen.Close()
	t.Cleanup(func() {
		config.SetLiveFacts(config.ProviderOpenCode, nil)
		pricing.SetLiveCatalog(config.ProviderOpenCode, nil)
	})
	client := upstream.New(zen.URL)
	client.SetCatalogDir(t.TempDir())
	command := upstream.NewCommandClient(cc.URL)
	reg := accounts.NewRegistry(client, command)
	reg.AddKnown("off", "sk-test-off", false, config.ProviderCommandCode)
	reg.AddKnown("on", "sk-test-on", true, config.ProviderCommandCode)
	srv := New(Options{Client: client, Command: command, Accounts: reg, Live: config.NewLiveConfig(config.New()).Get, Bus: NewEventBus()})
	models, _ := srv.buildOpencodeModels(context.Background())
	if len(models) != 2 || models[0].InputUSD != 7 || models[0].OutputUSD != 9 || models[0].CacheReadUSD != 0.7 {
		t.Errorf("models = %+v", models)
	}
	if models[1].ID != "commandcode/zai-org/GLM-5.4" || models[1].InputUSD != 1.4 {
		t.Errorf("Command Code's model = %+v", models[1])
	}
	_, _ = srv.buildOpencodeModels(context.Background())
	if lists.Load() != 1 {
		t.Errorf("the list was read %d times", lists.Load())
	}
}
