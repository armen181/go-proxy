package store

import (
	"testing"
	"time"
)

func TestBuildUserTimeSeries(t *testing.T) {
	base := time.Now().Add(-2 * time.Hour).Truncate(time.Hour)
	recs := []RequestRecord{
		{Time: base, Model: "deepseek-v4-flash", UserID: "u1", UserName: "Alice",
			Tokens: Tokens{Input: 100, Output: 20, Cached: 500}},
		{Time: base.Add(10 * time.Minute), Model: "deepseek-v4-flash", UserID: "u1", UserName: "Alice",
			Tokens: Tokens{Input: 200, Output: 40, Cached: 1000}},
		{Time: base.Add(time.Hour), Model: "glm-5.2", UserID: "u1", UserName: "Alice",
			Tokens: Tokens{Input: 50, Output: 10, Cached: 0}},
		{Time: base.Add(time.Hour), Model: "deepseek-v4-flash", UserID: "u2", UserName: "Bob",
			Tokens: Tokens{Input: 5, Output: 5, Cached: 5}},
		{Time: base.Add(-3 * time.Hour), Model: "old", UserID: "u1",
			Tokens: Tokens{Input: 1, Output: 1, Cached: 1}}, // outside 2h window
	}

	// All models for u1.
	ts := BuildUserTimeSeries(recs, base.Add(-time.Hour), "u1", "", time.Hour)
	if ts.UserName != "Alice" {
		t.Fatalf("userName = %q", ts.UserName)
	}
	if len(ts.Models) != 2 {
		t.Fatalf("models = %v", ts.Models)
	}
	if len(ts.Buckets) != 2 {
		t.Fatalf("buckets = %d, want 2", len(ts.Buckets))
	}
	// First bucket: deepseek 100+200 in, 20+40 out, 500+1000 cache.
	b0 := ts.Buckets[0]
	if b0.Input != 300 || b0.Output != 60 || b0.Cache != 1500 || b0.Requests != 2 {
		t.Fatalf("bucket0 = %+v", b0)
	}
	b1 := ts.Buckets[1]
	if b1.Input != 50 || b1.Output != 10 || b1.Requests != 1 {
		t.Fatalf("bucket1 = %+v", b1)
	}

	// Filter by model.
	ts2 := BuildUserTimeSeries(recs, base.Add(-time.Hour), "u1", "deepseek-v4-flash", time.Hour)
	if len(ts2.Buckets) != 1 || ts2.Buckets[0].Input != 300 {
		t.Fatalf("filtered buckets = %+v", ts2.Buckets)
	}
	if len(ts2.Models) != 1 {
		t.Fatalf("filtered models = %v", ts2.Models)
	}
}
