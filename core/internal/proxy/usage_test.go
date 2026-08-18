package proxy

import (
	"io"
	"strings"
	"testing"
)

// TestSniffReaderCapturesLateUsage: the usage (with cached tokens) arrives in
// the final SSE chunk — far past the old 256-byte first parse. The reader must
// re-parse as the buffer grows so the cache count is captured.
func TestSniffReaderCapturesLateUsage(t *testing.T) {
	// Build a stream: lots of text deltas, then the usage chunk with cache.
	var sb strings.Builder
	for i := 0; i < 200; i++ {
		sb.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"aaaaaaaaaa\"}}]}\n\n")
	}
	sb.WriteString("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":20,\"prompt_tokens_details\":{\"cached_tokens\":70}}}\n\n")
	sb.WriteString("data: [DONE]\n\n")

	sr := &sniffReader{r: strings.NewReader(sb.String())}
	_, _ = io.Copy(io.Discard, sr)
	if sr.tokens.Cached != 70 {
		t.Fatalf("cached = %d, want 70 (late usage chunk missed)", sr.tokens.Cached)
	}
	if sr.tokens.Input != 100 || sr.tokens.Output != 20 {
		t.Fatalf("tokens = %+v", sr.tokens)
	}
}
