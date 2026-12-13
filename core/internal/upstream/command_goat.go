package upstream

// GOAT plan pricing (https://commandcode.ai/docs/plans/goat), verified
// 2026-10-02. The GOAT plan costs $10/month → $70 of credits; per-model
// monthly allowances vary (boosted where Command Code negotiated capacity).
// DeepSeek V4 Pro/Flash/4.1 have off-peak/peak tiers (peak hours 01–04 &
// 06–10 UTC); the displayed price is the off-peak rate with the peak rate
// noted.

// goatModel is one GOAT-plan model with its per-1M-token USD prices and the
// monthly credit allowance embedded on that model.
type goatModel struct {
	Slug       string  // gateway slug (sent as model)
	Name       string  // display name
	Input      float64 // $/1M input
	Output     float64 // $/1M output
	CacheRead  float64 // $/1M cache read
	CacheWrite float64 // $/1M cache write (0 = none)
	// Monthly is the USD credit allowance embedded per model on GOAT
	// ($70/60/47/33/30/20 per the plan page). The GOAT plan's global monthly
	// cap is $70; per-model allowances can be lower.
	Monthly float64
	// PeakInput/PeakOutput are the DeepSeek peak-hour rates (0 for models
	// without peak pricing).
	PeakInput  float64
	PeakOutput float64
}

