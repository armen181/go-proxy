package proxy

import (
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// M4: a non-limit error (401) from the LAST fallback account, after an earlier
// account was benched for quota, must end with the clear all-exhausted reply —
// never the raw upstream 401 body.
func TestFailoverLastAccountAuthErrorAfterLimitGivesCleanMessage(t *testing.T) {
	od, _, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-od1": {Status: 402, Body: odInsufficientAt(time.Now().Add(96 * time.Hour))},
	})
	oc, _, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-oc1": {Status: 401, Body: `{"error":{"message":"RAW-UPSTREAM-AUTH-BODY invalid key"}}`},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), ocAccount("oc1")}, func(o *Options) {
		odWire(od.URL)(o)
		o.Client = upstream.New(oc.URL)
	})
	status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 429 || !strings.Contains(body, "All accounts for") {
		t.Fatalf("status=%d body=%s, want 429 all-exhausted message", status, body)
	}
	if strings.Contains(body, "RAW-UPSTREAM-AUTH-BODY") {
		t.Fatalf("raw upstream error leaked to client: %s", body)
	}
}

// M6: when every candidate is exhausted inside the failover loop, an
// "all.limited" event is published (the same event the router path emits).
func TestFailoverExhaustedInLoopPublishesAllLimited(t *testing.T) {
	od, _, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-od1": {Status: 402, Body: odInsufficientAt(time.Now().Add(96 * time.Hour))},
	})
	oc, _, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-oc1": {Status: 402, Body: odInsufficientAt(time.Now().Add(96 * time.Hour))},
	})
	bus := NewEventBus()
	events, cancel := bus.Subscribe()
	defer cancel()
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), ocAccount("oc1")}, func(o *Options) {
		odWire(od.URL)(o)
		o.Client = upstream.New(oc.URL)
		o.Bus = bus
	})
	status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 429 || !strings.Contains(body, "All accounts for") {
		t.Fatalf("status=%d body=%s", status, body)
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case e := <-events:
			if e.Type == EventAllLimited {
				return
			}
		case <-deadline:
			t.Fatal("no all.limited event published after the failover loop ran out")
		}
	}
}
