package proxy

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// A transient failure of the pinned provider's account retries that account
// once before moving on to a fallback provider's account.
func TestTransientPeerErrorRetriedBeforeFallback(t *testing.T) {
	fake, hits := seqFake(t, map[string][]fakeReply{
		"sk-test-od2": {{Status: 400, Body: odUpstreamErr}, {Status: 200, Body: okChat}},
		"sk-test-oc1": {{Status: 200, Body: okChat}},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("od2"), ocAccount("oc1")}, func(o *Options) {
		odWire(fake.URL)(o)
		o.Client = upstream.New(fake.URL)
	})
	status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 200 || hits("sk-test-od2") != 2 || hits("sk-test-oc1") != 0 {
		t.Fatalf("status=%d od2=%d oc1=%d body=%s; want the same account retried before the fallback",
			status, hits("sk-test-od2"), hits("sk-test-oc1"), body)
	}
}

// If the retried pinned account still fails temporarily and the fallback
// provider is out of quota, the client gets the real 502, not "all accounts
// out of quota".
func TestTransientPeerErrorKeptWhenFallbackExhausted(t *testing.T) {
	fake, hits := seqFake(t, map[string][]fakeReply{
		"sk-test-od1": {{Status: 402, Body: odInsufficientAt(time.Now().Add(96 * time.Hour))}},
		"sk-test-od2": {{Status: 400, Body: odUpstreamErr}},
		"sk-test-oc1": {{Status: 402, Body: odInsufficientAt(time.Now().Add(96 * time.Hour))}},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), odAccount("od2"), ocAccount("oc1")}, func(o *Options) {
		odWire(fake.URL)(o)
		o.Client = upstream.New(fake.URL)
	})
	status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != http.StatusBadGateway || !strings.Contains(body, "could not be completed") {
		t.Fatalf("status=%d body=%s; want the real 502 upstream error", status, body)
	}
	if strings.Contains(body, "All accounts for") {
		t.Fatalf("all-exhausted message hid the real error: %s", body)
	}
	if hits("sk-test-od2") != 2 {
		t.Fatalf("od2 hits = %d, want the same-account retry", hits("sk-test-od2"))
	}
}
