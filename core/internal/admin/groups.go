package admin

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
)

// handleRouting implements GET/PUT /api/routing.
func (s *Server) handleRouting(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		rs := s.opts.Router.Snapshot()
		rules := rs.Rules
		if rules == nil {
			rules = []config.RoutingRule{}
		}
		order := rs.Order
		if order == nil {
			order = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"rules":     rules,
			"order":     order,
			"preferred": rs.Preferred,
			"paused":    rs.Paused,
			"threshold": rs.Threshold,
			"next":      s.opts.Router.NextUnpinned(),
		})
	case http.MethodPut:
		var body struct {
			Rules []struct {
				config.RoutingRule
				UseOthers *bool `json:"useOthers"`
			} `json:"rules"`
			Preferred string `json:"preferred"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		before := s.opts.Router.Snapshot().Preferred
		if err := s.opts.Router.SetPreferred(body.Preferred); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		cfg, err := s.opts.Live.Update(func(c *config.Config) error {
			rules := make([]config.RoutingRule, 0, len(body.Rules))
			for _, in := range body.Rules {
				rule := in.RoutingRule
				if in.UseOthers != nil {
					rule.UseOthers = *in.UseOthers
				} else if i := slices.IndexFunc(c.Routing, func(o config.RoutingRule) bool { return o.Model == rule.Model }); i >= 0 {
					rule.UseOthers = c.Routing[i].UseOthers // the client does not know the field
				}
				rules = append(rules, rule)
			}
			c.Routing = rules
			return nil
		})
		if err != nil {
			_ = s.opts.Router.SetPreferred(before)
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		s.persistState()
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.opts.Router.RebuildFull(s.opts.Registry, cfg.Routing, cfg.Settings.SwitchThreshold, cfg.Groups)
		s.publish(proxy.EventRouteChanged, "", "routing rules updated")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		w.Header().Set("Allow", "GET, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleGroups implements GET (list) / POST (create) / PUT (update) on
// /api/groups.
func (s *Server) handleGroups(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg := s.opts.Live.Get()
		writeJSON(w, http.StatusOK, map[string]any{"groups": cfg.Groups})
	case http.MethodPost:
		var body config.ProviderGroup
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.validateGroupBody(body, ""); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if body.ID == "" {
			body.ID = "grp-" + randID()
		}
		cfg, err := s.opts.Live.Update(func(c *config.Config) error {
			for _, g := range c.Groups {
				if g.ID == body.ID {
					return fmt.Errorf("provider group %q already exists", body.ID)
				}
				if strings.EqualFold(g.Name, body.Name) {
					return fmt.Errorf("provider group name %q already in use", body.Name)
				}
			}
			c.Groups = append(c.Groups, body)
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.opts.Router.RebuildFull(s.opts.Registry, cfg.Routing, cfg.Settings.SwitchThreshold, cfg.Groups)
		s.publish(proxy.EventGroupChanged, body.ID, "provider group created")
		writeJSON(w, http.StatusCreated, body)
	case http.MethodPut:
		// Paused is optional on update: a nil value means "keep the current
		// pause state" so clients that rebuild the payload without the field
		// (older UIs, scripts) don't silently un-pause the group.
		var raw struct {
			config.ProviderGroup
			Paused *bool `json:"paused"`
		}
		if err := decodeJSON(r, &raw); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		body := raw.ProviderGroup
		if body.ID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "group id is required"})
			return
		}
		if err := s.validateGroupBody(body, body.ID); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		cfg, err := s.opts.Live.Update(func(c *config.Config) error {
			for i := range c.Groups {
				if c.Groups[i].ID == body.ID {
					for j, other := range c.Groups {
						if j != i && strings.EqualFold(other.Name, body.Name) {
							return fmt.Errorf("provider group name %q already in use", body.Name)
						}
					}
					if raw.Paused != nil {
						body.Paused = *raw.Paused
					} else {
						body.Paused = c.Groups[i].Paused
					}
					c.Groups[i] = body
					return nil
				}
			}
			return fmt.Errorf("provider group %q not found", body.ID)
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.opts.Router.RebuildFull(s.opts.Registry, cfg.Routing, cfg.Settings.SwitchThreshold, cfg.Groups)
		s.publish(proxy.EventGroupChanged, body.ID, "provider group updated")
		writeJSON(w, http.StatusOK, body)
	default:
		w.Header().Set("Allow", "GET, POST, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// validateGroupBody checks a group payload against the live account set
// BEFORE Live.Update normalizes (which would silently drop unknown members).
func (s *Server) validateGroupBody(g config.ProviderGroup, selfID string) error {
	if strings.TrimSpace(g.Name) == "" {
		return errors.New("provider group name is required")
	}
	if len(g.Accounts) == 0 {
		return errors.New("provider group has no member accounts")
	}
	ids := map[string]bool{}
	for _, a := range s.opts.Registry.List() {
		ids[a.ID] = true
	}
	seen := map[string]bool{}
	for _, id := range g.Accounts {
		if !ids[id] {
			return fmt.Errorf("provider group %q references unknown account %q", g.Name, id)
		}
		if seen[id] {
			return fmt.Errorf("provider group %q has duplicate account %q", g.Name, id)
		}
		seen[id] = true
	}
	// Duplicate name (excluding self on update) is checked inside the
	// Live.Update closure (it needs the current config).
	return nil
}

// handleGroupItem implements GET / DELETE /api/groups/{id}.
func (s *Server) handleGroupItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/groups/")
	id := strings.TrimSuffix(rest, "/")
	if id == "" {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		cfg := s.opts.Live.Get()
		g, ok := cfg.GroupByID(id)
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, g)
	case http.MethodDelete:
		cfg, err := s.opts.Live.Update(func(c *config.Config) error {
			kept := c.Groups[:0]
			found := false
			for _, g := range c.Groups {
				if g.ID == id {
					found = true
					continue
				}
				kept = append(kept, g)
			}
			if !found {
				return fmt.Errorf("provider group %q not found", id)
			}
			c.Groups = kept
			return nil
		})
		if err != nil {
			if strings.Contains(err.Error(), "not found") {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.opts.Router.RebuildFull(s.opts.Registry, cfg.Routing, cfg.Settings.SwitchThreshold, cfg.Groups)
		s.publish(proxy.EventGroupChanged, id, "provider group deleted")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		w.Header().Set("Allow", "GET, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleRoutingPreview implements GET /api/routing/preview?model=<id>: which
// account would serve a request for this model right now, the candidate
// order, and the synthesized error when none can. Read-only.
func (s *Server) handleRoutingPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	model := strings.TrimSpace(r.URL.Query().Get("model"))
	if model == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "model is required"})
		return
	}
	writeJSON(w, http.StatusOK, s.opts.Router.Preview(model))
}
