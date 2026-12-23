package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/vpn"
)

// handleAccounts implements GET (list) / POST (create) / PUT (update).
func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		showKeys := r.URL.Query().Get("showKeys") == "1"
		st := s.buildState(showKeys)
		writeJSON(w, http.StatusOK, st["accounts"])
	case http.MethodPost:
		showKeys := r.URL.Query().Get("showKeys") == "1"
		var body struct {
			Name       string              `json:"name"`
			Key        string              `json:"key"`
			ControlKey string              `json:"controlKey"`
			Enabled    *bool               `json:"enabled"`
			Provider   config.ProviderKind `json:"provider"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		enabled := true
		if body.Enabled != nil {
			enabled = *body.Enabled
		}
		if body.Provider == "" {
			body.Provider = config.ProviderOpenCode
		}
		acct, err := s.opts.Registry.AddWithControl(r.Context(), body.Name, body.Key, body.ControlKey, enabled, body.Provider)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			_ = s.opts.Registry.Delete(acct.ID)
			s.saveFailed(w, err, "the account was not added")
			return
		}
		s.publish(proxy.EventConfigChanged, acct.ID, "account created")
		writeJSON(w, http.StatusCreated, s.accountView(*acct, showKeys))
	case http.MethodPut:
		showKeys := r.URL.Query().Get("showKeys") == "1"
		var body struct {
			ID              string                   `json:"id"`
			Name            *string                  `json:"name"`
			Key             *string                  `json:"key"`
			ControlKey      *string                  `json:"controlKey"`
			ClearControlKey bool                     `json:"clearControlKey"`
			Enabled         *bool                    `json:"enabled"`
			Provider        *config.ProviderKind     `json:"provider"`
			VPN             *config.AccountVPNConfig `json:"vpn"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		// Merge redacted VPN: blank OVPN/Auth* must not wipe stored secrets.
		var vpnPatch **config.AccountVPNConfig
		if body.VPN != nil {
			merged := *body.VPN
			if prevAcct, ok := s.opts.Registry.Get(body.ID); ok && prevAcct.VPN != nil {
				prev := prevAcct.VPN
				if merged.OVPN == "" && prev.OVPN != "" {
					merged.OVPN = prev.OVPN
				}
				if merged.AuthUser == "" && prev.AuthUser != "" {
					merged.AuthUser = prev.AuthUser
				}
				if merged.AuthPass == "" && prev.AuthPass != "" {
					merged.AuthPass = prev.AuthPass
				}
			}
			vp := &merged
			vpnPatch = &vp
		}
		// Validate max 3 enabled account VPNs before applying.
		if vpnPatch != nil && *vpnPatch != nil && (**vpnPatch).Enabled {
			enabled := 0
			for _, a := range s.opts.Registry.List() {
				if a.ID == body.ID {
					continue
				}
				if a.VPN != nil && a.VPN.Enabled {
					enabled++
				}
			}
			// This account would become enabled.
			prevEnabled := false
			if prev, ok := s.opts.Registry.Get(body.ID); ok && prev.VPN != nil && prev.VPN.Enabled {
				prevEnabled = true
			}
			if !prevEnabled {
				enabled++
			}
			if enabled > 3 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "at most 3 account VPNs may be enabled simultaneously"})
				return
			}
		}
		// Control key: only apply when explicitly supplied; a blank value means
		// "keep the stored one" (the UI omits the field on edit), while
		// clearControlKey removes it.
		var controlPatch *string
		if body.ClearControlKey {
			empty := ""
			controlPatch = &empty
		} else if body.ControlKey != nil && strings.TrimSpace(*body.ControlKey) != "" {
			v := strings.TrimSpace(*body.ControlKey)
			controlPatch = &v
		}
		acct, err := s.updateAccount(r.Context(), body.ID, body.Name, body.Key, controlPatch, body.Enabled, body.Provider, vpnPatch)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		saveErr := s.persistConfig()
		if vpnPatch != nil || body.Enabled != nil {
			s.syncAccountVPNs()
		}
		s.publish(proxy.EventConfigChanged, acct.ID, "account updated")
		if saveErr != nil {
			s.saveFailed(w, saveErr, "the account was changed, but only until GoProxy restarts")
			return
		}
		writeJSON(w, http.StatusOK, s.accountView(*acct, showKeys))
	default:
		w.Header().Set("Allow", "GET, POST, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// syncAccountVPNs passes the current accounts to the VPN manager. The list
// applies at once; the tunnels follow in the background, which can take a
// minute. Docker is preferred, NetNS is the fallback.
func (s *Server) syncAccountVPNs() {
	list := s.opts.Registry.List()
	refs := make([]vpn.VPNAccountRef, 0, len(list))
	for _, a := range list {
		refs = append(refs, vpn.VPNAccountRef{
			ID: a.ID, Name: a.Name, Provider: a.Provider,
			VPN: a.VPN, Enabled: a.Enabled, State: string(a.State),
		})
	}
	if d := s.opts.DockerVPN; d != nil {
		d.SetAccounts(refs)
		go func() { _ = d.Sync() }()
	} else if s.opts.VPN != nil {
		_ = s.opts.VPN.SyncAccounts(refs)
	}
}

// saveFailed answers a change that could not be written to config.json. what
// says in one line what that means for the change.
func (s *Server) saveFailed(w http.ResponseWriter, err error, what string) {
	s.log.Printf("admin: persist config: %v", err)
	writeJSON(w, http.StatusInternalServerError, map[string]any{"error": what + ": could not save config: " + err.Error()})
}

// updateAccount applies a patch; a new key is validated first.
func (s *Server) updateAccount(ctx context.Context, id string, name, key, controlKey *string, enabled *bool, provider *config.ProviderKind, vpnPatch **config.AccountVPNConfig) (*accounts.Account, error) {
	if key != nil && *key != "" {
		// Validate against the account's provider (current or new).
		p := config.ProviderOpenCode
		if provider != nil && *provider != "" {
			p = *provider
		} else if a, ok := s.opts.Registry.Get(id); ok && a.Provider != "" {
			p = a.Provider
		}
		if _, err := s.opts.Registry.Probe(ctx, *key, p); err != nil {
			return nil, fmt.Errorf("key validation failed: %w", err)
		}
	}
	patch := accounts.UpdatePatch{Name: name, Key: key, ControlKey: controlKey, Enabled: enabled, Provider: provider, VPN: vpnPatch}
	acct, err := s.opts.Registry.Update(id, patch)
	if err != nil {
		return nil, err
	}
	if key != nil && *key != "" {
		s.opts.Registry.ClearInvalid(id)
	}
	return acct, nil
}

// handleAccountItem implements GET /api/accounts/{id}, DELETE, and
// POST /api/accounts/{id}/test.
func (s *Server) handleAccountItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/accounts/")
	parts := strings.Split(rest, "/")
	id := parts[0]
	if id == "" {
		http.NotFound(w, r)
		return
	}
	// Route /api/accounts/order to the order handler.
	if id == "order" {
		s.handleOrder(w, r)
		return
	}
	if len(parts) == 2 && parts[1] == "test" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		pr, err := s.opts.Registry.Test(r.Context(), id)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "usage": pr.Usage})
		return
	}
	if len(parts) == 2 && parts[1] == "amr-probe" {
		s.handleAMRProbe(w, r, id)
		return
	}
	if len(parts) == 2 && parts[1] == "clear-cooldown" {
		s.handleClearCooldown(w, r, id)
		return
	}
	if len(parts) == 2 && parts[1] == "od-login" {
		s.handleODLogin(w, r, id)
		return
	}

	switch r.Method {
	case http.MethodGet:
		showKeys := r.URL.Query().Get("showKeys") == "1"
		acct, ok := s.opts.Registry.Get(id)
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, s.accountView(acct, showKeys))
	case http.MethodDelete:
		if err := s.opts.Registry.Delete(id); err != nil {
			if errors.Is(err, accounts.ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		saveErr := s.persistConfig()
		s.syncAccountVPNs()
		s.publish(proxy.EventConfigChanged, id, "account deleted")
		if saveErr != nil {
			s.saveFailed(w, saveErr, "the account was deleted, but only until GoProxy restarts")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		w.Header().Set("Allow", "GET, DELETE, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleAMRProbe implements POST /api/accounts/{id}/amr-probe: an on-demand
// limit probe for Open-Design accounts. The AMR runtime key has no usage
// endpoint, so the probe reads the only live limit data available — the
// membership concurrency counter/reset (by exceeding the streaming cap) and
// the membership tier (from a disabled model's entitlement error). It is
// never wired to a poller.
func (s *Server) handleAMRProbe(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	acct, ok := s.opts.Registry.Get(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if acct.Provider != config.ProviderOpenDesign {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "amr-probe is only available for open-design accounts",
		})
		return
	}
	if s.opts.OpenDesign == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "open-design provider not configured",
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	res, err := s.opts.OpenDesign.ProbeLimits(ctx, acct.Key)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleClearCooldown implements POST /api/accounts/{id}/clear-cooldown: it
// lifts a bench (quota exhausted / rate limited / manual) immediately, e.g.
// after the operator topped up an Open-Design wallet before the plan reset.
func (s *Server) handleClearCooldown(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.opts.Registry.Get(id); !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "account not found"})
		return
	}
	if _, err := s.opts.Registry.Update(id, accounts.UpdatePatch{ClearCooldown: true}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	// Refresh the real usage figures right away (Clear zeroed the window the
	// bench had marked).
	if s.opts.Poller != nil {
		s.opts.Poller.Trigger(id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleOrder implements PUT /api/accounts/order.
func (s *Server) handleOrder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut && r.Method != http.MethodPost {
		w.Header().Set("Allow", "PUT, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Order []string `json:"order"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := s.opts.Registry.SetOrder(body.Order); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	saveErr := s.persistConfig()
	s.publish(proxy.EventRouteChanged, "", "account order updated")
	if saveErr != nil {
		s.saveFailed(w, saveErr, "the order was changed, but only until GoProxy restarts")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "order": s.opts.Registry.Order()})
}
