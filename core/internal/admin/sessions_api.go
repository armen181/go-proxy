package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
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
	// PauseHours is the schedule that pauses this session: its own hours
	// (custom) or the global peak schedule, with its status now.
	PauseHours pauseHoursView `json:"pauseHours"`
}

type pauseHoursView struct {
	Custom    bool              `json:"custom"`
	Windows   []peak.WindowSpec `json:"windows"`
	Active    bool              `json:"active"`
	WindowEnd time.Time         `json:"windowEnd,omitempty"`
	NextStart time.Time         `json:"nextStart,omitempty"`
	NextEnd   time.Time         `json:"nextEnd,omitempty"`
}

// sessionSchedule returns the schedule pausing a session: its own hours
// (or its parent's), else the global one.
func (s *Server) sessionSchedule(id, parentID string) (peak.Schedule, bool) {
	if w := s.opts.Sessions.PauseWindows(id, parentID); len(w) > 0 {
		if sched, err := peak.Parse(w, nil); err == nil {
			return sched, true
		}
	}
	if s.opts.PeakSchedule == nil {
		return peak.Schedule{}, false
	}
	return s.opts.PeakSchedule(), false
}

func hoursView(sched peak.Schedule, custom bool, now time.Time) pauseHoursView {
	v := pauseHoursView{Custom: custom, Windows: sched.Specs}
	if v.Windows == nil {
		v.Windows = []peak.WindowSpec{}
	}
	v.Active, v.WindowEnd = sched.Active(now)
	v.NextStart, v.NextEnd = sched.Next(now)
	return v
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
		sched, custom := s.sessionSchedule(v.ID, v.ParentID)
		sv.PauseHours = hoursView(sched, custom, now)
		sv.Waiting = sv.PauseHours.Active && s.opts.Sessions.PausePeak(v.ID, v.ParentID) &&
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
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled": s.opts.Sessions != nil, "sessions": views, "peak": pv,
		"defaults": map[string]any{"pauseNewSessions": s.sessionDefaultPause()},
	})
}

// sessionDefaultPause reports whether new root sessions start paused.
func (s *Server) sessionDefaultPause() bool {
	if s.opts.Live == nil {
		return false
	}
	cfg := s.opts.Live.Get()
	return cfg.Settings.PeakHours != nil && cfg.Settings.PeakHours.PauseNewSessions
}

// handleSessionDefaults implements GET and PUT /api/sessions/defaults
// {"pauseNewSessions":bool}: the switch new root sessions start with.
func (s *Server) handleSessionDefaults(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"pauseNewSessions": s.sessionDefaultPause()})
	case http.MethodPut:
		var body map[string]json.RawMessage
		var on bool
		if err := decodeJSON(r, &body); err != nil || body["pauseNewSessions"] == nil ||
			json.Unmarshal(body["pauseNewSessions"], &on) != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": `body must be {"pauseNewSessions": true|false}`})
			return
		}
		if s.opts.Live == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "config is not available"})
			return
		}
		if _, err := s.opts.Live.Update(func(c *config.Config) error {
			if c.Settings.PeakHours == nil {
				c.Settings.PeakHours = &config.PeakHoursSettings{}
			}
			c.Settings.PeakHours.PauseNewSessions = on
			return nil
		}); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		s.publish(proxy.EventConfigChanged, "", "new session default pause updated")
		writeJSON(w, http.StatusOK, map[string]any{"pauseNewSessions": on})
	default:
		w.Header().Set("Allow", "GET, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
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
	case action == "timeline" && r.Method == http.MethodGet:
		s.writeSessionTimeline(w, id)
	case action == "" && r.Method == http.MethodPut:
		var body map[string]json.RawMessage
		if err := decodeJSON(r, &body); err != nil || (body["pausePeak"] == nil && body["pauseWindows"] == nil) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": `body must set "pausePeak" (true|false) and/or "pauseWindows" ([…] or null)`})
			return
		}
		if raw, ok := body["pauseWindows"]; ok {
			var windows []peak.WindowSpec
			if string(raw) != "null" {
				if err := json.Unmarshal(raw, &windows); err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": "pauseWindows: " + err.Error()})
					return
				}
				if _, err := peak.Parse(windows, nil); err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
					return
				}
			}
			s.opts.Sessions.SetPauseWindows(id, windows)
		}
		if raw, ok := body["pausePeak"]; ok {
			var on bool
			if err := json.Unmarshal(raw, &on); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "pausePeak must be true or false"})
				return
			}
			s.opts.Sessions.SetPausePeak(id, on)
		}
		_ = s.opts.Sessions.Flush()
		s.publish(proxy.EventConfigChanged, "", "session "+id+" peak pause updated")
		writeJSON(w, http.StatusOK, s.opts.Sessions.Get(id))
	case action == "resume" && r.Method == http.MethodPost:
		view := s.opts.Sessions.Get(id)
		sched, _ := s.sessionSchedule(id, view.ParentID)
		active, end := sched.Active(time.Now())
		if !active {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "this session is not in its pause hours now; nothing to resume"})
			return
		}
		s.opts.Sessions.ResumeUntil(id, end)
		pv := peakView{WindowEnd: end}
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

