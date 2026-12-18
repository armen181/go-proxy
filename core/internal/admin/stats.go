package admin

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

// maxStatsHours caps every hours/minutes window (400 days): larger values
// would overflow time.Duration and produce absurd bucket lists.
const maxStatsHours = 24 * 400

// clampedQueryInt parses a window query value. Values above max, negative
// values and values overflowing int (ErrRange) all clamp to max; a value that
// is not a number at all returns ok=false (the caller's default applies).
func clampedQueryInt(raw string, max int) (int, bool) {
	n, err := strconv.Atoi(raw)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return max, true
		}
		return 0, false
	}
	if n < 0 || n > max {
		return max, true
	}
	return n, true
}

// statsSince is the window start for a stats query: `?minutes=N` (N > 0)
// when given, else `?hours=N` (default 24h). Zero time = all history.
func statsSince(q url.Values, now time.Time) time.Time {
	if v := q.Get("minutes"); v != "" {
		if parsed, ok := clampedQueryInt(v, maxStatsHours*60); ok && parsed > 0 {
			return now.Add(-time.Duration(parsed) * time.Minute)
		}
	}
	hours := 24
	if v := q.Get("hours"); v != "" {
		if parsed, ok := clampedQueryInt(v, maxStatsHours); ok {
			hours = parsed
		}
	}
	if hours == 0 {
		return time.Time{}
	}
	return now.Add(-time.Duration(hours) * time.Hour)
}

// handleStats implements GET /api/stats — aggregated content-free usage
// derived from the request log. `?minutes=N` (when > 0) or `?hours=N`
// filters the window (default 24h; 0 = all history).
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	since := statsSince(r.URL.Query(), time.Now())
	recs := s.history(since)
	stats := store.BuildStatsQuery(recs, store.StatsQuery{Since: since, UserID: r.URL.Query().Get("userId"), Cost: s.statsCost()})
	s.nameSessions(stats)
	// Overlay each user's monthly budget from the users registry (BuildStats
	// only sees request records).
	if s.opts.Users != nil {
		for id, us := range stats.PerUser {
			if u, ok := s.opts.Users.Get(id); ok {
				us.MonthlyBudget = u.MonthlyBudget
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"stats": stats, "errorsClearedAt": clearMark(s.opts.Store.ErrorsClearedAt())})
}

// handleStatsTimeseries implements GET /api/stats/timeseries — per-user token
// usage over time, filterable by user and model.
//
//	?userId=u1&model=deepseek-v4-flash&hours=24&bucket=5m
//
// hours=0 means all history; bucket accepts Go durations (e.g. "5m", "1h",
// default 1h).
func (s *Server) handleStatsTimeseries(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	userID := q.Get("userId")
	model := q.Get("model")
	hours := 24
	if v := q.Get("hours"); v != "" {
		if parsed, ok := clampedQueryInt(v, maxStatsHours); ok {
			hours = parsed
		}
	}
	var since time.Time
	if hours > 0 {
		since = time.Now().Add(-time.Duration(hours) * time.Hour)
	}
	bucket := time.Hour
	if v := q.Get("bucket"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Second {
			http.Error(w, "bucket must be a duration of at least 1s", http.StatusBadRequest)
			return
		}
		bucket = d
	}
	recs := s.history(since)
	ts := store.BuildUserTimeSeries(recs, since, userID, model, bucket)
	writeJSON(w, http.StatusOK, map[string]any{"timeseries": ts})
}

// handleExportStats implements GET /api/export/stats.json: the full content-free
// stats snapshot as JSON (the same computation as GET /api/stats, all history).
func (s *Server) handleExportStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	recs := s.history(time.Time{})
	stats := store.BuildStats(recs, time.Time{})
	if s.opts.Users != nil {
		for id, us := range stats.PerUser {
			if u, ok := s.opts.Users.Get(id); ok {
				us.MonthlyBudget = u.MonthlyBudget
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"stats": stats, "errorsClearedAt": clearMark(s.opts.Store.ErrorsClearedAt())})
}

// --- helpers ---
