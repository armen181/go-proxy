package console

import (
	"slices"
	"strings"

	"github.com/goproxy/goproxy-core/internal/config"
)

// Model is one catalog model as opencode sees it. Prices are USD per 1M
// tokens. Efforts lists the reasoning efforts the model accepts (empty when it
// has none).
type Model struct {
	ID, Name                                         string
	Context, Output                                  int
	InputUSD, OutputUSD, CacheReadUSD, CacheWriteUSD float64
	Tools, Vision                                    bool
	Efforts                                          []string
	// Providers are the display names of the providers that serve it; Aliases
	// are the ids of the entries merged into this one.
	Providers, Aliases []string
}

// is reports whether id names this model, under its own id or a merged one.
func (m Model) is(id string) bool { return m.ID == id || slices.Contains(m.Aliases, id) }

// FilterModels returns the models the sign-in should show. Without a chosen
// list (ModelsSet false) every model is shown; otherwise only the chosen ids,
// in catalog order.
func FilterModels(s config.OpencodeSettings, all []Model) []Model {
	if !s.ModelsSet {
		return all
	}
	var out []Model
	for _, m := range all {
		if slices.ContainsFunc(s.Models, m.is) {
			out = append(out, m)
		}
	}
	return out
}

// ConfigDocument is the provider config opencode receives at /api/v2/config.
// Its provider points at GoProxy's /v1 and removes opencode's own Zen
// providers, so the sign-in token never goes to opencode.ai. headerTimeoutSec
// is how long opencode waits for the first answer (settings.headerTimeout, ms).
func ConfigDocument(s config.OpencodeSettings, baseURL string, models []Model, headerTimeoutSec int) map[string]any {
	return ConfigDocumentWithCompaction(s, baseURL, models, headerTimeoutSec, nil)
}

// ConfigDocumentWithCompaction is ConfigDocument with the earlier
// auto-compaction threshold: compactAt returns the token threshold for a
// model (0 = client default). Because opencode's compaction threshold is the
// model window minus a buffer, the model's input limit is lowered so that its
// automatic compaction starts at the requested token count.
func ConfigDocumentWithCompaction(s config.OpencodeSettings, baseURL string, models []Model, headerTimeoutSec int, compactAt func(Model) int) map[string]any {
	s = s.Resolved()
	ms := make(map[string]any, len(models))
	for _, m := range models {
		threshold := 0
		if compactAt != nil {
			threshold = compactAt(m)
		}
		ms[m.ID] = modelDocumentCompacted(m, threshold)
	}
	return map[string]any{
		"providers": map[string]any{
			s.ProviderID: map[string]any{
				"name":    s.WorkspaceName,
				"package": "@ai-sdk/openai-compatible",
				"settings": map[string]any{
					"baseURL":       strings.TrimSuffix(baseURL, "/") + "/v1",
					"headerTimeout": headerTimeoutSec * 1000,
				},
				"models": ms,
			},
		},
		"policies": []map[string]string{
			{"action": "provider.use", "resource": "opencode", "effect": "deny"},
			{"action": "provider.use", "resource": "opencode-go", "effect": "deny"},
		},
	}
}

// opencodeCompactionWindow returns the synthetic input window opencode needs
// so that its automatic compaction starts at threshold tokens. 0 means no
// change: the default already compacts at or before that point.
func opencodeCompactionWindow(context, threshold int) int {
	if threshold <= 0 || context <= 0 || threshold >= context-opencodeCompactionBuffer(context) {
		return 0
	}
	w := (threshold*100 + 84) / 85
	if w-opencodeCompactionBuffer(w) < threshold {
		w = threshold + opencodeMinBuffer
	}
	if w >= context {
		return 0
	}
	return w
}

// opencodeMinBuffer is opencode's smallest buffer in a window of at least
// twice that size.
const opencodeMinBuffer = 16000

// opencodeCompactionBuffer is what opencode (2.5.1) leaves free in a window:
// 15%, and at least opencodeMinBuffer unless the window is small.
func opencodeCompactionBuffer(window int) int {
	b := window * 15 / 100
	if window >= 2*opencodeMinBuffer {
		b = max(b, opencodeMinBuffer)
	}
	return b
}

func modelDocumentCompacted(m Model, compactAtTokens int) map[string]any {
	name := m.Name
	if name == "" {
		name = m.ID
	}
	// capabilities.input is always explicit: opencode defaults to text plus
	// image when it is missing.
	input := []string{"text"}
	if m.Vision {
		input = append(input, "image")
	}
	doc := map[string]any{
		"name": name,
		"capabilities": map[string]any{
			"tools":  m.Tools,
			"input":  input,
			"output": []string{"text"},
		},
	}

	limit := map[string]any{}
	if m.Context > 0 {
		limit["context"] = m.Context
	}
	if w := opencodeCompactionWindow(m.Context, compactAtTokens); w > 0 {
		limit["input"] = w
	}
	if m.Output > 0 {
		limit["output"] = m.Output
	}
	if len(limit) > 0 {
		doc["limit"] = limit
	}

	if m.InputUSD != 0 || m.OutputUSD != 0 || m.CacheReadUSD != 0 || m.CacheWriteUSD != 0 {
		doc["cost"] = map[string]any{
			"input":  m.InputUSD,
			"output": m.OutputUSD,
			"cache": map[string]any{
				"read":  m.CacheReadUSD,
				"write": m.CacheWriteUSD,
			},
		}
	}

	if len(m.Efforts) > 0 {
		variants := make([]map[string]any, 0, len(m.Efforts))
		for _, e := range m.Efforts {
			variants = append(variants, map[string]any{
				"id":       e,
				"settings": map[string]any{"reasoningEffort": e},
			})
		}
		doc["variants"] = variants
	}
	return doc
}