// SessionTimelinePoint is one request in a session's timeline.
type SessionTimelinePoint struct {
	Time             time.Time `json:"time"`
	Model            string    `json:"model"`
	AccountID        string    `json:"accountId,omitempty"`
	UserID           string    `json:"userId,omitempty"`
	Status           int       `json:"status"`
	InputTokens      int       `json:"inputTokens"`
	CachedTokens     int       `json:"cachedTokens"`
	OutputTokens     int       `json:"outputTokens"`
	ContextTokens    int       `json:"contextTokens"` // reported input+output for this step (context growth)
	CachePercent     float64   `json:"cachePercent"`
	FirstTokenMs     int64     `json:"firstTokenMs,omitempty"` // without PausedMs
	LatencyMs        int64     `json:"latencyMs,omitempty"`
	PausedMs         int64     `json:"pausedMs,omitempty"`
	GuardCut         bool      `json:"guardCut,omitempty"`
	GuardDroppedMsgs int       `json:"guardDroppedMsgs,omitempty"`
	GuardEstBefore   int       `json:"guardEstBefore,omitempty"`
	GuardEstAfter    int       `json:"guardEstAfter,omitempty"`
	SessionID        string    `json:"sessionId,omitempty"`
}

// Compaction shortens the first token by about 13 s per 100k input tokens
// (measured). defaultCompactAt is the context size the timeline compares with
// when compactAtTokens is not set.
const (
	compactMsPer100Tokens = 13
	defaultCompactAt      = 200000
)

// writeSessionTimeline writes a session's requests in order: context (input and
// output per step), cache %, first-token times without the time on hold, pauses
// and context-guard cuts. The totals are the session's own; its subagents, which
// have their own context, are only listed.
func (s *Server) writeSessionTimeline(w http.ResponseWriter, id string) {
	if s.opts.Sessions == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "session tracking is off"})
		return
	}
	recs, cfg := s.recentRequests(0), s.opts.Live.Get()
	pts := make([]SessionTimelinePoint, 0)
	totalIn, contextEnd, compactAt := 0, 0, defaultCompactAt
	var totalPaused, totalFirst, firstCount, savingMs int64
	// Walk newest-first log into chronological order.
	for i := len(recs) - 1; i >= 0; i-- {
		rec := recs[i]
		if rec.SessionID != id && rec.ParentSessionID != id {
			continue
		}
		pt := SessionTimelinePoint{
			Time: rec.Time, Model: rec.Model, AccountID: rec.AccountID, UserID: rec.UserID,
			Status: rec.Status, InputTokens: rec.Tokens.Input, CachedTokens: rec.Tokens.Cached,
			OutputTokens: rec.Tokens.Output, ContextTokens: rec.Tokens.Input + rec.Tokens.Output,
			FirstTokenMs: max(rec.FirstTokenMS-rec.PausedMS, 0), LatencyMs: rec.LatencyMS, PausedMs: rec.PausedMS,
			SessionID: rec.SessionID,
		}
		if pt.InputTokens > 0 {
			pt.CachePercent = float64(pt.CachedTokens) / float64(pt.InputTokens) * 100
		}
		if rec.ContextGuard != nil {
			pt.GuardCut = rec.ContextGuard.DroppedMsgs > 0 || rec.ContextGuard.Overflow || rec.ContextGuard.Retried
			pt.GuardDroppedMsgs = rec.ContextGuard.DroppedMsgs
			pt.GuardEstBefore = rec.ContextGuard.EstBefore
			pt.GuardEstAfter = rec.ContextGuard.EstAfter
		}
		pts = append(pts, pt)
		if rec.SessionID != id {
			continue
		}
		totalIn += pt.InputTokens
		totalPaused += pt.PausedMs
		if pt.ContextTokens > 0 {
			contextEnd = pt.ContextTokens
		}
		if pt.FirstTokenMs > 0 {
			totalFirst += pt.FirstTokenMs
			firstCount++
		}
		compactAt = compactAtFor(cfg, rec.UserID, rec.Model)
		over := int64(max(pt.InputTokens-compactAt, 0))
		savingMs += min(over*compactMsPer100Tokens/100, pt.FirstTokenMs)
	}
	avgFirst := int64(0)
	if firstCount > 0 {
		avgFirst = totalFirst / firstCount
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"session": s.opts.Sessions.Get(id), "timeline": pts,
		"contextEnd": contextEnd, "totalInputTokens": totalIn,
		"totalPausedMs": totalPaused, "avgFirstTokenMs": avgFirst,
		"estimatedCompactionSavingMs": savingMs, "compactAtTokens": compactAt,
	})
}

// compactAtFor is the context size at which a client that signs in as userID
// compacts this model (the PC's, the model's or the general setting).
func compactAtFor(cfg *config.Config, userID, model string) int {
	var pc *config.Machine
	for i, m := range cfg.Machines {
		if userID != "" && (m.ConsoleUserID == userID || m.DSHUserID == userID) {
			pc = &cfg.Machines[i]
		}
	}
	if at := config.CompactAtTokensFor(cfg.Settings, pc, model); at > 0 {
		return at
	}
	return defaultCompactAt
}
