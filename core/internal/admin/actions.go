package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
)

// handleRecheck implements POST /api/actions/recheck (force poll all now).
func (s *Server) handleRecheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.opts.Poller != nil {
		s.opts.Poller.TriggerAll()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "scheduled": true})
}

// providerRefresh is one provider's outcome in the refresh-models response.
type providerRefresh struct {
	Models int    `json:"models"`
	Stale  bool   `json:"stale"`
	Error  string `json:"error"`
}

// handleRefreshModels implements POST /api/actions/refresh-models: it forces
// the model catalog of every configured provider (OpenCode Go, Open-Design and
// Command Code) to re-fetch now. The top-level count/models/modelProtocols
// fields keep describing the OpenCode catalog; each provider also reports its
// own result under "opencode", "open-design" and "commandcode". A failed
// OpenCode refresh is 502; a failure of another provider is reported on its
// own entry and does not change the status. A "models.refreshed" event is
// published so SSE clients resync.
func (s *Server) handleRefreshModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()

	// OpenCode Go.
	var ids []string
	protocols := map[string]string{}
	cat, err := s.opts.Client.RefreshCatalog(ctx)
	oc := providerRefresh{}
	if err != nil {
		oc.Error = err.Error()
	}
	if cat != nil {
		for _, m := range cat.Models {
			ids = append(ids, m.ID)
			protocols[m.ID] = string(config.ProtocolOf(config.ProviderOpenCode, m.ID))
		}
		oc.Stale = cat.Stale
	}
	oc.Models = len(ids)

	// Open-Design (the hourly cache is bypassed).
	odViews, odErr := s.openDesignModelsFetch(true)
	od := providerRefresh{Models: len(odViews)}
	if odErr != nil {
		od.Error = odErr.Error()
	}

	// Command Code (probe every catalog slug with the first enabled key).
	cc := providerRefresh{}
	if n, ccErr := s.commandModelsRefresh(ctx); ccErr != nil {
		cc.Error = ccErr.Error()
	} else {
		cc.Models = n
	}

	status := http.StatusOK
	if oc.Error != "" {
		status = http.StatusBadGateway
	}
	s.publish(proxy.EventModelsRefreshed, "", fmt.Sprintf("catalog refreshed: opencode=%d open-design=%d commandcode=%d", oc.Models, od.Models, cc.Models))
	body := map[string]any{
		"ok":             oc.Error == "",
		"count":          len(ids),
		"models":         ids,
		"modelProtocols": protocols,
		"opencode":       oc,
		"open-design":    od,
		"commandcode":    cc,
	}
	if oc.Error != "" {
		body["error"] = oc.Error
	}
	writeJSON(w, status, body)
}

// commandModelsRefresh force-probes the Command Code catalog with the first
// enabled Command Code account's key and returns how many models probed.
func (s *Server) commandModelsRefresh(ctx context.Context) (int, error) {
	if s.opts.Command == nil || s.opts.Live == nil {
		return 0, errors.New("commandcode provider not configured")
	}
	key := enabledKey(s.opts.Live.Get().Accounts, config.ProviderCommandCode)
	if key == "" {
		return 0, errors.New("no enabled commandcode account")
	}
	models, err := s.opts.Command.ModelsForce(ctx, key)
	if err != nil {
		return 0, err
	}
	return len(models), nil
}

// handleRefreshCatalog implements POST /api/actions/refresh-catalog: it forces
// the docs page (opencode.ai/docs/go) to be re-fetched immediately and returns
// the refreshed catalog with tiers. On fetch failure the previous catalog is
// kept and a 502 is returned (the /api/state endpoint always keeps serving the
// cached/flat fallback).
func (s *Server) handleRefreshCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	docs, err := s.opts.Client.ForceGoDocs(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.publish(proxy.EventModelsRefreshed, "", fmt.Sprintf("docs catalog refreshed: %d models", len(docs.Models)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(docs.Models)})
}

// handlePause / handleResume implement the routing kill-switch.
func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	s.pause(w, r, true)
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	s.pause(w, r, false)
}

func (s *Server) pause(w http.ResponseWriter, r *http.Request, paused bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.opts.Router.SetPaused(paused)
	s.persistState()
	msg := "routing paused"
	if !paused {
		msg = "routing resumed"
	}
	s.publish(proxy.EventRouteChanged, "", msg)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "paused": paused})
}

// handleAgingPurge implements POST /api/actions/aging/purge — report-first
// purge of retained tool-result originals (TOOL_RESULT_AGING_REQUIREMENTS.md
// §3.8). Without ?yes=1 it only counts; with it, matching .result files are
// deleted. 400 when retention is disabled (no aging State wired).
func (s *Server) handleAgingPurge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.opts.Aging == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "retention is disabled (set toolResultAging.retentionTTLDays > 0)",
		})
		return
	}
	dryRun := r.URL.Query().Get("yes") != "1"
	purged, bytes, err := s.opts.Aging.Purge(dryRun)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "dryRun": dryRun, "purged": purged, "bytes": bytes,
	})
}

// --- backup / export / import ---

// handleEncryptConfig implements POST /api/actions/encrypt-config: encrypts
// config.json with a generated password (stored in config-password for
// goproxy.sh) and keeps a plaintext backup. Needs a recent admin password.
func (s *Server) handleEncryptConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireRecentPassword(w, r, "") {
		return
	}
	if s.opts.EncryptConfig == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "config encryption is not available in this build"})
		return
	}
	if s.opts.ConfigEncrypted != nil && s.opts.ConfigEncrypted() {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "already": true})
		return
	}
	path, err := s.opts.EncryptConfig()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "passwordFile": path})
}
