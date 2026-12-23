package store

import (
	"math"
	"sort"
	"time"
)

// Stats is the aggregated, content-free usage statistics derived from the
// request log. No prompt bodies or keys are ever included — only counts,
// token totals, latency, speed and error rates.
type Stats struct {
	// Since is the window start (earliest request considered).
	Since time.Time `json:"since"`
	// TotalRequests is the number of proxied requests in the window.
	TotalRequests int `json:"totalRequests"`
	// TotalTokens is the canonical token count (input+output). Cache reads and
	// writes are SUBSETS of input and are reported separately; they are never
	// added again (see Tokens).
	TotalTokens int `json:"totalTokens"`
	// TotalTokensIn / TotalTokensOut split the totals.
	TotalTokensIn  int `json:"totalTokensIn"`
	TotalTokensOut int `json:"totalTokensOut"`
	// FreshInputTokens is input that was not read from the prompt cache
	// (TotalTokensIn - CacheReadTokens).
	FreshInputTokens int `json:"freshInputTokens"`
	// CacheReadTokens / CacheWriteTokens decompose TotalTokensIn.
	CacheReadTokens  int `json:"cacheReadTokens"`
	CacheWriteTokens int `json:"cacheWriteTokens"`
	// Cache telemetry coverage. Only "observed" requests count toward
	// CacheHitRate: synthesized zeros and unknown rows would otherwise average
	// in as false misses.
	CacheObservedRequests    int      `json:"cacheObservedRequests"`
	CacheSynthesizedRequests int      `json:"cacheSynthesizedRequests"`
	CacheUnknownRequests     int      `json:"cacheUnknownRequests"`
	CacheHitRate             *float64 `json:"cacheHitRate,omitempty"`
	// ErrorRequests is the count of non-2xx outcomes.
	ErrorRequests int `json:"errorRequests"`
	// AvgLatencyMS is the mean request latency in milliseconds.
	AvgLatencyMS float64 `json:"avgLatencyMs"`
	// EstimatedCost is the summed estimated USD cost in the window.
	EstimatedCost float64 `json:"estimatedCost"`
	// SpeedTPS is the generation speed (output tokens per second after the
	// first token) over SpeedSamples measured requests; 0 = not measured.
	SpeedTPS     float64 `json:"speedTps"`
	SpeedSamples int     `json:"speedSamples"`
	// FirstTokenMS is the median wait for the first token (pause excluded);
	// 0 = not measured.
	FirstTokenMS int64 `json:"firstTokenMs"`
	// MeasuredSince is the oldest record carrying first-token timing (speed
	// and first-token figures cover only records from then on).
	MeasuredSince *time.Time `json:"measuredSince,omitempty"`
	// OldestRecord is the oldest record in the window.
	OldestRecord *time.Time `json:"oldestRecord,omitempty"`
	// ToolResultsAged is the total count of tool results compacted to
	// receipts across the window (tool-result aging).
	ToolResultsAged int `json:"toolResultsAged,omitempty"`
	// ToolResultBytesSaved is the estimated input bytes removed.
	ToolResultBytesSaved int64 `json:"toolResultBytesSaved,omitempty"`
	// Users lists every user with traffic in the window, before any user
	// filter (it feeds the page's user selector).
	Users []UserRef `json:"users"`
	// PerUser aggregates by API user.
	PerUser map[string]*UserStats `json:"perUser"`
	// PerModel aggregates by model id.
	PerModel map[string]*ModelStats `json:"perModel"`
	// PerUserModel is the per-user × per-model breakdown.
	PerUserModel map[string]map[string]*ModelStats `json:"perUserModel"`
	// PerSession aggregates by opencode root session (subagents roll up into
	// their parent). Key "" holds requests without a session.
	PerSession map[string]*SessionStats `json:"perSession"`

	sp speedAcc
}

// UserRef names one user for the user selector.
type UserRef struct {
	UserID   string `json:"userId"`
	UserName string `json:"userName"`
}

