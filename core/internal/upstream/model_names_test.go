package upstream

import (
	"os"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/pricing"
)

// A list that was read says which models the provider has and what their ids
// stand for. Facts and prices of another build's name are found through it.
func TestCatalogFillsModelNames(t *testing.T) {
	t.Cleanup(func() {
		config.SetLiveFacts(config.ProviderOpenCode, nil)
		config.SetModelNames(config.ProviderOpenCode, nil)
		pricing.SetLiveCatalog(config.ProviderOpenCode, nil)
	})
	f, err := os.Open("../../testdata/models_v2.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cat, err := DecodeCatalog(f, config.ProviderOpenCode, nil)
	if err != nil {
		t.Fatal(err)
	}
	setLiveFactsSink(config.ProviderOpenCode)(cat)
	var unsupported, dated CatalogModel
	for _, m := range cat.Models {
		if m.Type != "chat" || factsOfModel(m, "").Unsupported {
			unsupported = m
		}
		if plain := config.PlainModelName(m.CanonicalID); plain != m.CanonicalID && plain[len(plain)-len(m.ID):] == m.ID && m.Cost != nil {
			dated = m
		}
	}
	if unsupported.ID == "" || dated.ID == "" {
		t.Fatalf("the recorded list has no such models: %q, %q", unsupported.ID, dated.ID)
	}
	if _, has, known := config.ModelIDOn(config.ProviderOpenCode, unsupported.ID); has || !known {
		t.Errorf("%s cannot answer a chat, but the provider counts as having it", unsupported.ID)
	}
	if id, _, _ := config.ModelIDOn(config.ProviderOpenCode, dated.CanonicalID); id != dated.ID {
		t.Errorf("%s is %q, want %q", dated.CanonicalID, id, dated.ID)
	}
	if got, want := config.FactsFor(config.ProviderOpenCode, dated.CanonicalID), config.FactsFor(config.ProviderOpenCode, dated.ID); got.ContextWindow != want.ContextWindow || want.ContextWindow == 0 {
		t.Errorf("facts of %s = %+v, want %+v", dated.CanonicalID, got, want)
	}
	got, ok := pricing.SheetFor(config.ProviderOpenCode, dated.CanonicalID, nil)
	want, _ := pricing.SheetFor(config.ProviderOpenCode, dated.ID, nil)
	if !ok || got != want || got.In == 0 {
		t.Errorf("price of %s = %+v, want %+v", dated.CanonicalID, got, want)
	}
}
