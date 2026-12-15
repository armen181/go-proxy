package store

import (
	"testing"
	"time"
)

func TestBuildStats(t *testing.T) {
	base := time.Now().Add(-time.Hour)
	recs := []RequestRecord{
		{Time: base, Model: "deepseek-v4-flash", UserID: "u1", UserName: "Alice",
			Status: 200, LatencyMS: 100, Tokens: Tokens{Input: 100, Output: 50, Cached: 10}},
		{Time: base.Add(10 * time.Second), Model: "deepseek-v4-flash", UserID: "u1", UserName: "Alice",
			Status: 200, LatencyMS: 200, Tokens: Tokens{Input: 200, Output: 100}},
		{Time: base.Add(20 * time.Second), Model: "glm-5.2", UserID: "u2", UserName: "Bob",
			Status: 429, LatencyMS: 50, Tokens: Tokens{Input: 50, Output: 25}},
		// Old record outside the window.
		{Time: base.Add(-2 * time.Hour), Model: "grok-4.5", UserID: "u2", UserName: "Bob",
			Status: 200, LatencyMS: 30, Tokens: Tokens{Input: 5, Output: 5}},
	}

	s := BuildStats(recs, base)
	if s.TotalRequests != 3 {
		t.Fatalf("TotalRequests = %d, want 3", s.TotalRequests)
	}
	if s.TotalTokens != 100+50+200+100+50+25 {
		t.Fatalf("TotalTokens = %d", s.TotalTokens)
	}
	if s.ErrorRequests != 1 {
		t.Fatalf("ErrorRequests = %d, want 1", s.ErrorRequests)
	}
	if s.AvgLatencyMS != 116.66666666666667 {
		t.Fatalf("AvgLatencyMS = %v", s.AvgLatencyMS)
	}

	// Per-user.
	if s.PerUser["u1"] == nil || s.PerUser["u1"].UserName != "Alice" {
		t.Fatalf("perUser u1 = %+v", s.PerUser["u1"])
	}
	if s.PerUser["u1"].Requests != 2 {
		t.Fatalf("u1 requests = %d", s.PerUser["u1"].Requests)
	}
	if s.PerUser["u2"].ErrorRequests != 1 {
		t.Fatalf("u2 errors = %d", s.PerUser["u2"].ErrorRequests)
	}

	// Per-model.
	if s.PerModel["deepseek-v4-flash"] == nil || s.PerModel["deepseek-v4-flash"].Requests != 2 {
		t.Fatalf("perModel deepseek = %+v", s.PerModel["deepseek-v4-flash"])
	}
	// TPS is generation speed and needs first-token timing; these records
	// have none, so speed is "not measured" (it used to be output tokens
	// divided by the whole window's span, which is not a speed).
	if s.PerModel["deepseek-v4-flash"].TPS != 0 || s.PerModel["glm-5.2"].TPS != 0 || s.SpeedSamples != 0 {
		t.Fatalf("speed without timing: flash %v, glm %v, samples %d",
			s.PerModel["deepseek-v4-flash"].TPS, s.PerModel["glm-5.2"].TPS, s.SpeedSamples)
	}

	// Per-user-model.
	um := s.PerUserModel["u1"]
	// The key is model+provider so both providers that handled a model show up.
	key := "deepseek-v4-flash\x00" // records carry no provider in this test
	if um == nil || um[key] == nil {
		t.Fatalf("perUserModel u1 = %+v", um)
	}
	if um[key].Requests != 2 {
		t.Fatalf("u1×flash requests = %d", um[key].Requests)
	}
}

func TestBuildStatsEmpty(t *testing.T) {
	s := BuildStats(nil, time.Time{})
	if s.TotalRequests != 0 || s.PerUser == nil || s.PerModel == nil {
		t.Fatalf("empty stats = %+v", s)
	}
}

// TestBuildStatsCacheAccounting: totals never double-count cached tokens, and
// the hit rate averages only over cache-observed requests.
func TestBuildStatsCacheAccounting(t *testing.T) {
	base := time.Now().Add(-time.Minute)
	recs := []RequestRecord{
		{Time: base, Model: "m", Status: 200, Tokens: Tokens{Input: 1000, Output: 50, Cached: 800, Reported: true, CacheProvenance: CacheObserved}},
		{Time: base.Add(time.Second), Model: "m", Status: 200, Tokens: Tokens{Input: 500, Output: 10, Reported: true, CacheProvenance: CacheSynthesized}},
		{Time: base.Add(2 * time.Second), Model: "m", Status: 200, Tokens: Tokens{Input: 100, Output: 5, Reported: true, CacheProvenance: CacheUnknown}},
	}
	s := BuildStats(recs, time.Time{})
	if s.TotalTokens != 1050+510+105 {
		t.Fatalf("TotalTokens = %d, want %d (cached must not be re-added)", s.TotalTokens, 1050+510+105)
	}
	if s.CacheReadTokens != 800 || s.CacheWriteTokens != 0 {
		t.Fatalf("cache decomposition = read %d write %d", s.CacheReadTokens, s.CacheWriteTokens)
	}
	if s.CacheObservedRequests != 1 || s.CacheSynthesizedRequests != 1 || s.CacheUnknownRequests != 1 {
		t.Fatalf("provenance counts = %d/%d/%d", s.CacheObservedRequests, s.CacheSynthesizedRequests, s.CacheUnknownRequests)
	}
	if s.CacheHitRate == nil || *s.CacheHitRate != 0.8 {
		t.Fatalf("CacheHitRate = %v, want 0.8 (800/1000, observed only)", s.CacheHitRate)
	}
}

func TestBuildStatsProviderAttribution(t *testing.T) {
	base := time.Now().Add(-time.Hour)
	recs := []RequestRecord{
		{Time: base, Model: "deepseek-v4-flash", UserID: "u1", UserName: "Alice",
			Provider: "opencode", Status: 200, LatencyMS: 100, Tokens: Tokens{Input: 10, Output: 5}},
		{Time: base.Add(time.Minute), Model: "deepseek-v4-flash", UserID: "u1", UserName: "Alice",
			Provider: "commandcode", Status: 200, LatencyMS: 200, Tokens: Tokens{Input: 20, Output: 10}},
	}
	s := BuildStats(recs, time.Time{})
	// Per-model stats record the provider of the last request that created them
	// (each model entry is created on first sight and its provider field is set
	// on creation; here both records share the same model key so the first
	// provider wins).
	if s.PerModel["deepseek-v4-flash"] == nil {
		t.Fatalf("perModel missing")
	}
	// The provider reflects the LAST request's provider.
	if s.PerModel["deepseek-v4-flash"].Provider != "commandcode" {
		t.Fatalf("provider = %q, want commandcode (last writer)", s.PerModel["deepseek-v4-flash"].Provider)
	}
	if s.PerModel["deepseek-v4-flash"].Requests != 2 {
		t.Fatalf("requests = %d", s.PerModel["deepseek-v4-flash"].Requests)
	}
}
