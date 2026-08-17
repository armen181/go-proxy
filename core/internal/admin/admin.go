// Package admin implements the loopback REST + SSE API (Section 5.6) that the
// GoProxy desktop app uses to manage accounts, routing, settings and to stream
// live events. It is token-authenticated: the token is generated at core start
// and handed to the app via stdin/env, so the app is the sole legitimate
// client.
package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// Options wires the admin API to the rest of the system.
type Options struct {
	Token    string
	Registry *accounts.Registry
	Router   *router.Router
	Client   *upstream.Client
	Store    *store.Store
	Bus      *proxy.EventBus
	Poller   *quota.Poller
	Live     *config.LiveConfig
	// Save persists the config (called after admin mutations).
	Save    func() error
	Version string
	Logger  *log.Logger
}

// Server is the admin HTTP server.
type Server struct {
	opts    Options
	handler http.Handler
	log     *log.Logger
}

// New builds the admin server.
func New(opts Options) *Server {
	if opts.Logger == nil {
		opts.Logger = log.Default()
	}
	s := &Server{opts: opts, log: opts.Logger}
	s.handler = s.routes()
	return s
}

// Handler returns the http.Handler (used by httptest and the daemon).
func (s *Server) Handler() http.Handler { return s.handler }

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/state", s.auth(s.handleState))
	mux.HandleFunc("/api/events", s.auth(s.handleEvents))
	mux.HandleFunc("/api/accounts", s.auth(s.handleAccounts))
	mux.HandleFunc("/api/accounts/", s.auth(s.handleAccountItem))
	mux.HandleFunc("/api/accounts/order", s.auth(s.handleOrder))
	mux.HandleFunc("/api/routing", s.auth(s.handleRouting))
	mux.HandleFunc("/api/settings", s.auth(s.handleSettings))
	mux.HandleFunc("/api/requests", s.auth(s.handleRequests))
	mux.HandleFunc("/api/actions/recheck", s.auth(s.handleRecheck))
	mux.HandleFunc("/api/actions/refresh-models", s.auth(s.handleRefreshModels))
	mux.HandleFunc("/api/actions/pause", s.auth(s.handlePause))
	mux.HandleFunc("/api/actions/resume", s.auth(s.handleResume))
	return mux
}

// auth wraps a handler with bearer-token (or ?token=) enforcement.
func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := r.URL.Query().Get("token")
		if tok == "" {
			h := r.Header.Get("Authorization")
			if strings.HasPrefix(strings.ToLower(h), "bearer ") {
				tok = strings.TrimSpace(h[len("bearer "):])
			}
		}
		if s.opts.Token == "" || tok != s.opts.Token {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error": map[string]any{"type": "AuthError", "message": "Invalid admin token."},
			})
			return
		}
		next(w, r)
	}
}

// --- handlers ---

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	showKeys := r.URL.Query().Get("showKeys") == "1"
	state := s.buildState(showKeys)
	writeJSON(w, http.StatusOK, state)
}

// AccountView is the JSON shape for one account in every admin API response.
// The raw key is only included when ShowKeys is set (explicit ?showKeys=1);
// otherwise clients receive the masked form (keyMasked).
type AccountView struct {
	ID            string           `json:"id"`
	Name          string           `json:"name"`
	KeyMasked     string           `json:"keyMasked"`
	Key           string           `json:"key,omitempty"`
	Enabled       bool             `json:"enabled"`
	State         quota.State      `json:"state"`
	Quota         quota.Usage      `json:"quota"`
	CooldownUntil time.Time        `json:"cooldownUntil"`
	CooldownLimit quota.WindowName `json:"cooldownLimit"`
	Invalid       bool             `json:"invalid"`
	LastChecked   time.Time        `json:"lastChecked"`
}

// accountView renders an account for admin responses. The raw key is included
// only when showKeys is true (request explicitly passed ?showKeys=1).
func (s *Server) accountView(a accounts.Account, showKeys bool) AccountView {
	v := AccountView{
		ID:            a.ID,
		Name:          a.Name,
		KeyMasked:     accounts.MaskKey(a.Key),
		Enabled:       a.Enabled,
		State:         a.State,
		Quota:         a.Quota,
		CooldownUntil: a.CooldownUntil,
		CooldownLimit: a.CooldownLimit,
		Invalid:       a.Invalid,
		LastChecked:   a.LastChecked,
	}
	if showKeys {
		v.Key = a.Key
	}
	return v
}

