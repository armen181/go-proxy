package admin

import (
	"net/http"
	"strconv"

	"github.com/goproxy/goproxy-core/internal/notify"
)

// handleEventsHistory implements GET /api/events/history?limit=50: the last
// notification entries for the web bell (and phone clients). No prompts or
// credentials are included.
func (s *Server) handleEventsHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	n := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			n = parsed
		}
	}
	if n > 50 {
		n = 50
	}
	list := []notify.Entry{}
	if s.opts.Notifications != nil {
		list = s.opts.Notifications.List(n)
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": list})
}
