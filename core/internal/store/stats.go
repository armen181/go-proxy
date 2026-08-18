package store

import (
	"time"
)

// Stats is the aggregated, content-free usage statistics derived from the
// request log. No prompt bodies or keys are ever included — only counts,
// token totals, latency and error rates.
type Stats struct {
	// Since is the window start (earliest request considered).
	Since time.Time `json:"since"`
	// TotalRequests is the number of proxied requests in the window.
	TotalRequests int `json:"totalRequests"`
	// TotalTokens is the total token count (input+output+cached).
	TotalTokens int `json:"totalTokens"`
	// TotalTokensIn / TotalTokensOut split the totals.
	TotalTokensIn  int `json:"totalTokensIn"`
	TotalTokensOut int `json:"totalTokensOut"`
	// ErrorRequests is the count of non-2xx outcomes.
	ErrorRequests int `json:"errorRequests"`
	// AvgLatencyMS is the mean request latency in milliseconds.
	AvgLatencyMS float64 `json:"avgLatencyMs"`
	// ToolResultsAged is the total count of tool results compacted to
	// receipts across the window (tool-result aging).
	ToolResultsAged int `json:"toolResultsAged,omitempty"`
	// ToolResultBytesSaved is the estimated input bytes removed.
	ToolResultBytesSaved int64 `json:"toolResultBytesSaved,omitempty"`
	// PerUser aggregates by API user.
	PerUser map[string]*UserStats `json:"perUser"`
	// PerModel aggregates by model id.
	PerModel map[string]*ModelStats `json:"perModel"`
	// PerUserModel is the per-user × per-model breakdown (drives the UI
	// "how many requests / tokens per model per user" view).
	PerUserModel map[string]map[string]*ModelStats `json:"perUserModel"`
}

// UserStats aggregates one API user's usage.
type UserStats struct {
	UserID        string  `json:"userId"`
	UserName      string  `json:"userName"`
	Requests      int     `json:"requests"`
	Tokens        int     `json:"tokens"`
	TokensIn      int     `json:"tokensIn"`
	TokensOut     int     `json:"tokensOut"`
	ErrorRequests int     `json:"errorRequests"`
	AvgLatencyMS  float64 `json:"avgLatencyMs"`
	// EstimatedCost is the summed estimated USD cost of the user's requests
	// in the window (derived from the per-model price table).
	EstimatedCost float64 `json:"estimatedCost,omitempty"`
	// MonthlyBudget is the user's monthly spend cap in USD (0 = unlimited).
	// Set by the admin layer (BuildStats only sees request records).
	MonthlyBudget float64 `json:"monthlyBudget,omitempty"`
	// Models is the per-model breakdown for this user.
	Models map[string]*ModelStats `json:"models"`
}

// ModelStats aggregates one model's usage across all users.
type ModelStats struct {
	Model string `json:"model"`
	// Provider is the upstream provider that served these requests
	// ("opencode" | "commandcode"); empty when mixed or unknown.
	Provider      string  `json:"provider,omitempty"`
	Requests      int     `json:"requests"`
	Tokens        int     `json:"tokens"`
	TokensIn      int     `json:"tokensIn"`
	TokensOut     int     `json:"tokensOut"`
	ErrorRequests int     `json:"errorRequests"`
	AvgLatencyMS  float64 `json:"avgLatencyMs"`
	// TPS is tokens-per-second (output tokens / total active seconds).
	// Active time is the span between the first and last request for this
	// model; TPS is 0 when there is no active span.
	TPS float64 `json:"tps"`
	// RequestsPerSec is requests/second over the active span.
	RequestsPerSec float64 `json:"requestsPerSec"`
}