// buildState assembles the full snapshot (Section 5.6 GET /api/state).
func (s *Server) buildState(showKeys bool) map[string]any {
	cfg := s.opts.Live.Get()
	accts := s.opts.Registry.List()
	accView := make([]AccountView, 0, len(accts))
	for _, a := range accts {
		accView = append(accView, s.accountView(a, showKeys))
	}
	rs := s.opts.Router.Snapshot()
	return map[string]any{
		"version": s.opts.Version,
		"time":    time.Now().UTC(),
		"settings": map[string]any{
			"proxyPort":       cfg.Settings.ProxyPort,
			"adminPort":       cfg.Settings.AdminPort,
			"switchThreshold": cfg.Settings.SwitchThreshold,
			"pollIntervalSec": cfg.Settings.PollIntervalSec,
			"autostart":       cfg.Settings.Autostart,
			"notifications":   cfg.Settings.NotificationsEnabled(),
			"proxyTokenSet":   cfg.Settings.ProxyToken != "",
		},
		"routing": map[string]any{
			"rules":     rs.Rules,
			"order":     rs.Order,
			"preferred": rs.Preferred,
			"paused":    rs.Paused,
			"threshold": rs.Threshold,
		},
		"accounts": accView,
		"requests": s.recentRequests(50),
		"models":   s.modelIDs(),
		// Per-model upstream protocol (responses | chat | messages). Shipped as
		// data (config.DefaultModelProtocols); unknown models default to chat.
		"modelProtocols": s.modelProtocols(),
	}
}

func (s *Server) modelProtocols() map[string]string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	models, err := s.opts.Client.Models(ctx)
	if err != nil {
		return nil
	}
	out := make(map[string]string, len(models))
	for _, m := range models {
		out[m.ID] = string(config.ProtocolForModel(m.ID))
	}
	return out
}

func (s *Server) modelIDs() []string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	models, err := s.opts.Client.Models(ctx)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(models))
	for _, m := range models {
		out = append(out, m.ID)
	}
	return out
}

func (s *Server) recentRequests(n int) []store.RequestRecord {
	if s.opts.Store == nil || s.opts.Store.Log == nil {
		return nil
	}
	recs, err := s.opts.Store.Log.Recent(n)
	if err != nil {
		s.log.Printf("admin: read request log: %v", err)
		return nil
	}
	return recs
}

// handleEvents serves the SSE stream (quota.updated, account.state,
// request.done, route.changed, config.changed). A snapshot "state" event is
// sent first so clients can render without an extra fetch.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")

	ch, cancel := s.opts.Bus.Subscribe()
	defer cancel()

	// Initial full snapshot.
	sendSSE(w, "state", s.buildState(false))
	flusher.Flush()

	// Keepalive ticker.
	tk := time.NewTicker(15 * time.Second)
	defer tk.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-tk.C:
			_, _ = fmt.Fprintf(w, ": keepalive\n\n")
			flusher.Flush()
		case e := <-ch:
			sendSSE(w, e.Type, e)
			flusher.Flush()
		}
	}
}

func sendSSE(w http.ResponseWriter, event string, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
}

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
			Name    string `json:"name"`
			Key     string `json:"key"`
			Enabled *bool  `json:"enabled"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		enabled := true
		if body.Enabled != nil {
			enabled = *body.Enabled
		}
		acct, err := s.opts.Registry.Add(r.Context(), body.Name, body.Key, enabled)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.publish(proxy.EventConfigChanged, acct.ID, "account created")
		writeJSON(w, http.StatusCreated, s.accountView(*acct, showKeys))
	case http.MethodPut:
		showKeys := r.URL.Query().Get("showKeys") == "1"
		var body struct {
			ID      string  `json:"id"`
			Name    *string `json:"name"`
			Key     *string `json:"key"`
			Enabled *bool   `json:"enabled"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		acct, err := s.updateAccount(r.Context(), body.ID, body.Name, body.Key, body.Enabled)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.publish(proxy.EventConfigChanged, acct.ID, "account updated")
		writeJSON(w, http.StatusOK, s.accountView(*acct, showKeys))
	default:
		w.Header().Set("Allow", "GET, POST, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// updateAccount applies a patch; a new key is validated first.
func (s *Server) updateAccount(ctx context.Context, id string, name, key *string, enabled *bool) (*accounts.Account, error) {
	if key != nil && *key != "" {
		if _, err := s.opts.Registry.Probe(ctx, *key); err != nil {
			return nil, fmt.Errorf("key validation failed: %w", err)
		}
	}
	patch := accounts.UpdatePatch{Name: name, Key: key, Enabled: enabled}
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
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.publish(proxy.EventConfigChanged, id, "account deleted")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		w.Header().Set("Allow", "GET, DELETE, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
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
	if err := s.persistConfig(); err != nil {
		s.log.Printf("admin: persist config: %v", err)
	}
	s.publish(proxy.EventRouteChanged, "", "account order updated")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "order": s.opts.Registry.Order()})
}

