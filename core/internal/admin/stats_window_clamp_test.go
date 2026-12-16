package admin

import (
	"net/url"
	"testing"
	"time"
)

// Item 9: huge or negative hours/minutes must clamp to 400 days instead of
// overflowing time.Duration (hours=200000000 used to yield ~320k buckets).
func TestStatsSinceClampsWindow(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	maxWindow := now.Add(-time.Duration(maxStatsHours) * time.Hour)
	cases := []struct {
		name string
		q    url.Values
		want time.Time
	}{
		{"huge hours", url.Values{"hours": {"200000000"}}, maxWindow},
		{"overflowing hours", url.Values{"hours": {"99999999999999999999999"}}, maxWindow},
		{"negative hours", url.Values{"hours": {"-5"}}, maxWindow},
		{"huge minutes", url.Values{"minutes": {"9223372036854775807"}}, maxWindow},
		{"minutes beyond 400 days", url.Values{"minutes": {"999999999"}}, maxWindow},
		{"normal hours kept", url.Values{"hours": {"6"}}, now.Add(-6 * time.Hour)},
		{"hours=0 is all history", url.Values{"hours": {"0"}}, time.Time{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := statsSince(c.q, now); !got.Equal(c.want) {
				t.Fatalf("statsSince(%v) = %v, want %v", c.q, got, c.want)
			}
		})
	}
}
