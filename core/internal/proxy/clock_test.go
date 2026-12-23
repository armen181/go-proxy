package proxy

import (
	"net/http"
	"testing"
	"time"
)

// The Date header has whole seconds and is written between the question and the
// answer: only what lies outside of that says something about the clock here.
func TestClockOffset(t *testing.T) {
	asked := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	answered := asked.Add(40 * time.Second) // a slow first byte is no wrong clock
	for name, c := range map[string]struct {
		date string
		want time.Duration
		ok   bool
	}{
		"in between":  {asked.Add(20 * time.Second).Format(http.TimeFormat), 0, true},
		"same second": {asked.Format(http.TimeFormat), 0, true},
		"clock fast":  {asked.Add(-10 * time.Minute).Format(http.TimeFormat), 10*time.Minute - time.Second, true},
		"clock slow":  {answered.Add(time.Hour).Format(http.TimeFormat), -time.Hour, true},
		"no header":   {"", 0, false},
		"nonsense":    {"yesterday", 0, false},
	} {
		var s Server
		s.noteClock(c.date, asked, answered)
		if got, ok := s.ClockOffset(); got != c.want || ok != c.ok {
			t.Errorf("%s: %v, %v; want %v, %v", name, got, ok, c.want, c.ok)
		}
	}
}

// Every answer of a provider sets it.
func TestAnswersCheckTheClock(t *testing.T) {
	h, _, _ := peakHarness(t, alwaysPeak(t))
	sessionPost(t, h.ts.URL, "ses_clock", "", chatWith("deepseek-v4.1-flash", "hi", "work", true))
	if off, ok := h.srv.ClockOffset(); !ok || off != 0 {
		t.Errorf("offset %v, %v; want 0 after an answer from this machine", off, ok)
	}
}
