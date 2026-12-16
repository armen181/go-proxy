package proxy

import (
	"net/http"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// classifyODNotEntitledBody and classifyODConcurrencyBody are the Open-Design error shapes
// recorded in upstream's tests (tier plan gate, membership concurrency limit).
const (
	classifyODNotEntitledBody = `{"error":{"code":"tier_request_kind_not_entitled","message":"[code=tier_request_kind_not_entitled] membership tier \"go\" is not entitled to use this model for chat_completions: go","type":"tier_request_kind_not_entitled"}}`
	classifyODConcurrencyBody = `{"error":{"code":"tier_limit_exceeded","message":"[code=tier_limit_exceeded] membership concurrency limit exceeded: 11/10 resets 2026-10-13T16:16:30Z","type":"tier_limit_exceeded"}}`
)

// TestClassifyAttemptTable pins every branch of the failover loop's error
// classification: provider x status x body -> verdict. Each verdict flag
// is independent; the loop applies them in its fixed order (Open-Design plan
// gate, limit, model-not-found, auth, Command Code plan gate, default).
func TestClassifyAttemptTable(t *testing.T) {
	cases := []struct {
		name   string
		kind   config.ProviderKind
		status int
		body   string
		want   attemptVerdict
	}{
		{"opencode 429 usage limit is quota", config.ProviderOpenCode, 429,
			`{"error":{"type":"GoUsageLimitError","message":"usage limit reached"}}`,
			attemptVerdict{Limit: upstream.LimitQuota}},
		{"opencode 429 plain is rate", config.ProviderOpenCode, 429,
			`{"error":{"type":"RateLimitError","message":"slow down"}}`,
			attemptVerdict{Limit: upstream.LimitRate}},
		{"opencode 402 is quota", config.ProviderOpenCode, 402,
			`{"error":{"message":"payment required"}}`,
			attemptVerdict{Limit: upstream.LimitQuota}},
		{"opencode 403 quota wording is quota", config.ProviderOpenCode, 403,
			`{"error":{"message":"quota exhausted for workspace"}}`,
			attemptVerdict{Limit: upstream.LimitQuota}},
		{"opencode 401 is auth", config.ProviderOpenCode, 401,
			`{"error":{"type":"AuthError","message":"Missing API key."}}`,
			attemptVerdict{Auth: true}},
		{"opencode 404 is model not found", config.ProviderOpenCode, 404,
			`{"error":{"message":"nope"}}`,
			attemptVerdict{ModelNotFound: true}},
		{"opencode 400 invalid model is model not found", config.ProviderOpenCode, 400,
			`{"error":{"message":"invalid model: foo"}}`,
			attemptVerdict{ModelNotFound: true}},
		{"opencode 400 other is terminal", config.ProviderOpenCode, 400,
			`{"error":{"message":"bad field"}}`,
			attemptVerdict{}},
		{"opencode 500 is server error", config.ProviderOpenCode, 500,
			`{"error":{"message":"boom"}}`,
			attemptVerdict{ServerError: true}},
		{"opencode 503 credits wording is not a limit on 5xx", config.ProviderOpenCode, 503,
			`{"error":{"message":"insufficient credits"}}`,
			attemptVerdict{ServerError: true}},

		{"commandcode 403 plan gate", config.ProviderCommandCode, 403,
			`{"error":{"type":"upgrade_required","message":"Your Go plan doesn't include API access"}}`,
			attemptVerdict{CommandPlanGated: true}},
		{"commandcode 403 model not in plan", config.ProviderCommandCode, 403,
			`{"error":{"code":"MODEL_NOT_IN_PLAN","message":"Model/provider not recognized"}}`,
			attemptVerdict{ModelNotFound: true}},
		{"commandcode 403 insufficient credits is quota", config.ProviderCommandCode, 403,
			`{"error":{"message":"insufficient credits"}}`,
			attemptVerdict{Limit: upstream.LimitQuota}},
		{"commandcode 429 without credits is rate", config.ProviderCommandCode, 429,
			`{"error":{"message":"slow down"}}`,
			attemptVerdict{Limit: upstream.LimitRate}},
		{"commandcode 401 is auth", config.ProviderCommandCode, 401,
			`{"error":{"type":"AuthError","message":"bad key"}}`,
			attemptVerdict{Auth: true}},
		{"commandcode 500 is server error", config.ProviderCommandCode, 500,
			`{"error":{"message":"gateway"}}`,
			attemptVerdict{ServerError: true}},

		{"open-design plan gate, no bench", config.ProviderOpenDesign, 403,
			classifyODNotEntitledBody,
			attemptVerdict{PlanGatedOD: true, ModelNotFound: true}},
		{"open-design plan gate that also says quota", config.ProviderOpenDesign, 403,
			`{"error":{"code":"tier_request_kind_not_entitled","message":"[code=tier_request_kind_not_entitled] membership tier \"go\" is not entitled; quota is exhausted","type":"tier_request_kind_not_entitled"}}`,
			attemptVerdict{PlanGatedOD: true, Limit: upstream.LimitQuota, ModelNotFound: true}},
		{"open-design concurrency is rate", config.ProviderOpenDesign, 429,
			classifyODConcurrencyBody,
			attemptVerdict{Limit: upstream.LimitRate}},
		{"open-design 402 insufficient balance is quota", config.ProviderOpenDesign, 402,
			`{"error":{"code":"insufficient_balance","message":"insufficient_balance: quota is exhausted"}}`,
			attemptVerdict{Limit: upstream.LimitQuota}},
		{"open-design 404 is model not found", config.ProviderOpenDesign, 404,
			`{"error":{"message":"model not found"}}`,
			attemptVerdict{ModelNotFound: true}},
		{"open-design 401 is auth", config.ProviderOpenDesign, 401,
			`{"error":{"message":"invalid key"}}`,
			attemptVerdict{Auth: true}},
		{"open-design 400 effort error is terminal", config.ProviderOpenDesign, 400,
			`{"error":{"message":"reasoning_effort must be one of low, medium"}}`,
			attemptVerdict{}},
		{"open-design 503 is server error", config.ProviderOpenDesign, 503,
			`gateway down`,
			attemptVerdict{ServerError: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: tc.status, Header: http.Header{}}
			got, uerr := classifyAttempt(tc.kind, resp, []byte(tc.body))
			if uerr == nil {
				t.Fatalf("classifyAttempt returned a nil *upstream.Error")
			}
			if got != tc.want {
				t.Fatalf("verdict = %+v, want %+v (cause %q, type %q)", got, tc.want, uerr.Cause, uerr.Type)
			}
		})
	}
}
