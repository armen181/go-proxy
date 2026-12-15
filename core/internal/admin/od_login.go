package admin

import (
	"context"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// Open-Design "Sign in for usage": the web UI equivalent of
// scripts/open-design-login.sh. POST starts the control plane's CLI device
// authorization and returns the approval page; the daemon then polls for the
// approval in the background (so closing the browser dialog loses nothing),
// and on approval stores the control key on the account. The device secret
// and the full key never leave the daemon.

var (
	// odLoginMinInterval floors the poll interval (tests lower it).
	odLoginMinInterval = 2 * time.Second
	// odLoginMaxDuration bounds a forgotten sign-in.
	odLoginMaxDuration = 10 * time.Minute
)

// Sign-in states shown to the UI.
const (
	odLoginPending  = "pending"
	odLoginApproved = "approved"
	odLoginDenied   = "denied"
	odLoginExpired  = "expired"
	odLoginCanceled = "canceled"
	odLoginError    = "error"
)

type odLogin struct {
	accountID     string
	activationURL string
	userCode      string
	expiresAt     time.Time
	state         string
	message       string
	keyMasked     string
	cancel        context.CancelFunc
}

// odLogins tracks one sign-in per account.
type odLogins struct {
	mu sync.Mutex
	m  map[string]*odLogin
}

func (s *Server) odLoginStore() *odLogins {
	s.odOnce.Do(func() { s.od = &odLogins{m: map[string]*odLogin{}} })
	return s.od
}

func (l *odLogin) view() map[string]any {
	v := map[string]any{
		"state":         l.state,
		"activationUrl": l.activationURL,
		"userCode":      l.userCode,
	}
	if !l.expiresAt.IsZero() {
		v["expiresAt"] = l.expiresAt.UTC().Format(time.RFC3339)
	}
	if l.message != "" {
		v["message"] = l.message
	}
	if l.keyMasked != "" {
		v["controlKeyMasked"] = l.keyMasked
	}
	return v
}

// handleODLogin implements /api/accounts/{id}/od-login:
// POST starts (or returns the pending) sign-in, GET reports it, DELETE cancels.
func (s *Server) handleODLogin(w http.ResponseWriter, r *http.Request, id string) {
	acct, ok := s.opts.Registry.Get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "account not found"})
		return
	}
	store := s.odLoginStore()
	switch r.Method {
	case http.MethodGet:
		store.mu.Lock()
		l := store.m[id]
		var v map[string]any
		if l != nil {
			v = l.view()
		}
		store.mu.Unlock()
		if v == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "no sign-in in progress"})
			return
		}
		writeJSON(w, http.StatusOK, v)
	case http.MethodDelete:
		store.mu.Lock()
		l := store.m[id]
		if l != nil && l.state == odLoginPending {
			l.state = odLoginCanceled
			l.cancel()
		}
		var v map[string]any
		if l != nil {
			v = l.view()
		}
		store.mu.Unlock()
		if v == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "no sign-in in progress"})
			return
		}
		writeJSON(w, http.StatusOK, v)
	case http.MethodPost:
		if acct.Provider != config.ProviderOpenDesign {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "sign-in for usage is only for Open-Design accounts"})
			return
		}
		var control *upstream.OpenDesignControlClient
		if s.opts.OpenDesign != nil {
			control = s.opts.OpenDesign.Control()
		}
		if control == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Open-Design control plane is not configured"})
			return
		}
		store.mu.Lock()
		if l := store.m[id]; l != nil && l.state == odLoginPending && time.Now().Before(l.expiresAt) {
			v := l.view()
			store.mu.Unlock()
			writeJSON(w, http.StatusOK, v) // reuse: one sign-in per account
			return
		}
		store.mu.Unlock()

		host, _ := os.Hostname()
		if host == "" {
			host = "goproxy"
		}
		da, err := control.StartDeviceAuthorization(r.Context(), host)
		if err != nil {
			s.log.Printf("admin: open-design sign-in start for %s: %v", id, err)
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "could not start the Open-Design sign-in: " + err.Error()})
			return
		}
		deadline := time.Now().Add(odLoginMaxDuration)
		if !da.ExpiresAt.IsZero() && da.ExpiresAt.Before(deadline) {
			deadline = da.ExpiresAt
		}
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		l := &odLogin{
			accountID:     id,
			activationURL: da.ActivationURL,
			userCode:      da.UserCode,
			expiresAt:     deadline,
			state:         odLoginPending,
			cancel:        cancel,
		}
		store.mu.Lock()
		if prev := store.m[id]; prev != nil && prev.state == odLoginPending {
			prev.cancel()
		}
		store.m[id] = l
		v := l.view()
		store.mu.Unlock()
		go s.runODLogin(ctx, store, l, control, da)
		writeJSON(w, http.StatusOK, v)
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// runODLogin polls the token endpoint until the user approves, denies, the
// authorization expires, or the sign-in is canceled.
func (s *Server) runODLogin(ctx context.Context, store *odLogins, l *odLogin, control *upstream.OpenDesignControlClient, da *upstream.DeviceAuthorization) {
	defer l.cancel()
	interval := da.PollInterval
	if interval < odLoginMinInterval {
		interval = odLoginMinInterval
	}
	finish := func(state, msg string) {
		store.mu.Lock()
		if l.state == odLoginPending {
			l.state, l.message = state, msg
		}
		store.mu.Unlock()
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			finish(odLoginExpired, "the sign-in was not approved in time")
			return
		case <-t.C:
		}
		tok, err := control.PollDeviceToken(ctx, da.DeviceID, da.DeviceSecret)
		if err != nil {
			continue // transient: keep polling until the deadline
		}
		switch tok.Status {
		case upstream.DeviceAuthApproved:
			key := tok.ControlKey
			if _, err := s.updateAccount(context.Background(), l.accountID, nil, nil, &key, nil, nil, nil); err != nil {
				s.log.Printf("admin: open-design sign-in for %s: store control key: %v", l.accountID, err)
				finish(odLoginError, "approved, but the key could not be saved: "+err.Error())
				return
			}
			if err := s.persistConfig(); err != nil {
				s.log.Printf("admin: persist config: %v", err)
			}
			if s.opts.Poller != nil {
				s.opts.Poller.Trigger(l.accountID)
			}
			s.publish(proxy.EventConfigChanged, l.accountID, "open-design control key saved")
			store.mu.Lock()
			if l.state == odLoginPending {
				l.state = odLoginApproved
				l.keyMasked = accounts.MaskKey(key)
			}
			store.mu.Unlock()
			s.log.Printf("admin: open-design sign-in for %s approved; control key saved", l.accountID)
			return
		case upstream.DeviceAuthDenied:
			finish(odLoginDenied, "the sign-in was denied on the Open-Design page")
			return
		case upstream.DeviceAuthExpired:
			finish(odLoginExpired, "the sign-in expired")
			return
		}
	}
}
