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