// goatCatalog is the GOAT-plan model list with official pricing.
var goatCatalog = []goatModel{
	{Slug: "zai/glm-5.3", Name: "GLM-5.3", Input: 1.40, Output: 4.40, CacheRead: 0.26, Monthly: 20},
	// z-ai/glm-5.3-flash is the GLM-5.3 Flash gateway slug (verified live via
	// GET /provider/v1/models; the GOAT docs list it under the z-ai vendor).
	{Slug: "z-ai/glm-5.3-flash", Name: "GLM-5.3 Flash", Input: 0.15, Output: 0.50, CacheRead: 0.03, Monthly: 15},
	{Slug: "google/gemini-3.7-flash", Name: "Gemini 3.7 Flash", Input: 0.75, Output: 3.75, CacheRead: 0.075, CacheWrite: 0.04167, Monthly: 40},
	{Slug: "xai/grok-4.6", Name: "Grok 4.6", Input: 2.00, Output: 6.00, CacheRead: 0.50, Monthly: 20},
	{Slug: "meta/muse-spark-1.2", Name: "Muse Spark 1.2", Input: 1.25, Output: 4.25, CacheRead: 0.15, Monthly: 20},
	{Slug: "meta/muse-spark-1.2-contributor", Name: "Muse Spark 1.2 Contributor", Input: 0.10, Output: 0.20, CacheRead: 0.002, Monthly: 20},
	{Slug: "alibaba/qwen3.8-max", Name: "Qwen 3.8 Max", Input: 2.00, Output: 6.00, CacheRead: 0.25, CacheWrite: 2.50, Monthly: 20},
	{Slug: "deepseek/deepseek-v4-flash", Name: "DeepSeek V4 Flash", Input: 0.15, Output: 0.60, CacheRead: 0.003, Monthly: 60, PeakInput: 0.30, PeakOutput: 1.20},
	// V4.1 Flash is the 1M-context successor and is vision-capable on the
	// gateway; Fast is a separate tier not carried in this catalog.
	{Slug: "deepseek/deepseek-v4.1-flash", Name: "DeepSeek V4.1 Flash", Input: 0.15, Output: 0.60, CacheRead: 0.003, Monthly: 60, PeakInput: 0.30, PeakOutput: 1.20},
	{Slug: "deepseek/deepseek-v4-flash-vision-exp", Name: "DeepSeek V4 Flash Vision Exp", Input: 0.15, Output: 0.60, CacheRead: 0.003, Monthly: 20, PeakInput: 0.30, PeakOutput: 1.20},
	{Slug: "thinkingmachines/inkling-small", Name: "Inkling Small", Input: 0.50, Output: 1.20, CacheRead: 0.10, Monthly: 20},
	{Slug: "alibaba/qwen3.7-flash", Name: "Qwen 3.7 Flash", Input: 0.03, Output: 0.13, CacheRead: 0.006, CacheWrite: 0.038, Monthly: 20},
	{Slug: "poolside/laguna-s-2.1-free", Name: "Laguna S 2.1 (Free)", Input: 0, Output: 0, CacheRead: 0, Monthly: 0},
	{Slug: "thinkingmachines/inkling", Name: "Inkling", Input: 1.00, Output: 4.05, CacheRead: 0.17, Monthly: 20},
	{Slug: "moonshotai/kimi-k3", Name: "Kimi K3", Input: 3.00, Output: 15.00, CacheRead: 0.30, Monthly: 20},
	{Slug: "gpt-5.6-luna", Name: "GPT-5.6 Luna", Input: 0.20, Output: 1.20, CacheRead: 0.02, CacheWrite: 0.25, Monthly: 20},
	{Slug: "xai/grok-4.5", Name: "Grok 4.5", Input: 2.00, Output: 6.00, CacheRead: 0.50, Monthly: 20},
	{Slug: "tencent/hy3", Name: "Tencent Hy3", Input: 0.14, Output: 0.58, CacheRead: 0.035, Monthly: 70},
	{Slug: "zai/glm-5.2-fast", Name: "GLM-5.2 Fast", Input: 3.00, Output: 10.25, CacheRead: 0.50, Monthly: 20},
	{Slug: "zai/glm-5.2", Name: "GLM-5.2", Input: 1.40, Output: 4.40, CacheRead: 0.26, Monthly: 70},
	{Slug: "moonshotai/kimi-k2.7-code-highspeed", Name: "Kimi K2.7 Code HighSpeed", Input: 1.90, Output: 8.00, CacheRead: 0.38, Monthly: 20},
	{Slug: "moonshotai/kimi-k2.7-code", Name: "Kimi K2.7 Code", Input: 0.95, Output: 4.00, CacheRead: 0.19, Monthly: 60},
	{Slug: "nvidia/nemotron-3-ultra-550b-a55b", Name: "Nemotron 3 Ultra 550B", Input: 0.60, Output: 2.40, CacheRead: 0.12, Monthly: 20},
	{Slug: "minimax/minimax-m3", Name: "MiniMax M3", Input: 0.30, Output: 1.20, CacheRead: 0.06, Monthly: 47},
	{Slug: "alibaba/qwen3.7-plus", Name: "Qwen 3.7 Plus", Input: 0.40, Output: 1.60, CacheRead: 0.08, CacheWrite: 0.50, Monthly: 33},
	{Slug: "stepfun/step-3.7-flash", Name: "Step 3.7 Flash", Input: 0.20, Output: 1.15, CacheRead: 0.04, Monthly: 20},
	{Slug: "xiaomi/mimo-v2.5", Name: "MiMo V2.5", Input: 0.14, Output: 0.28, CacheRead: 0.0028, Monthly: 30},
	{Slug: "xiaomi/mimo-v2.5-pro", Name: "MiMo V2.5 Pro", Input: 0.435, Output: 0.87, CacheRead: 0.0036, Monthly: 20},
	{Slug: "alibaba/qwen3.7-max", Name: "Qwen 3.7 Max", Input: 2.50, Output: 7.50, CacheRead: 0.50, CacheWrite: 3.13, Monthly: 33},
	{Slug: "stepfun/step-3.5-flash", Name: "Step 3.5 Flash", Input: 0.10, Output: 0.30, CacheRead: 0.02, Monthly: 20},
	{Slug: "zai/glm-5.1", Name: "GLM-5.1", Input: 1.40, Output: 4.40, CacheRead: 0.26, Monthly: 20},
	{Slug: "minimax/minimax-m2.7", Name: "MiniMax M2.7", Input: 0.30, Output: 1.20, CacheRead: 0.06, Monthly: 20},
	{Slug: "alibaba/qwen-3.6-max-preview", Name: "Qwen 3.6 Max Preview", Input: 1.30, Output: 7.80, CacheRead: 0.26, CacheWrite: 1.63, Monthly: 20},
	{Slug: "alibaba/qwen3.6-plus", Name: "Qwen 3.6 Plus", Input: 0.50, Output: 3.00, CacheRead: 0.10, Monthly: 33},
	{Slug: "deepseek/deepseek-v4-pro", Name: "DeepSeek V4 Pro", Input: 0.66, Output: 1.98, CacheRead: 0.022, Monthly: 20, PeakInput: 1.32, PeakOutput: 3.96},
	{Slug: "moonshotai/kimi-k2.6", Name: "Kimi K2.6", Input: 0.95, Output: 4.00, CacheRead: 0.16, Monthly: 20},
	{Slug: "zai/glm-5", Name: "GLM-5", Input: 1.00, Output: 3.20, CacheRead: 0.20, Monthly: 20},
	{Slug: "moonshotai/kimi-k2.5", Name: "Kimi K2.5", Input: 0.60, Output: 3.00, CacheRead: 0.10, Monthly: 20},
	{Slug: "minimax/minimax-m2.5", Name: "MiniMax M2.5", Input: 0.30, Output: 1.20, CacheRead: 0.03, Monthly: 20},
}

