package pricing

import (
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
)

// One call from the owner's Open-Design console (2026-12-23): 398 input,
// 208 output, 524,288 cache read; billed list price $0.0036, multiplier 0.42,
// actual Plan credits used $0.0016. Both are rounded up to whole credits
// ($0.0001): the unrounded list price is $0.003515.
func TestOpenDesignBillsLikeItsConsole(t *testing.T) {
	call := store.Tokens{Input: 398 + 524_288, Cached: 524_288, Output: 208}
	for _, model := range []string{"deepseek-v4.1-flash-1214", "deepseek-v4.1-flash", "open-design/deepseek-v4.1-flash"} {
		list, charged, known := pricer().Cost(config.ProviderOpenDesign, model, call, offPeakTime)
		if !known || !near(list, 0.0036) || !near(charged, 0.0016) {
			t.Errorf("%s: list %v charged %v known %v; want 0.0036, 0.0016", model, list, charged, known)
		}
		if got := Credits(config.ProviderOpenDesign, charged); !near(got, 16) {
			t.Errorf("%s: credits = %v, want 16", model, got)
		}
	}
	// The same call elsewhere keeps that provider's own price, unrounded.
	list, _, _ := pricer().Cost(config.ProviderOpenCode, "deepseek-v4.1-flash", call, offPeakTime)
	if !near(list, 0.001757364) {
		t.Errorf("opencode list = %v, want 0.001757364", list)
	}
}

// An amount that is exactly a whole number of credits is not rounded up by
// floating-point noise.
func TestOpenDesignWholeCreditsStay(t *testing.T) {
	// 1M output × $1.20 = 12,000 credits; × 0.42 = 5,040.
	list, charged, _ := pricer().Cost(config.ProviderOpenDesign, "deepseek-v4.1-flash-1214", store.Tokens{Output: 1_000_000}, offPeakTime)
	if !near(list, 1.2) || !near(charged, 0.504) {
		t.Fatalf("list %v charged %v, want 1.2 and 0.504", list, charged)
	}
	// 1,000 input tokens are exactly 3 credits, so k thousand are 3k.
	for k := 1; k <= 3000; k++ {
		list, _, _ := pricer().Cost(config.ProviderOpenDesign, "deepseek-v4.1-flash-1214", store.Tokens{Input: 1000 * k}, offPeakTime)
		if got := Credits(config.ProviderOpenDesign, list); got != float64(3*k) {
			t.Fatalf("%d input tokens = %v credits, want exactly %d", 1000*k, got, 3*k)
		}
	}
	list, charged, _ = pricer().Cost(config.ProviderOpenDesign, "deepseek-v4.1-flash-1214", store.Tokens{}, offPeakTime)
	if list != 0 || charged != 0 {
		t.Fatalf("no tokens cost %v / %v, want 0", list, charged)
	}
}

// Cache writes without a published price cost the input price; a published
// one is used, and a long request uses the long-context prices for all of it.
func TestOpenDesignCacheWriteAndLongContext(t *testing.T) {
	list, _, _ := pricer().Cost(config.ProviderOpenDesign, "deepseek-v4.1-flash-1214", store.Tokens{Input: 1_000_000, CacheWrite: 1_000_000}, offPeakTime)
	if !near(list, 0.30) {
		t.Errorf("cache write without a price = %v, want the input price 0.30", list)
	}
	// claude-haiku-5.5: 0.1/0.5, write 0.125; above 100,000 input 0.5/2.5.
	list, charged, _ := pricer().Cost(config.ProviderOpenDesign, "claude-haiku-5.5", store.Tokens{Input: 100_000, CacheWrite: 100_000}, offPeakTime)
	if !near(list, 0.0125) || !near(charged, 0.05) {
		t.Errorf("haiku write = %v charged %v, want 0.0125 and 0.05 (4x)", list, charged)
	}
	list, _, _ = pricer().Cost(config.ProviderOpenDesign, "claude-haiku-5.5", store.Tokens{Input: 200_000, Output: 100_000}, offPeakTime)
	if !near(list, 0.35) {
		t.Errorf("haiku long = %v, want 0.35 (200K × 0.5 + 100K × 2.5)", list)
	}
}

// The live public list replaces the shipped one; a broken answer does not.
func TestOpenDesignLivePrices(t *testing.T) {
	t.Cleanup(func() { _, _ = SetOpenDesignPrices(nil) })
	call := store.Tokens{Input: 1_000_000}
	price := func(model string) float64 {
		list, _, _ := pricer().Cost(config.ProviderOpenDesign, model, call, offPeakTime)
		return list
	}
	n, err := SetOpenDesignPrices([]byte(`{"data":[
		{"model":"deepseek-v4.1-flash-1214","pricing":{"unit":"1m_tokens","currency":"USD","input":0.2,"output":1}},
		{"model":"euro-model","pricing":{"unit":"1m_tokens","currency":"EUR","input":9,"output":9}},
		{"model":"negative","pricing":{"unit":"1m_tokens","currency":"USD","input":-1,"output":9}},
		{"model":"brand-new","pricing":{"unit":"1m_tokens","currency":"USD","input":3,"output":4}}]}`))
	if err != nil || n != 2 {
		t.Fatalf("SetOpenDesignPrices = %d, %v; want 2 usable prices", n, err)
	}
	if got := price("deepseek-v4.1-flash-1214"); !near(got, 0.2) {
		t.Errorf("live price = %v, want 0.2", got)
	}
	if got := price("brand-new"); !near(got, 3) {
		t.Errorf("new model = %v, want 3", got)
	}
	// Not in the live answer: the shipped price stays.
	if got := price("deepseek-v4-pro"); !near(got, 1.32) {
		t.Errorf("model missing from the live list = %v, want the shipped 1.32", got)
	}
	for _, bad := range []string{``, `<html>`, `{"data":[]}`, `{"data":[{"model":"x","pricing":{"unit":"request","currency":"USD","input":1,"output":1}}]}`} {
		if _, err := SetOpenDesignPrices([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if got := price("deepseek-v4.1-flash-1214"); !near(got, 0.2) {
		t.Errorf("a broken answer changed the price to %v", got)
	}
}

// An hourly summary row holds many calls: the tier and the rounding follow
// the average call. Priced as one call, ten calls of 50K input would cross the
// 100K long-context limit and cost five times as much.
func TestCostOfASummaryRow(t *testing.T) {
	sum := store.Tokens{Input: 500_000}
	list, charged, _ := pricer().CostOf(config.ProviderOpenDesign, "claude-haiku-5.5", sum, 10, offPeakTime)
	if !near(list, 0.05) || !near(charged, 0.2) {
		t.Errorf("ten calls = list %v charged %v, want 0.05 and 0.2", list, charged)
	}
	// Ten of the owner's calls cost ten times one.
	ten := store.Tokens{Input: 10 * (398 + 524_288), Cached: 10 * 524_288, Output: 2080}
	list, charged, _ = pricer().CostOf(config.ProviderOpenDesign, "deepseek-v4.1-flash-1214", ten, 10, offPeakTime)
	if !near(list, 0.036) || !near(charged, 0.016) {
		t.Errorf("ten console calls = list %v charged %v, want 0.036 and 0.016", list, charged)
	}
	one, _, _ := pricer().CostOf(config.ProviderOpenDesign, "claude-haiku-5.5", sum, 0, offPeakTime)
	if !near(one, 0.25) {
		t.Errorf("a row without a count = %v, want one long call (0.25)", one)
	}
}
