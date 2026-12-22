package upstream

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/quota"
)

const odTestConcurrencyBody = `{"error":{"code":"tier_limit_exceeded","message":"[code=tier_limit_exceeded] membership concurrency limit exceeded: 11/10 resets 2026-10-13T16:16:30Z","type":"tier_limit_exceeded"}}`

const odTestNotEntitledBody = `{"error":{"code":"tier_request_kind_not_entitled","message":"[code=tier_request_kind_not_entitled] membership tier \"go\" is not entitled to use this model for chat_completions: go","type":"tier_request_kind_not_entitled"}}`

// The concurrency/tier limit is a short concurrency limit whatever status
// carries it, and its wait is the reset the body states (default 10s when
// stale). It is not an exhausted quota.
func TestOpenDesignConcurrencyLimitIsConcurrency(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusTooManyRequests} {
		resp := &http.Response{StatusCode: status, Header: http.Header{}}
		e := ParseOpenDesignError(resp, []byte(odTestConcurrencyBody))
		if e.Cause != "concurrency_limit" || !IsConcurrencyLimit(e) {
			t.Fatalf("status %d: cause=%q, want concurrency_limit", status, e.Cause)
		}
		if got := ClassifyLimit(e); got != LimitRate {
			t.Fatalf("status %d: ClassifyLimit=%v, want rate", status, got)
		}
		if e.RetryAfterSecs != 10 {
			t.Fatalf("status %d: stale reset should default to 10s, got %d", status, e.RetryAfterSecs)
		}
	}
	future := time.Now().Add(90 * time.Second).UTC().Truncate(time.Second)
	body := fmt.Sprintf(`{"error":{"code":"tier_limit_exceeded","message":"membership concurrency limit exceeded: 11/10 resets %s","type":"tier_limit_exceeded"}}`, future.Format(time.RFC3339))
	e := ParseOpenDesignError(&http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{}}, []byte(body))
	if e.RetryAfterSecs < 80 || e.RetryAfterSecs > 90 {
		t.Fatalf("RetryAfterSecs=%d, want about 90 from the stated reset", e.RetryAfterSecs)
	}
}

// Not-entitled is a plan gate: it fails over but is not a rate limit, so it
// never benches the account for a window.
func TestOpenDesignNotEntitledIsPlanGated(t *testing.T) {
	e := ParseOpenDesignError(&http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{}}, []byte(odTestNotEntitledBody))
	if e.Cause != "plan_gated" {
		t.Fatalf("cause=%q, want plan_gated", e.Cause)
	}
	if got := ClassifyLimit(e); got != LimitNone {
		t.Fatalf("ClassifyLimit=%v, want none (no bench)", got)
	}
}

// An unknown model is classified so the caller can move to the next provider
// without benching the account.
func TestOpenDesignUnknownModelIsModelNotFound(t *testing.T) {
	body := []byte(`{"error":{"message":"model deepseek-x is not supported"}}`)
	e := ParseOpenDesignError(&http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}}, body)
	if e.Cause != "model_not_found" {
		t.Fatalf("cause=%q, want model_not_found", e.Cause)
	}
	if got := ClassifyLimit(e); got != LimitNone {
		t.Fatalf("ClassifyLimit=%v, want none (no cooldown)", got)
	}
}

// A revoked key must not ride on a catalog another key warmed: UsageFor
// validates the account's own key against the link API.
func TestOpenDesignUsageDetectsRevokedKey(t *testing.T) {
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		hits[auth]++
		if auth != "Bearer sk-test-good" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"deepseek-v4.1-flash","object":"model"}]}`))
	}))
	defer srv.Close()

	c := NewOpenDesignClientWithClient(srv.URL+"/v1", "", &http.Client{})
	ctx := context.Background()
	if _, err := c.UsageFor(ctx, quota.AccountRef{ID: "good", Key: "sk-test-good", Enabled: true}); err != nil {
		t.Fatalf("good key UsageFor: %v", err)
	}
	_, err := c.UsageFor(ctx, quota.AccountRef{ID: "revoked", Key: "sk-test-revoked", Enabled: true})
	if err == nil {
		t.Fatal("revoked key passed UsageFor on a catalog another key warmed")
	}
	if e, ok := err.(*Error); !ok || !e.IsAuthError() {
		t.Fatalf("revoked key error = %v, want an AuthError", err)
	}
	if hits["Bearer sk-test-revoked"] != 1 {
		t.Fatalf("revoked key hits=%d, want 1 real validation request", hits["Bearer sk-test-revoked"])
	}
}

// A validated key is not re-checked on every poll within the TTL.
func TestOpenDesignUsageCachesPerKeyValidation(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer srv.Close()
	c := NewOpenDesignClientWithClient(srv.URL+"/v1", "", &http.Client{})
	acct := quota.AccountRef{ID: "a", Key: "sk-test-a", Enabled: true}
	for i := 0; i < 3; i++ {
		if _, err := c.UsageFor(context.Background(), acct); err != nil {
			t.Fatalf("poll %d: %v", i, err)
		}
	}
	if n != 1 {
		t.Fatalf("validation requests=%d, want 1 within the TTL", n)
	}
}
