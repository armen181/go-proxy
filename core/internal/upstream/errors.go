package upstream

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// Error is a structured upstream error extracted from an HTTP error response.
// It is intentionally JSON-friendly so it can be surfaced over the admin API
// and SSE.
type Error struct {
	StatusCode int    `json:"statusCode"`
	Type       string `json:"type"`
	Message    string `json:"message"`
	LimitName  string `json:"limitName,omitempty"`
	Workspace  string `json:"workspace,omitempty"`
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

// retryAfterSecs parses the retry-after header. It accepts both a plain
// integer number of seconds (as produced by the Zen API) and an HTTP-date.
func retryAfterSecs(h string) int {
	if h == "" {
		return 0
	}
	if n, err := strconv.Atoi(h); err == nil {
		if n < 0 {
			return 0
		}
		return n
	}
	return 0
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
		Raw:            string(body),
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
		Raw:            string(body),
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

	// Classify: 401 → auth; insufficient credits → usage limit; 429 →
	// usage-ish rate limit (failover with retry-after).
	lower := strings.ToLower(e.Message)
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		e.Type = "AuthError"
	case strings.Contains(lower, "insufficient credits") || strings.Contains(lower, "credits") && resp.StatusCode == http.StatusForbidden:
		e.Type = "GoUsageLimitError"
	case resp.StatusCode == http.StatusTooManyRequests:
		e.Type = "GoUsageLimitError"
	}
	return e
}