// UserStats aggregates one API user's usage.
type UserStats struct {
	UserID        string  `json:"userId"`
	UserName      string  `json:"userName"`
	Requests      int     `json:"requests"`
	Tokens        int     `json:"tokens"`
	TokensIn      int     `json:"tokensIn"`
	TokensOut     int     `json:"tokensOut"`
	FreshInput    int     `json:"freshInput"`
	ErrorRequests int     `json:"errorRequests"`
	AvgLatencyMS  float64 `json:"avgLatencyMs"`
	// EstimatedCost is the summed estimated USD cost of the user's requests
	// in the window (derived from the per-model price table).
	EstimatedCost float64 `json:"estimatedCost,omitempty"`
	// CacheReadTokens / CacheWriteTokens decompose this user's input tokens.
	CacheReadTokens  int `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int `json:"cacheWriteTokens,omitempty"`
	// TPS / SpeedSamples / FirstTokenMS: see Stats.
	TPS          float64 `json:"tps"`
	SpeedSamples int     `json:"speedSamples"`
	FirstTokenMS int64   `json:"firstTokenMs"`
	// MonthlyBudget is the user's monthly spend cap in USD (0 = unlimited).
	// Set by the admin layer (BuildStats only sees request records).
	MonthlyBudget float64 `json:"monthlyBudget,omitempty"`
	// Models is the per-model breakdown for this user.
	Models map[string]*ModelStats `json:"models"`

	sp   speedAcc
	latN int // requests that carry a latency (summary rows do not)
}

// ModelStats aggregates one model's usage.
type ModelStats struct {
	Model string `json:"model"`
	// Provider is the upstream provider that served these requests
	// ("opencode" | "commandcode" | "open-design"); the latest one seen.
	Provider      string  `json:"provider,omitempty"`
	Requests      int     `json:"requests"`
	Tokens        int     `json:"tokens"`
	TokensIn      int     `json:"tokensIn"`
	TokensOut     int     `json:"tokensOut"`
	FreshInput    int     `json:"freshInput"`
	ErrorRequests int     `json:"errorRequests"`
	AvgLatencyMS  float64 `json:"avgLatencyMs"`
	EstimatedCost float64 `json:"estimatedCost,omitempty"`
	// CacheReadTokens / CacheWriteTokens decompose TokensIn.
	CacheReadTokens  int `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int `json:"cacheWriteTokens,omitempty"`
	// TPS is the generation speed: output tokens per second after the first
	// token, over SpeedSamples measured requests (0 = not measured).
	TPS          float64 `json:"tps"`
	SpeedSamples int     `json:"speedSamples"`
	// FirstTokenMS is the median wait for the first token (pause excluded).
	FirstTokenMS int64 `json:"firstTokenMs"`

	sp   speedAcc
	latN int
}

// SessionStats aggregates one opencode session, subagents included.
type SessionStats struct {
	ID string `json:"id"`
	// Name is set by the admin layer from the sessions registry.
	Name string `json:"name"`
	// Model is the model with the most requests in this session.
	Model           string    `json:"model"`
	Requests        int       `json:"requests"`
	Tokens          int       `json:"tokens"`
	TokensIn        int       `json:"tokensIn"`
	TokensOut       int       `json:"tokensOut"`
	FreshInput      int       `json:"freshInput"`
	CacheReadTokens int       `json:"cacheReadTokens"`
	ErrorRequests   int       `json:"errorRequests"`
	EstimatedCost   float64   `json:"estimatedCost"`
	TPS             float64   `json:"tps"`
	SpeedSamples    int       `json:"speedSamples"`
	FirstTokenMS    int64     `json:"firstTokenMs"`
	Subagents       int       `json:"subagents"`
	FirstSeen       time.Time `json:"firstSeen"`
	LastSeen        time.Time `json:"lastSeen"`

	sp       speedAcc
	children map[string]bool
	models   map[string]int
}

// StatsQuery selects the records BuildStatsQuery aggregates.
type StatsQuery struct {
	// Since is the window start (zero = all records).
	Since time.Time
	// UserID keeps only that user's requests (empty = all users).
	UserID string
	// Cost, when set, re-prices every record (replacing the EstimatedCost
	// stored when it was logged, which older builds got wrong).
	Cost func(rec *RequestRecord) float64
}

