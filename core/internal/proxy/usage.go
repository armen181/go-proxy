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
//
// It is estimator-only data (Section 5.5) — never used for routing.
func parseUsageTokens(prefix []byte) store.Tokens {
	var tokens store.Tokens

	// Try full JSON first (covers non-streaming Responses with top-level usage
	// and chat completions).
	var doc struct {
		Usage    *tokenUsage `json:"usage"`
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
			Usage    *tokenUsage `json:"usage"`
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

// tokenUsage mirrors the OpenAI/Anthropic usage shapes. Pointer fields are used
// so "absent" is distinguishable from "reported zero" — the difference decides
// whether a request is unmetered or a measured cache miss.
type tokenUsage struct {
	PromptTokens             *int `json:"prompt_tokens"`
	CompletionTokens         *int `json:"completion_tokens"`
	TotalTokens              *int `json:"total_tokens"`
	InputTokens              *int `json:"input_tokens"`
	OutputTokens             *int `json:"output_tokens"`
	CachedTokens             *int `json:"cached_tokens"`
	CacheCreationInputTokens *int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int `json:"cache_read_input_tokens"`
	PromptTokensDetails      *struct {
		CachedTokens        *int `json:"cached_tokens"`
		CacheCreationTokens *int `json:"cache_creation_tokens"`
	} `json:"prompt_tokens_details"`
}

// reported is true when the upstream sent any recognizable usage counter.
func (t *tokenUsage) reported() bool {
	return t.PromptTokens != nil || t.CompletionTokens != nil || t.TotalTokens != nil ||
		t.InputTokens != nil || t.OutputTokens != nil
}

// toRecord normalizes one upstream usage object into the canonical store.Tokens
// accounting (see store.Tokens for the definitions):
//
//   - OpenAI shape (prompt_tokens): prompt_tokens already INCLUDE cached tokens
//     (the cache detail is a subset), so Input is prompt_tokens as reported.
//   - Anthropic shape (input_tokens): input_tokens EXCLUDES cache reads and
//     cache creation, so Input = input_tokens + cache_read + cache_creation.
//   - Cache reads and writes are tracked separately as subsets of Input.
//   - Total is always Input + Output, never re-adding the cache subsets.
func (t *tokenUsage) toRecord() store.Tokens {
	// Cache decomposition: read (cached_tokens / cache_read_input_tokens /
	// prompt_tokens_details.cached_tokens) and write (cache_creation_input_tokens
	// / prompt_tokens_details.cache_creation_tokens).
	var read, write int
	cachePresent := false
	if t.CachedTokens != nil {
		read = *t.CachedTokens
		cachePresent = true
	}
	if t.CacheReadInputTokens != nil && *t.CacheReadInputTokens > 0 {
		read = *t.CacheReadInputTokens
		cachePresent = true
	}
	if t.PromptTokensDetails != nil {
		if t.PromptTokensDetails.CachedTokens != nil {
			if read == 0 {
				read = *t.PromptTokensDetails.CachedTokens
			}
			cachePresent = true
		}
		if t.PromptTokensDetails.CacheCreationTokens != nil {
			write = *t.PromptTokensDetails.CacheCreationTokens
			cachePresent = true
		}
	}
	if t.CacheCreationInputTokens != nil {
		write = *t.CacheCreationInputTokens
		cachePresent = true
	}

	in, out := 0, 0
	openAIShape := t.PromptTokens != nil
	if openAIShape {
		in = *t.PromptTokens
	} else if t.InputTokens != nil {
		// Anthropic: input_tokens excludes the cache buckets.
		in = *t.InputTokens + read + write
	}
	if t.CompletionTokens != nil {
		out = *t.CompletionTokens
	} else if t.OutputTokens != nil {
		out = *t.OutputTokens
	}
	if in == 0 && out == 0 && t.TotalTokens != nil && *t.TotalTokens > 0 {
		// Some providers report only total_tokens.
		in = *t.TotalTokens
	}

	provenance := store.CacheUnknown
	if cachePresent {
		if read > 0 || write > 0 {
			provenance = store.CacheObserved
		} else {
			provenance = store.CacheSynthesized
		}
	}
	return store.Tokens{
		Input:           in,
		Output:          out,
		Cached:          read,
		CacheWrite:      write,
		Total:           in + out,
		Reported:        t.reported(),
		CacheProvenance: provenance,
	}
}
