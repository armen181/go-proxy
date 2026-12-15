package store

import (
	"testing"
	"time"
)

// Item 11: a parent session that never made a request itself, but whose
// subagent did, must still roll up under the parent id in PerSession and in
// the series session filter.
func TestParentWithOnlySubagentRecordsRollsUp(t *testing.T) {
	c := streamed(-40*time.Minute, 100, 5000, 1000)
	c.SessionID, c.ParentSessionID = "ses_child", "ses_parent"
	recs := []RequestRecord{c}

	s := BuildStats(recs, sp0.Add(-time.Hour))
	ss, ok := s.PerSession["ses_parent"]
	if !ok {
		t.Fatalf("PerSession has no ses_parent entry: keys=%v", keysOf(s.PerSession))
	}
	if ss.Requests != 1 || ss.ID != "ses_parent" {
		t.Fatalf("ses_parent stats = %+v, want 1 request rolled up from the subagent", ss)
	}
	if _, bad := s.PerSession["ses_child"]; bad {
		t.Fatal("subagent id must not get its own PerSession entry")
	}

	series := BuildSeries(recs, SeriesQuery{Since: sp0.Add(-time.Hour), Until: sp0, Bucket: 2 * time.Minute, SessionID: "ses_parent"})
	n := 0
	for _, b := range series.Buckets {
		n += b.Requests
	}
	if n != 1 {
		t.Fatalf("series session ses_parent requests = %d, want 1 (subagent rolled up)", n)
	}
}

func keysOf(m map[string]*SessionStats) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
