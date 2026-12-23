package upstream

import (
	"time"

	"github.com/goproxy/goproxy-core/internal/pricing"
)

// goatModel is one model of Command Code's GOAT plan as published on
// https://commandcode.ai/docs/plans/goat (read on 2026-12-23): USD per 1M
// tokens and the model's monthly allowance. Which models an account can use,
// and under which id, comes from the account's own list (command_models.go);
// this table adds what that list does not say.
type goatModel struct {
	Slug       string // the gateway's model id
	Name       string // display name
	Input      float64
	Output     float64
	CacheRead  float64
	CacheWrite float64 // 0: not published
	// Monthly is the USD allowance for this model per month.
	Monthly float64
	// PeakInput and PeakOutput apply Mon-Fri 01-04 and 06-10 UTC (0: no peak
	// price).
	PeakInput  float64
	PeakOutput float64
	Context    int
	Free       bool
	// NoID: the page does not say the gateway's id (Slug is the bare name), so
	// the model is offered only once the account's list has it.
	NoID bool
	// Gone: no longer on the page. It prices old requests, and is offered only
	// when the account's list still has it.
	Gone bool
	// Decision models answer no chat, so they are never offered.
	Decision bool
}

var goatCatalog = []goatModel{
	{Slug: "subq-snap-1.3", Name: "SubQ Snap 1.3", Input: 0.02, CacheRead: 0.02, Monthly: 10, Context: 393000, Decision: true, NoID: true},
	{Slug: "claude-sonnet-5-6", Name: "Claude Sonnet 5.6", Input: 2, Output: 10, CacheRead: 0.1, CacheWrite: 2.5, Monthly: 10, Context: 1000000, NoID: true},
	{Slug: "subq-savant-1.5", Name: "SubQ Savant 1.5", Input: 0.1, Output: 0.5, CacheRead: 0.01, Monthly: 30, Context: 4194304, NoID: true},
	{Slug: "gemini-helium", Name: "Gemini Helium", Input: 1.5, Output: 7.5, CacheRead: 0.075, Monthly: 15, Context: 1000000, NoID: true},
	{Slug: "mistral-5-flash", Name: "Mistral 5 Flash", Input: 0.21, Output: 0.6, CacheRead: 0.025, Monthly: 15, Context: 1000000, NoID: true},
	{Slug: "mistral-5-nano", Name: "Mistral 5 Nano", Input: 0.105, Output: 0.3, CacheRead: 0.0125, Monthly: 15, Context: 1000000, NoID: true},
	{Slug: "deepseek/deepseek-v4.1-flash", Name: "DeepSeek V4.1 Flash", Input: 0.15, Output: 0.6, CacheRead: 0.003, Monthly: 100, PeakInput: 0.3, PeakOutput: 1.2, Context: 1000000},
	{Slug: "deepseek-v4.1-flash-fast", Name: "DeepSeek V4.1 Flash Fast", Input: 0.16, Output: 0.58, CacheRead: 0.016, Monthly: 45, PeakInput: 0.32, PeakOutput: 1.16, Context: 1000000, NoID: true},
	{Slug: "muse-ember-1.1", Name: "Muse Ember 1.1", Input: 0.07, Output: 0.35, CacheRead: 0.002, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "crux-alpha-free", Name: "Crux Alpha (Free)", Context: 1000000, Free: true, NoID: true},
	{Slug: "inkling-2-small", Name: "Inkling 2 Small", Input: 0.3, Output: 1, CacheRead: 0.03, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "minimax-m4", Name: "MiniMax M4", Input: 0.8, Output: 3.1, CacheRead: 0.05, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "flint-v1.1-free", Name: "Flint 1.1 (Free)", Context: 262000, Free: true, NoID: true},
	{Slug: "glm-5.4", Name: "GLM-5.4", Input: 1.4, Output: 4.4, CacheRead: 0.26, Monthly: 15, Context: 1000000, NoID: true},
	{Slug: "subq-savant-1.4", Name: "SubQ Savant 1.4", Input: 0.1, Output: 0.5, CacheRead: 0.01, Monthly: 15, Context: 4194304, NoID: true},
	{Slug: "beam-contributor-free", Name: "Beam 1.0 Contributor (Free)", Context: 1000000, Free: true, NoID: true},
	{Slug: "ergo-1.0", Name: "Ergo 1.0", Input: 1, Output: 3, CacheRead: 0.03, CacheWrite: 1.25, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "step-5", Name: "Step 5", Input: 1, Output: 2.7, CacheRead: 0.1, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "inkling-2-mini", Name: "Inkling 2 Mini", Input: 0.075, Output: 0.3, CacheRead: 0.015, Monthly: 15, Context: 1000000, NoID: true},
	{Slug: "qwen4-max", Name: "Qwen 4 Max", Input: 1.5, Output: 4.5, CacheRead: 0.075, CacheWrite: 1.875, Monthly: 15, Context: 1000000, NoID: true},
	{Slug: "hy4-flash", Name: "Tencent Hy4 Flash", Input: 0.07, Output: 0.281, CacheRead: 0.003, Monthly: 15, Context: 1000000, NoID: true},
	{Slug: "muse-ember", Name: "Muse Ember", Input: 0.1, Output: 0.5, CacheRead: 0.004, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "deepseek-v4.1-flash-ultrafast", Name: "DeepSeek V4.1 Flash Ultrafast", Input: 1.2, Output: 4.8, CacheRead: 0.024, Monthly: 10, Context: 1000000, NoID: true},
	{Slug: "hy4", Name: "Tencent Hy4", Input: 0.834, Output: 2.501, CacheRead: 0.042, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "ling-3.1-flash-1019", Name: "Ling 3.1 Flash 1019", Input: 0.3, Output: 0.9, CacheRead: 0.06, Monthly: 100, Context: 1000000, NoID: true},
	{Slug: "mistral-large-4", Name: "Mistral Large 4", Input: 1.36, Output: 4.18, CacheRead: 0.14, Monthly: 20, Context: 524000, NoID: true},
	{Slug: "kimi-k3.1-pro", Name: "Kimi K3.1 Pro", Input: 2, Output: 10, CacheRead: 0.2, Monthly: 60, Context: 1000000, NoID: true},
	{Slug: "ornith-1.5-122b", Name: "Ornith 1.5 122B", Input: 0.16, Output: 0.64, CacheRead: 0.02, Monthly: 20, Context: 262000, NoID: true},
	{Slug: "minimax-m3.1-flash", Name: "MiniMax M3.1 Flash", Input: 0.15, Output: 0.6, CacheRead: 0.015, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "muse-spark-open", Name: "Muse Spark Open", Input: 1.25, Output: 4.25, CacheRead: 0.15, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "nemotron-3.5-super-vl", Name: "Nemotron 3.5 Super VL", Input: 0.2, Output: 0.5, CacheRead: 0.04, Monthly: 20, Context: 262000, NoID: true},
	{Slug: "jev-1.14.0", Name: "Jev 1.14.0", Input: 0.042, Monthly: 20, Context: 32000, Decision: true, NoID: true},
	{Slug: "ling-3.1-flash", Name: "Ling 3.1 Flash", Input: 0.3, Output: 0.9, CacheRead: 0.06, Monthly: 100, Context: 262000, NoID: true},
	{Slug: "claude-haiku-5-5", Name: "Claude Haiku 5.5", Input: 0.1, Output: 0.5, CacheRead: 0.01, CacheWrite: 0.125, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "glyph-cluster-free", Name: "Glyph Cluster (Free)", Context: 256000, Free: true, NoID: true},
	{Slug: "claude-sonnet-5-5", Name: "Claude Sonnet 5.5", Input: 2, Output: 10, CacheRead: 0.1, CacheWrite: 2.5, Monthly: 10, Context: 1000000, NoID: true},
	{Slug: "gpt-6-luna", Name: "GPT-6 Luna", Input: 0.1, Output: 0.5, CacheRead: 0.01, CacheWrite: 0.125, Monthly: 20, Context: 1050000, NoID: true},
	{Slug: "qwen3.8-max-prime", Name: "Qwen 3.8 Max Prime", Input: 4, Output: 12, CacheRead: 0.5, CacheWrite: 5, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "jev", Name: "Jev", Input: 0.042, Monthly: 20, Context: 32000, Decision: true, NoID: true},
	{Slug: "mimo-v2.6-flash", Name: "MiMo V2.6 Flash", Input: 0.14, Output: 0.28, CacheRead: 0.0028, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "mimo-v2.6-pro", Name: "MiMo V2.6 Pro", Input: 0.435, Output: 0.87, CacheRead: 0.0036, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "mimo-v2.6-pro-ultraspeed", Name: "MiMo V2.6 Pro UltraSpeed", Input: 4.35, Output: 8.7, CacheRead: 0.036, Monthly: 10, Context: 1000000, NoID: true},
	{Slug: "grok-4.7", Name: "Grok 4.7", Input: 2, Output: 6, CacheRead: 0.5, Monthly: 20, Context: 500000, NoID: true},
	{Slug: "glm-5.3-flashx", Name: "GLM-5.3 FlashX", Input: 0.37, Output: 1.25, CacheRead: 0.075, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "qwen3.8-omni-flash", Name: "Qwen 3.8 Omni Flash", Input: 0.15, Output: 0.47, CacheRead: 0.016, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "gemini-3.8-flash", Name: "Gemini 3.8 Flash", Input: 1.5, Output: 7.5, CacheRead: 0.15, Monthly: 40, Context: 1000000, NoID: true},
	{Slug: "muse-spark-1.3", Name: "Muse Spark 1.3", Input: 1.25, Output: 4.25, CacheRead: 0.15, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "qwen3.8-max-0902", Name: "Qwen 3.8 Max 0902", Input: 2, Output: 6, CacheRead: 0.25, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "hy4-preview", Name: "Tencent Hy4 Preview", Input: 0.834, Output: 2.501, CacheRead: 0.042, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "z-ai/glm-5.3-flash", Name: "GLM-5.3 Flash", Input: 0.15, Output: 0.5, CacheRead: 0.03, Monthly: 100, Context: 1000000},
	{Slug: "longcat-2.0", Name: "LongCat 2.0", Input: 0.3, Output: 1.2, CacheRead: 0.006, Monthly: 50, Context: 1000000, NoID: true},
	{Slug: "qwen3.8-flash", Name: "Qwen 3.8 Flash", Input: 0.16, Output: 0.47, CacheRead: 0.016, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "deepseek-v4-flash-fast", Name: "DeepSeek V4 Flash Fast", Input: 0.28, Output: 0.56, CacheRead: 0.07, Monthly: 20, Context: 1000000, NoID: true},
	{Slug: "deepseek/deepseek-v4-flash-vision-exp", Name: "DeepSeek V4 Flash Vision Exp", Input: 0.15, Output: 0.6, CacheRead: 0.003, Monthly: 20, PeakInput: 0.3, PeakOutput: 1.2, Context: 1000000},
	{Slug: "zai/glm-5.3", Name: "GLM-5.3", Input: 1.4, Output: 4.4, CacheRead: 0.26, Monthly: 60, Context: 1000000},
	{Slug: "qwen3.8-27b", Name: "Qwen 3.8 27B", Input: 0.4, Output: 3, CacheRead: 0.04, Monthly: 15, Context: 262000, NoID: true},
	{Slug: "deepseek/deepseek-v4-pro", Name: "DeepSeek V4 Pro", Input: 0.66, Output: 1.98, CacheRead: 0.022, Monthly: 20, PeakInput: 1.32, PeakOutput: 3.96, Context: 1000000},
	{Slug: "google/gemini-3.7-flash", Name: "Gemini 3.7 Flash", Input: 1.5, Output: 7.5, CacheRead: 0.15, CacheWrite: 0.08334, Monthly: 40, Context: 1000000},
	{Slug: "xai/grok-4.6", Name: "Grok 4.6", Input: 2, Output: 6, CacheRead: 0.5, Monthly: 20, Context: 500000},
	{Slug: "meta/muse-spark-1.2", Name: "Muse Spark 1.2", Input: 1.25, Output: 4.25, CacheRead: 0.15, Monthly: 20, Context: 1000000},
	{Slug: "alibaba/qwen3.8-max", Name: "Qwen 3.8 Max", Input: 2, Output: 6, CacheRead: 0.25, CacheWrite: 2.5, Monthly: 20, Context: 1000000},
	{Slug: "deepseek/deepseek-v4-flash", Name: "DeepSeek V4 Flash", Input: 0.15, Output: 0.6, CacheRead: 0.003, Monthly: 60, PeakInput: 0.3, PeakOutput: 1.2, Context: 1000000},
	{Slug: "thinkingmachines/inkling-small", Name: "Inkling Small", Input: 0.5, Output: 1.2, CacheRead: 0.1, Monthly: 20, Context: 1000000},
	{Slug: "alibaba/qwen3.7-flash", Name: "Qwen 3.7 Flash", Input: 0.03, Output: 0.13, CacheRead: 0.006, CacheWrite: 0.038, Monthly: 20, Context: 1000000},
	{Slug: "thinkingmachines/inkling", Name: "Inkling", Input: 1, Output: 4.05, CacheRead: 0.17, Monthly: 20, Context: 256000},
	{Slug: "moonshotai/kimi-k3", Name: "Kimi K3", Input: 3, Output: 15, CacheRead: 0.3, Monthly: 20, Context: 1000000},
	{Slug: "gpt-5.6-luna", Name: "GPT-5.6 Luna", Input: 0.2, Output: 1.2, CacheRead: 0.02, CacheWrite: 0.25, Monthly: 20, Context: 1050000},
	{Slug: "gpt-5.6-sol", Name: "GPT-5.6 Sol", Input: 5, Output: 30, CacheRead: 0.5, CacheWrite: 6.25, Monthly: 20, Context: 1050000, NoID: true},
	{Slug: "xai/grok-4.5", Name: "Grok 4.5", Input: 2, Output: 6, CacheRead: 0.5, Monthly: 20, Context: 500000},
	{Slug: "tencent/hy3", Name: "Tencent Hy3", Input: 0.14, Output: 0.58, CacheRead: 0.035, Monthly: 70, Context: 262144},
	{Slug: "zai/glm-5.2-fast", Name: "GLM-5.2 Fast", Input: 3, Output: 10.25, CacheRead: 0.5, Monthly: 20, Context: 1000000},
	{Slug: "zai/glm-5.2", Name: "GLM-5.2", Input: 1.4, Output: 4.4, CacheRead: 0.26, Monthly: 70, Context: 1000000},
	{Slug: "moonshotai/kimi-k2.7-code-highspeed", Name: "Kimi K2.7 Code HighSpeed", Input: 1.9, Output: 8, CacheRead: 0.38, Monthly: 20, Context: 262000},
	{Slug: "moonshotai/kimi-k2.7-code", Name: "Kimi K2.7 Code", Input: 0.95, Output: 4, CacheRead: 0.19, Monthly: 60, Context: 256000},
	{Slug: "nvidia/nemotron-3-ultra-550b-a55b", Name: "Nemotron 3 Ultra 550B", Input: 0.6, Output: 2.4, CacheRead: 0.12, Monthly: 20, Context: 1000000},
	{Slug: "minimax/minimax-m3", Name: "MiniMax M3", Input: 0.3, Output: 1.2, CacheRead: 0.06, Monthly: 47, Context: 1000000},
	{Slug: "alibaba/qwen3.7-plus", Name: "Qwen 3.7 Plus", Input: 0.4, Output: 1.6, CacheRead: 0.08, CacheWrite: 0.5, Monthly: 33, Context: 1000000},
	{Slug: "stepfun/step-3.7-flash", Name: "Step 3.7 Flash", Input: 0.2, Output: 1.15, CacheRead: 0.04, Monthly: 20, Context: 256000},
	{Slug: "alibaba/qwen3.7-max", Name: "Qwen 3.7 Max", Input: 2.5, Output: 7.5, CacheRead: 0.5, CacheWrite: 3.13, Monthly: 33, Context: 1000000},
	{Slug: "stepfun/step-3.5-flash", Name: "Step 3.5 Flash", Input: 0.09, Output: 0.3, CacheRead: 0.02, Monthly: 20, Context: 262144},
	{Slug: "zai/glm-5.1", Name: "GLM-5.1", Input: 1.4, Output: 4.4, CacheRead: 0.26, Monthly: 20, Context: 200000},
	{Slug: "minimax/minimax-m2.7", Name: "MiniMax M2.7", Input: 0.3, Output: 1.2, CacheRead: 0.06, Monthly: 20, Context: 200000},
	{Slug: "alibaba/qwen-3.6-max-preview", Name: "Qwen 3.6 Max Preview", Input: 1.3, Output: 7.8, CacheRead: 0.26, CacheWrite: 1.63, Monthly: 20, Context: 200000},
	{Slug: "alibaba/qwen3.6-plus", Name: "Qwen 3.6 Plus", Input: 0.5, Output: 3, CacheRead: 0.1, Monthly: 33, Context: 200000},
	{Slug: "moonshotai/kimi-k2.6", Name: "Kimi K2.6", Input: 0.95, Output: 4, CacheRead: 0.16, Monthly: 20, Context: 256000},
	{Slug: "zai/glm-5", Name: "GLM-5", Input: 1, Output: 3.2, CacheRead: 0.2, Monthly: 20, Context: 200000},
	{Slug: "moonshotai/kimi-k2.5", Name: "Kimi K2.5", Input: 0.6, Output: 3, CacheRead: 0.1, Monthly: 20, Context: 256000},
	{Slug: "minimax/minimax-m2.5", Name: "MiniMax M2.5", Input: 0.3, Output: 1.2, CacheRead: 0.03, Monthly: 20, Context: 200000},

	// No longer on the page.
	{Slug: "meta/muse-spark-1.2-contributor", Name: "Muse Spark 1.2 Contributor", Input: 0.1, Output: 0.2, CacheRead: 0.002, Monthly: 20, Context: 1000000, Gone: true},
	{Slug: "poolside/laguna-s-2.1-free", Name: "Laguna S 2.1 (Free)", Context: 256000, Free: true, Gone: true},
	{Slug: "xiaomi/mimo-v2.5", Name: "MiMo V2.5", Input: 0.14, Output: 0.28, CacheRead: 0.0028, Monthly: 30, Context: 1000000, Gone: true},
	{Slug: "xiaomi/mimo-v2.5-pro", Name: "MiMo V2.5 Pro", Input: 0.435, Output: 0.87, CacheRead: 0.0036, Monthly: 20, Context: 1000000, Gone: true},
}

// goatByName finds a plan model by its normalized name.
var goatByName = func() map[string]goatModel {
	out := make(map[string]goatModel, len(goatCatalog))
	for _, m := range goatCatalog {
		out[NormalizeModelName(m.Slug)] = m
	}
	return out
}()

// CommandPrices prices Command Code requests from the plan table, for any id
// that names the model.
func CommandPrices() pricing.LiveSource {
	return func(model string, _ int, _ time.Time) (pricing.LivePrice, bool) {
		m, ok := goatByName[NormalizeModelName(model)]
		if !ok {
			return pricing.LivePrice{}, false
		}
		p := pricing.LivePrice{
			Input:  pricing.LiveRate{Price: m.Input, CacheRead: m.CacheRead, CacheWrite: m.CacheWrite},
			Output: pricing.LiveRate{Price: m.Output},
			Factor: 1,
		}
		if m.PeakInput > 0 {
			p.Factor = 0 // the peak schedule decides
		}
		return p, true
	}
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

// catalogVision resolves the vision capability for one catalog model by its
// normalized bare id. Unknown models are not vision-capable.
func catalogVision(slug string) bool {
	return visionModels[NormalizeModelName(slug)]
}
