package proxy

import (
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

func TestContextRatioLetsFittingHistoryThrough(t *testing.T) {
	body := buildBigChatHistory(80, 4000)
	f := config.Facts{ContextWindow: 100000}
	_, trunc1, over1, _ := enforceChatContextLimitFactsRatio(body, "deepseek-flash", f, 1)
	if over1 != nil || trunc1 == nil || !trunc1.Truncated {
		t.Fatalf("ratio 1: trunc=%v over=%v, want truncation", trunc1, over1)
	}
	_, truncHalf, overHalf, est := enforceChatContextLimitFactsRatio(body, "deepseek-flash", f, 0.5)
	if overHalf != nil || (truncHalf != nil && truncHalf.Truncated) {
		t.Fatalf("ratio 0.5: trunc=%v over=%v, want passthrough", truncHalf, overHalf)
	}
	if est <= 0 {
		t.Fatal("estimate not returned")
	}
}

func TestIsContextLengthError(t *testing.T) {
	if !isContextLengthError(&upstream.Error{StatusCode: 400, Type: "invalid_request_error", Message: "This model's maximum context length is 128000 tokens"}) {
		t.Fatal("maximum context length not recognized")
	}
	if isContextLengthError(&upstream.Error{StatusCode: 400, Type: "invalid_request_error", Message: "bad tool shape"}) {
		t.Fatal("unrelated 400 recognized")
	}
}
