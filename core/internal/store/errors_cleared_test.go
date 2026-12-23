package store

import (
	"testing"
	"time"
)

func failedAt(at time.Time, status int) RequestRecord {
	return RequestRecord{Time: at, Model: "m1", AccountID: "a1", Status: status, LatencyMS: 100}
}

// Failures from before the "cleared" mark no longer count as failed in the
// totals, the series and the provider windows. They still count as requests.
func TestClearedFailuresLeaveTheCounts(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC()
	addAll(t, s, []RequestRecord{
		failedAt(now.Add(-50*time.Minute), 429),
		failedAt(now.Add(-40*time.Minute), 502),
		failedAt(now.Add(-30*time.Minute), 200),
		failedAt(now.Add(-5*time.Minute), 429),
		failedAt(now.Add(-4*time.Minute), 200),
	})
	if got := BuildStats(s.HistorySince(time.Time{}), time.Time{}).ErrorRequests; got != 3 {
		t.Fatalf("before clearing: %d failed, want 3", got)
	}
	s.SetErrorsClearedAt(now.Add(-10 * time.Minute))
	st := BuildStats(s.HistorySince(time.Time{}), time.Time{})
	if st.ErrorRequests != 1 || st.TotalRequests != 5 {
		t.Fatalf("after clearing: %d failed of %d, want 1 of 5", st.ErrorRequests, st.TotalRequests)
	}
	series := BuildSeries(s.HistorySince(time.Time{}), SeriesQuery{Since: now.Add(-time.Hour), Bucket: time.Hour})
	failed := 0
	for _, b := range series.Buckets {
		failed += b.Errors
	}
	if failed != 1 {
		t.Fatalf("series: %d failed, want 1", failed)
	}
	s.SetErrorsClearedAt(time.Time{})
	if got := BuildStats(s.HistorySince(time.Time{}), time.Time{}).ErrorRequests; got != 3 {
		t.Fatalf("after undo: %d failed, want 3", got)
	}
}

// The mark is saved with the state, so a restart keeps it.
func TestErrorsClearedAtIsSaved(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	mark := time.Now().UTC().Truncate(time.Second)
	s.SetErrorsClearedAt(mark)
	if err := s.SaveState(StateSnapshot{}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s2, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	snap, err := s2.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if !snap.ErrorsClearedAt.Equal(mark) {
		t.Fatalf("saved mark %v, want %v", snap.ErrorsClearedAt, mark)
	}
}
