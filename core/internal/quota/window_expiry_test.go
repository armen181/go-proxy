package quota

import (
	"testing"
	"time"
)

func TestHardLimitedIgnoresExpiredWindow(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	u := Usage{Rolling: Window{Status: "rate-limited", Percent: 100, ResetsAt: past}}
	if u.HardLimited() {
		t.Fatal("a window whose reset has passed must not count as hard-limited")
	}
	if Classify(u, 0.98) == StateRateLimited {
		t.Fatal("expired window must not classify as rate-limited")
	}
	future := Usage{Rolling: Window{Status: "rate-limited", Percent: 100, ResetsAt: time.Now().Add(time.Hour)}}
	if !future.HardLimited() {
		t.Fatal("a window that resets in the future must stay hard-limited")
	}
}

func TestWindowEffectiveAtResetsExpiredWindow(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	w := Window{Status: "rate-limited", Percent: 100, ResetsAt: now.Add(-time.Second)}
	got := w.EffectiveAt(now)
	if got.Status != "ok" || got.Percent != 0 {
		t.Fatalf("EffectiveAt after reset = %+v, want status ok and percent 0", got)
	}
	still := Window{Status: "rate-limited", Percent: 100, ResetsAt: now.Add(time.Second)}
	if got := still.EffectiveAt(now); got.Status != "rate-limited" || got.Percent != 100 {
		t.Fatalf("EffectiveAt before reset changed the window: %+v", got)
	}
}

func TestUsageResetForNamedWindow(t *testing.T) {
	rolling := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	weekly := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	u := Usage{Rolling: Window{ResetsAt: rolling}, Weekly: Window{ResetsAt: weekly}}
	if got := u.ResetFor(WindowWeekly); !got.Equal(weekly) {
		t.Fatalf("ResetFor(weekly) = %v, want %v (not the earliest reset)", got, weekly)
	}
	if got := u.ResetFor(WindowRolling); !got.Equal(rolling) {
		t.Fatalf("ResetFor(rolling) = %v, want %v", got, rolling)
	}
}
