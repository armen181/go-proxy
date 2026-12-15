package upstream

import (
	"net/http"
	"time"
)

// openDesignConcurrencyDefaultSecs is the wait used for a concurrency/tier
// limit whose body states no usable reset.
const openDesignConcurrencyDefaultSecs = 10

// ParseOpenDesignError turns an Open-Design inference error into an *Error
// whose Cause the proxy's failover loop can act on:
//
//   - the membership concurrency limit (tier_limit_exceeded, any status) is a
//     short rate limit: Cause "rate_limit", waiting for the stated reset
//     (default 10s);
//   - tier_request_kind_not_entitled is a plan gate: Cause "plan_gated", which
//     fails over without benching the account;
//   - an unknown model (404/400) is Cause "model_not_found": fail over to the
//     next provider, no cooldown.
//
// Everything else keeps the generic ParseError classification.
func ParseOpenDesignError(resp *http.Response, body []byte) *Error {
	e := ParseError(resp, body)
	if _, _, resetsAt, ok := parseOpenDesignConcurrency(body); ok {
		e.Cause = "rate_limit"
		if e.RetryAfterSecs <= 0 {
			e.RetryAfterSecs = openDesignConcurrencyDefaultSecs
			if t, err := time.Parse(time.RFC3339, resetsAt); err == nil {
				if secs := int(time.Until(t).Seconds()); secs > 0 {
					e.RetryAfterSecs = secs
				}
			}
		}
		return e
	}
	if _, ok := parseOpenDesignTier(body); ok {
		e.Cause = "plan_gated"
		return e
	}
	if (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusBadRequest) && IsModelNotFound(e) {
		e.Cause = "model_not_found"
	}
	return e
}
