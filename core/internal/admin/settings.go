package admin

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/goproxy/goproxy-core/internal/cachewatch"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/notify"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/vision"
	"github.com/goproxy/goproxy-core/internal/vpn"
)

// writeSettingsWithRestart writes the settings object plus restartRequired:
// the bind/port keys whose change only takes effect after a restart.
func writeSettingsWithRestart(w http.ResponseWriter, st config.Settings, restart []string) {
	raw, err := json.Marshal(st)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if restart == nil {
		restart = []string{}
	}
	out["restartRequired"] = restart
	writeJSON(w, http.StatusOK, out)
}

// handleSettings implements GET/PUT /api/settings.
func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg := s.opts.Live.Get()
		writeJSON(w, http.StatusOK, redactSecretSettings(cfg.Settings))
	case http.MethodPut:
		// PATCH semantics: only the keys present in the body change (see
		// applySettingsPatch). The body is decoded as raw values so an omitted
		// key can never be mistaken for a zero value.
		var patch map[string]json.RawMessage
		if err := decodeJSON(r, &patch); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		cur := s.opts.Live.Get()
		next, restart, err := applySettingsPatch(cur.Settings, patch)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		// The address opencode sends its key and prompts to is a routing
		// decision for every connected PC: only a web login may change it.
		if next.Opencode.PublicURL != cur.Settings.Opencode.PublicURL && callerOf(r) == callerDevice {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "web login required to change the address opencode uses"})
			return
		}
		if err := checkLanProxyAuth(next, cur.Users, restart); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		// PATCH semantics already keep omitted keys (pollIntervalSec,
		// bodiesRetentionHours, allowedHosts, …); prevSettings is the value
		// before this save, for the capture-off purge below.
		prevSettings := cur.Settings
		cfg, err := s.opts.Live.Update(func(c *config.Config) error {
			c.Settings = next
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if s.opts.Store != nil {
			// Turning capture off must not leave previously captured prompts on
			// disk.
			if prevSettings.CaptureBodies && !cfg.Settings.CaptureBodies {
				if err := s.opts.Store.PurgeBodies(); err != nil {
					s.log.Printf("admin: purge captured bodies: %v", err)
				}
			}
			s.opts.Store.SetBodiesRetention(time.Duration(cfg.Settings.BodiesRetentionHours) * time.Hour)
		}
		if s.opts.Router != nil {
			s.opts.Router.SetCrossProviderFailover(cfg.Settings.CrossProviderFailoverOn())
		}
		if s.opts.Poller != nil {
			s.opts.Poller.SetInterval(time.Duration(cfg.Settings.PollIntervalSec) * time.Second)
		}
		if s.opts.CacheWatch != nil {
			s.opts.CacheWatch.SetConfig(cachewatch.ConfigFrom(cfg.Settings.CacheGuard))
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.opts.Registry.SetThreshold(cfg.Settings.SwitchThreshold)
		s.opts.Router.RebuildFull(s.opts.Registry, cfg.Routing, cfg.Settings.SwitchThreshold, cfg.Groups)
		// Live-update vision bridge without daemon restart: push new
		// Provider/VisionModel fields (ranking recomputes on next
		// ResolvedEngines/MaybeBridge from the provider-affine closure that
		// captures provider via Bridge fields). Rebuild RankedVision via
		// vision layer helper.
		if s.opts.Vision != nil {
			if vb := cfg.Settings.VisionBridge; vb != nil {
				var local *vision.LocalVision
				if vb.Local != nil {
					local = &vision.LocalVision{BaseURL: vb.Local.BaseURL, Model: vb.Local.Model}
				}
				s.opts.Vision.UpdateSettings(vb.Enabled, vb.Engine, vb.Effort, string(vb.Provider), vb.VisionModel, local)
				if s.opts.Registry != nil {
					cap := s.opts.Vision.Capability
					s.opts.Vision.RankedVision = vision.RankedVisionFor(s.opts.Registry, cap, vb.Provider, vb.VisionModel)
				}
			} else {
				s.opts.Vision.UpdateSettings(false, "", "", "", "", nil)
			}
		}
		s.rebuildWebhook(cfg)
		// Global VPN: update docker factory and async reconcile.
		if s.opts.DockerVPN != nil {
			s.opts.DockerVPN.SetGlobalVPN(cfg.Settings.GlobalVPN)
			go func() {
				var refs []vpn.VPNAccountRef
				for _, a := range s.opts.Registry.List() {
					refs = append(refs, vpn.VPNAccountRef{
						ID: a.ID, Name: a.Name, Provider: a.Provider,
						VPN: a.VPN, Enabled: a.Enabled, State: string(a.State),
					})
				}
				_ = s.opts.DockerVPN.SyncAccounts(refs)
			}()
		}
		if s.opts.OnSettingsChanged != nil {
			te := cfg.Settings.TrayEnabled
			s.opts.OnSettingsChanged(te)
		}
		s.publish(proxy.EventConfigChanged, "", "settings updated")
		writeSettingsWithRestart(w, redactSecretSettings(cfg.Settings), restart)
	default:
		w.Header().Set("Allow", "GET, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// rebuildWebhook stops the current webhook notifier and creates a new one
// from the (already normalized) live settings. Config imports swap the whole
// config — the same path keeps the notifier consistent with what was
// persisted.
func (s *Server) rebuildWebhook(cfg *config.Config) {
	// Serialize concurrent rebuilds (settings PUT vs config import) so a
	// Stop/new-notifier swap never races.
	s.webhookMu.Lock()
	defer s.webhookMu.Unlock()
	if s.opts.WebhookNotifier != nil {
		s.opts.WebhookNotifier.Stop()
	}
	s.opts.WebhookNotifier = notify.New(
		s.opts.Bus,
		cfg.Settings.WebhookURL,
		cfg.Settings.WebhookSecret,
		cfg.Settings.WebhookEventsResolved(),
		s.log,
	)
}

// redactSecretSettings returns a copy of the settings with shared secrets
// blanked — the admin API never returns proxyToken/webhookSecret in
// plaintext. PUTs with an empty value keep the stored secret.
func redactSecretSettings(s config.Settings) config.Settings {
	s.ProxyToken = ""
	s.WebhookSecret = ""
	if s.GlobalVPN != nil {
		// Return a copy with AuthPass blanked; AuthUser stays for display.
		cp := *s.GlobalVPN
		cp.AuthPass = ""
		s.GlobalVPN = &cp
	}
	return s
}
