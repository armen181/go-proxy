package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