// handleRouting implements GET/PUT /api/routing.
func (s *Server) handleRouting(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		rs := s.opts.Router.Snapshot()
		writeJSON(w, http.StatusOK, map[string]any{
			"rules":     rs.Rules,
			"order":     rs.Order,
			"preferred": rs.Preferred,
			"paused":    rs.Paused,
			"threshold": rs.Threshold,
		})
	case http.MethodPut:
		var body struct {
			Rules     []config.RoutingRule `json:"rules"`
			Preferred string               `json:"preferred"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		cfg, err := s.opts.Live.Update(func(c *config.Config) error {
			c.Routing = body.Rules
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.opts.Router.SetPreferred(body.Preferred); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.opts.Router.Rebuild(s.opts.Registry, cfg.Routing, cfg.Settings.SwitchThreshold)
		s.publish(proxy.EventRouteChanged, "", "routing rules updated")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		w.Header().Set("Allow", "GET, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleSettings implements GET/PUT /api/settings.
func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg := s.opts.Live.Get()
		writeJSON(w, http.StatusOK, cfg.Settings)
	case http.MethodPut:
		var body config.Settings
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		// Preserve the proxyToken unless the payload explicitly overrides it
		// (read it before taking the write lock; RWMutex is not reentrant).
		prev := s.opts.Live.Get().Settings.ProxyToken
		if body.ProxyToken == "" {
			body.ProxyToken = prev
		}
		// Preserve the notifications toggle unless the payload explicitly
		// sends it (absent field = keep the current value; default true).
		if body.Notifications == nil {
			body.Notifications = s.opts.Live.Get().Settings.Notifications
		}
		cfg, err := s.opts.Live.Update(func(c *config.Config) error {
			c.Settings = body
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.opts.Registry.SetThreshold(cfg.Settings.SwitchThreshold)
		s.opts.Router.Rebuild(s.opts.Registry, cfg.Routing, cfg.Settings.SwitchThreshold)
		s.publish(proxy.EventConfigChanged, "", "settings updated")
		writeJSON(w, http.StatusOK, cfg.Settings)
	default:
		w.Header().Set("Allow", "GET, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleRequests implements GET /api/requests?n=…
func (s *Server) handleRequests(w http.ResponseWriter, r *http.Request) {
	n := 50
	if v := r.URL.Query().Get("n"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			n = parsed
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"requests": s.recentRequests(n)})
}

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

// handleRefreshModels implements POST /api/actions/refresh-models: it forces
// the upstream model catalog to re-fetch immediately (Section 5.1 on-demand
// refresh) and returns the refreshed catalog plus its protocol map. A
// "models.refreshed" event is published so SSE clients resync.
func (s *Server) handleRefreshModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	models, err := s.opts.Client.ModelsForce(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	ids := make([]string, 0, len(models))
	protocols := make(map[string]string, len(models))
	for _, m := range models {
		ids = append(ids, m.ID)
		protocols[m.ID] = string(config.ProtocolForModel(m.ID))
	}
	s.publish(proxy.EventModelsRefreshed, "", fmt.Sprintf("catalog refreshed: %d models", len(ids)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(ids), "models": ids, "modelProtocols": protocols})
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
	msg := "routing paused"
	if !paused {
		msg = "routing resumed"
	}
	s.publish(proxy.EventRouteChanged, "", msg)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "paused": paused})
}

// --- helpers ---

func (s *Server) persistConfig() error {
	if s.opts.Save == nil {
		return nil
	}
	return s.opts.Save()
}

func (s *Server) publish(eventType, accountID, msg string) {
	if s.opts.Bus == nil {
		return
	}
	s.opts.Bus.Publish(proxy.Event{
		Type: eventType, AccountID: accountID, Message: msg,
	})
}

func decodeJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(r.Body)
	return dec.Decode(v)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
