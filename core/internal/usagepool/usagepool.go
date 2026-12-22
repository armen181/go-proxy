// Package usagepool turns per-account quota windows into pool meters (how
// full each window is across all accounts) and per-model budgets (how much
// of a model's candidate accounts is left). It is pure: no I/O, no clocks
// beyond the now arguments it is given.
package usagepool

import (
	"math"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
)

// Slot is one of the three usage windows.
type Slot int

const (
	// Rolling is the 5-hour window.
	Rolling Slot = iota
	// Weekly is the 7-day window.
	Weekly
	// Monthly is the 30-day window.
	Monthly
)

// Duration is the length of the slot's window.
func (s Slot) Duration() time.Duration {
	switch s {
	case Weekly:
		return 7 * 24 * time.Hour
	case Monthly:
		return 30 * 24 * time.Hour
	default:
		return 5 * time.Hour
	}
}

// Window is one account's window in USD.
type Window struct {
	AllowanceUSD float64
	UsedUSD      float64
	ResetsAt     time.Time
	Limited      bool
}

// AccountWindows holds the windows of one account, keyed by slot. A slot the
// account does not have is absent from the map.
type AccountWindows struct {
	ID      string
	Windows map[Slot]Window
}

// Meter is one pool-wide window. Present is false when no account has the
// slot; Limited is true only when every account that has it is out.
type Meter struct {
	Percent  float64
	Limited  bool
	ResetsAt time.Time
	Present  bool
}

// Meters are the pool-wide meters for the three slots.
type Meters struct {
	Rolling, Weekly, Monthly Meter
}

// Any reports whether any meter is present.
func (m Meters) Any() bool {
	return m.Rolling.Present || m.Weekly.Present || m.Monthly.Present
}

// ModelBudget is the budget of one model over its candidate accounts, in the
// slot that is tightest. OK is false when no candidate has any window.
type ModelBudget struct {
	LimitUSD, SpentUSD float64
	ResetsAt           time.Time
	Slot               Slot
	OK                 bool
}

// CreditUSD is the value of one Open-Design credit in USD.
const CreditUSD = 0.0001

// DefaultAllowances are the plan allowances (USD, per slot) used when a
// provider reading carries none.
var DefaultAllowances = map[config.ProviderKind][3]float64{
	config.ProviderOpenCode:    {12, 30, 60},
	config.ProviderCommandCode: {14, 35, 70},
}

// FromAccount derives an account's USD windows from its last reading. A
// disabled account has none; a benched one has every window fully used.
func FromAccount(a accounts.Account, now time.Time) AccountWindows {
	out := AccountWindows{ID: a.ID, Windows: map[Slot]Window{}}
	if !a.Enabled {
		return out
	}
	if a.Provider == config.ProviderOpenDesign {
		if c := a.Quota.Control; c != nil {
			for _, cw := range c.Windows {
				slot, ok := slotForSeconds(cw.DurationSeconds)
				if !ok {
					continue
				}
				w := Window{
					AllowanceUSD: cw.LimitCredits * CreditUSD,
					UsedUSD:      cw.UsedCredits * CreditUSD,
					ResetsAt:     cw.ResetsAt,
					Limited:      cw.LimitCredits > 0 && cw.UsedCredits >= cw.LimitCredits,
				}
				out.Windows[slot] = w
			}
		}
	} else {
		allow := DefaultAllowances[a.Provider]
		if allow == [3]float64{} {
			allow = DefaultAllowances[config.ProviderOpenCode]
		}
		ws := [3]quota.Window{a.Quota.Rolling, a.Quota.Weekly, a.Quota.Monthly}
		for i, qw := range ws {
			if qw.Status == "" && qw.Percent == 0 && qw.ResetsAt.IsZero() {
				continue
			}
			allowance := qw.Allowance
			if allowance <= 0 {
				allowance = allow[i]
			}
			out.Windows[Slot(i)] = Window{
				AllowanceUSD: allowance,
				UsedUSD:      qw.Percent / 100 * allowance,
				ResetsAt:     qw.ResetsAt,
				Limited:      qw.Status == "rate-limited" || qw.Percent >= 100,
			}
		}
	}
	if a.CooldownUntil.After(now) {
		for slot, w := range out.Windows {
			w.Limited = true
			w.UsedUSD = w.AllowanceUSD
			out.Windows[slot] = w
		}
	}
	return out
}

// slotForSeconds maps an Open-Design window length to its slot.
func slotForSeconds(sec int) (Slot, bool) {
	switch {
	case sec == 18000:
		return Rolling, true
	case sec == 604800:
		return Weekly, true
	case sec >= 2419200:
		return Monthly, true
	}
	return 0, false
}

