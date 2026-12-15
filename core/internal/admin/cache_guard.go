package admin

import (
	"net/http"
	"strings"

	"github.com/goproxy/goproxy-core/internal/cachewatch"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
)

// cacheGuardState is the /api/state slice the dashboard banner reads.
func (s *Server) cacheGuardState(cfg *config.Config) map[string]any {
	enabled := s.opts.CacheWatch != nil && (cfg == nil || cfg.Settings.CacheGuardOn())
	blocked := []cachewatch.SessionView{}
	if s.opts.CacheWatch != nil {
		for _, v := range s.opts.CacheWatch.Sessions() {
			if v.Blocked {
				blocked = append(blocked, v)
			}
		}
	}
	return map[string]any{"enabled": enabled, "blocked": blocked}
}

// handleCacheGuard implements GET /api/cache-guard: whether the guard is on,
// its thresholds, and every tracked session (blocked first).
func (s *Server) handleCacheGuard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cfg := s.opts.Live.Get()
	out := map[string]any{"enabled": false, "sessions": []cachewatch.SessionView{}}
	if s.opts.CacheWatch != nil {
		c := s.opts.CacheWatch.Config()
		out["enabled"] = cfg == nil || cfg.Settings.CacheGuardOn()
		out["config"] = map[string]any{
			"threshold": c.Threshold, "window": c.Window,
			"minInputTokens": c.MinInputTokens, "missRatio": c.MissRatio,
		}
		out["sessions"] = s.opts.CacheWatch.Sessions()
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCacheGuardItem implements POST /api/cache-guard/sessions/{id}/unblock.
func (s *Server) handleCacheGuardItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/cache-guard/sessions/")
	id, action, ok := strings.Cut(rest, "/")
	if !ok || id == "" || action != "unblock" || rest == r.URL.Path {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.opts.CacheWatch == nil || !s.opts.CacheWatch.Unblock(id) {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "unknown session"})
		return
	}
	s.log.Printf("admin: cache guard: session %s unblocked", id)
	s.publish(proxy.EventConfigChanged, "", "cache guard: session "+id+" unblocked")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
