package config

// CurrentPricesVersion is the shipped-price revision. Version 1 corrected the
// DeepSeek rows (V4 Pro, V4 Flash). Normalize drops stored rows that still
// equal the superseded shipped values, so an upgraded config picks up the
// built-in row again; any other stored row is an operator edit and is kept.
const CurrentPricesVersion = 1

// supersededPriceRows are the shipped rows replaced at a PricesVersion bump.
var supersededPriceRows = PriceTable{
	"deepseek-v4-pro":   {Model: "deepseek-v4-pro", In: 0.435, Out: 0.87, CacheRead: 0.003625, U: 15},
	"deepseek-v4-flash": {Model: "deepseek-v4-flash", In: 0.14, Out: 0.28, CacheRead: 0.0028, U: 60},
}

// dropShippedPriceRows removes rows that equal a superseded shipped row.
func dropShippedPriceRows(t PriceTable) {
	for model, old := range supersededPriceRows {
		if row, ok := t[model]; ok && row == old {
			delete(t, model)
		}
	}
}

// builtinPriceTable is the built-in per-model price table from Section 12 of
// ARCHITECTURE.md (per-1M-token USD; U = monthly usage allowance embedded per
// model). It ships as config so it can be updated without a release. It is
// estimator-only data — the upstream /usage percent is always authoritative.
var builtinPriceTable = PriceTable{
	"grok-4.5":          {Model: "grok-4.5", In: 2.00, Out: 6.00, CacheRead: 0.30, U: 15},
	"gpt-5.6-luna":      {Model: "gpt-5.6-luna", In: 0.20, Out: 1.20, CacheRead: 0.02, CacheWrite: 0.25, U: 15},
	"glm-5.3":           {Model: "glm-5.3", In: 1.40, Out: 4.40, CacheRead: 0.26, U: 15},
	"glm-5.2":           {Model: "glm-5.2", In: 1.40, Out: 4.40, CacheRead: 0.26, U: 60},
	"glm-5.1":           {Model: "glm-5.1", In: 1.40, Out: 4.40, CacheRead: 0.26, U: 60},
	"kimi-k3":           {Model: "kimi-k3", In: 3.00, Out: 15.00, CacheRead: 0.30, U: 15},
	"kimi-k2.7-code":    {Model: "kimi-k2.7-code", In: 0.95, Out: 4.00, CacheRead: 0.19, U: 60},
	"kimi-k2.6":         {Model: "kimi-k2.6", In: 0.95, Out: 4.00, CacheRead: 0.16, U: 60},
	"kimi-k2.5":         {Model: "kimi-k2.5", In: 0.95, Out: 4.00, CacheRead: 0.16, U: 60},
	"mimo-v2.5":         {Model: "mimo-v2.5", In: 0.14, Out: 0.28, CacheRead: 0.0028, U: 60},
	"mimo-v2.5-pro":     {Model: "mimo-v2.5-pro", In: 0.435, Out: 0.87, CacheRead: 0.003625, U: 15},
	"minimax-m3":        {Model: "minimax-m3", In: 0.30, Out: 1.20, CacheRead: 0.06, U: 60},
	"minimax-m2.7":      {Model: "minimax-m2.7", In: 0.30, Out: 1.20, CacheRead: 0.06, CacheWrite: 0.375, U: 60},
	"minimax-m2.5":      {Model: "minimax-m2.5", In: 0.30, Out: 1.20, CacheRead: 0.06, CacheWrite: 0.375, U: 60},
	"qwen3.8-max":       {Model: "qwen3.8-max", In: 2.00, Out: 6.00, CacheRead: 0.25, CacheWrite: 2.50, U: 15},
	"qwen3.7-max":       {Model: "qwen3.7-max", In: 2.50, Out: 7.50, CacheRead: 0.50, CacheWrite: 3.125, U: 60},
	"qwen3.7-plus":      {Model: "qwen3.7-plus", In: 0.40, Out: 1.60, CacheRead: 0.04, CacheWrite: 0.50, U: 60},
	"qwen3.6-plus":      {Model: "qwen3.6-plus", In: 0.50, Out: 3.00, CacheRead: 0.05, CacheWrite: 0.625, U: 60},
	"deepseek-v4-pro":   {Model: "deepseek-v4-pro", In: 0.66, Out: 1.98, CacheRead: 0.022, U: 15},
	"deepseek-v4-flash": {Model: "deepseek-v4-flash", In: 0.15, Out: 0.60, CacheRead: 0.003, U: 60},
	// DeepSeek V4.1 Flash (+ the 1214 build Open-Design serves it as):
	// list prices from the Command Code GOAT catalog; peak hours double
	// input/output where the provider charges peak (see internal/pricing).
	"deepseek-v4.1-flash":          {Model: "deepseek-v4.1-flash", In: 0.15, Out: 0.60, CacheRead: 0.003, U: 60},
	"deepseek-v4.1-flash-1214":     {Model: "deepseek-v4.1-flash-1214", In: 0.15, Out: 0.60, CacheRead: 0.003, U: 60},
	"deepseek-v4-flash-vision-exp": {Model: "deepseek-v4-flash-vision-exp", In: 0.14, Out: 0.28, CacheRead: 0.0028, U: 60},
	"hy3":                          {Model: "hy3", In: 0.14, Out: 0.58, CacheRead: 0.035, U: 60},
}

// DefaultPriceTable returns a fresh copy of the built-in table. The built-in
// table itself is read-only (package-level, built once), so callers that
// mutate their copy never affect other requests.
func DefaultPriceTable() PriceTable {
	out := make(PriceTable, len(builtinPriceTable))
	for k, v := range builtinPriceTable {
		out[k] = v
	}
	return out
}

// EstimateTokensToUSD converts a token count for a model into an approximate
// USD cost using the price table. It is display-only (Section 5.5).
func (t PriceTable) EstimateTokensToUSD(model string, inTokens, outTokens, cacheRead, cacheWrite int) float64 {
	row, ok := t[model]
	if !ok {
		// Unknown model: fall back to a conservative flat estimate.
		return float64(inTokens+outTokens) / 1_000_000 * 0.5
	}
	perM := 1_000_000.0
	return float64(inTokens)/perM*row.In +
		float64(outTokens)/perM*row.Out +
		float64(cacheRead)/perM*row.CacheRead +
		float64(cacheWrite)/perM*row.CacheWrite
}
