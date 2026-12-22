package admin

import (
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/cachewatch"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/vision"
	"github.com/goproxy/goproxy-core/internal/vpn"
)

// writeSettingsWithRestart writes the settings (without secrets) plus restartRequired:
// the bind/port keys whose change only takes effect after a restart.
func writeSettingsWithRestart(w http.ResponseWriter, st config.Settings, restart []string) {
	out, err := settingsView(st)
	if err != nil {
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
		view, err := settingsView(cfg.Settings)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, view)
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
		if s.opts.OnSettingsChanged != nil {
			s.opts.OnSettingsChanged(cfg.Settings)
		}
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
		s.publish(proxy.EventConfigChanged, "", "settings updated")
		writeSettingsWithRestart(w, cfg.Settings, restart)
	default:
		w.Header().Set("Allow", "GET, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// settingsView is the settings as GET and PUT /api/settings answer them:
// without secrets, and with the values that say what is set.
func settingsView(s config.Settings) (map[string]any, error) {
	raw, err := json.Marshal(redactSecretSettings(s))
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if s.Push != nil {
		out["push"] = pushView(*s.Push)
	}
	out["machineAlertMinutes"] = machineAlertMinutes(s)
	return out, nil
}

// pushView is the push settings without the ntfy and webhook URLs (who has
// one can read or send the notifications) and the Gotify token.
func pushView(p config.PushSettings) map[string]any {
	return map[string]any{
		"ntfyUrl": "", "hasNtfyUrl": p.NtfyURL != "", "ntfyHost": maskHost(p.NtfyURL),
		"gotifyUrl": withoutLogin(p.GotifyURL), "hasGotifyToken": p.GotifyToken != "",
		"webhookUrl": "", "hasWebhookUrl": p.WebhookURL != "", "webhookHost": maskHost(p.WebhookURL),
		"waitMinutes": p.WaitMinutes, "skipJobs": p.SkipJobs,
	}
}

// machineAlertMinutes is the offline alert's delay in effect: -1 is off.
func machineAlertMinutes(s config.Settings) int {
	if d := s.MachineAlertDelay(); d > 0 {
		return int(d / time.Minute)
	}
	return -1
}

// maskHost names the server of a secret URL. Some services put the key in a
// subdomain, so only the last two parts of a name are shown.
func maskHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	host := u.Hostname()
	parts := strings.Split(host, ".")
	if len(parts) <= 2 || net.ParseIP(host) != nil {
		return host
	}
	return "…." + strings.Join(parts[len(parts)-2:], ".")
}

// withoutLogin drops a user name and password from a URL.
func withoutLogin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = nil
	return u.String()
}

// redactSecretSettings returns a copy of the settings with shared secrets
// blanked — the admin API never returns proxyToken, the global VPN password or
// the push secrets in plaintext. PUTs with an empty value keep the stored
// secret.
func redactSecretSettings(s config.Settings) config.Settings {
	s.ProxyToken = ""
	if s.Push != nil {
		cp := *s.Push
		cp.NtfyURL, cp.GotifyToken, cp.WebhookURL = "", "", ""
		cp.GotifyURL = withoutLogin(cp.GotifyURL)
		s.Push = &cp
	}
	if s.GlobalVPN != nil {
		// Return a copy with AuthPass blanked; AuthUser stays for display.
		cp := *s.GlobalVPN
		cp.AuthPass = ""
		s.GlobalVPN = &cp
	}
	return s
}
