package proxy

import (
	"encoding/json"
	"strings"

	"github.com/goproxy/goproxy-core/internal/store"
)

// parseUsageTokens extracts token usage from the beginning of an upstream
// response body. It handles:
//   - JSON responses (Responses / Chat / Messages) with a "usage" object;
//   - SSE streams where the usage arrives in the final data chunk
//     (data: {...usage...}\n\n data: [DONE]).
//
// It is estimator-only data (Section 5.5) — never used for routing.
func parseUsageTokens(prefix []byte) store.Tokens {
	var tokens store.Tokens

	// Try full JSON first.
	var doc struct {
		Usage *tokenUsage `json:"usage"`
	}
	if json.Unmarshal(prefix, &doc) == nil && doc.Usage != nil {
		return doc.Usage.toRecord()
	}

	// SSE: scan for the last complete "data:" line containing a usage object.
	lines := strings.Split(string(prefix), "\n")
	for _, ln := range lines {
		if !strings.HasPrefix(ln, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(ln, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var d struct {
			Usage *tokenUsage `json:"usage"`
		}
		if json.Unmarshal([]byte(payload), &d) == nil && d.Usage != nil {
			tokens = d.Usage.toRecord()
		}
	}
	return tokens
}

// tokenUsage mirrors the OpenAI/Anthropic usage shapes.
type tokenUsage struct {
	PromptTokens             int `json:"prompt_tokens"`
	CompletionTokens         int `json:"completion_tokens"`
	TotalTokens              int `json:"total_tokens"`
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CachedTokens             int `json:"cached_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

func (t *tokenUsage) toRecord() store.Tokens {
	return store.Tokens{
		Input:  t.PromptTokens + t.InputTokens,
		Output: t.CompletionTokens + t.OutputTokens,
		Cached: t.CachedTokens + t.CacheCreationInputTokens + t.CacheReadInputTokens,
		Total:  t.TotalTokens,
	}
}
