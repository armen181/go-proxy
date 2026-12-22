package admin

import (
	"math"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

// healthWindow is the span the dashboard's health line covers.
const healthWindow = 5 * time.Minute

// Health levels, shown as the coloured dot on the dashboard.
const (
	healthNone  = "none"  // no requests in the window
	healthGreen = "green" // requests went through, failures < 20 %, first token < 30 s
	healthAmber = "amber" // failures 20 % to 50 %, or first token >= 30 s
	healthRed   = "red"   // more than half failed
)

// healthFirstTokenWarnMS is the average first token at which the level turns
// amber.
const healthFirstTokenWarnMS = 30000

// HealthView is the last-5-minutes health of one account (or of all accounts
// together). Speed is all their output tokens over all their writing time, as
// in Statistics; first token is an average. Both are 0 when no request
// measured them.
type HealthView struct {
	Requests          int    `json:"requests"`
	Failed            int    `json:"failed"`
	SpeedSamples      int    `json:"speedSamples"`
	SpeedTPS          int    `json:"speedTps"`
	FirstTokenSamples int    `json:"firstTokenSamples"`
	FirstTokenMS      int64  `json:"firstTokenMs"`
	Level             string `json:"level"`
}

// requestFailed reports whether a request counts as a failure. A client that
// cancelled (499) is neither a failure nor a success; it still counts as a
// request.
func requestFailed(r store.RequestRecord) bool {
	return store.FailedStatus(r.Status)
}

// requestWentThrough reports a 2xx or 3xx answer.
func requestWentThrough(r store.RequestRecord) bool {
	return r.Status >= 200 && r.Status < 400
}

// ComputeHealth summarises the requests in recs that fall in the window
// (now-healthWindow, now] and, when accountID is not empty, belong to that
// account. recs may be in any order. Rounding: speed and first token are
// rounded to the nearest whole number.
func ComputeHealth(recs []store.RequestRecord, accountID string, now time.Time) HealthView {
	from := now.Add(-healthWindow)
	var h HealthView
	var speedTokens int
	var speedMS int64
	var firstSum int64
	okCount := 0
	for i := range recs {
		r := recs[i]
		if r.Time.Before(from) || r.Time.After(now) {
			continue
		}
		if accountID != "" && r.AccountID != accountID {
			continue
		}
		// A failure the operator cleared is left out entirely.
		if r.ErrorCleared {
			continue
		}
		h.Requests++
		if requestFailed(r) {
			h.Failed++
		}
		if requestWentThrough(r) {
			okCount++
			// Time held for a peak-hour pause or a wait for quota is not the
			// provider's slowness: it is left out, as in the statistics.
			if ft := r.FirstTokenMS - r.PausedMS; r.FirstTokenMS > 0 && ft > 0 {
				h.FirstTokenSamples++
				firstSum += ft
			}
		}
		if tokens, ms, ok := r.Speed(); ok {
			h.SpeedSamples++
			speedTokens += tokens
			speedMS += ms
		}
	}
	if h.SpeedSamples > 0 {
		h.SpeedTPS = int(math.Round(float64(speedTokens) / (float64(speedMS) / 1000)))
	}
	if h.FirstTokenSamples > 0 {
		h.FirstTokenMS = int64(math.Round(float64(firstSum) / float64(h.FirstTokenSamples)))
	}
	h.Level = healthLevel(h, okCount)
	return h
}

// healthLevel maps the counts to the dot colour. okCount is the number of
// requests that went through (2xx/3xx).
func healthLevel(h HealthView, okCount int) string {
	if h.Requests == 0 {
		return healthNone
	}
	if h.Failed*2 > h.Requests {
		return healthRed
	}
	if okCount == 0 || h.Failed*5 >= h.Requests || h.FirstTokenMS >= healthFirstTokenWarnMS {
		return healthAmber
	}
	return healthGreen
}
