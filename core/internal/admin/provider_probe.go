package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
)

// handleProviderProbe (SPIKE) implements GET /api/accounts/{id}/provider-probe
// ?hours=N: Open-Design's raw usage data for the last N hours (default 2)
// next to GoProxy's own records for that account. The result is also saved
// to <data dir>/provider-probe-<id>.json for offline analysis. No keys are
// included.
func (s *Server) handleProviderProbe(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	acct, ok := s.opts.Registry.Get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown account"})
		return
	}
	if acct.Provider != config.ProviderOpenDesign || s.opts.ODControl == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "provider check is only available for Open-Design accounts"})
		return
	}
	hours := 2
	if v, err := strconv.Atoi(r.URL.Query().Get("hours")); err == nil && v > 0 && v <= 24*8 {
		hours = v
	}
	out, err := s.providerProbe(r, acct, id, hours)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ProbeProvidersOnce (SPIKE) runs the provider probe for every Open-Design
// account (last 24 hours) and saves each result to the data dir, so the
// usage API's shapes can be checked without anyone clicking.
func (s *Server) ProbeProvidersOnce(ctx context.Context) {
	if s.opts.ODControl == nil {
		return
	}
	for _, a := range s.opts.Registry.List() {
		if a.Provider != config.ProviderOpenDesign {
			continue
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
		if _, err := s.providerProbe(req, a, a.ID, 24); err != nil {
			s.log.Printf("admin: provider probe %s: %v", a.ID, err)
		} else {
			s.log.Printf("admin: provider probe %s saved", a.ID)
		}
	}
}

// providerProbe fetches the provider data and GoProxy's records for the
// last hours and saves them to <data dir>/provider-probe-<id>.json.
func (s *Server) providerProbe(r *http.Request, acct accounts.Account, id string, hours int) (map[string]any, error) {
	to := time.Now()
	from := to.Add(-time.Duration(hours) * time.Hour)
	provider, err := s.opts.ODControl.ProbeUsage(r.Context(), acct.ControlKey, from, to)
	if err != nil {
		return nil, err
	}
	type ours struct {
		Time         time.Time `json:"time"`
		Model        string    `json:"model"`
		Status       int       `json:"status"`
		Input        int       `json:"input"`
		Cached       int       `json:"cached"`
		CacheWrite   int       `json:"cacheWrite"`
		Output       int       `json:"output"`
		Estimated    float64   `json:"estimatedCost"`
		LatencyMS    int64     `json:"latencyMs"`
		FirstTokenMS int64     `json:"firstTokenMs,omitempty"`
		SessionID    string    `json:"sessionId,omitempty"`
		Error        string    `json:"error,omitempty"`
	}
	var mine []ours
	for _, rec := range s.recentRequests(0) {
		if rec.AccountID != id || rec.Time.Before(from) {
			continue
		}
		mine = append(mine, ours{rec.Time, rec.Model, rec.Status, rec.Tokens.Input, rec.Tokens.Cached, rec.Tokens.CacheWrite,
			rec.Tokens.Output, rec.EstimatedCost, rec.LatencyMS, rec.FirstTokenMS, rec.SessionID, rec.Error})
	}
	out := map[string]any{"account": acct.Name, "hours": hours, "provider": provider, "goproxy": mine}
	if s.opts.DataDir != "" {
		if b, err := json.MarshalIndent(out, "", "  "); err == nil {
			_ = os.WriteFile(filepath.Join(s.opts.DataDir, "provider-probe-"+id+".json"), b, 0o600)
		}
	}
	return out, nil
}
