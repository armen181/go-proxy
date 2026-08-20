package upstream

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// RateLimitInfo is the quota hint harvested passively from an upstream
// response's rate-limit headers (zero extra requests — providers report
// remaining quota on every response, codex-router's rate-limit-headers.mjs).
type RateLimitInfo struct {
	// HasData reports whether any rate-limit header was present.
	HasData bool
	// Exhausted reports whether a remaining counter hit zero.
	Exhausted bool
	// Reset is when the exhausted window resets (zero when unknown).
	Reset time.Time
}

// ParseRateLimitHeaders reads the OpenAI-style (x-ratelimit-*) and
// Anthropic-style (anthropic-ratelimit-*) rate-limit headers. It is tolerant:
// unknown shapes simply contribute nothing.
func ParseRateLimitHeaders(h http.Header) RateLimitInfo {
	var info RateLimitInfo
	type counter struct {
		remaining string
		reset     string
	}
	var counters []counter
	// OpenAI-style pairs.
	for _, name := range []string{"requests", "tokens"} {
		rem := h.Get("X-Ratelimit-Remaining-" + name)
		if rem != "" {
			info.HasData = true
			counters = append(counters, counter{
				remaining: rem,
				reset:     h.Get("X-Ratelimit-Reset-" + name),
			})
		}
	}
	// Anthropic-style pairs.
	for _, name := range []string{"requests", "tokens", "input-tokens", "output-tokens"} {
		rem := h.Get("Anthropic-Ratelimit-" + name + "-remaining")
		if rem != "" {
			info.HasData = true
			counters = append(counters, counter{
				remaining: rem,
				reset:     h.Get("Anthropic-Ratelimit-" + name + "-reset"),
			})
		}
	}
	for _, c := range counters {
		n, err := strconv.ParseFloat(strings.TrimSpace(c.remaining), 64)
		if err != nil || n > 0 {
			continue
		}
		info.Exhausted = true
		if reset := parseResetValue(c.reset); !reset.IsZero() && (info.Reset.IsZero() || reset.Before(info.Reset)) {
			info.Reset = reset
		}
	}
	return info
}

// parseResetValue parses a rate-limit reset value: an RFC 3339 / HTTP date,
// an epoch seconds value, or a Go duration ("2m59.56s", "45s"). Returns the
// zero time when the value is empty or unparseable.
func parseResetValue(v string) time.Time {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t
	}
	if t, err := http.ParseTime(v); err == nil {
		return t
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return time.Now().Add(d)
	}
	if n, err := strconv.ParseFloat(v, 64); err == nil && n > 0 {
		// Epoch seconds are large (post-2001 > 1e9); small values are a
		// relative seconds count.
		if n > 1e9 {
			return time.Unix(int64(n), 0)
		}
		return time.Now().Add(time.Duration(n * float64(time.Second)))
	}
	return time.Time{}
}
