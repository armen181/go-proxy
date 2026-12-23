package proxy

import (
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// A bench published by failover carries the previous state and the reset time,
// so the UI can tell a transition from a repeated bench and show "next".
func TestFailoverBenchEventCarriesPrevStateAndUntil(t *testing.T) {
	reset := time.Now().Add(96 * time.Hour).UTC().Truncate(time.Second)
	fake, _, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-a": {Status: 402, Body: odInsufficientAt(reset)},
		"sk-test-b": {Status: 200, Body: okChat},
	})
	bus := NewEventBus()
	ch, cancel := bus.Subscribe()
	defer cancel()
	h := newFailoverHarness(t, []config.Account{odAccount("a"), odAccount("b")}, func(o *Options) {
		odWire(fake.URL)(o)
		o.Bus = bus
	})
	if status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq); status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Type != EventAccountState || ev.AccountID != "a" {
				continue
			}
			if ev.State != "rate-limited" {
				t.Fatalf("state = %q, want rate-limited", ev.State)
			}
			if ev.PrevState != "unknown" {
				t.Fatalf("prevState = %q, want unknown", ev.PrevState)
			}
			if d := ev.Until.Sub(reset); d < -time.Second || d > time.Second {
				t.Fatalf("until = %v, want %v", ev.Until, reset)
			}
			return
		case <-deadline:
			t.Fatal("no account.state event for the benched account")
		}
	}
}
