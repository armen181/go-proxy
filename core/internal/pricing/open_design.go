package pricing

import (
	_ "embed"
	"encoding/json"
	"errors"
	"math"
	"sync"

	"github.com/goproxy/goproxy-core/internal/config"
)

// Open-Design bills one call like this (its console's usage detail, checked
// against a call of 2026-12-23):
//
//	list price   = fresh input × input + output × output + cache read × cacheRead
//	               + cache write × cacheWrite, rounded up to a whole credit
//	plan credits = list price × the model's multiplier, rounded up again
//
// 1 credit is $0.0001. The unit prices come from its public price list (no
// login, no key); the multipliers are published only on
// open-design.ai/model-credits (see openDesignPlanModels).

// openDesignCreditsPerUSD converts dollars into Coding Plan credits.
const openDesignCreditsPerUSD = 10000

//go:embed open_design_prices.json
var openDesignShippedPrices []byte

// openDesignRate is one model's published price sheet, USD per 1M tokens. A
// price of 0 for the cache means "not published": it costs the input price.
type openDesignRate struct {
	In, Out, CacheRead, CacheWrite float64
	// Above LongAbove input tokens the whole call uses Long (0 = never).
	LongAbove int
	Long      *openDesignRate
}

func (r openDesignRate) at(inputTokens int) openDesignRate {
	if r.Long != nil && inputTokens > r.LongAbove {
		return *r.Long
	}
	return r
}

var (
	openDesignMu      sync.RWMutex
	openDesignRates   = shippedOpenDesignRates()
	errNoODModelPrice = errors.New("no usable model price in the Open-Design price list")
)

func shippedOpenDesignRates() map[string]openDesignRate {
	rates, err := parseOpenDesignPrices(openDesignShippedPrices)
	if err != nil {
		panic("pricing: shipped Open-Design prices: " + err.Error())
	}
	return rates
}

// SetOpenDesignPrices installs a live answer of Open-Design's public price
// list over the shipped one and returns how many models it prices. An answer
// without a usable price changes nothing; nil goes back to the shipped list.
func SetOpenDesignPrices(body []byte) (int, error) {
	if body == nil {
		installOpenDesignRates(shippedOpenDesignRates())
		return 0, nil
	}
	live, err := parseOpenDesignPrices(body)
	if err != nil {
		return 0, err
	}
	rates := shippedOpenDesignRates()
	for k, r := range live {
		rates[k] = r
	}
	installOpenDesignRates(rates)
	return len(live), nil
}

func installOpenDesignRates(rates map[string]openDesignRate) {
	openDesignMu.Lock()
	openDesignRates = rates
	openDesignMu.Unlock()
}

// OpenDesignPrice is a model's published price per 1M tokens (its base tier).
type OpenDesignPrice struct{ In, Out, CacheRead, CacheWrite float64 }

// OpenDesignPriceFor returns the published price of an Open-Design model. A
// cache price of 0 is one that Open-Design does not publish.
func OpenDesignPriceFor(model string) (OpenDesignPrice, bool) {
	r, ok := openDesignRateFor(model)
	return OpenDesignPrice{In: r.In, Out: r.Out, CacheRead: r.CacheRead, CacheWrite: r.CacheWrite}, ok
}

// OpenDesignPrices returns the price lookup for Open-Design models: the
// published price, else the row of table with the same model name.
func OpenDesignPrices(table config.PriceTable) func(model string) (OpenDesignPrice, bool) {
	byKey := make(map[string]config.PriceRow, len(table))
	for id, row := range table {
		byKey[ModelKey(id)] = row
	}
	return func(model string) (OpenDesignPrice, bool) {
		if p, ok := OpenDesignPriceFor(model); ok {
			return p, true
		}
		row, ok := byKey[ModelKey(model)]
		return OpenDesignPrice{In: row.In, Out: row.Out, CacheRead: row.CacheRead, CacheWrite: row.CacheWrite}, ok
	}
}

func openDesignRateFor(model string) (openDesignRate, bool) {
	openDesignMu.RLock()
	defer openDesignMu.RUnlock()
	r, ok := openDesignRates[ModelKey(model)]
	return r, ok
}

type wireODPrice struct {
	Input      *float64 `json:"input"`
	Output     *float64 `json:"output"`
	CacheRead  float64  `json:"cacheRead"`
	CacheWrite float64  `json:"cacheWrite"`
}

func (w wireODPrice) rate() (openDesignRate, bool) {
	if w.Input == nil || w.Output == nil {
		return openDesignRate{}, false
	}
	r := openDesignRate{In: *w.Input, Out: *w.Output, CacheRead: w.CacheRead, CacheWrite: w.CacheWrite}
	for _, v := range []float64{r.In, r.Out, r.CacheRead, r.CacheWrite} {
		if v < 0 {
			return openDesignRate{}, false
		}
	}
	return r, true
}

// parseOpenDesignPrices reads GET /api/v1/public/model-prices. Entries in
// another unit or currency, or without a price, are skipped.
func parseOpenDesignPrices(body []byte) (map[string]openDesignRate, error) {
	var doc struct {
		Data []struct {
			Model   string `json:"model"`
			Pricing struct {
				Unit     string `json:"unit"`
				Currency string `json:"currency"`
				wireODPrice
				Long *struct {
					Above int `json:"inputTokensAbove"`
					wireODPrice
				} `json:"longContext"`
			} `json:"pricing"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	out := make(map[string]openDesignRate, len(doc.Data))
	for _, m := range doc.Data {
		key := ModelKey(m.Model)
		if key == "" || m.Pricing.Unit != "1m_tokens" || m.Pricing.Currency != "USD" {
			continue
		}
		r, ok := m.Pricing.rate()
		if !ok {
			continue
		}
		if l := m.Pricing.Long; l != nil && l.Above > 0 {
			if long, ok := l.rate(); ok {
				r.LongAbove, r.Long = l.Above, &long
			}
		}
		out[key] = r
	}
	if len(out) == 0 {
		return nil, errNoODModelPrice
	}
	return out, nil
}

// wholeCreditsUSD rounds dollars up to a whole number of credits. The small
// rounding first keeps an exact amount from going up by float noise.
func wholeCreditsUSD(usd float64) float64 {
	credits := math.Ceil(math.Round(usd*openDesignCreditsPerUSD*1e6) / 1e6)
	return credits / openDesignCreditsPerUSD
}
