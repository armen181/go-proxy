package proxy

import (
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
)

// estimateCost computes the estimated USD cost of a request's tokens using the
// per-model price table. It mirrors config.PriceTable.EstimateTokensToUSD:
//
//	cost = input/1M*In + output/1M*Out + cacheRead/1M*CacheRead +
//	       cacheWrite/1M*CacheWrite
//
// store.Tokens carries a single Cached bucket (the parsed usage merges cache
// reads and cache writes), so cached tokens are priced at the CacheRead rate —
// cache writes are a rare subset and treating them at the read rate keeps the
// estimate conservative without double-counting.
//
// When prices is nil or empty the built-in default table is used. Unknown
// models fall back to a conservative flat estimate ((input+output)/1M * $0.5).
// Estimator-only data (Section 5.5) — never used for upstream routing.
func estimateCost(model string, tokens store.Tokens, prices config.PriceTable) float64 {
	if len(prices) == 0 {
		prices = config.DefaultPriceTable()
	}
	row, ok := prices[model]
	if !ok {
		return float64(tokens.Input+tokens.Output) / 1_000_000 * 0.5
	}
	perM := 1_000_000.0
	return float64(tokens.Input)/perM*row.In +
		float64(tokens.Output)/perM*row.Out +
		float64(tokens.Cached)/perM*row.CacheRead
}
