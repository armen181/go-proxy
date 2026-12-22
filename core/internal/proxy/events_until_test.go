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
