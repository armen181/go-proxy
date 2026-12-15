// Package pricing turns a request's tokens into money: the model's list
// price (fresh input, cached input and output priced separately, DeepSeek
// peak-hour doubling where the provider charges it) and what the provider
// counts against a plan (Open-Design's per-model credit multipliers).
// Estimator data: the providers' own usage readings stay authoritative.
package pricing

import (
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/peak"
	"github.com/goproxy/goproxy-core/internal/store"
)

// Pricer prices requests from a price table and the DeepSeek peak schedule.
type Pricer struct {
	Prices config.PriceTable
	Peak   peak.Schedule
}

// peakProviders charge DeepSeek models double during peak hours (OpenCode Go
// catalog; Command Code GOAT peak prices). Open-Design publishes no standing
// peak pricing.
var peakProviders = map[config.ProviderKind]bool{
	config.ProviderOpenCode:    true,
	config.ProviderCommandCode: true,
}

// openDesignMultipliers are Open-Design's Coding Plan credit multipliers
// (open-design.ai/model-credits, 2026-12-14). V4.1 Flash is calibrated, not
// the published 0.5x: on 2026-12-15 three Go windows showed used credits =
// list price here x 10,000 (+-3%), i.e. charged at list price.
// deepseek-v4.1-flash is served as the 1214 build.
var openDesignMultipliers = map[string]float64{
	"deepseek-v4.1-flash-1214":     1,
	"deepseek-v4.1-flash":          1,
	"deepseek-v4.1-flash-eco":      0.27,
	"deepseek-v4-flash":            1,
	"deepseek-v4-flash-vision-exp": 1,
	"deepseek-v4-pro":              1,
}

// openDesignCreditsPerUSD converts a charged dollar into Open-Design Coding
// Plan credits (1 credit = $0.0001; calibrated 2026-12-15).
const openDesignCreditsPerUSD = 10000

// Credits converts a charged amount into the provider's plan credits (0 when
// the provider does not count in credits).
func Credits(provider config.ProviderKind, charged float64) float64 {
	if provider == config.ProviderOpenDesign {
		return charged * openDesignCreditsPerUSD
	}
	return 0
}

// Multiplier is how many plan credits a provider counts per dollar of list
// price for model (1 when the provider has no multipliers).
func Multiplier(provider config.ProviderKind, model string) float64 {
	if provider == config.ProviderOpenDesign {
		if m, ok := openDesignMultipliers[model]; ok {
			return m
		}
	}
	return 1
}

// Cost returns the list-price value of the tokens and the amount the
// provider charges against the plan. known is false (and both are 0) when
// the model has no price row: an unknown price is not guessed.
func (p Pricer) Cost(provider config.ProviderKind, model string, t store.Tokens, at time.Time) (list, charged float64, known bool) {
	row, ok := p.Prices[model]
	if !ok {
		return 0, 0, false
	}
	in, out := row.In, row.Out
	if peakProviders[provider] && p.Peak.Applies(model) {
		if active, _ := p.Peak.Active(at); active {
			in, out = in*2, out*2
		}
	}
	fresh := t.Input - t.Cached - t.CacheWrite
	if fresh < 0 {
		fresh = 0
	}
	cacheRead, cacheWrite := row.CacheRead, row.CacheWrite
	if cacheRead == 0 {
		cacheRead = in
	}
	if cacheWrite == 0 {
		cacheWrite = in
	}
	const perM = 1_000_000.0
	list = float64(fresh)/perM*in + float64(t.Cached)/perM*cacheRead +
		float64(t.CacheWrite)/perM*cacheWrite + float64(t.Output)/perM*out
	return list, list * Multiplier(provider, model), true
}

// Table is the built-in price table overlaid with the configured one, so
// rows added in a newer build exist even when config.json carries an older
// copy of the table.
func Table(configured config.PriceTable) config.PriceTable {
	t := config.DefaultPriceTable()
	for k, v := range configured {
		t[k] = v
	}
	return t
}
