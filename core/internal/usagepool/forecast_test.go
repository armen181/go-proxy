package usagepool

import (
	"testing"
	"time"
)

func TestForecastWindow(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	reset := now.Add(2 * time.Hour) // rolling window (5h) started 3h ago
	// 60% in 3h -> 20%/h -> full in 2h, exactly at reset: not before it.
	if fc := ForecastWindow(60, Rolling, reset, now); fc.OK {
		t.Fatalf("exactly at reset should not forecast early: %+v", fc)
	}
	// 75% in 3h -> 25%/h -> full in 1h.
	fc := ForecastWindow(75, Rolling, reset, now)
	if !fc.OK || !fc.FullAt.Equal(now.Add(time.Hour)) || fc.RatePerHour != 25 {
		t.Fatalf("forecast = %+v, want full in 1h at 25%%/h", fc)
	}
	// Already full -> now.
	if fc := ForecastWindow(100, Rolling, reset, now); !fc.OK || !fc.FullAt.Equal(now) {
		t.Fatalf("full forecast = %+v", fc)
	}
	// No reading -> no forecast.
	if fc := ForecastWindow(0, Rolling, reset, now); fc.OK {
		t.Fatal("zero percent forecasted")
	}
}

func TestAllOutAt(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	reset := now.Add(2 * time.Hour)
	accts := []AccountWindows{
		{ID: "a", Windows: map[Slot]Window{Rolling: {AllowanceUSD: 100, UsedUSD: 75, ResetsAt: reset}}}, // full in 1h
		{ID: "b", Windows: map[Slot]Window{Rolling: {AllowanceUSD: 100, UsedUSD: 90, ResetsAt: reset}}}, // full in 40m
	}
	at, ok := AllOutAt(accts, Rolling, now)
	if !ok || !at.Equal(now.Add(time.Hour)) {
		t.Fatalf("AllOutAt = %v %v, want +1h", at, ok)
	}
	// One account will not fill before reset -> all-out unknown.
	accts[1].Windows[Rolling] = Window{AllowanceUSD: 100, UsedUSD: 10, ResetsAt: reset}
	if _, ok := AllOutAt(accts, Rolling, now); ok {
		t.Fatal("all-out reported when one account will not fill")
	}
}
