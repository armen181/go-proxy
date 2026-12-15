package admin

import (
	"net/http"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/peak"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/sessions"
)

// waitingRecency: a paused attempt this recent means opencode is still
// retrying (it retries at least every 15 minutes, plus the ~5 minute hold).
const waitingRecency = 25 * time.Minute

// sessionView is a session as the Sessions page shows it.
type sessionView struct {
	sessions.View
	CacheHitPct *float64 `json:"cacheHitPct,omitempty"`
	Waiting     bool     `json:"waiting"`
	Blocked     bool     `json:"blocked"`
}

type peakView struct {
	Active    bool              `json:"active"`
	WindowEnd time.Time         `json:"windowEnd,omitempty"`
	NextStart time.Time         `json:"nextStart,omitempty"`
	NextEnd   time.Time         `json:"nextEnd,omitempty"`
	Windows   []peak.WindowSpec `json:"windows"`
	Models    []string          `json:"models"`
}

func (s *Server) peakNow(now time.Time) (peakView, peak.Schedule, bool) {
	if s.opts.PeakSchedule == nil {
		return peakView{Windows: []peak.WindowSpec{}, Models: []string{}}, peak.Schedule{}, false
	}
	sched := s.opts.PeakSchedule()
	v := peakView{Windows: sched.Specs, Models: sched.Models}
	if v.Windows == nil {
		v.Windows = []peak.WindowSpec{}
	}
	v.Active, v.WindowEnd = sched.Active(now)
	v.NextStart, v.NextEnd = sched.Next(now)
	return v, sched, true
}

func (s *Server) sessionViews(now time.Time) ([]sessionView, peakView) {
	pv, _, _ := s.peakNow(now)
	out := []sessionView{}
	if s.opts.Sessions == nil {
		return out, pv
	}
	for _, v := range s.opts.Sessions.List(now) {
		sv := sessionView{View: v}
		if v.InputTokens > 0 {
			pct := float64(int(1000*float64(v.CachedTokens)/float64(v.InputTokens))) / 10
			sv.CacheHitPct = &pct
		}
		sv.Waiting = pv.Active && s.opts.Sessions.PausePeak(v.ID, v.ParentID) &&
			!s.opts.Sessions.Resumed(v.ID, v.ParentID, now) && now.Sub(v.LastPaused) < waitingRecency
		if s.opts.CacheWatch != nil {
			_, sv.Blocked = s.opts.CacheWatch.Blocked(v.ID)
		}
		out = append(out, sv)
	}
	return out, pv
}

// sessionsSummary is the /api/state slice for the dashboard card.
func (s *Server) sessionsSummary() map[string]any {
	now := time.Now()
	views, pv := s.sessionViews(now)
	active, waiting, paused, blocked := 0, 0, 0, 0
	for _, v := range views {
		if v.ParentID != "" {
			continue // subagents are counted with their parent
		}
		active++
		if v.Waiting {
			waiting++
		}
		if v.PausePeak {
			paused++
		}
		if v.Blocked {
			blocked++
		}
	}
	return map[string]any{
		"enabled": s.opts.Sessions != nil, "active": active, "waiting": waiting,
		"pausedSwitch": paused, "blocked": blocked, "peak": pv,
	}
}

// handleSessions implements GET /api/sessions.
func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	views, pv := s.sessionViews(time.Now())
	writeJSON(w, http.StatusOK, map[string]any{"enabled": s.opts.Sessions != nil, "sessions": views, "peak": pv})
}

// handleSessionItem implements PUT /api/sessions/{id} {"pausePeak":bool} and
// POST /api/sessions/{id}/resume.
func (s *Server) handleSessionItem(w http.ResponseWriter, r *http.Request) {
	if s.opts.Sessions == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "session tracking is off"})
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/sessions/")
	id, action, _ := strings.Cut(rest, "/")
	if id == "" || !s.opts.Sessions.Known(id) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown session"})
		return
	}
	switch {
	case action == "" && r.Method == http.MethodPut:
		var body struct {
			PausePeak *bool `json:"pausePeak"`
		}
		if err := decodeJSON(r, &body); err != nil || body.PausePeak == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": `body must be {"pausePeak": true|false}`})
			return
		}
		s.opts.Sessions.SetPausePeak(id, *body.PausePeak)
		_ = s.opts.Sessions.Flush()
		s.publish(proxy.EventConfigChanged, "", "session "+id+" peak pause updated")
		writeJSON(w, http.StatusOK, s.opts.Sessions.Get(id))
	case action == "resume" && r.Method == http.MethodPost:
		pv, _, _ := s.peakNow(time.Now())
		if !pv.Active {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "it is not peak hours now; nothing to resume"})
			return
		}
		s.opts.Sessions.ResumeUntil(id, pv.WindowEnd)
		_ = s.opts.Sessions.Flush()
		s.publish(proxy.EventConfigChanged, "", "session "+id+" resumed for this peak window")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "resumedUntil": pv.WindowEnd})
	case action == "" || action == "resume":
		w.Header().Set("Allow", map[string]string{"": "PUT", "resume": "POST"}[action])
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	default:
		http.NotFound(w, r)
	}
}
