package store

import (
	"sort"
	"time"
)

// CostFunc prices one record: its list-price value, the amount the provider
// charges against the plan, and whether the model has a known price.
type CostFunc func(rec *RequestRecord) (list, charged float64, known bool)

// WindowTotals is GoProxy's own count of one account's requests inside a
// provider limit window — what the provider should be counting.
type WindowTotals struct {
	Requests   int `json:"requests"`
	Errors     int `json:"errors"`
	FreshInput int `json:"freshInput"`
	// Cached is cache read input; CacheWrite is cache creation input. Both
	// are subsets of input, so FreshInput + Cached + CacheWrite + Output is
	// the request's usage with no overlap.
	Cached     int     `json:"cached"`
	CacheWrite int     `json:"cacheWrite"`
	Output     int     `json:"output"`
	ListUSD    float64 `json:"listUsd"`
	Charged    float64 `json:"charged"`
	// Unpriced counts requests whose model has no price (not in the sums).
	Unpriced int                     `json:"unpriced"`
	Models   map[string]*WindowModel `json:"models"`
}

// WindowModel is one model's share of a window.
type WindowModel struct {
	Requests   int     `json:"requests"`
	FreshInput int     `json:"freshInput"`
	Cached     int     `json:"cached"`
	CacheWrite int     `json:"cacheWrite"`
	Output     int     `json:"output"`
	ListUSD    float64 `json:"listUsd"`
	Charged    float64 `json:"charged"`
}

// windowFreshInput is input that was neither a cache read nor a cache write
// (both are subsets of input), so the four usage parts stay disjoint.
func windowFreshInput(t Tokens) int {
	if f := t.Input - t.Cached - t.CacheWrite; f > 0 {
		return f
	}
	return 0
}

// inWindow reports whether rec belongs to accountID's window [from, to].
// A request-list record counts by its own time. A summary row (hourly totals)
// stands for an hour's unlisted share, so it counts when its hour overlaps the
// window: the whole share is included once, and never dropped.
func inWindow(rec *RequestRecord, accountID string, from, to time.Time) bool {
	if rec.AccountID != accountID {
		return false
	}
	if rec.hourly {
		return rec.Time.Add(time.Hour).After(from) && !rec.Time.After(to)
	}
	return !rec.Time.Before(from) && !rec.Time.After(to)
}

// BuildWindowTotals sums accountID's requests with from <= time <= to. A
// non-empty userID counts only that user's requests ("" = all users).
func BuildWindowTotals(recs []RequestRecord, accountID, userID string, from, to time.Time, cost CostFunc) *WindowTotals {
	w := &WindowTotals{Models: map[string]*WindowModel{}}
	for i := range recs {
		rec := &recs[i]
		if !inWindow(rec, accountID, from, to) || (userID != "" && rec.UserID != userID) {
			continue
		}
		n := rec.Requests()
		w.Requests += n
		if rec.Status < 200 || rec.Status >= 400 {
			w.Errors += n
		}
		m := w.Models[rec.Model]
		if m == nil {
			m = &WindowModel{}
			w.Models[rec.Model] = m
		}
		fresh := windowFreshInput(rec.Tokens)
		m.Requests += n
		w.FreshInput += fresh
		m.FreshInput += fresh
		w.Cached += rec.Tokens.Cached
		m.Cached += rec.Tokens.Cached
		w.CacheWrite += rec.Tokens.CacheWrite
		m.CacheWrite += rec.Tokens.CacheWrite
		w.Output += rec.Tokens.Output
		m.Output += rec.Tokens.Output
		if cost == nil {
			continue
		}
		list, charged, known := cost(rec)
		if !known {
			if rec.Tokens.Input+rec.Tokens.Output > 0 {
				w.Unpriced++
			}
			continue
		}
		w.ListUSD += list
		m.ListUSD += list
		w.Charged += charged
		m.Charged += charged
	}
	return w
}

// WindowRecords returns accountID's requests with from <= time <= to,
// newest first.
func WindowRecords(recs []RequestRecord, accountID string, from, to time.Time) []RequestRecord {
	var out []RequestRecord
	for i := range recs {
		if inWindow(&recs[i], accountID, from, to) {
			out = append(out, recs[i])
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out
}
