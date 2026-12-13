package store

import (
	"testing"
	"time"
)

// TestBuildLocalUsageWindows covers the three trailing windows and their
// boundaries (a record exactly on a boundary counts as inside).
func TestBuildLocalUsageWindows(t *testing.T) {
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	rec := func(age time.Duration, in, out int) RequestRecord {
		return RequestRecord{
			Time:      now.Add(-age),
			AccountID: "od1",
			Model:     "deepseek-v4.1-flash",
			Status:    200,
			Tokens:    Tokens{Input: in, Output: out, Total: in + out},
		}
	}
	recs := []RequestRecord{
		rec(time.Hour, 100, 50),                        // all three windows
		rec(4*time.Hour+30*time.Minute, 10, 5),         // all three windows (inside 5h)
		rec(LocalUsageWindow5h, 1, 2),                  // exactly 5h → inside 5h (+7d/+30d)
		rec(LocalUsageWindow5h+time.Second, 7, 3),      // outside 5h, inside 7d/30d
		rec(LocalUsageWindow7d, 20, 10),                // exactly 7d → inside 7d (+30d)
		rec(169*time.Hour, 2, 1),                       // outside 7d, inside 30d
		rec(LocalUsageWindow30d, 1000, 200),            // exactly 30d → inside 30d
		rec(LocalUsageWindow30d+time.Hour, 9999, 9999), // outside all windows
		{Time: now.Add(-time.Minute), AccountID: "oc1", Status: 200,
			Tokens: Tokens{Input: 777, Output: 777}}, // other account → ignored
		{Time: now.Add(-time.Minute), AccountID: "", Status: 200,
			Tokens: Tokens{Input: 555, Output: 555}}, // unattributed → ignored
	}

	u := BuildLocalUsage(recs, "od1", now)

	if u.Window5h.Requests != 3 || u.Window5h.PromptTokens != 111 ||
		u.Window5h.CompletionTokens != 57 || u.Window5h.TotalTokens != 168 {
		t.Fatalf("window5h = %+v, want 3 req / 111 prompt / 57 completion / 168 total", u.Window5h)
	}
	if u.Window7d.Requests != 5 || u.Window7d.PromptTokens != 138 ||
		u.Window7d.CompletionTokens != 70 || u.Window7d.TotalTokens != 208 {
		t.Fatalf("window7d = %+v, want 5 req / 138 prompt / 70 completion / 208 total", u.Window7d)
	}
	if u.Window30d.Requests != 7 || u.Window30d.PromptTokens != 1140 ||
		u.Window30d.CompletionTokens != 271 || u.Window30d.TotalTokens != 1411 {
		t.Fatalf("window30d = %+v, want 7 req / 1140 prompt / 271 completion / 1411 total", u.Window30d)
	}
}

// TestBuildLocalUsageEmptyAndFuture: an unknown/empty account yields zero
// windows, a future-stamped record (clock skew) counts in every window, and a
// request record that never reported usage still counts as a request.
func TestBuildLocalUsageEmptyAndFuture(t *testing.T) {
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)

	if u := BuildLocalUsage(nil, "od1", now); u != (LocalUsage{}) {
		t.Fatalf("empty recs = %+v, want zero usage", u)
	}
	if u := BuildLocalUsage([]RequestRecord{{Time: now, AccountID: "od1"}}, "", now); u != (LocalUsage{}) {
		t.Fatalf("empty account = %+v, want zero usage", u)
	}

	recs := []RequestRecord{
		{Time: now.Add(time.Hour), AccountID: "od1", Tokens: Tokens{Input: 4, Output: 6}}, // future
		{Time: now.Add(-time.Minute), AccountID: "od1", Status: 500},                      // no usage reported
	}
	u := BuildLocalUsage(recs, "od1", now)
	for name, w := range map[string]LocalUsageWindow{"5h": u.Window5h, "7d": u.Window7d, "30d": u.Window30d} {
		if w.Requests != 2 || w.TotalTokens != 10 {
			t.Fatalf("%s = %+v, want 2 requests / 10 total tokens", name, w)
		}
	}
}
