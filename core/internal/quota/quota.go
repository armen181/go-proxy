// Package quota implements the per-account usage model (rolling/weekly/monthly
// windows), the window state machine, and the background poller that keeps
// quota state fresh against the upstream usage API.
package quota

import (
	"fmt"
	"time"
)

// WindowName identifies one of the three usage windows.
type WindowName string

const (
	// WindowRolling is the 5-hour rolling window.
	WindowRolling WindowName = "rolling"
	// WindowWeekly is the weekly window.
	WindowWeekly WindowName = "weekly"
	// WindowMonthly is the monthly window.
	WindowMonthly WindowName = "monthly"
)

// Window is one quota window as reported by GET /v1/usage.
type Window struct {
	Status   string    `json:"status"`  // "ok" | "rate-limited"
	Percent  float64   `json:"percent"` // 0–100
	ResetsAt time.Time `json:"resetsAt"`
	// Allowance is the USD cap for this window (display-only: used to derive
	// the $X/$Y estimate from the percent). Zero means "unknown" — the client
	// falls back to its built-in per-provider allowance. OpenCode Go fills it
	// from the docs (§2.2: $12/$30/$60); Command Code fills it from the live
	// credits response ($14 five-hour / $35 weekly / spent+remaining monthly).
	Allowance float64 `json:"allowance,omitempty"`
}

// Usage is the full quota snapshot for one account.
type Usage struct {
	Rolling Window `json:"rolling"`
	Weekly  Window `json:"weekly"`
	Monthly Window `json:"monthly"`
}

// State is the account health classification used by the router and UI.
type State string

const (
	// StateUnknown is the pre-first-poll state.
	StateUnknown State = "unknown"
	// StateOK means all windows below the switch threshold.
	StateOK State = "ok"
	// StateNearLimit means at least one window is at/over the switch
	// threshold but none is hard rate-limited.
	StateNearLimit State = "near-limit"
	// StateRateLimited means at least one window is hard-limited (status
	// "rate-limited" or percent >= 100).
	StateRateLimited State = "rate-limited"
)

// AllStates lists every state in order for UI displays.
var AllStates = []State{StateUnknown, StateOK, StateNearLimit, StateRateLimited}

// Classify maps a usage snapshot to a State given the switch threshold
// (fraction, e.g. 0.98).
func Classify(u Usage, threshold float64) State {
	if u.HardLimited() {
		return StateRateLimited
	}
	if u.MaxPercent() >= threshold*100 {
		return StateNearLimit
	}
	return StateOK
}

// HardLimited reports whether any window is rate-limited (status
// "rate-limited") or at 100%.
func (u Usage) HardLimited() bool {
	for _, w := range u.Windows() {
		if w.Status == "rate-limited" || w.Percent >= 100 {
			return true
		}
	}
	return false
}

// MaxPercent returns the maximum percent across windows (0 if unknown).
func (u Usage) MaxPercent() float64 {
	m := 0.0
	for _, w := range u.Windows() {
		if w.Percent > m {
			m = w.Percent
		}
	}
	return m
}

// EarliestReset returns the soonest resetsAt across windows, or the zero time
// if no window carries a reset.
func (u Usage) EarliestReset() time.Time {
	var earliest time.Time
	for _, w := range u.Windows() {
		if w.ResetsAt.IsZero() {
			continue
		}
		if earliest.IsZero() || w.ResetsAt.Before(earliest) {
			earliest = w.ResetsAt
		}
	}
	return earliest
}

// Window returns the named window.
func (u Usage) Window(name WindowName) Window {
	switch name {
	case WindowRolling:
		return u.Rolling
	case WindowWeekly:
		return u.Weekly
	default:
		return u.Monthly
	}
}

// Windows returns the three windows in stable order.
func (u Usage) Windows() []Window {
	return []Window{u.Rolling, u.Weekly, u.Monthly}
}

// MarkWindowRateLimited returns a copy of u with the named window forced to
// status "rate-limited" with percent 100 and the given reset time. It is used
// when a proxied request receives a GoUsageLimitError whose retry-after is
// more authoritative than the last poll.
func (u Usage) MarkWindowRateLimited(name WindowName, resetsAt time.Time) Usage {
	w := u.Window(name)
	w.Status = "rate-limited"
	w.Percent = 100
	if !resetsAt.IsZero() {
		w.ResetsAt = resetsAt
	}
	switch name {
	case WindowRolling:
		u.Rolling = w
	case WindowWeekly:
		u.Weekly = w
	case WindowMonthly:
		u.Monthly = w
	}
	return u
}

// IsZero reports whether the usage has never been populated.
func (u Usage) IsZero() bool {
	return u.Rolling.Percent == 0 && u.Weekly.Percent == 0 && u.Monthly.Percent == 0 &&
		u.Rolling.ResetsAt.IsZero() && u.Weekly.ResetsAt.IsZero() && u.Monthly.ResetsAt.IsZero()
}

func (w Window) String() string {
	return fmt.Sprintf("%s %.1f%% reset %s", w.Status, w.Percent, w.ResetsAt.Format(time.RFC3339))
}
