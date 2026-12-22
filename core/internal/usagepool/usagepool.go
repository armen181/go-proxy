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
// account does not have is absent from the map. BenchedUntil is set while the
// account serves nothing, whatever its windows say.
type AccountWindows struct {
	ID           string
	Windows      map[Slot]Window
	BenchedUntil time.Time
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

// FromAccount is Readings with every window of a benched account fully used:
// for meters that tell a client how much it can still use right now.
func FromAccount(a accounts.Account, now time.Time) AccountWindows {
	out := Readings(a, now)
	if !out.BenchedUntil.IsZero() {
		for slot, w := range out.Windows {
			w.Limited = true
			w.UsedUSD = w.AllowanceUSD
			out.Windows[slot] = w
		}
	}
	return out
}

// Readings derives an account's USD windows from its last reading. A disabled
// account has none.
func Readings(a accounts.Account, now time.Time) AccountWindows {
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
		out.BenchedUntil = a.CooldownUntil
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
			if !w.Limited && !aw.BenchedUntil.After(now) {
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

// minElapsed is the part of a window that must be over before its pace says
// something: 30 minutes of the 5-hour window, 17 hours of the week, 3 days of
// the month. Before that one large request looks like a trend.
const minElapsed = 0.1

// ForecastWindow projects one window's fill time from its current percent and
// the elapsed part of the window. The window is assumed to have started
// duration before ResetsAt. OK is false when the pace is unknown, the window
// is already over or resets before it would fill.
func ForecastWindow(percent float64, slot Slot, resetsAt, now time.Time) WindowForecast {
	if !resetsAt.After(now) || percent <= 0 {
		return WindowForecast{}
	}
	if percent >= 100 {
		return WindowForecast{FullAt: now, OK: true}
	}
	elapsed := slot.Duration() - resetsAt.Sub(now)
	if elapsed.Seconds() < minElapsed*slot.Duration().Seconds() {
		return WindowForecast{}
	}
	rate := percent / elapsed.Hours()
	fullAt := now.Add(time.Duration((100 - percent) / rate * float64(time.Hour)))
	if !fullAt.Before(resetsAt) {
		return WindowForecast{RatePerHour: rate}
	}
	return WindowForecast{FullAt: fullAt, RatePerHour: rate, OK: true}
}

// span is a time in which an account cannot serve.
type span struct{ from, to time.Time }

// outSpan is when w is full: from its fill time to its reset.
func outSpan(w Window, slot Slot, now time.Time) (span, bool) {
	pct := 0.0
	if w.AllowanceUSD > 0 {
		pct = w.UsedUSD / w.AllowanceUSD * 100
	}
	if w.Limited {
		pct = 100
	}
	fc := ForecastWindow(pct, slot, w.ResetsAt, now)
	return span{fc.FullAt, w.ResetsAt}, fc.OK
}

// AllOutAt reports the next time in which no account can serve, at the current
// pace: from when the last of them is out until the first is back. An account
// is out while any of its windows is full and while it is benched. ok is false
// when that is not expected, which includes an account without a reading.
func AllOutAt(accts []AccountWindows, now time.Time) (from, until time.Time, ok bool) {
	out := make([][]span, len(accts))
	for i, aw := range accts {
		if aw.BenchedUntil.After(now) {
			out[i] = append(out[i], span{now, aw.BenchedUntil})
		}
		for _, slot := range []Slot{Rolling, Weekly, Monthly} {
			if s, full := outSpan(aw.Windows[slot], slot, now); full {
				out[i] = append(out[i], s)
			}
		}
	}
	return overlap(out)
}

// PoolFullAt reports when slot's window is full on every account that has it,
// at the same time.
func PoolFullAt(accts []AccountWindows, slot Slot, now time.Time) (time.Time, bool) {
	var out [][]span
	for _, aw := range accts {
		if w, has := aw.Windows[slot]; has {
			s, full := outSpan(w, slot, now)
			if !full {
				return time.Time{}, false
			}
			out = append(out, []span{s})
		}
	}
	at, _, ok := overlap(out)
	return at, ok
}

// overlap finds the first time that lies in a span of every account, and when
// the first account leaves its spans again.
func overlap(accts [][]span) (from, until time.Time, ok bool) {
	for _, spans := range accts {
		for _, s := range spans {
			// The overlap starts where some span starts.
			if ok && !s.from.Before(from) {
				continue
			}
			if end, all := allOutUntil(accts, s.from); all {
				from, until, ok = s.from, end, true
			}
		}
	}
	return from, until, ok
}

// allOutUntil reports whether every account is out at t, and until when.
func allOutUntil(accts [][]span, t time.Time) (time.Time, bool) {
	var first time.Time
	for _, spans := range accts {
		back := t
		// One limit can take over from another: follow them to the end.
		for moved := true; moved; {
			moved = false
			for _, s := range spans {
				if !s.from.After(back) && s.to.After(back) {
					back, moved = s.to, true
				}
			}
		}
		if back.Equal(t) {
			return time.Time{}, false
		}
		if first.IsZero() || back.Before(first) {
			first = back
		}
	}
	return first, !first.IsZero()
}
