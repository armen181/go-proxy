package upstream

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrMalformedBody marks a client request body that cannot be used at all
// (invalid JSON). It is a CLIENT error — a 400, never an upstream failure — so
// the proxy must neither fail over to another account nor report a 502 for it.
var ErrMalformedBody = errors.New("malformed request body")

// rawCap bounds how much of an upstream error body is kept in Error.Raw (the
// struct is JSON-friendly and can surface over the admin API / SSE; error
// bodies occasionally echo request material, so keep only a display snippet).
const rawCap = 4096

// Error is a structured upstream error extracted from an HTTP error response.
// It is intentionally JSON-friendly so it can be surfaced over the admin API
// and SSE.
type Error struct {
	StatusCode int    `json:"statusCode"`
	Type       string `json:"type"`
	Message    string `json:"message"`
	// Cause separates an ordinary rate limit from quota exhaustion so failover
	// policy, metrics and the UI can tell "wait" from "switch account".
	// Values: "rate_limit", "quota_exhausted", "" (other).
	Cause     string `json:"cause,omitempty"`
	LimitName string `json:"limitName,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	// RetryAfterSecs is the value of the retry-after header, 0 if absent.
	RetryAfterSecs int    `json:"retryAfterSecs,omitempty"`
	Raw            string `json:"raw,omitempty"`
}

// Error implements the error interface.
func (e *Error) Error() string {
	return fmt.Sprintf("upstream %d %s: %s", e.StatusCode, e.Type, e.Message)
}

// IsUsageLimit reports whether e is the quota-exhausted error that must
// trigger account failover.
func (e *Error) IsUsageLimit() bool { return e.Type == "GoUsageLimitError" }

// IsAuthError reports whether e is an authentication error (401).
func (e *Error) IsAuthError() bool {
	return e.Type == "AuthError" || e.StatusCode == http.StatusUnauthorized
}

// LimitKind separates the two reasons an account must step aside: a short
// rate limit ("wait a minute") and an exhausted quota or balance ("switch
// until the reset").
type LimitKind int

const (
	// LimitNone: the error is not a limit (auth, bad request, 5xx, …).
	LimitNone LimitKind = iota
	// LimitRate: an ordinary rate limit; the account is usable again soon.
	LimitRate
	// LimitQuota: quota, credits or wallet balance exhausted; the account is
	// unusable until its plan window resets (or it is topped up).
	LimitQuota
)

func (k LimitKind) String() string {
	switch k {
	case LimitRate:
		return "rate"
	case LimitQuota:
		return "quota"
	}
	return "none"
}

// quotaWording is matched case-insensitively against an error's type,
// message and raw body. Every provider words exhaustion differently:
// Open-Design "insufficient_balance … quota is exhausted", Command Code
// "insufficient credits", OpenCode Go "GoUsageLimitError" / usage limits.
var quotaWording = []string{
	"insufficient_balance",
	"insufficient balance",
	"quota is exhausted",
	"quota exhausted",
	"insufficient credits",
	"out of credits",
	"usage limit",
	"billing hard limit",
}

// ClassifyLimit reports whether e means the account hit a limit, and which
// kind. Quota wording wins over a 429 status: a 429 that says "usage limit"
// is an exhausted quota, not a short rate limit. Wording only counts on
// limit-shaped statuses (402/403/429) so a 400 echoing prompt text, or a 5xx
// mentioning a balance, never benches an account.
func ClassifyLimit(e *Error) LimitKind {
	if e == nil {
		return LimitNone
	}
	if e.StatusCode == http.StatusPaymentRequired || e.Cause == "quota_exhausted" {
		return LimitQuota
	}
	switch e.StatusCode {
	case http.StatusForbidden, http.StatusTooManyRequests:
		hay := strings.ToLower(e.Type + " " + e.Message + " " + e.Raw)
		for _, w := range quotaWording {
			if strings.Contains(hay, w) {
				return LimitQuota
			}
		}
	}
	switch {
	case e.Cause == "rate_limit":
		// Command Code types every 429 GoUsageLimitError but marks one
		// without credit language as a plain rate limit.
		return LimitRate
	case e.IsUsageLimit():
		return LimitQuota
	case e.StatusCode == http.StatusTooManyRequests:
		return LimitRate
	}
	return LimitNone
}

var resetTimeRe = regexp.MustCompile(`(?i)reset(?:s|ting)?\s+(?:(?:at|on)\s+)?(\d{4}-\d{2}-\d{2}T[0-9:.]+(?:Z|[+-]\d{2}:\d{2}))`)

// ParseResetTime extracts the reset instant a provider states in an error
// message, e.g. Open-Design's "Coding Plan quota resets at
// 2026-12-19T18:28:22Z".
func ParseResetTime(s string) (time.Time, bool) {
	m := resetTimeRe.FindStringSubmatch(s)
	if m == nil {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, m[1])
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

var modelNotFoundWording = []string{"not found", "not supported", "does not exist", "unknown", "invalid model", "not available"}

// modelNotInPlanWording matches the 403s providers use for "this account's
// plan does not carry that model" (Command Code MODEL_NOT_IN_PLAN /
// "Model/provider not recognized"; Open-Design not-entitled).
var modelNotInPlanWording = []string{"model_not_in_plan", "not in plan", "not recognized", "not_entitled", "not entitled"}

// IsModelNotFound reports whether e says the requested model does not exist
// on this provider (as opposed to the account being unusable). A fallback
// provider answering this is skipped without being benched.
func IsModelNotFound(e *Error) bool {
	if e == nil {
		return false
	}
	if e.StatusCode == http.StatusNotFound {
		return true
	}
	if e.StatusCode == http.StatusForbidden {
		hay := strings.ToLower(e.Type + " " + e.Message + " " + e.Raw)
		for _, w := range modelNotInPlanWording {
			if strings.Contains(hay, w) {
				return true
			}
		}
		return false
	}
	if e.StatusCode != http.StatusBadRequest && e.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	msg := strings.ToLower(e.Message + " " + e.Raw)
	if !strings.Contains(msg, "model") {
		return false
	}
	for _, w := range modelNotFoundWording {
		if strings.Contains(msg, w) {
			return true
		}
	}
	return false
}

// retryAfterSecs parses the retry-after header. It accepts a plain integer
// number of seconds (as produced by the Zen API) and an HTTP-date
// (RFC 7231 §7.1.3), which some gateways send.
func retryAfterSecs(h string) int {
	if h == "" {
		return 0
	}
	if n, err := strconv.Atoi(strings.TrimSpace(h)); err == nil {
		if n < 0 {
			return 0
		}
		return n
	}
	if t, err := http.ParseTime(strings.TrimSpace(h)); err == nil {
		if d := int(time.Until(t).Seconds()); d > 0 {
			return d
		}
	}
	return 0
}

// rawSnippet caps the raw error body kept for display/export (rawCap).
func rawSnippet(body []byte) string {
	if len(body) > rawCap {
		return string(body[:rawCap])
	}
	return string(body)
}

// ParseError consumes a full error response (status + headers + body) and
// produces a structured Error. It tolerates every error shape the Zen API
// emits:
//
//	{"type":"error","error":{"type":"GoUsageLimitError","message":"...","metadata":null},
//	 "metadata":{"workspace":"wrk_...","limitName":"monthly"}}
//	{"error":{"type":"AuthError","message":"Missing API key."}}
//
// The top-level metadata object holds workspace+limitName for
// GoUsageLimitError; error.metadata (when present) is also honored.
func ParseError(resp *http.Response, body []byte) *Error {
	e := &Error{
		StatusCode:     resp.StatusCode,
		Type:           http.StatusText(resp.StatusCode),
		RetryAfterSecs: retryAfterSecs(resp.Header.Get("Retry-After")),
		Raw:            rawSnippet(body),
	}
	trimmed := body
	// Body may be huge; only inspect the first MB.
	if len(trimmed) > 1<<20 {
		trimmed = trimmed[:1<<20]
	}
	var doc struct {
		Type  string `json:"type"`
		Error struct {
			Type     string `json:"type"`
			Code     string `json:"code"`
			Message  string `json:"message"`
			Metadata *struct {
				LimitName string `json:"limitName"`
				Workspace string `json:"workspace"`
			} `json:"metadata"`
		} `json:"error"`
		Metadata *struct {
			LimitName string `json:"limitName"`
			Workspace string `json:"workspace"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(trimmed, &doc); err == nil {
		if doc.Error.Type != "" {
			e.Type = doc.Error.Type
		} else if doc.Error.Code != "" {
			e.Type = doc.Error.Code
		}
		if doc.Error.Message != "" {
			e.Message = doc.Error.Message
		}
		if doc.Metadata != nil {
			e.LimitName = doc.Metadata.LimitName
			e.Workspace = doc.Metadata.Workspace
		}
		if e.LimitName == "" && doc.Error.Metadata != nil {
			e.LimitName = doc.Error.Metadata.LimitName
			e.Workspace = doc.Error.Metadata.Workspace
		}
	}
	if e.Message == "" {
		e.Message = strings.TrimSpace(string(trimmed))
	}
	// A GoUsageLimitError is the plan/quota wall; a bare 429 is an ordinary
	// rate limit. Operators (and the retry policy) act differently on each.
	switch {
	case e.Type == "GoUsageLimitError":
		e.Cause = "quota_exhausted"
	case resp.StatusCode == http.StatusTooManyRequests:
		e.Cause = "rate_limit"
	}
	return e
}

