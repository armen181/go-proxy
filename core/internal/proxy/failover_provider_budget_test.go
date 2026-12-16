package proxy

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// A request never stops while another provider can serve it: three 5xx
// answers from one provider use up that provider's budget, not the request's.
func TestServerErrorsMoveToNextProvider(t *testing.T) {
	od, odHits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-od1": {Status: 503, Body: `{"error":{"message":"overloaded"}}`},
		"sk-test-od2": {Status: 503, Body: `{"error":{"message":"overloaded"}}`},
		"sk-test-od3": {Status: 503, Body: `{"error":{"message":"overloaded"}}`},
	})
	oc, ocHits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-oc1": {Status: 200, Body: okChat},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), odAccount("od2"), odAccount("od3"), ocAccount("oc1")}, func(o *Options) {
		odWire(od.URL)(o)
		o.Client = upstream.New(oc.URL)
	})
	status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if odHits("sk-test-od1")+odHits("sk-test-od2")+odHits("sk-test-od3") != 3 || ocHits("sk-test-oc1") != 1 {
		t.Fatalf("hits od=%d/%d/%d oc=%d", odHits("sk-test-od1"), odHits("sk-test-od2"), odHits("sk-test-od3"), ocHits("sk-test-oc1"))
	}
}

// Same for connection resets after the request was written.
func TestConnectionResetsMoveToNextProvider(t *testing.T) {
	var resets atomic.Int32
	reset := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resets.Add(1)
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("no hijacker")
			return
		}
		c, _, err := hj.Hijack()
		if err == nil {
			_ = c.Close()
		}
	}))
	t.Cleanup(reset.Close)
	oc, ocHits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-oc1": {Status: 200, Body: okChat},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), odAccount("od2"), odAccount("od3"), ocAccount("oc1")}, func(o *Options) {
		odWire(reset.URL)(o)
		o.Client = upstream.New(oc.URL)
	})
	status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if resets.Load() != 3 || ocHits("sk-test-oc1") != 1 {
		t.Fatalf("resets=%d oc=%d", resets.Load(), ocHits("sk-test-oc1"))
	}
}

// Within one provider the budget still holds: after three 5xx answers the
// provider's remaining accounts are not tried, and the client gets the
// upstream's own error (unchanged from before).
func TestServerErrorBudgetHoldsWithinProvider(t *testing.T) {
	od, odHits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-od1": {Status: 503, Body: `{"error":{"message":"overloaded"}}`},
		"sk-test-od2": {Status: 503, Body: `{"error":{"message":"overloaded"}}`},
		"sk-test-od3": {Status: 503, Body: `{"error":{"message":"overloaded"}}`},
		"sk-test-od4": {Status: 200, Body: okChat},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), odAccount("od2"), odAccount("od3"), odAccount("od4")}, odWire(od.URL))
	status, _, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 503 {
		t.Fatalf("status=%d, want the upstream's 503", status)
	}
	if odHits("sk-test-od4") != 0 {
		t.Fatalf("od4 tried after the provider's budget was spent")
	}
}
