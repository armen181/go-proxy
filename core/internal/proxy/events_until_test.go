package proxy

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// An event without a known return time must not carry one: the zero time
// reads as a real time ("next: 02:58 AM") in the web UI and the phone app.
func TestEventLeavesOutAnUnknownUntil(t *testing.T) {
	b, err := json.Marshal(Event{Type: EventAccountState, AccountID: "a", State: "rate-limited"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "until") {
		t.Fatalf("event = %s, want no until", b)
	}
	at := time.Date(2026, 12, 23, 14, 20, 0, 0, time.UTC)
	b, err = json.Marshal(Event{Type: EventAccountState, Until: at})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"until":"2026-12-23T14:20:00Z"`) {
		t.Fatalf("event = %s, want the known until", b)
	}
}

// The same for a request in the Now list.
func TestActiveRequestLeavesOutAnUnknownUntil(t *testing.T) {
	b, err := json.Marshal(ActiveRequest{ID: "r1", Phase: "uploading"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "until") {
		t.Errorf("a request that waits for nothing says until when: %s", b)
	}
}

// A session that is held for the peak hours says until when, for the alert.
func TestSessionWaitingSaysUntilWhen(t *testing.T) {
	h, reg, _ := peakHarness(t, alwaysPeak(t))
	body := chatWith("deepseek-v4.1-flash", "You are an AI agent running in OpenCode.", "work", true)
	sessionPost(t, h.ts.URL, "ses_until", "", body)
	reg.SetPausePeak("ses_until", true)
	bus := NewEventBus()
	h.srv.opts.Bus = bus
	events, cancel := bus.Subscribe()
	defer cancel()
	go func() { _, _, _ = sessionPost(t, h.ts.URL, "ses_until", "", body) }()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev.Type != EventSessionWaiting {
				continue
			}
			if !ev.Until.After(time.Now()) || ev.Message != "paused for peak hours" {
				t.Errorf("until %v, message %q", ev.Until, ev.Message)
			}
			h.srv.BeginShutdown()
			return
		case <-timeout:
			t.Fatal("no session.waiting event")
		}
	}
}