// ParseErrorResponse is a convenience wrapper: reads the (capped) body and
// calls ParseError.
func ParseErrorResponse(resp *http.Response) (*Error, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	return ParseError(resp, body), nil
}

// ParseCommandError parses a Command Code gateway error response. Shapes:
//
//	401 → AuthError
//	403 "insufficient credits" → treated as a usage limit (Cooldown/failover)
//	403 "MODEL_NOT_IN_PLAN" / "not recognized" → plan error (surfaced)
//	429 → rate limit (retry-after honored)
//
// The returned *Error uses the same Type vocabulary as ParseError so the
// proxy's retry state machine (IsUsageLimit / IsAuthError) works unchanged.
func ParseCommandError(resp *http.Response, body []byte) *Error {
	e := &Error{
		StatusCode:     resp.StatusCode,
		Type:           http.StatusText(resp.StatusCode),
		RetryAfterSecs: retryAfterSecs(resp.Header.Get("Retry-After")),
		Raw:            rawSnippet(body),
	}
	trimmed := body
	if len(trimmed) > 1<<20 {
		trimmed = trimmed[:1<<20]
	}
	// Tolerate both {"error":{...}} and {"message":...} shapes.
	var doc struct {
		Error *struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
		Code    string `json:"code"`
	}
	if err := json.Unmarshal(trimmed, &doc); err == nil {
		if doc.Error != nil {
			if doc.Error.Message != "" {
				e.Message = doc.Error.Message
			}
			if doc.Error.Type != "" {
				e.Type = doc.Error.Type
			} else if doc.Error.Code != "" {
				e.Type = doc.Error.Code
			}
		}
		if e.Message == "" {
			e.Message = doc.Message
		}
		if e.Type == "" || e.Type == http.StatusText(resp.StatusCode) {
			if doc.Code != "" {
				e.Type = doc.Code
			}
		}
	}
	if e.Message == "" {
		e.Message = strings.TrimSpace(string(trimmed))
	}

	// Classify (explicit precedence — a bare "credits" mention only counts on
	// the statuses that actually report quota):
	//   401                          → auth
	//   "insufficient credits" + 402/403/429 → usage limit (cooldown/failover)
	//   any "credits" mention + 403  → usage limit
	//   429                          → usage-ish rate limit (failover, retry-after)
	lower := strings.ToLower(e.Message)
	insufficientCredits := strings.Contains(lower, "insufficient credits")
	mentionsCredits := strings.Contains(lower, "credits")
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		e.Type = "AuthError"
	case insufficientCredits && (resp.StatusCode == http.StatusPaymentRequired ||
		resp.StatusCode == http.StatusForbidden ||
		resp.StatusCode == http.StatusTooManyRequests):
		e.Type = "GoUsageLimitError"
	case resp.StatusCode == http.StatusForbidden && mentionsCredits:
		e.Type = "GoUsageLimitError"
	case resp.StatusCode == http.StatusTooManyRequests:
		e.Type = "GoUsageLimitError"
	}
	// Credit language marks the quota wall; a 429 without it is a plain rate
	// limit that should be waited out rather than failed over blindly.
	if insufficientCredits || (mentionsCredits && resp.StatusCode == http.StatusForbidden) {
		e.Cause = "quota_exhausted"
	} else if resp.StatusCode == http.StatusTooManyRequests {
		e.Cause = "rate_limit"
	}
	return e
}
