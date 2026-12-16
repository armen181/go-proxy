package store

import (
	"testing"
	"time"
)

var sp0 = time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)

// streamed is a successful streamed request with measured timing.
func streamed(at time.Duration, out int, latency, firstToken int64) RequestRecord {
	return RequestRecord{Time: sp0.Add(at), Model: "deepseek-v4.1-flash", Status: 200, Stream: true,
		LatencyMS: latency, FirstTokenMS: firstToken, Tokens: Tokens{Input: 1000, Output: out}}
}

func TestSpeedUsesGenerationTime(t *testing.T) {
	s := BuildStats([]RequestRecord{streamed(0, 1000, 11000, 1000)}, time.Time{})
	m := s.PerModel["deepseek-v4.1-flash"]
	if m.TPS != 100 || s.SpeedTPS != 100 || s.SpeedSamples != 1 || m.SpeedSamples != 1 {
		t.Fatalf("speed: model %v (%d samples), total %v (%d samples); want 100 tok/s from 1000 tokens in 10s",
			m.TPS, m.SpeedSamples, s.SpeedTPS, s.SpeedSamples)
	}
}

func TestSpeedSamplesOnlyStreamedSuccess(t *testing.T) {
	notStreamed := streamed(0, 1000, 11000, 1000)
	notStreamed.Stream = false
	failed := streamed(time.Second, 1000, 11000, 1000)
	failed.Status = 500
	cancelled := streamed(2*time.Second, 1000, 11000, 1000)
	cancelled.Status = 499
	tiny := streamed(3*time.Second, 10, 11000, 1000)
	s := BuildStats([]RequestRecord{notStreamed, failed, cancelled, tiny}, time.Time{})
	if s.SpeedSamples != 0 || s.SpeedTPS != 0 || s.PerModel["deepseek-v4.1-flash"].TPS != 0 {
		t.Fatalf("speed from non-samples: %d samples, %v tok/s", s.SpeedSamples, s.SpeedTPS)
	}
}

func TestFirstTokenMedianExcludesPause(t *testing.T) {
	a := streamed(0, 100, 5000, 1200)
	b := streamed(time.Minute, 100, 70000, 61500)
	b.PausedMS = 60000
	c := streamed(2*time.Minute, 100, 9000, 3000)
	s := BuildStats([]RequestRecord{a, b, c}, time.Time{})
	if s.FirstTokenMS != 1500 || s.PerModel["deepseek-v4.1-flash"].FirstTokenMS != 1500 {
		t.Fatalf("first token = %d (model %d), want median of 1200/1500/3000 = 1500",
			s.FirstTokenMS, s.PerModel["deepseek-v4.1-flash"].FirstTokenMS)
	}
}

func TestStatsOldRecordsExcludedFromSpeed(t *testing.T) {
	old := RequestRecord{Time: sp0, Model: "deepseek-v4.1-flash", Status: 200, LatencyMS: 20000,
		Tokens: Tokens{Input: 1000, Output: 500}}
	fresh := streamed(time.Hour, 1000, 11000, 1000)
	s := BuildStats([]RequestRecord{old, fresh}, time.Time{})
	if s.SpeedSamples != 1 || s.SpeedTPS != 100 {
		t.Fatalf("speed %v from %d samples, want 100 from 1", s.SpeedTPS, s.SpeedSamples)
	}
	if s.MeasuredSince == nil || !s.MeasuredSince.Equal(fresh.Time) {
		t.Fatalf("measuredSince = %v, want %v", s.MeasuredSince, fresh.Time)
	}
	if s.OldestRecord == nil || !s.OldestRecord.Equal(old.Time) {
		t.Fatalf("oldestRecord = %v, want %v", s.OldestRecord, old.Time)
	}
}

func TestSessionRollupIncludesSubagents(t *testing.T) {
	p1 := streamed(0, 100, 5000, 1000)
	p1.SessionID = "ses_p"
	p2 := streamed(time.Minute, 100, 5000, 1000)
	p2.SessionID = "ses_p"
	child := streamed(2*time.Minute, 100, 5000, 1000)
	child.SessionID, child.ParentSessionID = "ses_c", "ses_p"
	other := streamed(3*time.Minute, 100, 5000, 1000)
	s := BuildStats([]RequestRecord{p1, p2, child, other}, time.Time{})
	p := s.PerSession["ses_p"]
	if p == nil || p.Requests != 3 || p.Subagents != 1 || !p.FirstSeen.Equal(p1.Time) || !p.LastSeen.Equal(child.Time) {
		t.Fatalf("parent roll-up = %+v", p)
	}
	if o := s.PerSession[""]; o == nil || o.Requests != 1 {
		t.Fatalf("other traffic = %+v", o)
	}
	if _, ok := s.PerSession["ses_c"]; ok {
		t.Fatal("subagent listed as its own session")
	}
}

func TestStatsUserFilter(t *testing.T) {
	a := streamed(0, 100, 5000, 1000)
	a.UserID, a.UserName = "u1", "Test user"
	b := streamed(time.Minute, 100, 5000, 1000)
	b.UserID, b.UserName = "u2", "Ps5"
	s := BuildStatsQuery([]RequestRecord{a, b}, StatsQuery{UserID: "u1"})
	if s.TotalRequests != 1 || len(s.PerUser) != 1 || s.PerUser["u1"] == nil {
		t.Fatalf("filtered stats: %d requests, users %v", s.TotalRequests, s.PerUser)
	}
	if len(s.Users) != 2 || s.Users[0].UserName == "" {
		t.Fatalf("user list for the filter = %+v", s.Users)
	}
}

func TestFreshInputIsInputMinusCached(t *testing.T) {
	r := streamed(0, 50, 5000, 1000)
	r.Tokens = Tokens{Input: 1000, Cached: 800, Output: 50}
	s := BuildStats([]RequestRecord{r}, time.Time{})
	if s.FreshInputTokens != 200 || s.PerModel["deepseek-v4.1-flash"].FreshInput != 200 || s.TotalTokens != 1050 {
		t.Fatalf("fresh %d (model %d), total %d", s.FreshInputTokens, s.PerModel["deepseek-v4.1-flash"].FreshInput, s.TotalTokens)
	}
}
