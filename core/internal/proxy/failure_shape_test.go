package proxy

import (
	"strings"
	"testing"
)

// A large failure must be logged with the context guard's uncapped estimate,
// not the TPM rate-limit's 1000-token placeholder.
func TestRequestShapeLargeBodyNotCapped(t *testing.T) {
	body := []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"` +
		strings.Repeat("a", 40000) + `"}]}`)
	shape := requestShape(body)
	if !strings.Contains(shape, "est ~") {
		t.Fatalf("shape has no token estimate: %q", shape)
	}
	if strings.Contains(shape, "est ~1000 tokens") {
		t.Fatalf("shape used the capped TPM estimate: %q", shape)
	}
	if got := estimateBodyTokens(body); got < 9000 || got > 12000 {
		t.Fatalf("estimateBodyTokens = %d, want ~10000", got)
	}
}

func TestEstimateBodyTokensCountsToolsAndInstructions(t *testing.T) {
	body := []byte(`{
		"instructions":"` + strings.Repeat("b", 4000) + `",
		"tools":[{"type":"function","function":{"name":"read","description":"` + strings.Repeat("c", 4000) + `"}}],
		"input":[{"role":"user","content":[{"type":"input_text","text":"` + strings.Repeat("d", 4000) + `"}]}]
	}`)
	if got := estimateBodyTokens(body); got < 2500 || got > 4000 {
		t.Fatalf("estimateBodyTokens = %d, want ~3000 tokens across instructions, tools and input", got)
	}
}
