package admin

import (
	"net/http"
	"strconv"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

// nameSessions sets each session's display name from the sessions registry
// (kept 14 days), falling back to a short id; requests without a session are
// "Other traffic".
func (s *Server) nameSessions(stats *store.Stats) {
	for id, ss := range stats.PerSession {
		switch {
		case id == "":
			ss.Name = "Other traffic"
		case s.opts.Sessions != nil && s.opts.Sessions.Get(id).ID != "":
			ss.Name = s.opts.Sessions.Get(id).Name
		default:
			short := id
			if len(short) > 6 {
				short = short[len(short)-6:]
			}
			ss.Name = "Session \u2026" + short
		}
	}
}

// handleStatsSeries implements GET /api/stats/series — the zero-filled
// activity series behind the Statistics chart.
//
//	?hours=24&userId=u1&sessionId=ses_… (sessionId "-" = no session)
//
// hours=0 means all retained history; the bucket size follows the window.
func (s *Server) handleStatsSeries(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	hours := 24
	if v := q.Get("hours"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed >= 0 {
			hours = parsed
		}
	}
	now := time.Now()
	sq := store.SeriesQuery{Until: now, Bucket: store.BucketFor(hours), UserID: q.Get("userId"), SessionID: q.Get("sessionId")}
	if hours > 0 {
		sq.Since = now.Add(-time.Duration(hours) * time.Hour)
	}
	writeJSON(w, http.StatusOK, map[string]any{"series": store.BuildSeries(s.recentRequests(0), sq)})
}
