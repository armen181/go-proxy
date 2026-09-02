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
//   - Responses SSE where usage is nested as response.usage or data.usage
//     inside response.completed events.
// It is estimator-only data (Section 5.5) — never used for routing.
func parseUsageTokens(prefix []byte) store.Tokens {
	var tokens store.Tokens

	// Try full JSON first (covers non-streaming Responses with top-level usage
	// and chat completions).
	var doc struct {
		Usage *tokenUsage `json:"usage"`
		Response *struct {
			Usage *tokenUsage `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(prefix, &doc) == nil {
		if doc.Usage != nil {
			return doc.Usage.toRecord()
		}
		if doc.Response != nil && doc.Response.Usage != nil {
			return doc.Response.Usage.toRecord()
		}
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
			Response *struct {
				Usage *tokenUsage `json:"usage"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(payload), &d) == nil {
			if d.Usage != nil {
				tokens = d.Usage.toRecord()
			} else if d.Response != nil && d.Response.Usage != nil {
				tokens = d.Response.Usage.toRecord()
			}
		}
		// Responses API also nests usage inside response completions that are
		// wrapped as data: {"type":"response.completed","response":{"usage":{...}}}
		// already handled above via Response.Usage.
	}
	return tokens
}

// tokenUsage mirrors the OpenAI/Anthropic usage shapes. Cached tokens may
// arrive top-level (cached_tokens / cache_read_input_tokens) or nested
// (prompt_tokens_details.cached_tokens — the shape the Command Code converter
// emits).
type tokenUsage struct {
	PromptTokens             int `json:"prompt_tokens"`
	CompletionTokens         int `json:"completion_tokens"`
	TotalTokens              int `json:"total_tokens"`
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CachedTokens             int `json:"cached_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	PromptTokensDetails      *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (t *tokenUsage) toRecord() store.Tokens {
	cached := t.CachedTokens + t.CacheCreationInputTokens + t.CacheReadInputTokens
	if cached == 0 && t.PromptTokensDetails != nil {
		cached = t.PromptTokensDetails.CachedTokens
	}
	return store.Tokens{
		Input:  t.PromptTokens + t.InputTokens,
		Output: t.CompletionTokens + t.OutputTokens,
		Cached: cached,
		Total:  t.TotalTokens,
	}
}
