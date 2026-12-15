package pricing

import (
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
)

// Monday 2026-12-14: 02:30 UTC is inside the DeepSeek peak window, 05:00 UTC
// is not.
var (
	monPeak    = time.Date(2026, 12, 14, 2, 30, 0, 0, time.UTC)
	monOffPeak = time.Date(2026, 12, 14, 5, 0, 0, 0, time.UTC)
)

// withLive installs a live price source for one provider for the duration of
// the test.
func withLive(t *testing.T, p config.ProviderKind, s LiveSource) {
	t.Helper()
	SetLiveCatalog(p, s)
	t.Cleanup(func() { SetLiveCatalog(p, nil) })
}

func TestDeepSeekPeakDoublesBuiltinRow(t *testing.T) {
	out1M := store.Tokens{Output: 1_000_000}
	_, charged, known := pricer().Cost(config.ProviderOpenCode, "deepseek-v4-pro", out1M, monPeak)
	if !known || !near(charged, 3.96) {
		t.Fatalf("peak charged %v known %v; want 3.96", charged, known)
	}
	_, charged, _ = pricer().Cost(config.ProviderOpenCode, "deepseek-v4-pro", out1M, monOffPeak)
	if !near(charged, 1.98) {
		t.Fatalf("off-peak charged %v; want 1.98", charged)
	}
}

// Context tiers: gpt-5.6-luna charges 0.40 input above 272K context.
func TestCatalogContextTierPicksRateByInputTokens(t *testing.T) {
	withLive(t, config.ProviderOpenCode, func(model string, ctx int, at time.Time) (LivePrice, bool) {
		if model != "gpt-5.6-luna" {
			return LivePrice{}, false
		}
		lp := LivePrice{Input: LiveRate{Price: 0.20, CacheRead: 0.02}, Output: LiveRate{Price: 1.20}}
		if ctx > 272000 {
			lp = LivePrice{Input: LiveRate{Price: 0.40, CacheRead: 0.04}, Output: LiveRate{Price: 1.80}}
		}
		return lp, true
	})
	_, charged, known := pricer().Cost(config.ProviderOpenCode, "gpt-5.6-luna", store.Tokens{Input: 300_000}, offPeakTime)
	if !known || !near(charged, 0.12) {
		t.Fatalf("300k input charged %v known %v; want 0.12 (input rate 0.40)", charged, known)
	}
	_, charged, _ = pricer().Cost(config.ProviderOpenCode, "gpt-5.6-luna", store.Tokens{Input: 1_000}, offPeakTime)
	if !near(charged, 0.0002) {
		t.Fatalf("1k input charged %v; want 0.0002 (input rate 0.20)", charged)
	}
}

func TestCatalogFreeModelIsZeroAndKnown(t *testing.T) {
	withLive(t, config.ProviderOpenCode, func(model string, _ int, _ time.Time) (LivePrice, bool) {
		return LivePrice{}, model == "free-model"
	})
	list, charged, known := pricer().Cost(config.ProviderOpenCode, "free-model", tok, offPeakTime)
	if !known || list != 0 || charged != 0 {
		t.Fatalf("free model list %v charged %v known %v; want 0 / 0 / true", list, charged, known)
	}
}

// A catalog multiplier replaces the hard-coded peak doubling.
func TestCatalogMultiplierReplacesPeakDoubling(t *testing.T) {
	withLive(t, config.ProviderOpenCode, func(model string, _ int, _ time.Time) (LivePrice, bool) {
		return LivePrice{
			Input:  LiveRate{Price: 0.66, CacheRead: 0.022},
			Output: LiveRate{Price: 1.98},
			Factor: 1.5,
		}, model == "deepseek-v4-pro"
	})
	out1M := store.Tokens{Output: 1_000_000}
	_, charged, _ := pricer().Cost(config.ProviderOpenCode, "deepseek-v4-pro", out1M, monPeak)
	if !near(charged, 2.97) {
		t.Fatalf("catalog factor 1.5 at peak charged %v; want 2.97 (not doubled)", charged)
	}
}

// A catalog that publishes a multiplier of 1 at peak charges list: no doubling.
func TestCatalogFactorOneAtPeakIsNotDoubled(t *testing.T) {
	withLive(t, config.ProviderOpenCode, func(model string, _ int, _ time.Time) (LivePrice, bool) {
		return LivePrice{Output: LiveRate{Price: 1.98}, Factor: 1}, model == "deepseek-v4-pro"
	})
	_, charged, _ := pricer().Cost(config.ProviderOpenCode, "deepseek-v4-pro", store.Tokens{Output: 1_000_000}, monPeak)
	if !near(charged, 1.98) {
		t.Fatalf("factor 1 at peak charged %v; want 1.98", charged)
	}
}

// Without a catalog multiplier the built-in peak rule stays.
func TestCatalogWithoutMultiplierKeepsPeakRule(t *testing.T) {
	withLive(t, config.ProviderOpenCode, func(model string, _ int, _ time.Time) (LivePrice, bool) {
		return LivePrice{Output: LiveRate{Price: 1.98}}, model == "deepseek-v4-pro"
	})
	_, charged, _ := pricer().Cost(config.ProviderOpenCode, "deepseek-v4-pro", store.Tokens{Output: 1_000_000}, monPeak)
	if !near(charged, 3.96) {
		t.Fatalf("no catalog factor at peak charged %v; want 3.96", charged)
	}
}

// The catalog price is consulted before the built-in row.
func TestCatalogBeatsBuiltinRow(t *testing.T) {
	withLive(t, config.ProviderOpenCode, func(model string, _ int, _ time.Time) (LivePrice, bool) {
		return LivePrice{Output: LiveRate{Price: 5}}, model == "deepseek-v4-pro"
	})
	_, charged, _ := pricer().Cost(config.ProviderOpenCode, "deepseek-v4-pro", store.Tokens{Output: 1_000_000}, monOffPeak)
	if !near(charged, 5) {
		t.Fatalf("catalog output 5 charged %v", charged)
	}
}

// A model the catalog does not price keeps the built-in row.
func TestCatalogMissFallsBackToBuiltinRow(t *testing.T) {
	withLive(t, config.ProviderOpenCode, func(string, int, time.Time) (LivePrice, bool) {
		return LivePrice{}, false
	})
	_, charged, known := pricer().Cost(config.ProviderOpenCode, "mimo-v2.5", store.Tokens{Output: 1_000_000}, monOffPeak)
	if !known || !near(charged, 0.28) {
		t.Fatalf("builtin fallback charged %v known %v; want 0.28", charged, known)
	}
}

// The catalog is per provider: an OpenCode catalog does not price Open-Design.
func TestCatalogIsScopedToItsProvider(t *testing.T) {
	withLive(t, config.ProviderOpenCode, func(string, int, time.Time) (LivePrice, bool) {
		return LivePrice{Output: LiveRate{Price: 5}}, true
	})
	list, _, _ := pricer().Cost(config.ProviderOpenDesign, "mimo-v2.5", store.Tokens{Output: 1_000_000}, monOffPeak)
	if !near(list, 0.28) {
		t.Fatalf("open-design list %v; want the built-in 0.28", list)
	}
}
