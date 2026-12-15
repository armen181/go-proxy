package store

import (
	"testing"
	"time"
)

func TestBucketFor(t *testing.T) {
	for hours, want := range map[int]time.Duration{1: 2 * time.Minute, 24: 30 * time.Minute, 168: 6 * time.Hour, 0: 24 * time.Hour, 48: time.Hour} {
		if got := BucketFor(hours); got != want {
			t.Errorf("BucketFor(%d) = %v, want %v", hours, got, want)
		}
	}
}

func TestSeriesZeroFilledWhenEmpty(t *testing.T) {
	until := sp0 // 08:00 UTC, a bucket boundary
	s := BuildSeries(nil, SeriesQuery{Since: until.Add(-time.Hour), Until: until, Bucket: 2 * time.Minute})
	if len(s.Buckets) != 30 || s.BucketSeconds != 120 {
		t.Fatalf("buckets = %d (size %ds), want 30 of 120s", len(s.Buckets), s.BucketSeconds)
	}
	for _, b := range s.Buckets {
		if b.Requests != 0 || b.FreshInput != 0 || b.TPS != 0 {
			t.Fatalf("empty window bucket not zero: %+v", b)
		}
	}
}

func TestSeriesSplitsTokensWithoutDoubleCounting(t *testing.T) {
	r := streamed(-30*time.Minute, 50, 5000, 1000)
	r.Tokens = Tokens{Input: 1000, Cached: 800, Output: 50}
	s := BuildSeries([]RequestRecord{r}, SeriesQuery{Since: sp0.Add(-time.Hour), Until: sp0, Bucket: 2 * time.Minute})
	var got SeriesBucket
	for _, b := range s.Buckets {
		if b.Requests > 0 {
			got = b
		}
	}
	if got.FreshInput != 200 || got.Cached != 800 || got.Output != 50 || got.Requests != 1 {
		t.Fatalf("bucket = %+v, want fresh 200 / cached 800 / output 50", got)
	}
}

func TestSeriesFiltersSessionIncludingSubagents(t *testing.T) {
	p := streamed(-50*time.Minute, 100, 5000, 1000)
	p.SessionID = "ses_p"
	c := streamed(-40*time.Minute, 100, 5000, 1000)
	c.SessionID, c.ParentSessionID = "ses_c", "ses_p"
	o := streamed(-30*time.Minute, 100, 5000, 1000)
	o.SessionID = "ses_o"
	none := streamed(-20*time.Minute, 100, 5000, 1000)
	q := SeriesQuery{Since: sp0.Add(-time.Hour), Until: sp0, Bucket: 2 * time.Minute}
	total := func(s *Series) (n int) {
		for _, b := range s.Buckets {
			n += b.Requests
		}
		return
	}
	q.SessionID = "ses_p"
	if n := total(BuildSeries([]RequestRecord{p, c, o, none}, q)); n != 2 {
		t.Fatalf("session ses_p requests = %d, want 2 (itself + subagent)", n)
	}
	q.SessionID = NoSession
	if n := total(BuildSeries([]RequestRecord{p, c, o, none}, q)); n != 1 {
		t.Fatalf("no-session requests = %d, want 1", n)
	}
}

func TestSeriesSpeedPerBucket(t *testing.T) {
	r := streamed(-30*time.Minute, 1000, 11000, 1000)
	s := BuildSeries([]RequestRecord{r}, SeriesQuery{Since: sp0.Add(-time.Hour), Until: sp0, Bucket: 2 * time.Minute})
	seen := false
	for _, b := range s.Buckets {
		if b.Requests > 0 {
			seen = true
			if b.TPS != 100 {
				t.Fatalf("bucket speed = %v, want 100", b.TPS)
			}
		} else if b.TPS != 0 {
			t.Fatalf("empty bucket speed = %v", b.TPS)
		}
	}
	if !seen {
		t.Fatal("request not in any bucket")
	}
}