// visionModels marks the known vision-capable Command Code models. Keys are
// NORMALIZED bare model ids (normalizeModelName: vendor prefix stripped,
// lowercase, non-alphanumerics removed), so "gpt-5.6-luna" → "gpt56luna".
// gpt-5.6-luna is the primary documented vision model; gemini/qwen/glm are
// additional multimodal GOAT models exposed via the same gateway. The map is
// static metadata — a probe can refine it later and the bridge's capability
// lookup is injected, so expanding here is safe.
var visionModels = map[string]bool{
	"gpt56luna":                true,
	"gemini37flash":            true,
	"qwen37flash":              true,
	"qwen38max":                true,
	"glm53":                    true,
	"mimov25":                  true,
	"mimov25pro":               true,
	"deepseekv4flashvisionexp": true,
	"deepseekv41flash":         true,
}

// goatContextWindows maps each GOAT slug to the upstream context window in
// tokens (live GET /provider/v1/models, verified 2026-10-02).
var goatContextWindows = map[string]int{
	"zai/glm-5.3":                           1000000,
	"z-ai/glm-5.3-flash":                    1000000,
	"google/gemini-3.7-flash":               1000000,
	"xai/grok-4.6":                          500000,
	"meta/muse-spark-1.2":                   1000000,
	"meta/muse-spark-1.2-contributor":       1000000,
	"alibaba/qwen3.8-max":                   1000000,
	"deepseek/deepseek-v4-flash":            1000000,
	"deepseek/deepseek-v4.1-flash":          1000000,
	"deepseek/deepseek-v4-flash-vision-exp": 1000000,
	"thinkingmachines/inkling-small":        1000000,
	"alibaba/qwen3.7-flash":                 1000000,
	"poolside/laguna-s-2.1-free":            256000,
	"thinkingmachines/inkling":              256000,
	"moonshotai/kimi-k3":                    1000000,
	"gpt-5.6-luna":                          1000000,
	"xai/grok-4.5":                          500000,
	"tencent/hy3":                           262144,
	"zai/glm-5.2-fast":                      1000000,
	"zai/glm-5.2":                           1000000,
	"moonshotai/kimi-k2.7-code-highspeed":   262000,
	"moonshotai/kimi-k2.7-code":             256000,
	"nvidia/nemotron-3-ultra-550b-a55b":     1000000,
	"minimax/minimax-m3":                    1000000,
	"alibaba/qwen3.7-plus":                  1000000,
	"stepfun/step-3.7-flash":                256000,
	"xiaomi/mimo-v2.5":                      1000000,
	"xiaomi/mimo-v2.5-pro":                  1000000,
	"alibaba/qwen3.7-max":                   1000000,
	"stepfun/step-3.5-flash":                262144,
	"zai/glm-5.1":                           200000,
	"minimax/minimax-m2.7":                  200000,
	"alibaba/qwen-3.6-max-preview":          200000,
	"alibaba/qwen3.6-plus":                  200000,
	"deepseek/deepseek-v4-pro":              1000000,
	"moonshotai/kimi-k2.6":                  256000,
	"zai/glm-5":                             200000,
	"moonshotai/kimi-k2.5":                  256000,
	"minimax/minimax-m2.5":                  200000,
}

// catalogVision resolves the vision capability for one catalog model by its
// normalized bare id. Unknown models are not vision-capable.
func catalogVision(slug string) bool {
	return visionModels[NormalizeModelName(slug)]
}
