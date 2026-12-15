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
		rec("b", time.Hour, "m", 200),     // other account
		rec("a", 6*time.Hour, "m", 200),   // after the window
	}
	cost := func(r *RequestRecord) (float64, float64, bool) {
		if r.Model == "new" {
			return 0, 0, false
		}
		return float64(r.Tokens.Output), float64(r.Tokens.Output) / 2, true
	}
	w := BuildWindowTotals(recs, "a", from, to, cost)
	if w.Requests != 3 || w.Errors != 1 || w.Unpriced != 1 {
		t.Fatalf("counts: %+v", w)
	}
	if w.FreshInput != 1200 || w.Cached != 1800 || w.Output != 300 || w.ListUSD != 200 || w.Charged != 100 {
		t.Fatalf("totals: %+v", w)
	}
	if m := w.Models["m"]; m == nil || m.Requests != 2 || m.Charged != 100 {
		t.Fatalf("per model: %+v", w.Models)
	}
	if got := WindowRecords(recs, "a", from, to); len(got) != 3 || !got[0].Time.After(got[2].Time) {
		t.Fatalf("window records (newest first): %d", len(got))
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
