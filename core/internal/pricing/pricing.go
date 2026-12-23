// Package pricing turns a request's tokens into money: the model's list
// price (fresh input, cached input and output priced separately, DeepSeek
// peak-hour doubling where the provider charges it) and what the provider
// counts against a plan (Open-Design's per-model credit multipliers).
// Estimator data: the providers' own usage readings stay authoritative.
package pricing

import (
	"math"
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

// openDesignPlan is one Open-Design Coding Plan model. Keys are
// ModelKey-normalized ids. Multiplier is the "Plan contribution multiplier"
// published on open-design.ai/model-credits: the share of the list price that
// counts against the plan. Read on 2026-12-23; Open-Design calls them
// promotional and changes them (V4.1 Flash went from 0.5 to 0.42).
type openDesignPlan struct {
	Name       string
	Multiplier float64
}

var openDesignPlanModels = map[string]openDesignPlan{
	"deepseekv41flash1214":     {"DeepSeek V4.1 Flash", 0.42},
	"deepseekv41flash":         {"DeepSeek V4.1 Flash", 0.42},
	"deepseekv41flasheco":      {"DeepSeek V4.1 Flash Eco", 0.27},
	"deepseekv41flasheco1214":  {"DeepSeek V4.1 Flash Eco", 0.27},
	"deepseekv4flash":          {"DeepSeek V4 Flash", 1},
	"deepseekv4flashvisionexp": {"DeepSeek V4 Flash Vision Exp", 1},
	"deepseekv4pro":            {"DeepSeek V4 Pro", 1},
	"claudehaiku55":            {"Claude Haiku 5.5", 4},
	"gpt6luna":                 {"GPT-6 Luna", 4},
	"mimov26flash":             {"MiMo V2.6 Flash", 4},
	"mimov26pro":               {"MiMo V2.6 Pro", 4},
	"minimaxm4":                {"MiniMax M4", 1},
	"minimaxm31flash":          {"MiniMax M3.1 Flash", 1},
	"hunyuan4flash":            {"Hunyuan 4 Flash", 1},
	"hy4preview":               {"Hy4 Preview", 1},
	"glm53flash":               {"GLM-5.3 Flash", 1},
	"kimik27code":              {"Kimi K2.7 Code", 1},
	"kimik32flash":             {"Kimi K3.2 Flash", 0.75},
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

// Credits converts a charged amount into the provider's plan credits (0 when
// the provider does not count in credits).
func Credits(provider config.ProviderKind, charged float64) float64 {
	if provider == config.ProviderOpenDesign {
		return math.Round(charged*openDesignCreditsPerUSD*100) / 100
	}
	return 0
}

// Multiplier is the share of model's list price that a provider counts against
// the plan (1 when the provider has no multipliers).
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
	price, ok := src(model, contextTokens, at)
	if !ok {
		// The provider may list the model under another name.
		if id, has, _ := config.ModelIDOn(p, model); has {
			return src(id, contextTokens, at)
		}
	}
	return price, ok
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
// provider charges against the plan. Open-Design has its own published prices
// and rounding (open_design.go). For the others the live catalog price is
// consulted first (its context tier from the request's input tokens; its
// multiplier replaces the built-in peak doubling), then the price table. known
// is false
// (and both are 0) when neither has a price: an unknown price is not guessed.
func (p Pricer) Cost(provider config.ProviderKind, model string, t store.Tokens, at time.Time) (list, charged float64, known bool) {
	return p.CostOf(provider, model, t, 1, at)
}

// CostOf prices the summed tokens of several requests (an hourly summary row).
// What a provider decides per request, the context tier and the rounding,
// follows the average request, never the sum.
func (p Pricer) CostOf(provider config.ProviderKind, model string, t store.Tokens, requests int, at time.Time) (list, charged float64, known bool) {
	requests = max(requests, 1)
	contextTokens := t.Input / requests
	var in, out, cacheRead, cacheWrite float64
	if r, ok := openDesignRateFor(model); ok && provider == config.ProviderOpenDesign {
		r = r.at(contextTokens)
		in, out, cacheRead, cacheWrite = r.In, r.Out, r.CacheRead, r.CacheWrite
	} else if lp, ok := liveFor(provider, model, contextTokens, at); ok {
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
	if provider == config.ProviderOpenDesign {
		n := float64(requests)
		each := wholeCreditsUSD(list / n)
		return each * n, wholeCreditsUSD(each*Multiplier(provider, model)) * n, true
	}
	return list, list, true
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
