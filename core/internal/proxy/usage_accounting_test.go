package proxy

import (
	"testing"

	"github.com/goproxy/goproxy-core/internal/store"
)

// TestUsageOpenAIShape: OpenAI prompt_tokens already INCLUDE cached tokens; the
// cache detail is a subset, Total is input+output, and the cached count is
// classified observed.
func TestUsageOpenAIShape(t *testing.T) {
	body := []byte(`{"usage":{"prompt_tokens":1000,"completion_tokens":50,"total_tokens":1050,"prompt_tokens_details":{"cached_tokens":800}}}`)
	got := parseUsageTokens(body)
	if !got.Reported {
		t.Fatal("usage must be marked reported")
	}
	if got.Input != 1000 || got.Output != 50 || got.Cached != 800 {
		t.Fatalf("tokens = %+v", got)
	}
	if got.Total != 1050 {
		t.Fatalf("total = %d, want 1050 (input+output, cached not re-added)", got.Total)
	}
	if got.CacheProvenance != store.CacheObserved {
		t.Fatalf("provenance = %q, want observed", got.CacheProvenance)
	}
}

// TestUsageCacheMissIsSynthesized: a wire-parsed all-zero cache detail is not a
// measured miss; it must not enter the hit-rate denominator as a zero.
func TestUsageCacheMissIsSynthesized(t *testing.T) {
	body := []byte(`{"usage":{"prompt_tokens":500,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":0}}}`)
	got := parseUsageTokens(body)
	if got.CacheProvenance != store.CacheSynthesized {
		t.Fatalf("provenance = %q, want synthesized", got.CacheProvenance)
	}
	if got.Cached != 0 || got.Total != 510 {
		t.Fatalf("tokens = %+v", got)
	}
}

// TestUsageNoCacheTelemetryIsUnknown: no cache fields at all → unknown, not a
// zero-token cache miss.
func TestUsageNoCacheTelemetryIsUnknown(t *testing.T) {
	body := []byte(`{"usage":{"prompt_tokens":100,"completion_tokens":5}}`)
	got := parseUsageTokens(body)
	if got.CacheProvenance != store.CacheUnknown {
		t.Fatalf("provenance = %q, want unknown", got.CacheProvenance)
	}
}

// TestUsageAnthropicShape: input_tokens EXCLUDES cache reads and creation, so
// Input folds them in; reads and writes stay separately decomposed.
func TestUsageAnthropicShape(t *testing.T) {
	body := []byte(`{"usage":{"input_tokens":100,"output_tokens":20,"cache_read_input_tokens":900,"cache_creation_input_tokens":50}}`)
	got := parseUsageTokens(body)
	if got.Input != 1050 {
		t.Fatalf("input = %d, want 1050 (100 fresh + 900 read + 50 write)", got.Input)
	}
	if got.Cached != 900 || got.CacheWrite != 50 {
		t.Fatalf("cache decomposition = read %d write %d", got.Cached, got.CacheWrite)
	}
	if got.Total != 1070 {
		t.Fatalf("total = %d, want 1070", got.Total)
	}
	if got.CacheProvenance != store.CacheObserved {
		t.Fatalf("provenance = %q, want observed", got.CacheProvenance)
	}
}

// TestUsageAnthropicSSE: the same shape arriving in an SSE data line.
func TestUsageAnthropicSSE(t *testing.T) {
	sse := []byte("event: message_delta\ndata: {\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"cache_read_input_tokens\":4000}}\n\n")
	got := parseUsageTokens(sse)
	if got.Input != 4010 || got.Cached != 4000 || got.Total != 4012 {
		t.Fatalf("tokens = %+v", got)
	}
}
