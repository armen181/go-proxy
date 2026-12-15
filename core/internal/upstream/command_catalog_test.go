package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// probeCounter serves /alpha/generate probes and counts them per key. A key
// listed in okKeys streams a finish event for every slug; any other key is
// refused by the gateway (403 plan-gated) for every slug.
type probeCounter struct {
	mu     sync.Mutex
	okKeys map[string]bool
	calls  map[string]int
}

func (p *probeCounter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Authorization")
	p.mu.Lock()
	p.calls[key]++
	ok := p.okKeys[key]
	p.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"message":"Model/provider not recognized"}}`))
		return
	}
	var gb struct {
		Params struct {
			Model string `json:"model"`
		} `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&gb)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"type":"start"}` + "\n" + `{"type":"finish","finishReason":"end_turn"}` + "\n"))
}

// TestCommandModelsAllProbesFailReturnsError: when every probe fails,
// ModelsForce reports an error and nothing is cached, so the next call probes
// again instead of serving an empty catalog for 4 h.
func TestCommandModelsAllProbesFailReturnsError(t *testing.T) {
	pc := &probeCounter{okKeys: map[string]bool{}, calls: map[string]int{}}
	srv := httptest.NewServer(pc)
	defer srv.Close()
	c := NewCommandClientWithClient(srv.URL, &http.Client{})

	if _, err := c.ModelsForce(context.Background(), "sk-test-bad"); !errors.Is(err, ErrNoCommandModels) {
		t.Fatalf("ModelsForce err = %v, want ErrNoCommandModels", err)
	}
	before := pc.calls["Bearer sk-test-bad"]
	if _, err := c.Models(context.Background(), "sk-test-bad"); !errors.Is(err, ErrNoCommandModels) {
		t.Fatalf("Models err = %v, want ErrNoCommandModels", err)
	}
	if pc.calls["Bearer sk-test-bad"] == before {
		t.Fatal("empty result was cached: second Models did not re-probe")
	}
}

// TestCommandModelsCachePerKey: the probed catalog is cached per key. A
// successful key's cache is not served to another key.
func TestCommandModelsCachePerKey(t *testing.T) {
	pc := &probeCounter{okKeys: map[string]bool{"Bearer sk-test-a": true}, calls: map[string]int{}}
	srv := httptest.NewServer(pc)
	defer srv.Close()
	c := NewCommandClientWithClient(srv.URL, &http.Client{})

	if _, err := c.ModelsForce(context.Background(), "sk-test-a"); err != nil {
		t.Fatalf("ModelsForce(a): %v", err)
	}
	// Key B was never probed successfully: it must not see key A's catalog.
	if _, err := c.Models(context.Background(), "sk-test-b"); !errors.Is(err, ErrNoCommandModels) {
		t.Fatalf("Models(b) err = %v, want ErrNoCommandModels (key-blind cache?)", err)
	}
	// Key A is served from its own cache without new probes.
	before := pc.calls["Bearer sk-test-a"]
	if models, err := c.Models(context.Background(), "sk-test-a"); err != nil || len(models) == 0 {
		t.Fatalf("Models(a) = %d models, err %v", len(models), err)
	}
	if pc.calls["Bearer sk-test-a"] != before {
		t.Fatal("Models(a) re-probed while its cache was fresh")
	}
}

// TestCheckEntitlementCapturesCatalog: a 200 from /provider/v1/models keeps the
// plan's decoded model list for that key, and a body with no usable models
// keeps nothing.
func TestCheckEntitlementCapturesCatalog(t *testing.T) {
	body := `{"object":"list","data":[{"id":"deepseek/deepseek-v4-flash","owned_by":"commandcode"},{"id":"zai/glm-5.2"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := NewCommandClientWithClient(srv.URL, &http.Client{})
	if _, known := c.CheckEntitlement(context.Background(), "sk-test-cat"); !known {
		t.Fatal("entitlement not known")
	}
	cat := c.ProviderCatalog("sk-test-cat")
	if cat == nil || len(cat.Models) != 2 || cat.Models[0].ID != "deepseek/deepseek-v4-flash" {
		t.Fatalf("ProviderCatalog = %+v, want the two reported models", cat)
	}
	if c.ProviderCatalog("sk-test-other") != nil {
		t.Fatal("catalog leaked to another key")
	}
}