// Speed-sample thresholds: tiny replies and sub-quarter-second generations
// measure overhead, not speed.
const (
	minSpeedOutput = 32
	minSpeedGenMS  = 250
)

// speedAcc accumulates generation speed and first-token samples.
type speedAcc struct {
	out     int
	genMS   int64
	samples int
	first   []int64
}

func isSuccess(rec *RequestRecord) bool { return rec.Status >= 200 && rec.Status < 300 }

// Speed is how fast the reply was written: the output tokens the client could
// see and the time from the first to the last of them. The wait for the first
// token is not part of it. ok is false when the request does not measure
// speed: it failed, had no stream, or was too short.
func (r *RequestRecord) Speed() (tokens int, ms int64, ok bool) {
	if !r.Stream || !isSuccess(r) || r.FirstTokenMS <= 0 {
		return 0, 0, false
	}
	tokens, ms = r.Tokens.Output-r.UnseenTokens, r.GenerationMS
	if ms == 0 {
		ms = r.LatencyMS - r.FirstTokenMS // a record from before it was measured
	}
	if tokens < minSpeedOutput || ms < minSpeedGenMS {
		return 0, 0, false
	}
	return tokens, ms, true
}

// TPS is the reply's speed in tokens per second with one decimal, 0 when the
// request does not measure speed.
func (r *RequestRecord) TPS() float64 {
	tokens, ms, ok := r.Speed()
	if !ok {
		return 0
	}
	return math.Round(float64(tokens)/float64(ms)*10000) / 10
}

func (a *speedAcc) add(rec *RequestRecord) {
	if tokens, ms, ok := rec.Speed(); ok {
		a.out += tokens
		a.genMS += ms
		a.samples++
	}
	if rec.Stream && isSuccess(rec) && rec.FirstTokenMS > 0 {
		w := rec.FirstTokenMS - rec.PausedMS
		if w < 0 {
			w = 0
		}
		a.first = append(a.first, w)
	}
}

// result returns tok/s, sample count and the median first-token wait.
func (a *speedAcc) result() (float64, int, int64) {
	var tps float64
	if a.samples > 0 && a.genMS > 0 {
		tps = float64(a.out) / (float64(a.genMS) / 1000)
	}
	var med int64
	if n := len(a.first); n > 0 {
		v := append([]int64(nil), a.first...)
		sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
		if n%2 == 1 {
			med = v[n/2]
		} else {
			med = (v[n/2-1] + v[n/2]) / 2
		}
	}
	return tps, a.samples, med
}

func freshInput(t Tokens) int {
	if f := t.Input - t.Cached; f > 0 {
		return f
	}
	return 0
}

func (ms *ModelStats) add(rec *RequestRecord) {
	if rec.Provider != "" {
		ms.Provider = rec.Provider
	}
	ms.Requests += rec.Requests()
	if !rec.hourly {
		ms.latN += rec.Requests()
		ms.AvgLatencyMS += float64(rec.LatencyMS)
	}
	ms.Tokens += rec.Tokens.AccountingTotal()
	ms.TokensIn += rec.Tokens.Input
	ms.TokensOut += rec.Tokens.Output
	ms.FreshInput += freshInput(rec.Tokens)
	ms.CacheReadTokens += rec.Tokens.Cached
	ms.CacheWriteTokens += rec.Tokens.CacheWrite
	ms.EstimatedCost += rec.EstimatedCost
	if rec.Failed() {
		ms.ErrorRequests += rec.Requests()
	}
	ms.sp.add(rec)
}

func (ms *ModelStats) finalize() {
	if ms.latN > 0 {
		ms.AvgLatencyMS /= float64(ms.latN)
	}
	ms.TPS, ms.SpeedSamples, ms.FirstTokenMS = ms.sp.result()
}

