package upstream

import (
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/peak"
	"github.com/goproxy/goproxy-core/internal/pricing"
	"github.com/goproxy/goproxy-core/internal/store"
)

// installCatalogPrices feeds a decoded fixture catalog through the same sink
// the catalog stores use, and removes both live layers when the test ends.
func installCatalogPrices(t *testing.T, cat *Catalog) {
	t.Helper()
	setLiveFactsSink(cat.Provider)(cat)
	t.Cleanup(func() {
		config.SetLiveFacts(cat.Provider, nil)
		pricing.SetLiveCatalog(cat.Provider, nil)
	})
}

func TestCatalogPricesReachThePricer(t *testing.T) {
	cat := decodeFixture(t, "models_v2.json", config.ProviderOpenCode)
	installCatalogPrices(t, cat)
	pr := pricing.Pricer{Prices: pricing.Table(nil), Peak: peak.DeepSeek()}
	mon0230 := time.Date(2026, 12, 14, 2, 30, 0, 0, time.UTC)
	mon0500 := time.Date(2026, 12, 14, 5, 0, 0, 0, time.UTC)

	// Context tier: gpt-5.6-luna input above 272K is 0.40 per 1M.
	_, charged, known := pr.Cost(config.ProviderOpenCode, "gpt-5.6-luna", store.Tokens{Input: 300_000}, mon0500)
	if !known || !nearEq(charged, 0.12) {
		t.Fatalf("gpt-5.6-luna 300k input charged %v known %v; want 0.12", charged, known)
	}
	// Time multiplier: deepseek-v4.1-flash output doubles at Monday 02:30 UTC
	// and is list price at 05:00 UTC; the catalog's factor, not the built-in one.
	_, charged, _ = pr.Cost(config.ProviderOpenCode, "deepseek-v4.1-flash", store.Tokens{Output: 1_000_000}, mon0230)
	if !nearEq(charged, 1.2) {
		t.Fatalf("deepseek-v4.1-flash peak output charged %v; want 1.2", charged)
	}
	_, charged, _ = pr.Cost(config.ProviderOpenCode, "deepseek-v4.1-flash", store.Tokens{Output: 1_000_000}, mon0500)
	if !nearEq(charged, 0.6) {
		t.Fatalf("deepseek-v4.1-flash off-peak output charged %v; want 0.6", charged)
	}
}

func TestCatalogPricesUnknownEntryIsNotPriced(t *testing.T) {
	cat := &Catalog{Provider: config.ProviderOpenCode, Models: []CatalogModel{{ID: "no-price-model"}}}
	installCatalogPrices(t, cat)
	pr := pricing.Pricer{Prices: pricing.Table(nil), Peak: peak.DeepSeek()}
	if _, _, known := pr.Cost(config.ProviderOpenCode, "no-price-model", store.Tokens{Output: 1000}, time.Now()); known {
		t.Fatal("a catalog entry without a price sheet must fall back to the table (unknown here)")
	}
}

func nearEq(a, b float64) bool {
	d := a - b
	return d < 1e-9 && d > -1e-9
}
