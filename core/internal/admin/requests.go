package admin

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

func (s *Server) recentRequests(n int) []store.RequestRecord {
	if s.opts.Store == nil {
		return nil
	}
	recs, err := s.opts.Store.Recent(n)
	if err != nil {
		s.log.Printf("admin: read request log: %v", err)
		return nil
	}
	s.opts.Store.MarkCleared(recs)
	return recs
}

// history is the request list plus hourly summary rows (store.HistorySince),
// the source for totals, series and provider windows. Single-request views
// keep using recentRequests. since zero means all history.
func (s *Server) history(since time.Time) []store.RequestRecord {
	if s.opts.Store == nil {
		return nil
	}
	return s.opts.Store.HistorySince(since)
}

// handleRequests implements GET /api/requests?n=…
func (s *Server) handleRequests(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	n := 50
	if v := q.Get("n"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			n = parsed
		}
	}
	filtered := q.Get("failed") == "1" || q.Get("model") != "" || q.Get("account") != "" ||
		q.Get("session") != "" || q.Get("user") != "" || q.Get("before") != ""
	var before time.Time
	if v := q.Get("before"); v != "" {
		if parsed, err := time.Parse(time.RFC3339, v); err == nil {
			before = parsed
		} else if parsed, err := time.Parse(time.RFC3339Nano, v); err == nil {
			before = parsed
		} else if sec, err := strconv.ParseInt(v, 10, 64); err == nil {
			before = time.Unix(sec, 0)
		}
	}
	var recs []store.RequestRecord
	if filtered {
		recs = s.recentRequests(0)
	} else {
		recs = s.recentRequests(n)
	}
	if filtered {
		model, acct, session, user := q.Get("model"), q.Get("account"), q.Get("session"), q.Get("user")
		failedOnly := q.Get("failed") == "1"
		out := make([]store.RequestRecord, 0, len(recs))
		for _, rec := range recs {
			if failedOnly && !rec.Failed() {
				continue
			}
			if model != "" && rec.Model != model && !strings.Contains(rec.Model, model) &&
				strings.TrimPrefix(rec.Model, "opencode-go/") != model {
				continue
			}
			if acct != "" && rec.AccountID != acct {
				continue
			}
			if session != "" && rec.SessionID != session {
				continue
			}
			if user != "" && rec.UserID != user {
				continue
			}
			if !before.IsZero() && !rec.Time.Before(before) {
				continue
			}
			out = append(out, rec)
			if len(out) >= n {
				break
			}
		}
		recs = out
	}
	if recs == nil {
		// An empty log is an empty list, never null.
		recs = []store.RequestRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"requests": recs})
}

// handleRequestItem implements the M2 replay endpoints on
// /api/requests/{id}:
//
//	GET  /api/requests/{id}/body    → the captured request JSON
//	POST /api/requests/{id}/replay  → re-forwards the captured body
func (s *Server) handleRequestItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/requests/")
	parts := strings.Split(rest, "/")
	id := parts[0]
	if id == "" {
		http.NotFound(w, r)
		return
	}
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	switch parts[1] {
	case "body":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleRequestBody(w, id)
	case "response":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleRequestResponse(w, id)
	case "replay":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleReplayRequest(w, r, id)
	default:
		http.NotFound(w, r)
	}
}

// handleRequestBody serves the captured request JSON for a record id (M2).
// 404 when the body was never captured (captureBodies off at request time or
// pruned from the ring).
func (s *Server) handleRequestBody(w http.ResponseWriter, id string) {
	if s.opts.Store == nil {
		http.NotFound(w, nil)
		return
	}
	body, ok := s.opts.Store.GetBody(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error": "request body not captured (is captureBodies enabled?)",
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body.RequestJSON)
}

// handleRequestResponse serves the captured response for a request id (Inspect
// view). 404 when response capture was off at request time or the ring
// evicted/truncated it.
func (s *Server) handleRequestResponse(w http.ResponseWriter, id string) {
	if s.opts.Proxy == nil || s.opts.Proxy.Responses == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error": "response not captured (is captureResponses enabled?)",
		})
		return
	}
	resp, ok := s.opts.Proxy.Responses.Get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error": "response not captured (is captureResponses enabled?)",
		})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleReplayRequest replays a captured request (M2): the body is re-forwarded
// through the normal proxy path, producing a NEW RequestRecord with
// ReplayID=<original id> (recorded in requests.log + published on the bus).
// The response mirrors what the replay produced: status, model, latency, id.
func (s *Server) handleReplayRequest(w http.ResponseWriter, r *http.Request, id string) {
	if s.opts.Store == nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "store unavailable"})
		return
	}
	body, ok := s.opts.Store.GetBody(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error": "request body not captured (is captureBodies enabled?)",
		})
		return
	}
	// The proxy server lives in opts.Proxy (wired in goproxyd); fall back to
	// a direct store-level replay when unavailable.
	if s.opts.Proxy == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "proxy not wired"})
		return
	}
	rec, err := s.opts.Proxy.ReplayRequest(body)
	if errors.Is(err, store.ErrBodyRedacted) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        rec.Status >= 200 && rec.Status < 400,
		"id":        rec.ID,
		"replayId":  rec.ReplayID,
		"status":    rec.Status,
		"model":     rec.Model,
		"latencyMs": rec.LatencyMS,
		"accountId": rec.AccountID,
	})
}

// handleExportRequests implements GET /api/export/requests?n=N: downloads the
// request log as JSONL (newest first, matching GET /api/requests). n=0 (the
// default) means all records, capped at 10000.
func (s *Server) handleExportRequests(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	n := 10000
	if v := r.URL.Query().Get("n"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			n = parsed
		}
	}
	recs := s.recentRequests(n)
	if s.opts.Store == nil || s.opts.Store.Log == nil {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Disposition", `attachment; filename="goproxy-requests.jsonl"`)
		_, _ = w.Write([]byte(""))
		return
	}
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	for _, rec := range recs {
		_ = enc.Encode(rec)
	}
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Content-Disposition", `attachment; filename="goproxy-requests.jsonl"`)
	_, _ = w.Write([]byte(sb.String()))
}

// handleExportBodies implements GET /api/export/bodies?n=N: downloads the
// captured request-body log as JSONL (newest first). n=0 (the default) means
// all records, capped at 10000. Bodies are only present when captureBodies
// was enabled at request time.
func (s *Server) handleExportBodies(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	n := 10000
	if v := r.URL.Query().Get("n"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			n = parsed
		}
	}
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Content-Disposition", `attachment; filename="goproxy-bodies.jsonl"`)
	if s.opts.Store == nil || s.opts.Store.Bodies == nil {
		_, _ = w.Write([]byte(""))
		return
	}
	lines, err := s.opts.Store.Bodies.RecentRaw(n)
	if err != nil {
		_, _ = w.Write([]byte(""))
		return
	}
	enc := json.NewEncoder(w)
	for _, ln := range lines {
		_ = enc.Encode(ln)
	}
}