// SessionKey is the root session a record belongs to: its parent session
// for a subagent, else its own ("" when it has none).
func SessionKey(rec *RequestRecord) string {
	if rec.ParentSessionID != "" {
		return rec.ParentSessionID
	}
	return rec.SessionID
}

// BuildStats aggregates the given request records into a Stats snapshot.
// Only records with Time >= since are included (pass zero time for all).
func BuildStats(recs []RequestRecord, since time.Time) *Stats {
	return BuildStatsQuery(recs, StatsQuery{Since: since})
}

// BuildStatsQuery aggregates the records selected by q.
func BuildStatsQuery(recs []RequestRecord, q StatsQuery) *Stats {
	s := &Stats{
		Since:        q.Since,
		Users:        []UserRef{},
		PerUser:      map[string]*UserStats{},
		PerModel:     map[string]*ModelStats{},
		PerUserModel: map[string]map[string]*ModelStats{},
		PerSession:   map[string]*SessionStats{},
	}
	if q.Since.IsZero() {
		s.Since = time.Unix(0, 0)
	}
	var latencySum int64
	latencyN := 0
	cacheObservedInput, cacheObservedRead := 0, 0
	users := map[string]int{}            // user id -> index in s.Users
	userNameAt := map[string]time.Time{} // user id -> time of the name kept
	for i := range recs {
		rec := &recs[i]
		if !q.Since.IsZero() && rec.Time.Before(q.Since) {
			continue
		}
		if s.OldestRecord == nil || rec.Time.Before(*s.OldestRecord) {
			t := rec.Time
			s.OldestRecord = &t
		}
		if rec.UserID != "" {
			if _, ok := users[rec.UserID]; !ok {
				users[rec.UserID] = len(s.Users)
				s.Users = append(s.Users, UserRef{UserID: rec.UserID})
			}
			// Keep the NEWEST name by record time (a rename leaves older
			// records with the old name); do not rely on slice order.
			if rec.UserName != "" && !rec.Time.Before(userNameAt[rec.UserID]) {
				s.Users[users[rec.UserID]].UserName = rec.UserName
				userNameAt[rec.UserID] = rec.Time
			}
		}
		if q.UserID != "" && rec.UserID != q.UserID {
			continue
		}
		if q.Cost != nil {
			r := *rec
			r.EstimatedCost = q.Cost(rec)
			rec = &r
		}
		if rec.FirstTokenMS > 0 && (s.MeasuredSince == nil || rec.Time.Before(*s.MeasuredSince)) {
			t := rec.Time
			s.MeasuredSince = &t
		}
		n := rec.Requests()
		s.TotalRequests += n
		s.TotalTokens += rec.Tokens.AccountingTotal()
		s.TotalTokensIn += rec.Tokens.Input
		s.TotalTokensOut += rec.Tokens.Output
		s.FreshInputTokens += freshInput(rec.Tokens)
		s.CacheReadTokens += rec.Tokens.Cached
		s.CacheWriteTokens += rec.Tokens.CacheWrite
		s.EstimatedCost += rec.EstimatedCost
		switch rec.Tokens.CacheProvenance {
		case CacheObserved:
			s.CacheObservedRequests += n
			cacheObservedInput += rec.Tokens.Input
			cacheObservedRead += rec.Tokens.Cached
		case CacheSynthesized:
			s.CacheSynthesizedRequests += n
		default:
			s.CacheUnknownRequests += n
		}
		s.ToolResultsAged += rec.ToolResultsAged
		s.ToolResultBytesSaved += rec.ToolResultBytesSaved
		if !rec.hourly {
			latencySum += rec.LatencyMS
			latencyN++
		}
		if rec.Failed() {
			s.ErrorRequests += n
		}
		s.sp.add(rec)

		// Per-user, plus per-user × model keyed by model+provider so both
		// providers that handled the same model appear as separate rows.
		if rec.UserID != "" {
			us := s.PerUser[rec.UserID]
			if us == nil {
				us = &UserStats{UserID: rec.UserID, UserName: rec.UserName, Models: map[string]*ModelStats{}}
				s.PerUser[rec.UserID] = us
			}
			us.Requests += n
			if !rec.hourly {
				us.latN++
				us.AvgLatencyMS += float64(rec.LatencyMS)
			}
			us.Tokens += rec.Tokens.AccountingTotal()
			us.TokensIn += rec.Tokens.Input
			us.TokensOut += rec.Tokens.Output
			us.FreshInput += freshInput(rec.Tokens)
			us.CacheReadTokens += rec.Tokens.Cached
			us.CacheWriteTokens += rec.Tokens.CacheWrite
			us.EstimatedCost += rec.EstimatedCost
			if rec.Failed() {
				us.ErrorRequests += n
			}
			us.sp.add(rec)
			umKey := rec.Model + "\x00" + rec.Provider
			um := s.PerUserModel[rec.UserID]
			if um == nil {
				um = map[string]*ModelStats{}
				s.PerUserModel[rec.UserID] = um
			}
			for _, m := range []map[string]*ModelStats{um, us.Models} {
				ms := m[umKey]
				if ms == nil {
					ms = &ModelStats{Model: rec.Model, Provider: rec.Provider}
					m[umKey] = ms
				}
				ms.add(rec)
			}
		}

		// Per-model: the provider ends as the latest request's provider.
		ms := s.PerModel[rec.Model]
		if ms == nil {
			ms = &ModelStats{Model: rec.Model, Provider: rec.Provider}
			s.PerModel[rec.Model] = ms
		}
		ms.add(rec)

		// Per-session (root session; subagents roll up). Summary rows have no
		// session and are left out.
		if rec.hourly {
			continue
		}
		key := SessionKey(rec)
		ss := s.PerSession[key]
		if ss == nil {
			ss = &SessionStats{ID: key, FirstSeen: rec.Time, LastSeen: rec.Time,
				children: map[string]bool{}, models: map[string]int{}}
			s.PerSession[key] = ss
		}
		if rec.Time.Before(ss.FirstSeen) {
			ss.FirstSeen = rec.Time
		}
		if rec.Time.After(ss.LastSeen) {
			ss.LastSeen = rec.Time
		}
		if rec.ParentSessionID != "" && rec.SessionID != "" {
			ss.children[rec.SessionID] = true
		}
		ss.models[rec.Model]++
		ss.Requests++
		ss.Tokens += rec.Tokens.AccountingTotal()
		ss.TokensIn += rec.Tokens.Input
		ss.TokensOut += rec.Tokens.Output
		ss.FreshInput += freshInput(rec.Tokens)
		ss.CacheReadTokens += rec.Tokens.Cached
		ss.EstimatedCost += rec.EstimatedCost
		if rec.Failed() {
			ss.ErrorRequests++
		}
		ss.sp.add(rec)
	}

	if latencyN > 0 {
		s.AvgLatencyMS = float64(latencySum) / float64(latencyN)
	}
	// Cache hit rate over OBSERVED requests only; see the field comment.
	if cacheObservedInput > 0 {
		rate := float64(cacheObservedRead) / float64(cacheObservedInput)
		if rate < 0 {
			rate = 0
		}
		if rate > 1 {
			rate = 1
		}
		s.CacheHitRate = &rate
	}
	s.SpeedTPS, s.SpeedSamples, s.FirstTokenMS = s.sp.result()
	for _, ms := range s.PerModel {
		ms.finalize()
	}
	for _, us := range s.PerUser {
		if us.latN > 0 {
			us.AvgLatencyMS /= float64(us.latN)
		}
		us.TPS, us.SpeedSamples, us.FirstTokenMS = us.sp.result()
		for _, ms := range us.Models {
			ms.finalize()
		}
	}
	for _, um := range s.PerUserModel {
		for _, ms := range um {
			ms.finalize()
		}
	}
	for _, ss := range s.PerSession {
		ss.TPS, ss.SpeedSamples, ss.FirstTokenMS = ss.sp.result()
		ss.Subagents = len(ss.children)
		best := -1
		for m, n := range ss.models {
			if n > best || (n == best && m < ss.Model) {
				ss.Model, best = m, n
			}
		}
	}
	return s
}
