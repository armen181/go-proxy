package upstream

import (
	"net/http"
	"testing"
	"time"
)

// odInsufficient is the verbatim shape of the Open-Design 402 the live
// account returned on 2026-12-15 when its Coding Plan quota ran out.
const odInsufficient = `{"error":{"type":"insufficient_balance","code":"insufficient_balance","message":"[code=insufficient_balance] Coding Plan quota is exhausted and wallet balance is insufficient. Please top up your wallet to continue now. Coding Plan quota resets at 2026-12-19T18:28:22Z; this does not replenish your wallet."}}`

func errFor(status int, body string) *Error {
	return ParseError(&http.Response{StatusCode: status, Header: http.Header{}}, []byte(body))
}

func TestClassifyLimit(t *testing.T) {
	cases := []struct {
		name string
		e    *Error
		want LimitKind
	}{
		{"od 402 balance", errFor(402, odInsufficient), LimitQuota},
		{"bare 402", errFor(402, `{}`), LimitQuota},
		{"go usage limit", &Error{StatusCode: 429, Type: "GoUsageLimitError"}, LimitQuota},
		{"cc credits 403", &Error{StatusCode: 403, Message: "Insufficient credits"}, LimitQuota},
		{"quota wording on 429", errFor(429, `{"error":{"message":"monthly usage limit reached"}}`), LimitQuota},
		{"plain 429", errFor(429, `{"error":{"message":"Too many requests"}}`), LimitRate},
		{"500", errFor(500, `{}`), LimitNone},
		{"401", errFor(401, `{}`), LimitNone},
		{"400 unrelated", errFor(400, `{"error":{"message":"messages: invalid tool_call_id"}}`), LimitNone},
		{"nil", nil, LimitNone},
	}
	for _, c := range cases {
		if got := ClassifyLimit(c.e); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestParseResetTime(t *testing.T) {
	got, ok := ParseResetTime("… Coding Plan quota resets at 2026-12-19T18:28:22Z; this does not …")
	if !ok || !got.Equal(time.Date(2026, 12, 19, 18, 28, 22, 0, time.UTC)) {
		t.Fatalf("got %v %v", got, ok)
	}
	if _, ok := ParseResetTime("no time here"); ok {
		t.Fatal("false positive")
	}
	if got, ok := ParseResetTime("limit resets on 2026-12-20T01:00:00+04:00"); !ok || got.UTC().Hour() != 21 {
		t.Fatalf("offset: %v %v", got, ok)
	}
	if got, ok := ParseResetTime(odInsufficient); !ok || got.UTC().Day() != 19 {
		t.Fatalf("raw body: %v %v", got, ok)
	}
}

func TestIsModelNotFound(t *testing.T) {
	if !IsModelNotFound(errFor(404, `{}`)) {
		t.Error("404")
	}
	if !IsModelNotFound(errFor(400, `{"error":{"message":"model deepseek-x is not supported"}}`)) {
		t.Error("400 unsupported")
	}
	if IsModelNotFound(errFor(400, `{"error":{"message":"messages: invalid tool_call_id"}}`)) {
		t.Error("false positive")
	}
	if IsModelNotFound(nil) {
		t.Error("nil")
	}
}

func ccErrFor(status int, body string) *Error {
	return ParseCommandError(&http.Response{StatusCode: status, Header: http.Header{}}, []byte(body))
}

// Review M1: Command Code labels every 429 GoUsageLimitError but marks a
// plain one Cause=rate_limit — that is a short rate limit, not a quota wall.
func TestClassifyCommandCode429IsRate(t *testing.T) {
	if got := ClassifyLimit(ccErrFor(429, `{"error":{"message":"Too many requests"}}`)); got != LimitRate {
		t.Fatalf("cc plain 429 = %v, want rate", got)
	}
	if got := ClassifyLimit(ccErrFor(429, `{"error":{"message":"Insufficient credits"}}`)); got != LimitQuota {
		t.Fatalf("cc credits 429 = %v, want quota", got)
	}
}

// Review M3: quota wording only counts on limit-shaped statuses; a 400 that
// echoes prompt text or a 503 mentioning a balance must not bench an account.
func TestClassifyQuotaWordingNeedsLimitStatus(t *testing.T) {
	echo := errFor(400, `{"error":{"message":"bad request: you wrote insufficient_balance resets at 2027-06-01T00:00:00Z"}}`)
	if got := ClassifyLimit(echo); got != LimitNone {
		t.Fatalf("400 echo = %v, want none", got)
	}
	if got := ClassifyLimit(errFor(503, `{"error":{"message":"insufficient balance on provider account"}}`)); got != LimitNone {
		t.Fatalf("503 = %v, want none", got)
	}
}

// Review I2: Command Code's "model unavailable" answers are 403s.
func TestIsModelNotFoundCommandCode403(t *testing.T) {
	if !IsModelNotFound(ccErrFor(403, `{"error":{"code":"MODEL_NOT_IN_PLAN","message":"model not in plan"}}`)) {
		t.Error("MODEL_NOT_IN_PLAN")
	}
	if !IsModelNotFound(ccErrFor(403, `{"error":{"message":"Model/provider not recognized"}}`)) {
		t.Error("not recognized")
	}
	if IsModelNotFound(ccErrFor(403, `{"error":{"code":"upgrade_required","message":"Your Go plan doesn't include API access"}}`)) {
		t.Error("plan gate is account-level, not model-not-found")
	}
}

// Review I6: Open-Design concurrency limits say "resets <time>" without "at".
func TestParseResetTimeWithoutPreposition(t *testing.T) {
	got, ok := ParseResetTime("membership concurrency limit exceeded: 11/10 resets 2026-12-15T16:16:30Z")
	if !ok || !got.Equal(time.Date(2026, 12, 15, 16, 16, 30, 0, time.UTC)) {
		t.Fatalf("got %v %v", got, ok)
	}
}

// String names the kind in test diagnostics (fmt uses it for %v).
func (k LimitKind) String() string {
	switch k {
	case LimitRate:
		return "rate"
	case LimitQuota:
		return "quota"
	}
	return "none"
}
