package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// odConcurrencyAt is the verbatim Open-Design tier_limit_exceeded shape with a
// chosen reset.
func odConcurrencyAt(reset time.Time) string {
	return fmt.Sprintf(`{"error":{"code":"tier_limit_exceeded","message":"[code=tier_limit_exceeded] membership concurrency limit exceeded: 11/10 resets %s","type":"tier_limit_exceeded"}}`,
		reset.UTC().Format(time.RFC3339))
}

const odNotEntitledBody = `{"error":{"code":"tier_request_kind_not_entitled","message":"[code=tier_request_kind_not_entitled] membership tier \"go\" is not entitled to use this model for chat_completions: go","type":"tier_request_kind_not_entitled"}}`

// A concurrency limit on one account fails over to the next, and benches that
// account until the stated reset (not a quota window).
func TestOpenDesignConcurrencyLimitFailsOver(t *testing.T) {
	reset := time.Now().Add(60 * time.Second).UTC().Truncate(time.Second)
	fake, hits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-a": {Status: 400, Body: odConcurrencyAt(reset)},
		"sk-test-b": {Status: 200, Body: okChat},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("a"), odAccount("b")}, odWire(fake.URL))
	status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 200 || strings.Contains(body, "concurrency") {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if hits("sk-test-a") != 1 || hits("sk-test-b") != 1 {
		t.Fatalf("hits a=%d b=%d", hits("sk-test-a"), hits("sk-test-b"))
	}
	a, _ := h.reg.Get("a")
	if d := a.CooldownUntil.Sub(reset); d < -time.Second || d > time.Second {
		t.Fatalf("bench until %v, want the stated reset %v", a.CooldownUntil, reset)
	}
	if a.CooldownLimit != "" {
		t.Fatalf("CooldownLimit=%q: a concurrency limit must not mark a quota window", a.CooldownLimit)
	}
	if a.CooldownReason != "concurrency limit" {
		t.Fatalf("CooldownReason=%q, want concurrency limit", a.CooldownReason)
	}
}

// A plan-gated (not-entitled) answer fails over, is remembered for the key and
// flags the account, but does not bench it.
func TestOpenDesignNotEntitledRemembered(t *testing.T) {
	fake, hits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-a": {Status: 400, Body: odNotEntitledBody},
		"sk-test-b": {Status: 200, Body: okChat},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("a"), odAccount("b")}, odWire(fake.URL))
	if status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq); status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if hits("sk-test-a") != 1 || hits("sk-test-b") != 1 {
		t.Fatalf("hits a=%d b=%d", hits("sk-test-a"), hits("sk-test-b"))
	}
	a, _ := h.reg.Get("a")
	// "Not entitled" is about this model, not the account: the account keeps
	// serving every other model and is not labelled "no API access".
	if a.NoApiAccess {
		t.Fatal("a per-model plan gate flagged the whole account NoApiAccess")
	}
	if !a.CooldownUntil.IsZero() {
		t.Fatalf("plan gate benched the account until %v; it must only fail over", a.CooldownUntil)
	}
}

// /v1/responses carries the effort under reasoning.effort. A rejection that
// enumerates the accepted set is repaired (xhigh aliased to max) and retried
// once on the same account.
func TestOpenDesignResponsesEffortRepaired(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen = append(seen, string(b))
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(b), `"xhigh"`) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"reasoning effort is unsupported for deepseek-v4.1-flash; use one of low, high, max","type":"invalid_request_error"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"resp-od","object":"response"}`))
	}))
	defer srv.Close()
	h := newFailoverHarness(t, []config.Account{odAccount("a")}, odWire(srv.URL))
	body := `{"model":"deepseek-v4.1-flash","input":"hi","reasoning":{"effort":"xhigh"}}`
	if status, out, _ := h.post(t, "/open-design/v1/responses", body); status != 200 {
		t.Fatalf("status=%d body=%s", status, out)
	}
	if len(seen) != 2 {
		t.Fatalf("upstream requests=%d, want 2 (original + one repair)", len(seen))
	}
	if !strings.Contains(seen[1], `"reasoning_effort":"max"`) {
		t.Fatalf("repair retry body = %s, want effort max", seen[1])
	}
}

// A responses-shaped body (reasoning.effort) is repaired in place too.
func TestRepairOpenDesignEffortResponsesShape(t *testing.T) {
	errBody := []byte(`{"error":{"message":"reasoning effort is unsupported for deepseek-v4.1-flash; use one of low, high, max"}}`)
	body := []byte(`{"model":"deepseek-v4.1-flash","input":"hi","reasoning":{"effort":"xhigh"}}`)
	nb, action, ok := repairOpenDesignReasoningEffort(body, errBody)
	if !ok {
		t.Fatal("responses-shaped effort was not repaired")
	}
	if !strings.Contains(string(nb), `"reasoning":{"effort":"max"}`) {
		t.Fatalf("repaired body = %s (action %q), want reasoning.effort max", nb, action)
	}
}
