package config

import "strings"

// modelKey normalizes a model id to the bare lowercase form used by the fact
// tables: the vendor prefix (everything up to the last "/") is dropped.
func modelKey(model string) string {
	m := strings.TrimSpace(model)
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	return strings.ToLower(m)
}

// modelContextWindows maps known model ids (bare, lowercase) to the upstream
// context window the proxy guards against. Values mirror the enforced windows
// observed in production (context_guard) plus the documented windows for
// OpenCode Go and Command Code models.
var modelContextWindows = map[string]int{
	// DeepSeek family (1M enforced; live 400 showed 1000000, not 1000000).
	"deepseek-flash":               1000000,
	"deepseek-v4-flash":            1000000,
	"deepseek-v4-pro":              1000000,
	"deepseek-v4-flash-vision-exp": 1000000,
	"deepseek-v4.1-flash":          1000000,
	// Contributor Muses and MiMo/Kimi plans.
	"muse-spark-1.3-contributor": 1000000,
	"muse-spark-1.2-contributor": 1000000,
	"mimo-v2-pro":                1000000,
	"mimo-v2.5-pro":              1000000,
	"kimi-k3":                    1000000,
	// OpenCode Go roster.
	"gpt-5.6-luna":   1000000,
	"hy4-preview":    1000000,
	"glm-5.3-flash":  1000000,
	"glm-5.3":        1000000,
	"glm-5.2":        1000000,
	"mimo-v2.5":      1000000,
	"qwen3.8-flash":  1000000,
	"longcat-2.0":    1000000,
	"grok-4.5":       500000,
	"grok-4.6":       500000,
	"omen-alpha":     500000,
	"kimi-k2.5":      262144,
	"kimi-k2.6":      262144,
	"kimi-k2.7-code": 262144,
	"mimo-v2-omni":   262144,
	"hy3":            256000,
	"hy3-preview":    256000,
	"glm-5":          202752,
	"glm-5.1":        202752,
}

// ContextWindowFor returns the upstream context window in tokens for a model
// id, or 0 when unknown.
func ContextWindowFor(model string) int {
	return modelContextWindows[modelKey(model)]
}

// openCodeVisionModels is the positive vision list for OpenCode Go routes
// (Command Code carries its own per-catalog vision flag). Models absent from
// the list are treated as text-only, matching the catalog floor.
var openCodeVisionModels = map[string]bool{
	"kimi-k3":                      true,
	"glm-5.3-flash":                true,
	"deepseek-v4-flash-vision-exp": true,
	"deepseek-v4.1-flash":          true,
	"muse-spark-1.3-contributor":   true,
	"muse-spark-1.2-contributor":   true,
}

// ModelVision reports whether an OpenCode Go model accepts image input.
func ModelVision(model string) bool {
	return openCodeVisionModels[modelKey(model)]
}
