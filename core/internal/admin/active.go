package admin

import (
	"net/http"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/proxy"
)

// handleActiveRequests implements GET /api/requests/active: every request
// that is still open (paused for peak, waiting for quota, uploading, waiting
// for first token or streaming), for the Now panel and phone clients.
func (s *Server) handleActiveRequests(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	list := []proxy.ActiveRequest{}
	if s.opts.Proxy != nil {
		list = s.opts.Proxy.ActiveRequests()
	}
	writeJSON(w, http.StatusOK, map[string]any{"requests": list, "now": time.Now().UTC()})
}

// handleActiveRequestItem implements POST /api/requests/active/{id}/resume
// and /cancel. Both changes need a web login or operator token.
func (s *Server) handleActiveRequestItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/requests/active/")
	id, action, _ := strings.Cut(rest, "/")
	if id == "" || action == "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.opts.Proxy == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no open request"})
		return
	}
	act, ok := s.opts.Proxy.ActiveRequest(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no such open request"})
		return
	}
	switch action {
	case "resume":
		if !act.CanResume || act.SessionID == "" || s.opts.Sessions == nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "this request is not paused for peak hours"})
			return
		}
		view := s.opts.Sessions.Get(act.SessionID)
		sched, _ := s.sessionSchedule(act.SessionID, view.ParentID)
		active, end := sched.Active(time.Now())
		if !active {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "this session is not in its pause hours now; nothing to resume"})
			return
		}
		s.opts.Sessions.ResumeUntil(act.SessionID, end)
		_ = s.opts.Sessions.Flush()
		s.publish(proxy.EventConfigChanged, "", "session "+act.SessionID+" resumed for this peak window")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "resumedUntil": end})
	case "cancel":
		if !act.CanCancel || !s.opts.Proxy.CancelActive(id) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "this request cannot be cancelled"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		http.NotFound(w, r)
	}
}
