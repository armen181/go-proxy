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

// The first minutes after a reset say nothing about the pace: 2 % after 2
// minutes is one request, not "full in 1 h 38 min".
func TestForecastNeedsEnoughOfTheWindow(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		slot    Slot
		percent float64
		elapsed time.Duration
		ok      bool
	}{
		{Rolling, 2, 2 * time.Minute, false},
		{Rolling, 50, 29 * time.Minute, false},
		{Rolling, 50, 30 * time.Minute, true},
		{Weekly, 1, 30 * time.Minute, false},
		{Weekly, 40, 24 * time.Hour, true},
		{Monthly, 20, 2 * 24 * time.Hour, false},
	} {
		fc := ForecastWindow(c.percent, c.slot, now.Add(c.slot.Duration()-c.elapsed), now)
		if fc.OK != c.ok || (fc.RatePerHour > 0) != c.ok {
			t.Errorf("slot %d, %.0f %% after %v: %+v, want ok=%v", c.slot, c.percent, c.elapsed, fc, c.ok)
		}
	}
}

func TestAllOutAt(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	in := func(d time.Duration) time.Time { return now.Add(d) }
	rolling := func(used float64, resets time.Duration) AccountWindows {
		return AccountWindows{Windows: map[Slot]Window{Rolling: {AllowanceUSD: 100, UsedUSD: used, ResetsAt: in(resets), Limited: used >= 100}}}
	}
	benched := func(aw AccountWindows, d time.Duration) AccountWindows {
		aw.BenchedUntil = in(d)
		return aw
	}
	both := rolling(10, 4*time.Hour) // slow in the 5-hour window, but the week is full
	both.Windows[Weekly] = Window{AllowanceUSD: 100, UsedUSD: 100, ResetsAt: in(48 * time.Hour), Limited: true}
	next := rolling(75, 2*time.Hour) // full in an hour, just when the week is free again
	next.Windows[Weekly] = Window{AllowanceUSD: 100, UsedUSD: 100, ResetsAt: in(time.Hour), Limited: true}
	for _, c := range []struct {
		name     string
		accts    []AccountWindows
		from, to time.Duration // 0, 0 = never all out
	}{
		{"the last one to fill decides", []AccountWindows{rolling(75, 2*time.Hour), rolling(90, 2*time.Hour)}, time.Hour, 2 * time.Hour},
		{"one that does not fill", []AccountWindows{rolling(75, 2*time.Hour), rolling(10, 2*time.Hour)}, 0, 0},
		// A is full now and back in 10 minutes; B is full in an hour.
		{"never out together", []AccountWindows{rolling(100, 10*time.Minute), rolling(75, 2*time.Hour)}, 0, 0},
		{"a full week counts too", []AccountWindows{rolling(75, 2*time.Hour), both}, time.Hour, 2 * time.Hour},
		{"a bench ends before the other fills", []AccountWindows{benched(rolling(10, 4*time.Hour), time.Minute), rolling(75, 2*time.Hour)}, 0, 0},
		{"a bench until after the other fills", []AccountWindows{benched(rolling(10, 4*time.Hour), 90*time.Minute), rolling(75, 2*time.Hour)}, time.Hour, 90 * time.Minute},
		{"an account without a reading can serve", []AccountWindows{rolling(100, time.Hour), {}}, 0, 0},
		{"no accounts", nil, 0, 0},
		// Back from the 5-hour limit, the full week still keeps it out.
		{"two limits at once", []AccountWindows{benched(both, time.Hour)}, -1, 48 * time.Hour},
		{"one limit follows the other", []AccountWindows{next}, -1, 2 * time.Hour},
		{"the next time counts", []AccountWindows{benched(rolling(75, 2*time.Hour), 30*time.Minute)}, -1, 30 * time.Minute},
	} {
		from, to, ok := AllOutAt(c.accts, now)
		if c.from == 0 && c.to == 0 {
			if ok {
				t.Errorf("%s: all out from %v to %v, want never", c.name, from.Sub(now), to.Sub(now))
			}
			continue
		}
		if c.from < 0 {
			c.from = 0
		}
		if !ok || !from.Equal(in(c.from)) || !to.Equal(in(c.to)) {
			t.Errorf("%s: %v to %v (%v), want %v to %v", c.name, from.Sub(now), to.Sub(now), ok, c.from, c.to)
		}
	}
}

// The pool is full in a window when all its accounts are, at the same time.
func TestPoolFullAt(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	acct := func(used float64, resets time.Duration) AccountWindows {
		return AccountWindows{Windows: map[Slot]Window{Rolling: {AllowanceUSD: 100, UsedUSD: used, ResetsAt: now.Add(resets), Limited: used >= 100}}}
	}
	a, b := acct(75, 2*time.Hour), acct(90, 2*time.Hour)
	a.BenchedUntil = now.Add(time.Minute) // a bench is not usage
	if at, ok := PoolFullAt([]AccountWindows{a, b, {}}, Rolling, now); !ok || !at.Equal(now.Add(time.Hour)) {
		t.Fatalf("full at %v (%v), want +1h", at.Sub(now), ok)
	}
	if at, ok := PoolFullAt([]AccountWindows{a, b, acct(10, 2*time.Hour)}, Rolling, now); ok {
		t.Fatalf("full at %v although one account does not fill", at.Sub(now))
	}
	if at, ok := PoolFullAt([]AccountWindows{a, b}, Weekly, now); ok {
		t.Fatalf("weekly full at %v without a weekly window", at)
	}
}
