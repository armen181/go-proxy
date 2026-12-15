package store

import (
	"testing"
	"time"
)

// useLocation sets time.Local for one test and restores it afterwards.
func useLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Skipf("zoneinfo %s unavailable: %v", name, err)
	}
	prev := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = prev })
	return loc
}

// Item 10: a +05:45 zone must not shift 2-minute buckets onto odd minutes.
// Sub-hour buckets align to the UTC grid; the local offset only applies to
// buckets of one hour or longer.
func TestSeriesSubHourBucketsAlignedInKathmandu(t *testing.T) {
	useLocation(t, "Asia/Kathmandu")
	until := sp0 // 08:00 UTC, a bucket boundary in every zone
	s := BuildSeries(nil, SeriesQuery{Since: until.Add(-time.Hour), Until: until, Bucket: 2 * time.Minute})
	if len(s.Buckets) != 30 {
		t.Fatalf("buckets = %d, want 30", len(s.Buckets))
	}
	for _, b := range s.Buckets {
		if b.Time.Unix()%120 != 0 {
			t.Fatalf("2-minute bucket starts at %v, not on an even minute", b.Time)
		}
	}
}

// Item 10: daily buckets start at local midnight on every day, including the
// days either side of a DST change (no one-hour drift).
func TestSeriesDailyBucketsStayLocalMidnightAcrossDST(t *testing.T) {
	loc := useLocation(t, "America/New_York")
	// US DST starts 2026-03-08 (02:00 local). Window: 7 Mar 00:00 .. 10 Mar 00:00 local.
	since := time.Date(2026, 3, 7, 0, 0, 0, 0, loc)
	until := time.Date(2026, 3, 10, 0, 0, 0, 0, loc)
	s := BuildSeries(nil, SeriesQuery{Since: since, Until: until, Bucket: 24 * time.Hour})
	if len(s.Buckets) != 3 {
		t.Fatalf("buckets = %d, want 3 (one per local day)", len(s.Buckets))
	}
	for i, b := range s.Buckets {
		local := b.Time.In(loc)
		if local.Hour() != 0 || local.Minute() != 0 || local.Day() != 7+i {
			t.Fatalf("bucket %d starts at %v local, want local midnight of day %d", i, local, 7+i)
		}
	}
}
