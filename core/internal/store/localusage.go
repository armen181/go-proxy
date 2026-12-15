package store

import "time"

// Local usage window durations. GoProxy tracks these trailing windows per
// account by aggregating its OWN request log — the Open-Design AMR link API
// exposes no server-side usage/remaining-quota endpoint, so this is the only
// per-account usage signal available for those accounts.
const (
	LocalUsageWindow5h  = 5 * time.Hour
	LocalUsageWindow7d  = 168 * time.Hour
	LocalUsageWindow30d = 720 * time.Hour
)

// LocalUsageWindow is one trailing-window aggregate of proxied traffic for a
// single account, computed locally from the request log. It is clearly
// LOCAL/TRACKED data (GoProxy's own accounting), never an upstream quota:
//   - Requests counts every request the proxy attributed to the account
//     (including failures that produced a record).
//   - Token sums come from the usage object of each upstream response
//     (prompt side = Input, completion side = Output; reasoning tokens are not
//     tracked in the request log).
type LocalUsageWindow struct {
	Requests         int `json:"requests"`
	PromptTokens     int `json:"promptTokens"`
	CompletionTokens int `json:"completionTokens"`
	TotalTokens      int `json:"totalTokens"`
}

// LocalUsage is the per-account local usage snapshot over the three trailing
// windows GoProxy tracks (5h / 7d / 30d).
type LocalUsage struct {
	Window5h  LocalUsageWindow `json:"window5h"`
	Window7d  LocalUsageWindow `json:"window7d"`
	Window30d LocalUsageWindow `json:"window30d"`
}

// BuildLocalUsage aggregates the records attributed to accountID over the
// three trailing windows ending at now. A record exactly on a window boundary
// counts as inside the window (age <= window). Records with a future
// timestamp (clock skew) count in every window.
func BuildLocalUsage(recs []RequestRecord, accountID string, now time.Time) LocalUsage {
	var u LocalUsage
	if accountID == "" {
		return u
	}
	add := func(w *LocalUsageWindow, rec *RequestRecord) {
		w.Requests++
		w.PromptTokens += rec.Tokens.Input
		w.CompletionTokens += rec.Tokens.Output
		w.TotalTokens += rec.Tokens.AccountingTotal()
	}
	for i := range recs {
		rec := &recs[i]
		if rec.AccountID != accountID {
			continue
		}
		age := now.Sub(rec.Time)
		if age > LocalUsageWindow30d {
			continue
		}
		if age <= LocalUsageWindow5h {
			add(&u.Window5h, rec)
		}
		if age <= LocalUsageWindow7d {
			add(&u.Window7d, rec)
		}
		add(&u.Window30d, rec)
	}
	return u
}

// WithLedger raises the 7d and 30d windows to the durable ledger's totals
// when the ledger has seen more requests than the request-log ring (the ring
// holds only days of history). The 5h window stays ring-based: the ledger is
// day-granular. A nil ledger leaves u unchanged.
func (u *LocalUsage) WithLedger(l *UsageLedger, accountID string, now time.Time) {
	if l == nil || accountID == "" {
		return
	}
	if w := l.AccountWindow(accountID, now, LocalUsageWindow7d); w.Requests > u.Window7d.Requests {
		u.Window7d = w
	}
	if w := l.AccountWindow(accountID, now, LocalUsageWindow30d); w.Requests > u.Window30d.Requests {
		u.Window30d = w
	}
}
