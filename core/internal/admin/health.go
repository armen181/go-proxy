package admin

import (
	"math"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

// healthWindow is the span the dashboard's health line covers.
const healthWindow = 5 * time.Minute

// healthMinGenMS is the shortest generation time (latency minus first token)
// that gives a meaningful tokens-per-second number.
const healthMinGenMS = 200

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
// together). Speed and first token are averages over the requests that have
// them; they are 0 when there is no such request.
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
	if r.Status == statusCancelled {
		return false
	}
	return r.Status == 0 || r.Status >= 400
}

// statusCancelled is the status GoProxy records when the client went away.
const statusCancelled = 499

// requestWentThrough reports a 2xx or 3xx answer.
func requestWentThrough(r store.RequestRecord) bool {
	return r.Status >= 200 && r.Status < 400
}

// requestSpeed returns the output tokens per second of one request, over its
// generation time (latency minus first token). ok is false for failed
// requests, requests without output tokens or without a first token, and
// generation times under healthMinGenMS.
func requestSpeed(r store.RequestRecord) (float64, bool) {
	if !requestWentThrough(r) || r.Tokens.Output <= 0 || r.FirstTokenMS <= 0 {
		return 0, false
	}
	gen := r.LatencyMS - r.FirstTokenMS
	if gen < healthMinGenMS {
		return 0, false
	}
	return float64(r.Tokens.Output) / (float64(gen) / 1000), true
}

// ComputeHealth summarises the requests in recs that fall in the window
// (now-healthWindow, now] and, when accountID is not empty, belong to that
// account. recs may be in any order. Rounding: speed and first token are
// rounded to the nearest whole number.
func ComputeHealth(recs []store.RequestRecord, accountID string, now time.Time) HealthView {
	from := now.Add(-healthWindow)
	var h HealthView
	var speedSum float64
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
		if tps, ok := requestSpeed(r); ok {
			h.SpeedSamples++
			speedSum += tps
		}
	}
	if h.SpeedSamples > 0 {
		h.SpeedTPS = int(math.Round(speedSum / float64(h.SpeedSamples)))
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
