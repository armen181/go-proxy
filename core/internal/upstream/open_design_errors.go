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
//     short concurrency limit: Cause "concurrency_limit", waiting for the
//     stated reset (default 10s);
//   - tier_request_kind_not_entitled is a plan gate: Cause "plan_gated", which
//     fails over without benching the account;
//   - an unknown model (404/400) is Cause "model_not_found": fail over to the
//     next provider, no cooldown.
//
// Everything else keeps the generic ParseError classification.
func ParseOpenDesignError(resp *http.Response, body []byte) *Error {
	e := ParseError(resp, body)
	if _, _, resetsAt, ok := parseOpenDesignConcurrency(body); ok {
		e.Cause = "concurrency_limit"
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
	// [code=upstream_error] "The request could not be completed.": Open-Design's
	// backend failed. Live it came after ~25 s, 4 in 4000 requests, each with
	// successes of the same size right before and after: not the request's
	// fault, so it is retried like a server error.
	if code, _ := openDesignErrorParts(body); code == "upstream_error" {
		e.Cause = causeTransient
	}
	return e
}

// causeTransient marks a provider failure that is not the request's fault.
const causeTransient = "upstream_transient"

// IsTransientUpstream reports whether e is a provider failure worth one retry
// (Open-Design's upstream_error), whatever its HTTP status.
func IsTransientUpstream(e *Error) bool { return e != nil && e.Cause == causeTransient }

// IsConcurrencyLimit reports whether e is Open-Design's membership
// concurrency limit (too many simultaneous requests on the plan), which is
// not an exhausted quota.
func IsConcurrencyLimit(e *Error) bool { return e != nil && e.Cause == "concurrency_limit" }
