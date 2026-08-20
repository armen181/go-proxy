package upstream

import (
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestParseRateLimitHeadersOpenAIStyle(t *testing.T) {
	h := http.Header{}
	h.Set("X-Ratelimit-Remaining-Tokens", "0")
	h.Set("X-Ratelimit-Reset-Tokens", "2m59.56s")
	h.Set("X-Ratelimit-Remaining-Requests", "42")
	info := ParseRateLimitHeaders(h)
	if !info.HasData || !info.Exhausted {
		t.Fatalf("info = %+v, want HasData+Exhausted", info)
	}
	if info.Reset.IsZero() || !info.Reset.After(time.Now()) {
		t.Fatalf("Reset = %v, want ~3m in the future", info.Reset)
	}
	want := time.Now().Add(3 * time.Minute)
	if info.Reset.After(want.Add(10*time.Second)) || info.Reset.Before(time.Now().Add(2*time.Minute)) {
		t.Fatalf("Reset = %v, want ~now+3m", info.Reset)
	}
}

func TestParseRateLimitHeadersAnthropicStyle(t *testing.T) {
	reset := time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)
	h := http.Header{}
	h.Set("Anthropic-Ratelimit-Requests-Remaining", "0")
	h.Set("Anthropic-Ratelimit-Requests-Reset", reset)
	info := ParseRateLimitHeaders(h)
	if !info.Exhausted || info.Reset.IsZero() {
		t.Fatalf("info = %+v, want exhausted with reset", info)
	}
	if d := time.Until(info.Reset); d < 4*time.Minute || d > 6*time.Minute {
		t.Fatalf("Reset delta = %v, want ~5m", d)
	}
}

func TestParseRateLimitHeadersEpochAndNone(t *testing.T) {
	// Epoch seconds reset.
	h := http.Header{}
	epoch := time.Now().Add(10 * time.Minute).Unix()
	h.Set("X-Ratelimit-Remaining-Tokens", "0")
	h.Set("X-Ratelimit-Reset-Tokens", strconv.FormatInt(epoch, 10))
	info := ParseRateLimitHeaders(h)
	if !info.Exhausted || info.Reset.IsZero() {
		t.Fatalf("info = %+v, want exhausted with epoch reset", info)
	}
	// No headers → no data, not exhausted.
	if got := ParseRateLimitHeaders(http.Header{}); got.HasData || got.Exhausted {
		t.Fatalf("empty headers = %+v, want zero value", got)
	}
	// Remaining > 0 → not exhausted.
	h2 := http.Header{}
	h2.Set("X-Ratelimit-Remaining-Tokens", "1500")
	if got := ParseRateLimitHeaders(h2); !got.HasData || got.Exhausted {
		t.Fatalf("remaining>0 = %+v, want not exhausted", got)
	}
}
