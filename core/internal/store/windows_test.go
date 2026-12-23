package store

import (
	"testing"
	"time"
)

func TestWindowTotalsCountOneAccountInsideTheWindow(t *testing.T) {
	from, to := sp0, sp0.Add(5*time.Hour)
	rec := func(acct string, at time.Duration, model string, status int) RequestRecord {
		return RequestRecord{Time: sp0.Add(at), AccountID: acct, Model: model, Status: status,
			Tokens: Tokens{Input: 1000, Cached: 600, Output: 100}}
	}
	recs := []RequestRecord{
		rec("a", -time.Minute, "m", 200),  // before the window
		rec("a", time.Hour, "m", 200),     // in
		rec("a", 2*time.Hour, "m", 502),   // in, failed
		rec("a", 3*time.Hour, "new", 200), // in, unpriced model
		{Time: sp0.Add(90 * time.Minute), AccountID: "a", UserID: "u2", Model: "m", Status: 200,
			Tokens: Tokens{Input: 500, Cached: 100, CacheWrite: 300, Output: 50}}, // in, other user
		rec("b", time.Hour, "m", 200),   // other account
		rec("a", 6*time.Hour, "m", 200), // after the window
	}
	cost := func(r *RequestRecord) (float64, float64, bool) {
		if r.Model == "new" {
			return 0, 0, false
		}
		return float64(r.Tokens.Output), float64(r.Tokens.Output) / 2, true
	}
	w := BuildWindowTotals(recs, "a", "", from, to, cost)
	if w.Requests != 4 || w.Errors != 1 || w.Unpriced != 1 {
		t.Fatalf("counts: %+v", w)
	}
	// Four disjoint parts: fresh input (400 per request, 100 for the cache
	// write row's 500-100-300), cache read, cache write, output.
	if w.FreshInput != 1300 || w.Cached != 1900 || w.CacheWrite != 300 || w.Output != 350 || w.ListUSD != 250 || w.Charged != 125 {
		t.Fatalf("totals: %+v", w)
	}
	if m := w.Models["m"]; m == nil || m.Requests != 3 || m.Charged != 125 || m.CacheWrite != 300 {
		t.Fatalf("per model: %+v", w.Models)
	}
	if u := BuildWindowTotals(recs, "a", "u2", from, to, cost); u.Requests != 1 || u.CacheWrite != 300 || u.FreshInput != 100 {
		t.Fatalf("user-filtered window: %+v", u)
	}
	if got := WindowRecords(recs, "a", from, to); len(got) != 4 || !got[0].Time.After(got[3].Time) {
		t.Fatalf("window records (newest first): %d", len(got))
	}
}

// A request that waited for the reset counts in the window it was sent in.
func TestWindowCountsRequestsWhenTheyWereSent(t *testing.T) {
	reset := sp0.Add(5 * time.Hour)
	waited := RequestRecord{Time: reset.Add(-time.Hour), SentAt: reset.Add(time.Minute), AccountID: "a", Status: 200}
	free := func(*RequestRecord) (float64, float64, bool) { return 0, 0, true }
	if w := BuildWindowTotals([]RequestRecord{waited}, "a", "", sp0, reset, free); w.Requests != 0 {
		t.Errorf("the window before the reset has %d requests, want 0", w.Requests)
	}
	if w := BuildWindowTotals([]RequestRecord{waited}, "a", "", reset, reset.Add(5*time.Hour), free); w.Requests != 1 {
		t.Errorf("the window after the reset has %d requests, want 1", w.Requests)
	}
}

func TestStatsCostOverrideRepricesHistory(t *testing.T) {
	r := streamed(0, 100, 5000, 1000)
	r.EstimatedCost = 99 // a wrong estimate stored by an older build
	s := BuildStatsQuery([]RequestRecord{r}, StatsQuery{Cost: func(*RequestRecord) float64 { return 0.25 }})
	if s.EstimatedCost != 0.25 || s.PerModel["deepseek-v4.1-flash"].EstimatedCost != 0.25 {
		t.Fatalf("cost not re-priced: %v / %v", s.EstimatedCost, s.PerModel["deepseek-v4.1-flash"].EstimatedCost)
	}
}