// Pool aggregates the accounts' windows into one meter per slot.
func Pool(accts []AccountWindows, now time.Time) Meters {
	var m Meters
	for _, slot := range []Slot{Rolling, Weekly, Monthly} {
		var meter Meter
		var sumAllow, sumUsed float64
		allLimited := true
		for _, aw := range accts {
			w, ok := aw.Windows[slot]
			if !ok {
				continue
			}
			meter.Present = true
			sumAllow += w.AllowanceUSD
			sumUsed += w.UsedUSD
			if !w.Limited {
				allLimited = false
			}
			if w.ResetsAt.After(now) && (meter.ResetsAt.IsZero() || w.ResetsAt.Before(meter.ResetsAt)) {
				meter.ResetsAt = w.ResetsAt
			}
		}
		if meter.Present {
			pct := 0.0
			if sumAllow > 0 {
				pct = clamp(sumUsed/sumAllow*100, 0, 100)
			}
			meter.Percent = math.Round(pct*10) / 10
			meter.Limited = allLimited
		}
		switch slot {
		case Rolling:
			m.Rolling = meter
		case Weekly:
			m.Weekly = meter
		case Monthly:
			m.Monthly = meter
		}
	}
	return m
}

// ForAccounts is the budget of a model over the given accounts (its candidate
// accounts). It reports the slot with the least money left.
func ForAccounts(accts []AccountWindows, now time.Time) ModelBudget {
	var best ModelBudget
	bestLeft := math.Inf(1)
	for _, slot := range []Slot{Rolling, Weekly, Monthly} {
		var allow, used, left float64
		var resets time.Time
		present := false
		for _, aw := range accts {
			w, ok := aw.Windows[slot]
			if !ok {
				continue
			}
			present = true
			allow += w.AllowanceUSD
			used += w.UsedUSD
			left += math.Max(0, w.AllowanceUSD-w.UsedUSD)
			if w.ResetsAt.After(now) && (resets.IsZero() || w.ResetsAt.Before(resets)) {
				resets = w.ResetsAt
			}
		}
		if !present {
			continue
		}
		if left < bestLeft {
			bestLeft = left
			best = ModelBudget{LimitUSD: allow, SpentUSD: math.Min(used, allow), ResetsAt: resets, Slot: slot, OK: true}
		}
	}
	return best
}

func clamp(v, lo, hi float64) float64 {
	return math.Max(lo, math.Min(hi, v))
}

// WindowForecast is when a window is expected to reach 100% at the current
// pace, if that happens before it resets. RatePerHour is the observed pace in
// percentage points per hour.
type WindowForecast struct {
	FullAt      time.Time
	RatePerHour float64
	OK          bool
}

// ForecastWindow projects one window's fill time from its current percent and
// the elapsed part of the window. The window is assumed to have started
// duration before ResetsAt. OK is false when the pace is unknown, the window
// is already over or resets before it would fill.
func ForecastWindow(percent float64, slot Slot, resetsAt, now time.Time) WindowForecast {
	if percent >= 100 && resetsAt.After(now) {
		return WindowForecast{FullAt: now, OK: true}
	}
	if percent <= 0 || !resetsAt.After(now) {
		return WindowForecast{}
	}
	start := resetsAt.Add(-slot.Duration())
	elapsed := now.Sub(start)
	if elapsed <= 0 || elapsed >= slot.Duration() {
		return WindowForecast{}
	}
	rate := percent / elapsed.Hours()
	if rate <= 0 {
		return WindowForecast{}
	}
	if percent >= 100 {
		return WindowForecast{FullAt: now, RatePerHour: rate, OK: true}
	}
	fullAt := now.Add(time.Duration((100 - percent) / rate * float64(time.Hour)))
	if !fullAt.Before(resetsAt) {
		return WindowForecast{RatePerHour: rate}
	}
	return WindowForecast{FullAt: fullAt, RatePerHour: rate, OK: true}
}

// AllOutAt reports when every account with this slot is expected to be out
// (the latest per-account fill time), when all of them fill before their
// reset. If one account will not fill first, or no account has the slot, OK
// is false.
func AllOutAt(accts []AccountWindows, slot Slot, now time.Time) (time.Time, bool) {
	var latest time.Time
	found := false
	for _, aw := range accts {
		w, ok := aw.Windows[slot]
		if !ok {
			continue
		}
		found = true
		if w.Limited {
			continue
		}
		if w.AllowanceUSD <= 0 {
			return time.Time{}, false
		}
		pct := clamp(w.UsedUSD/w.AllowanceUSD*100, 0, 100)
		fc := ForecastWindow(pct, slot, w.ResetsAt, now)
		if !fc.OK {
			return time.Time{}, false
		}
		if fc.FullAt.After(latest) {
			latest = fc.FullAt
		}
	}
	if !found {
		return time.Time{}, false
	}
	if latest.IsZero() {
		return now, true
	}
	return latest, true
}
