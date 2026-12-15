// Package pricing turns a request's tokens into money: the model's list
// price (fresh input, cached input and output priced separately, DeepSeek
// peak-hour doubling where the provider charges it) and what the provider
// counts against a plan (Open-Design's per-model credit multipliers).
// Estimator data: the providers' own usage readings stay authoritative.
package pricing

import (
	"strings"
	"sync"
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

// openDesignPlan is one Open-Design Coding Plan model (open-design.ai/
// model-credits, 2026-12-14): every entry is included in the Go plan. Keys
// are ModelKey-normalized ids. Multiplier is the calibrated credits-per-dollar
// value GoProxy charges with; Published is the marketing value when it
// differs (0 = same). V4.1 Flash is calibrated, not the published 0.5x: on
// 2026-12-15 three Go windows showed used credits = list price here x 10,000
// (+-3%), i.e. charged at list price.
type openDesignPlan struct {
	Name       string
	Multiplier float64
	Published  float64
}

var openDesignPlanModels = map[string]openDesignPlan{
	"deepseekv41flash1214":     {"DeepSeek V4.1 Flash", 1, 0},
	"deepseekv41flash":         {"DeepSeek V4.1 Flash", 1, 0.5},
	"deepseekv41flasheco":      {"DeepSeek V4.1 Flash Eco", 0.27, 0},
	"deepseekv4flash":          {"DeepSeek V4 Flash", 1, 0},
	"deepseekv4flashvisionexp": {"DeepSeek V4 Flash Vision Exp", 1, 0},
	"deepseekv4pro":            {"DeepSeek V4 Pro", 1, 0},
	"claudehaiku55":            {"Claude Haiku 5.5", 4, 0},
	"gpt6luna":                 {"GPT-6 Luna", 4, 0},
	"mimov26flash":             {"MiMo V2.6 Flash", 4, 0},
	"mimov26pro":               {"MiMo V2.6 Pro", 4, 0},
	"minimaxm4":                {"MiniMax M4", 1, 0},
	"minimaxm31flash":          {"MiniMax M3.1 Flash", 1, 0},
	"hunyuan4flash":            {"Hunyuan 4 Flash", 1, 0},
	"hy4preview":               {"Hy4 Preview", 1, 0},
	"glm53flash":               {"GLM-5.3 Flash", 1, 0},
	"kimik27code":              {"Kimi K2.7 Code", 1, 0},
}

// ModelKey is the cross-provider model identity used for plan and price
// matching: the vendor prefix (after the last "/") dropped, lowercased, and
// every non-alphanumeric removed, so "open-design/DeepSeek-V4.1 Flash" and
// "deepseek-v4.1-flash" share one key.
func ModelKey(model string) string {
	if i := strings.LastIndexByte(model, '/'); i >= 0 {
		model = model[i+1:]
	}
	var b strings.Builder
	for _, r := range strings.ToLower(model) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// openDesignPlanFor looks up the Coding Plan entry for a model id.
func openDesignPlanFor(model string) (openDesignPlan, bool) {
	p, ok := openDesignPlanModels[ModelKey(model)]
	return p, ok
}

// InOpenDesignPlan reports whether an Open-Design model is included in the
// Go plan (every Coding Plan model is).
func InOpenDesignPlan(model string) bool {
	_, ok := openDesignPlanFor(model)
	return ok
}

// OpenDesignDisplayName is the published display name of a Coding Plan model
// ("" when the model is not in the plan).
func OpenDesignDisplayName(model string) string {
	p, _ := openDesignPlanFor(model)
	return p.Name
}

// OpenDesignPublishedMultiplier returns the published (marketing) multiplier
// when it differs from the calibrated one that GoProxy charges with.
func OpenDesignPublishedMultiplier(model string) (float64, bool) {
	p, ok := openDesignPlanFor(model)
	if !ok || p.Published == 0 {
		return 0, false
	}
	return p.Published, true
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
		if p, ok := openDesignPlanFor(model); ok {
			return p.Multiplier
		}
	}
	return 1
}

// LiveRate is one live price point, per 1M tokens.
type LiveRate struct {
	Price, CacheRead, CacheWrite float64
}

// LivePrice is a model's live catalog price for one request: the input and
// output rates at the request's context tier, and the time factor. Factor 0
// means the catalog publishes no multiplier, so the built-in peak rule applies.
type LivePrice struct {
	Input, Output LiveRate
	Factor        float64
}

// LiveSource prices a model from a live provider catalog. contextTokens is
// the request's input (context) size and at its time. ok is false when the
// catalog has no price for the model.
type LiveSource func(model string, contextTokens int, at time.Time) (LivePrice, bool)

var (
	liveMu      sync.RWMutex
	liveCatalog = map[config.ProviderKind]LiveSource{}
)

// SetLiveCatalog installs (or, with nil, removes) the live price source of one
// provider. The catalog stores call it on every successful refresh.
func SetLiveCatalog(p config.ProviderKind, s LiveSource) {
	liveMu.Lock()
	defer liveMu.Unlock()
	if s == nil {
		delete(liveCatalog, p)
		return
	}
	liveCatalog[p] = s
}

func liveFor(p config.ProviderKind, model string, contextTokens int, at time.Time) (LivePrice, bool) {
	liveMu.RLock()
	src := liveCatalog[p]
	liveMu.RUnlock()
	if src == nil {
		return LivePrice{}, false
	}
	return src(model, contextTokens, at)
}

// peakFactor is the built-in DeepSeek peak doubling for a provider and model.
func (p Pricer) peakFactor(provider config.ProviderKind, model string, at time.Time) float64 {
	if peakProviders[provider] && p.Peak.Applies(model) {
		if active, _ := p.Peak.Active(at); active {
			return 2
		}
	}
	return 1
}

// Cost returns the list-price value of the tokens and the amount the
// provider charges against the plan. The live catalog price is consulted
// first (its context tier from the request's input tokens; its multiplier
// replaces the built-in peak doubling), then the price table. known is false
// (and both are 0) when neither has a price: an unknown price is not guessed.
func (p Pricer) Cost(provider config.ProviderKind, model string, t store.Tokens, at time.Time) (list, charged float64, known bool) {
	var in, out, cacheRead, cacheWrite float64
	if lp, ok := liveFor(provider, model, t.Input, at); ok {
		factor := lp.Factor
		if factor == 0 {
			factor = p.peakFactor(provider, model, at)
		}
		in, out = lp.Input.Price*factor, lp.Output.Price*factor
		cacheRead, cacheWrite = lp.Input.CacheRead, lp.Input.CacheWrite
	} else {
		row, ok := p.Prices[model]
		if !ok {
			return 0, 0, false
		}
		factor := p.peakFactor(provider, model, at)
		in, out = row.In*factor, row.Out*factor
		cacheRead, cacheWrite = row.CacheRead, row.CacheWrite
	}
	fresh := t.Input - t.Cached - t.CacheWrite
	if fresh < 0 {
		fresh = 0
	}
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
