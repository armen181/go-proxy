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
	// Advisory marks a reading made with a credential the model requests never
	// send (an Open-Design control-plane key, signed in for the same plan). It
	// counts for the switch threshold and the full-limit check like any other
	// reading, but a poll never lifts a bench the provider itself caused.
	Advisory bool `json:"advisory,omitempty"`
	// Unsupported marks a provider whose allowance cannot be read at all (for
	// Open-Design: no control key configured). No request was made; the
	// account stays healthy and the UI reports the quota unsupported.
	Unsupported bool `json:"unsupported,omitempty"`
	// Control carries the raw control-plane detail behind an advisory reading
	// (Open-Design Coding Plan). Nil for the ordinary single-credential
	// providers, so their payloads are unchanged.
	Control *ControlPlan `json:"control,omitempty"`
	// KeyWorks tells that the provider accepted the account's own key for this
	// reading, just now. An advisory reading alone does not say so.
	KeyWorks bool `json:"-"`
}

// ControlPlan is the Open-Design control-plane allowance detail. The window
// percentages are mirrored into Usage.Rolling/Weekly for the gauges; this
// struct keeps the exact credits, tier and account balance the plane reports.
type ControlPlan struct {
	WorkspaceID string          `json:"workspaceId,omitempty"`
	Tier        string          `json:"tier,omitempty"`
	BalanceUSD  float64         `json:"balanceUsd,omitempty"`
	HasBalance  bool            `json:"hasBalance,omitempty"`
	PeriodStart time.Time       `json:"periodStart,omitempty"`
	PeriodEnd   time.Time       `json:"periodEnd,omitempty"`
	Windows     []ControlWindow `json:"windows,omitempty"`
	ReadAt      time.Time       `json:"readAt,omitempty"`
	// Note is a non-fatal caveat (a refused billing summary, a window with an
	// unknown duration, …).
	Note string `json:"note,omitempty"`
	// Shared is true when the reading was taken with the operator's fallback
	// control key rather than the account's own: the usage then belongs to the
	// whole workspace, not to this account.
	Shared bool `json:"shared,omitempty"`
}

// ControlWindow is one raw allowance window from the control plane. Durations
// are the vendor's own spans: 18000s = 5 hours, 604800s = 7 days.
type ControlWindow struct {
	Name            string    `json:"name,omitempty"`
	UsedCredits     float64   `json:"usedCredits"`
	LimitCredits    float64   `json:"limitCredits"`
	DurationSeconds int       `json:"durationSeconds"`
	ResetsAt        time.Time `json:"resetsAt,omitempty"`
	Eligible        bool      `json:"eligible"`
	// Percent is the clamped used share (0–100) used for the gauge.
	Percent float64 `json:"percent"`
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
// "rate-limited") or at 100%. A window whose reset time has passed no longer
// counts: the account has regained quota locally, before the next poll.
func (u Usage) HardLimited() bool {
	for _, w := range u.effectiveWindows(time.Now()) {
		if w.Status == "rate-limited" || w.Percent >= 100 {
			return true
		}
	}
	return false
}

// EffectiveAt returns the window as it stands at now: once its reset time has
// passed it is ok with zero percent, whatever the last poll said.
func (w Window) EffectiveAt(now time.Time) Window {
	if !w.ResetsAt.IsZero() && !now.Before(w.ResetsAt) {
		w.Status = "ok"
		w.Percent = 0
	}
	return w
}

// effectiveWindows returns the three windows as they stand at now.
func (u Usage) effectiveWindows(now time.Time) []Window {
	ws := u.Windows()
	for i := range ws {
		ws[i] = ws[i].EffectiveAt(now)
	}
	return ws
}

// ResetFor returns the reset time of the named window only (zero when the
// window carries none). A usage-limit error names the window it hit, so the
// bench follows that window instead of the soonest reset of any window.
func (u Usage) ResetFor(name WindowName) time.Time {
	return u.Window(name).ResetsAt
}

// MaxPercent returns the maximum percent across windows (0 if unknown).
func (u Usage) MaxPercent() float64 {
	m := 0.0
	for _, w := range u.effectiveWindows(time.Now()) {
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

// BlockedUntil is when an account whose windows are full is free again: the
// latest reset among its full or rate-limited windows (every one of them has
// to reset). It is zero when no window is full, or when a full window does not
// say when it resets.
func (u Usage) BlockedUntil() time.Time {
	var until time.Time
	for _, w := range u.effectiveWindows(time.Now()) {
		if w.Status != "rate-limited" && w.Percent < 100 {
			continue
		}
		if w.ResetsAt.IsZero() {
			return time.Time{}
		}
		if w.ResetsAt.After(until) {
			until = w.ResetsAt
		}
	}
	return until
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

// ClearWindowRateLimited releases a window MarkWindowRateLimited marked
// (operator Clear after a top-up): status ok, percent 0 until the next poll
// reports the real figure.
func (u Usage) ClearWindowRateLimited(name WindowName) Usage {
	w := u.Window(name)
	if w.Status != "rate-limited" && w.Percent < 100 {
		return u
	}
	w.Status = "ok"
	w.Percent = 0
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
	if u.Advisory || u.Unsupported {
		return false
	}
	return u.Rolling.Percent == 0 && u.Weekly.Percent == 0 && u.Monthly.Percent == 0 &&
		u.Rolling.ResetsAt.IsZero() && u.Weekly.ResetsAt.IsZero() && u.Monthly.ResetsAt.IsZero()
}

func (w Window) String() string {
	return fmt.Sprintf("%s %.1f%% reset %s", w.Status, w.Percent, w.ResetsAt.Format(time.RFC3339))
}
