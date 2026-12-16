package admin

import (
	"net/http"
	"strconv"
)

// maxLogLines caps GET /api/logs?n=.
const maxLogLines = 5000

// handleLogs implements GET /api/logs?n=500: the newest lines of the daemon
// log, oldest first. Lines can name accounts and addresses, so the route is
// behind authWeb (a web login or the operator token; not a device token).
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	n := 500
	if q := r.URL.Query().Get("n"); q != "" {
		v, err := strconv.Atoi(q)
		if err != nil || v < 1 || v > maxLogLines {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "n must be between 1 and 5000"})
			return
		}
		n = v
	}
	lines := []string{}
	if s.opts.DaemonLog != nil {
		lines = s.opts.DaemonLog.Lines(n)
	}
	writeJSON(w, http.StatusOK, map[string]any{"lines": lines})
}

// persistState writes the state snapshot at once (see Options.PersistState).
func (s *Server) persistState() {
	if s.opts.PersistState != nil {
		s.opts.PersistState()
	}
}
