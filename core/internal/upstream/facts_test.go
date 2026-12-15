package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

func loadFixtureCatalog(t *testing.T, name string) *Catalog {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cat, err := DecodeCatalog(f, config.ProviderOpenCode, nil)
	if err != nil {
		t.Fatal(err)
	}
	return cat
}

func TestCatalogFactsProtocolsAndVision(t *testing.T) {
	src := FactsFromCatalog(loadFixtureCatalog(t, "models_v2.json"))
	check := func(id string) config.Facts {
		t.Helper()
		f, ok := src.Facts(id)
		if !ok {
			t.Fatalf("%s: no facts", id)
		}
		return f
	}
	if f := check("grok-4.7"); len(f.Protocols) != 1 || f.Protocols[0] != config.ProtocolResponses {
		t.Errorf("grok-4.7 protocols = %v", f.Protocols)
	}
	if f := check("minimax-m4"); len(f.Protocols) != 2 || f.Protocols[0] != config.ProtocolChat || f.Protocols[1] != config.ProtocolMessages {
		t.Errorf("minimax-m4 protocols = %v (recommended chat-completions first)", f.Protocols)
	}
	if f := check("gemini-4-argon"); !f.Unsupported || len(f.Protocols) != 0 {
		t.Errorf("gemini-4-argon = %+v, want Unsupported", f)
	}
	if f := check("jev-1.14"); !f.Unsupported {
		t.Errorf("jev-1.14 (systemone only) must be Unsupported: %+v", f)
	}
	if f := check("glm-5.3"); f.Vision == nil || *f.Vision {
		t.Errorf("glm-5.3 must be known text-only, got %v", f.Vision)
	}
	if f := check("deepseek-v4.1-flash"); f.Vision == nil || !*f.Vision {
		t.Errorf("deepseek-v4.1-flash must be vision")
	}
	if f := check("deepseek-v4.1-flash"); f.ContextWindow != 1000000 || f.MaxOutput != 384000 {
		t.Errorf("limits = %d/%d", f.ContextWindow, f.MaxOutput)
	}
	if _, ok := src.Facts("no-such-model"); ok {
		t.Error("unknown model must report no facts")
	}
}

func TestCatalogRefreshWiresLiveFacts(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", "testdata", "models_v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	config.SetLiveFacts(config.ProviderOpenCode, nil)
	t.Cleanup(func() { config.SetLiveFacts(config.ProviderOpenCode, nil) })

	c := NewWithClient(srv.URL, srv.Client())
	c.SetCatalogDir(t.TempDir())
	if _, err := c.Models(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := config.ProtocolFor(config.ProviderOpenCode, "grok-4.7", "/v1/chat/completions")
	if err != nil || got != config.ProtocolResponses {
		t.Fatalf("grok-4.7 over chat = %q, %v; want responses (translate)", got, err)
	}
	if f := config.FactsFor(config.ProviderOpenCode, "grok-4.7"); f.Source == "" || f.Source == "builtin" {
		t.Errorf("Source = %q, want a live label", f.Source)
	}
}

func TestCatalogPersistedCopyLoadsAtBoot(t *testing.T) {
	dir := t.TempDir()
	body, err := os.ReadFile(filepath.Join("..", "..", "testdata", "models_v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "catalog"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "catalog", "opencode.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	config.SetLiveFacts(config.ProviderOpenCode, nil)
	t.Cleanup(func() { config.SetLiveFacts(config.ProviderOpenCode, nil) })

	c := New("")
	c.SetCatalogDir(dir)
	if f := config.FactsFor(config.ProviderOpenCode, "gpt-6-luna"); len(f.Protocols) == 0 || f.Protocols[0] != config.ProtocolResponses {
		t.Fatalf("boot copy not loaded into facts: %+v", f)
	}
}

func TestCommandBuiltinFactsVision(t *testing.T) {
	src := CommandBuiltinFacts()
	f, ok := src.Facts("zai/glm-5.3")
	if !ok || f.Vision == nil || !*f.Vision {
		t.Fatalf("zai/glm-5.3 must be vision-capable in the GOAT builtin: %+v ok=%v", f, ok)
	}
	if f.ContextWindow != 1000000 {
		t.Errorf("context = %d", f.ContextWindow)
	}
	if _, ok := src.Facts("no/such-slug"); ok {
		t.Error("unknown slug must report no facts")
	}
}