// BuildStats aggregates the given request records into a Stats snapshot.
// Only records with Time >= since are included (pass zero time for all).
func BuildStats(recs []RequestRecord, since time.Time) *Stats {
	s := &Stats{
		Since:        since,
		PerUser:      map[string]*UserStats{},
		PerModel:     map[string]*ModelStats{},
		PerUserModel: map[string]map[string]*ModelStats{},
	}
	if since.IsZero() {
		s.Since = time.Unix(0, 0)
	}
	var latencySum int64
	var first, last time.Time
	for i := range recs {
		rec := &recs[i]
		if !since.IsZero() && rec.Time.Before(since) {
			continue
		}
		s.TotalRequests++
		s.TotalTokens += rec.Tokens.Input + rec.Tokens.Output + rec.Tokens.Cached
		s.TotalTokensIn += rec.Tokens.Input
		s.TotalTokensOut += rec.Tokens.Output
		s.ToolResultsAged += rec.ToolResultsAged
		s.ToolResultBytesSaved += rec.ToolResultBytesSaved
		latencySum += rec.LatencyMS
		if rec.Status < 200 || rec.Status >= 400 {
			s.ErrorRequests++
		}
		if first.IsZero() || rec.Time.Before(first) {
			first = rec.Time
		}
		if last.IsZero() || rec.Time.After(last) {
			last = rec.Time
		}

		// Per-user.
		if rec.UserID != "" {
			us := s.PerUser[rec.UserID]
			if us == nil {
				us = &UserStats{UserID: rec.UserID, UserName: rec.UserName, Models: map[string]*ModelStats{}}
				s.PerUser[rec.UserID] = us
			}
			us.Requests++
			us.Tokens += rec.Tokens.Input + rec.Tokens.Output + rec.Tokens.Cached
			us.TokensIn += rec.Tokens.Input
			us.TokensOut += rec.Tokens.Output
			us.EstimatedCost += rec.EstimatedCost
			us.AvgLatencyMS += float64(rec.LatencyMS)
			if rec.Status < 200 || rec.Status >= 400 {
				us.ErrorRequests++
			}
			// Per-user × model, keyed by model+provider so both providers that
			// handled the same model appear as separate rows for the user.
			umKey := rec.Model + "\x00" + rec.Provider
			um := s.PerUserModel[rec.UserID]
			if um == nil {
				um = map[string]*ModelStats{}
				s.PerUserModel[rec.UserID] = um
			}
			ms := um[umKey]
			if ms == nil {
				ms = &ModelStats{Model: rec.Model, Provider: rec.Provider}
				um[umKey] = ms
			}
			ms.Requests++
			ms.Tokens += rec.Tokens.Input + rec.Tokens.Output + rec.Tokens.Cached
			ms.TokensIn += rec.Tokens.Input
			ms.TokensOut += rec.Tokens.Output
			ms.AvgLatencyMS += float64(rec.LatencyMS)
			if rec.Status < 200 || rec.Status >= 400 {
				ms.ErrorRequests++
			}
			// Mirror into the user's per-user models map (same compound key).
			usm := us.Models[umKey]
			if usm == nil {
				usm = &ModelStats{Model: rec.Model, Provider: rec.Provider}
				us.Models[umKey] = usm
			}
			usm.Requests++
			usm.Tokens += rec.Tokens.Input + rec.Tokens.Output + rec.Tokens.Cached
			usm.TokensIn += rec.Tokens.Input
			usm.TokensOut += rec.Tokens.Output
			usm.AvgLatencyMS += float64(rec.LatencyMS)
			if rec.Status < 200 || rec.Status >= 400 {
				usm.ErrorRequests++
			}
		}

		// Per-model: the provider reflects the LAST request's provider
		// (records are processed oldest→newest, so this ends as the latest).
		ms := s.PerModel[rec.Model]
		if ms == nil {
			ms = &ModelStats{Model: rec.Model, Provider: rec.Provider}
			s.PerModel[rec.Model] = ms
		}
		if rec.Provider != "" {
			ms.Provider = rec.Provider
		}
		ms.Requests++
		ms.Tokens += rec.Tokens.Input + rec.Tokens.Output + rec.Tokens.Cached
		ms.TokensIn += rec.Tokens.Input
		ms.TokensOut += rec.Tokens.Output
		ms.AvgLatencyMS += float64(rec.LatencyMS)
		if rec.Status < 200 || rec.Status >= 400 {
			ms.ErrorRequests++
		}
	}

	if s.TotalRequests > 0 {
		s.AvgLatencyMS = float64(latencySum) / float64(s.TotalRequests)
	}
	// Normalize averages + compute TPS for per-model and per-user entries.
	span := last.Sub(first)
	for _, ms := range s.PerModel {
		finalizeModel(ms, span)
	}
	for _, us := range s.PerUser {
		if us.Requests > 0 {
			us.AvgLatencyMS /= float64(us.Requests)
		}
		for _, ms := range us.Models {
			finalizeModel(ms, span)
		}
	}
	for _, um := range s.PerUserModel {
		for _, ms := range um {
			finalizeModel(ms, span)
		}
	}
	return s
}

func finalizeModel(ms *ModelStats, span time.Duration) {
	if ms.Requests > 0 {
		ms.AvgLatencyMS /= float64(ms.Requests)
	}
	if span > 0 {
		secs := span.Seconds()
		ms.TPS = float64(ms.TokensOut) / secs
		ms.RequestsPerSec = float64(ms.Requests) / secs
	}
}
