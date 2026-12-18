package admin

import (
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

// failedGroup is one kind of failure: the same status and (shortened) error.
type failedGroup struct {
	Status int    `json:"status"`
	Error  string `json:"error"`
	Count  int    `json:"count"`
}

// shortError trims an error text to 120 characters for grouping and display.
func shortError(s string) string {
	const max = 120
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

// handleStatsFailed implements GET /api/stats/failed — the failed requests
// (status < 200 or >= 400) of a window, newest first, with the failure kinds
// grouped. Query: minutes=N or hours=N (see statsSince), userId, model,
// limit (default 500, max 5000), cleared=1 to include the failures cleared
// with "Clear errors" (marked "cleared"). Groups and total cover every
// matching failure, not only the listed ones; clearedCount is the number of
// cleared failures in the window.
func (s *Server) handleStatsFailed(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	since := statsSince(q, time.Now())
	limit := 500
	if v, err := strconv.Atoi(q.Get("limit")); err == nil && v > 0 {
		limit = min(v, 5000)
	}
	userID, model := q.Get("userId"), q.Get("model")
	withCleared := q.Get("cleared") == "1"

	names := map[string]string{}
	if s.opts.Registry != nil {
		for _, a := range s.opts.Registry.List() {
			names[a.ID] = a.Name
		}
	}

	type row struct {
		Time      time.Time `json:"time"`
		Model     string    `json:"model"`
		Provider  string    `json:"provider"`
		AccountID string    `json:"accountId"`
		Account   string    `json:"account"`
		Status    int       `json:"status"`
		Error     string    `json:"error"`
		SessionID string    `json:"sessionId,omitempty"`
		LatencyMS int64     `json:"latencyMs"`
		Cleared   bool      `json:"cleared,omitempty"`
	}
	failed := []row{}
	groups := map[failedGroup]int{}
	total, clearedCount := 0, 0
	var matched []*store.RequestRecord
	recs := s.recentRequests(0)
	for i := range recs {
		rec := &recs[i]
		if rec.Status >= 200 && rec.Status < 400 {
			continue
		}
		if (!since.IsZero() && rec.Time.Before(since)) || (userID != "" && rec.UserID != userID) || (model != "" && rec.Model != model) {
			continue
		}
		if rec.ErrorCleared {
			clearedCount++
			if !withCleared {
				continue
			}
		}
		total++
		matched = append(matched, rec)
		groups[failedGroup{Status: rec.Status, Error: shortError(rec.Error)}]++
	}
	// The log is not time-sorted: order the matches newest first.
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].Time.After(matched[j].Time) })
	for _, rec := range matched {
		if len(failed) >= limit {
			break
		}
		name := names[rec.AccountID]
		if name == "" {
			name = rec.AccountID
		}
		failed = append(failed, row{rec.Time, rec.Model, rec.Provider, rec.AccountID, name, rec.Status,
			rec.Error, rec.SessionID, rec.LatencyMS, rec.ErrorCleared})
	}
	list := make([]failedGroup, 0, len(groups))
	for g, n := range groups {
		g.Count = n
		list = append(list, g)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Count != list[j].Count {
			return list[i].Count > list[j].Count
		}
		if list[i].Status != list[j].Status {
			return list[i].Status < list[j].Status
		}
		return list[i].Error < list[j].Error
	})
	if len(list) > 10 {
		list = list[:10]
	}
	writeJSON(w, http.StatusOK, map[string]any{"failed": failed, "groups": list, "total": total,
		"clearedCount": clearedCount, "errorsClearedAt": clearMark(s.opts.Store.ErrorsClearedAt())})
}
