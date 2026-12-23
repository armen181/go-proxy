package admin

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/goproxy/goproxy-core/internal/proxy"
)

// clearMark formats the "Clear errors" mark for the API ("" when none).
func clearMark(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// handleClearErrors implements POST /api/actions/clear-errors. Failures from
// before the mark stop counting: in the totals, the failed list, the series
// and the health line. Nothing is deleted. Body (optional):
// {"until": "<RFC3339>"} sets the mark to that time and {"until": ""} removes
// it (the web UI's Undo sends the returned "previous" back); without a body
// the mark is now.
func (s *Server) handleClearErrors(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.opts.Store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "no request store"})
		return
	}
	now := time.Now().UTC()
	mark := now
	var body struct {
		Until *string `json:"until"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "body must be JSON: {\"until\": \"<RFC3339 time or empty>\"}"})
		return
	}
	if body.Until != nil {
		if *body.Until == "" {
			mark = time.Time{}
		} else {
			t, err := time.Parse(time.RFC3339Nano, *body.Until)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "until must be an RFC3339 time or empty"})
				return
			}
			if t.After(now.Add(time.Minute)) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "until must not be in the future"})
				return
			}
			mark = t.UTC()
		}
	}
	prev := s.opts.Store.ErrorsClearedAt()
	s.opts.Store.SetErrorsClearedAt(mark)
	s.persistState()
	msg := "errors cleared"
	if mark.IsZero() {
		msg = "cleared errors restored"
	}
	s.publish(proxy.EventConfigChanged, "", msg)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "errorsClearedAt": clearMark(mark), "previous": clearMark(prev)})
}
