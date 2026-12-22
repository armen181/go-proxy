package admin

// DeepSeek Harness (dsh) web UI through GoProxy: /pc/{id}/dsh/ on the DSH
// gateway listener (its own port, so its own origin: a page of a PC can never
// read the admin UI's login in localStorage) serves the PC's dsh web UI over
// GoProxy's SSH connection to the PC. GoProxy signs in to dsh itself (the token from the PC, dsh's cookie kept
// here), so the browser holds only GoProxy's cookie for that path, given in
// exchange for a one-time ticket from POST /api/machines/{id}/dsh/open. That
// path is the same site as GoProxy's page, so dsh's SameSite=Strict cookie
// never gets in the way, and the web UI can stay on the PC's loopback.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/netguard"
	"github.com/goproxy/goproxy-core/internal/usagepool"
)

const (
	dshTicketTTL       = 60 * time.Second
	dshProxySessionTTL = 12 * time.Hour
	dshProxyCookie     = "gp_dsh"
	dshMaxProxySession = 64
)

// dshBackend is what the proxy needs from the Remote PCs (tests fake it).
type dshBackend interface {
	DSHLoginLink(ctx context.Context, id string) (string, error)
	DSHTarget(ctx context.Context, id string) (string, error)
	DSHDial(ctx context.Context, id, listen string) (net.Conn, error)
}

type dshTicket struct {
	session, machine string
	exp              time.Time
}

// dshProxySession is one browser's way into one PC's dsh web UI.
type dshProxySession struct {
	transport           *http.Transport
	webSession, machine string
	exp                 time.Time

	// ctx ends with the session (logout): open connections close with it.
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	listen  string
	cookies map[string]*http.Cookie // dsh's own cookies, never sent to the browser
	signIns int                     // counts the sign-ins to dsh
	rp      *httputil.ReverseProxy

	againMu sync.Mutex // one sign-in at a time
	triedAt time.Time  // the last try of dshSignInAgain
}

type dshProxyState struct {
	mu       sync.Mutex
	tickets  map[string]dshTicket
	sessions map[string]*dshProxySession
}

func (s *Server) dshState() *dshProxyState {
	s.dshOnce.Do(func() {
		s.dshProxy = &dshProxyState{tickets: map[string]dshTicket{}, sessions: map[string]*dshProxySession{}}
	})
	return s.dshProxy
}

func (s *Server) dshBackend() dshBackend {
	if s.dshTestBackend != nil {
		return s.dshTestBackend
	}
	if s.opts.Machines == nil {
		return nil
	}
	return s.opts.Machines
}

func dshPrefix(id string) string { return "/pc/" + url.PathEscape(id) + "/dsh" }

// SetDSHGateway records the port the DSH gateway listens on (0 = none);
// with DSHGatewayPerPC it is the first port per-PC listeners try.
func (s *Server) SetDSHGateway(port int) { s.dshGatewayPort.Store(int32(port)) }

type dshPerPCListener struct {
	port   int
	server *http.Server
	ln     net.Listener
}

// close frees the port and ends the open pages. The listener is closed on its
// own too: the server does not know it before Serve has started.
func (l *dshPerPCListener) close() {
	_ = l.server.Close()
	_ = l.ln.Close()
}

// CloseDSHGateways closes the per-PC DSH listeners and their connections. An
// open DSH page keeps a stream open and connects again, so nothing is awaited.
func (s *Server) CloseDSHGateways() {
	s.dshPerPCMu.Lock()
	listeners := s.dshPerPC
	s.dshPerPC = nil
	s.dshPerPCMu.Unlock()
	for _, l := range listeners {
		l.close()
	}
}

// DSHGatewayHandlerFor serves only one PC's DSH on its own origin (port).
func (s *Server) DSHGatewayHandlerFor(id string) http.Handler {
	mux := http.NewServeMux()
	path := "/pc/{id}/dsh"
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != id {
			http.NotFound(w, r)
			return
		}
		s.handleDSHProxy(w, r)
	})
	mux.HandleFunc(path+"/", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != id {
			http.NotFound(w, r)
			return
		}
		s.handleDSHProxy(w, r)
	})
	mux.HandleFunc("/", http.NotFound)
	return netguard.Guard(mux, netguard.AllowLocal(s.allowedHosts))
}

// dshGatewayPorts is how many ports from the gateway's base on GoProxy uses
// for PCs (one each).
const dshGatewayPorts = 128

// StartDSHGateways opens the ports of the PCs that have one, so a DSH tab that
// is still open works again after a restart. A busy port is only logged: Open
// DSH then moves the PC to a free one.
func (s *Server) StartDSHGateways() {
	base := int(s.dshGatewayPort.Load())
	if base <= 0 || s.opts.Live == nil {
		return
	}
	s.dshPerPCMu.Lock()
	defer s.dshPerPCMu.Unlock()
	for _, m := range s.opts.Live.Get().Machines {
		if m.DSHGatewayPort < base || m.DSHGatewayPort >= base+dshGatewayPorts || s.dshPerPC[m.ID] != nil {
			continue
		}
		if err := s.listenDSHGateway(m.ID, m.DSHGatewayPort); err != nil {
			s.log.Printf("WARN DSH gateway port %d of PC %s: %v (Open DSH will use another port)", m.DSHGatewayPort, m.ID, err)
		}
	}
}

// ensureDSHGatewayListener returns the port of a PC's own gateway listener and
// starts it when it is not running. The PC keeps its port (stored with it); a
// new one is the first free port from the gateway's base on that belongs to
// no other PC.
func (s *Server) ensureDSHGatewayListener(id string) (int, error) {
	base := int(s.dshGatewayPort.Load())
	if base <= 0 {
		return 0, errors.New("the DSH gateway is not running (settings.dshGatewayPort)")
	}
	s.dshPerPCMu.Lock()
	defer s.dshPerPCMu.Unlock()
	if l, ok := s.dshPerPC[id]; ok {
		return l.port, nil
	}
	own, taken := 0, map[int]bool{}
	if s.opts.Live != nil {
		for _, m := range s.opts.Live.Get().Machines {
			switch {
			case m.ID != id:
				taken[m.DSHGatewayPort] = true
			case m.DSHGatewayPort >= base && m.DSHGatewayPort < base+dshGatewayPorts:
				own = m.DSHGatewayPort
			}
		}
	}
	ports := make([]int, 0, dshGatewayPorts+1)
	if own != 0 {
		ports = append(ports, own)
	}
	for port := base; port < base+dshGatewayPorts && port <= 65535; port++ {
		if port != own && !taken[port] {
			ports = append(ports, port)
		}
	}
	lastErr := errors.New("no free port")
	for _, port := range ports {
		if err := s.listenDSHGateway(id, port); err != nil {
			lastErr = err
			continue
		}
		if port != own {
			s.storeDSHGatewayPort(id, port)
		}
		return port, nil
	}
	return 0, fmt.Errorf("could not start the DSH gateway for this PC: %w", lastErr)
}

// listenDSHGateway starts the listener of one PC. s.dshPerPCMu is held.
func (s *Server) listenDSHGateway(id string, port int) error {
	bind := s.opts.DSHGatewayBind
	if bind == "" {
		bind = "127.0.0.1"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(bind, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           s.DSHGatewayHandlerFor(id),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	if s.dshPerPC == nil {
		s.dshPerPC = make(map[string]*dshPerPCListener)
	}
	s.dshPerPC[id] = &dshPerPCListener{port: port, server: srv, ln: ln}
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// storeDSHGatewayPort keeps a PC's port in the config. A failed save is only
// logged: the port works now, it may just change at the next start.
func (s *Server) storeDSHGatewayPort(id string, port int) {
	if s.opts.Live == nil {
		return
	}
	if _, err := s.opts.Live.Update(func(c *config.Config) error {
		for i := range c.Machines {
			if c.Machines[i].ID == id {
				c.Machines[i].DSHGatewayPort = port
			}
		}
		return nil
	}); err != nil {
		s.log.Printf("WARN DSH gateway port of PC %s: %v", id, err)
		return
	}
	if err := s.persistConfig(); err != nil {
		s.log.Printf("admin: persist config: %v", err)
	}
}

// closeStaleDSHGateways closes the listeners of PCs that are gone (removed,
// or replaced by an import), open pages included.
func (s *Server) closeStaleDSHGateways() {
	if s.opts.Live == nil {
		return
	}
	known := map[string]bool{}
	for _, m := range s.opts.Live.Get().Machines {
		known[m.ID] = true
	}
	s.dshPerPCMu.Lock()
	defer s.dshPerPCMu.Unlock()
	for id, l := range s.dshPerPC {
		if !known[id] {
			l.close()
			delete(s.dshPerPC, id)
		}
	}
}

// DSHGatewayHandler serves the DSH gateway listener: only /pc/{id}/dsh/, behind
// the same Host and Origin guard as the admin listener.
func (s *Server) DSHGatewayHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/pc/{id}/dsh", s.handleDSHProxy)
	mux.HandleFunc("/pc/{id}/dsh/", s.handleDSHProxy)
	mux.HandleFunc("/", http.NotFound)
	return netguard.Guard(mux, netguard.AllowLocal(s.allowedHosts))
}

// end stops the session: its open connections close, idle ones too.
func (ps *dshProxySession) end() {
	ps.cancel()
	if ps.transport != nil {
		ps.transport.CloseIdleConnections()
	}
}

// handleMachineDSHOpen implements POST /api/machines/{id}/dsh/open
// {password?}: a one-time URL on GoProxy (valid dshTicketTTL) that opens the
// PC's dsh web UI signed in. The admin password re-check is the terminal's.
func (s *Server) handleMachineDSHOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	b := s.dshBackend()
	if b == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "remote PCs disabled"})
		return
	}
	id := r.PathValue("id")
	if s.opts.Machines != nil {
		if _, ok := s.opts.Machines.Get(id); !ok {
			machineErr(w, machines.ErrNotFound)
			return
		}
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	password := body.Password
	body.Password = ""
	if !s.requireRecentPassword(w, r, password) {
		return
	}
	port := int(s.dshGatewayPort.Load())
	if port == 0 {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "the DSH gateway is not running (settings.dshGatewayPort); see GoProxy's log"})
		return
	}
	if s.opts.DSHGatewayPerPC {
		var err error
		port, err = s.ensureDSHGatewayListener(id)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
			return
		}
	}
	session := bearer(r.Header.Get("Authorization"))
	if callerOf(r) == callerOperator {
		session = ""
	}
	tok := randomToken(32)
	if tok == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "ticket allocation failed"})
		return
	}
	st := s.dshState()
	now := s.sessions.now()
	st.mu.Lock()
	for t, tk := range st.tickets {
		if now.After(tk.exp) {
			delete(st.tickets, t)
		}
	}
	st.tickets[tok] = dshTicket{session: session, machine: id, exp: now.Add(dshTicketTTL)}
	st.mu.Unlock()
	// The gateway is on the host the caller used for GoProxy, at its port.
	host := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		host = h
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"url":       scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port)) + dshPrefix(id) + "/?gp_ticket=" + url.QueryEscape(tok),
		"expiresIn": int(dshTicketTTL.Seconds()),
	})
}

// redeemDSHTicket consumes a ticket (single use, even when it does not match).
func (s *Server) redeemDSHTicket(tok, machine string) (string, bool) {
	st := s.dshState()
	st.mu.Lock()
	tk, found := st.tickets[tok]
	delete(st.tickets, tok)
	st.mu.Unlock()
	if !found || s.sessions.now().After(tk.exp) || tk.machine != machine {
		return "", false
	}
	if tk.session != "" && !s.sessions.valid(tk.session) {
		return "", false
	}
	return tk.session, true
}

// handleDSHProxy serves /pc/{id}/dsh and everything below it.
func (s *Server) handleDSHProxy(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	prefix := dshPrefix(id)
	b := s.dshBackend()
	if b == nil {
		http.NotFound(w, r)
		return
	}
	if r.URL.Path == prefix {
		http.Redirect(w, r, prefix+"/", http.StatusMovedPermanently)
		return
	}
	// Only this origin's own pages: dsh's Origin check is answered for it
	// below, so another page must not get that far.
	if o := r.Header.Get("Origin"); o != "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		if o != scheme+"://"+r.Host {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
	}
	if tok := r.URL.Query().Get("gp_ticket"); tok != "" {
		s.dshStartSession(w, r, b, id, tok)
		return
	}
	ps := s.dshSessionFrom(r, id)
	if ps == nil {
		s.dshPage(w, r, http.StatusUnauthorized, "Open DSH from GoProxy",
			"This page needs a fresh start from GoProxy: open the PC's page there and press Open DSH.", id)
		return
	}
	// GoProxy's own answer for its DSH plugin; never sent to the PC.
	if strings.TrimPrefix(r.URL.Path, prefix) == dshQuotaPath {
		s.serveDSHQuota(w, r)
		return
	}
	ps.mu.Lock()
	rp := ps.rp
	ps.mu.Unlock()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(ps.ctx, cancel)
	defer stop()
	if (r.Header.Get("Upgrade") != "" || strings.Contains(r.Header.Get("Accept"), "text/event-stream")) && ps.webSession != "" {
		// A websocket or event stream outlives the request checks: watch the
		// login.
		go func() {
			t := time.NewTicker(dshLoginWatch)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if !s.sessions.alive(ps.webSession) {
						cancel()
						return
					}
				}
			}
		}()
	}
	rp.ServeHTTP(w, r.WithContext(ctx))
}

// dshQuotaPath is where GoProxy's DSH plugin reads the quota, under the PC's
// gateway path (core/internal/machines/dshplugin/client.js).
const dshQuotaPath = "/goproxy/quota.json"

// serveDSHQuota answers the quota plugin: the pool meters of the enabled
// accounts (as for opencode's usage), each account's state and bench, and a
// link to the dashboard. No key or reading of a provider goes out.
func (s *Server) serveDSHQuota(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	now := time.Now()
	var windows []usagepool.AccountWindows
	accts := []map[string]any{}
	if s.opts.Registry != nil {
		for _, a := range s.opts.Registry.List() {
			if !a.Enabled {
				continue
			}
			windows = append(windows, usagepool.FromAccount(a, now))
			row := map[string]any{"name": a.Name, "provider": string(a.Provider), "state": string(a.State)}
			if a.CooldownUntil.After(now) {
				row["benchedUntil"] = a.CooldownUntil.UTC().Format(time.RFC3339)
				if a.CooldownReason != "" {
					row["reason"] = a.CooldownReason
				}
			}
			accts = append(accts, row)
		}
	}
	m := usagepool.Pool(windows, now)
	var acctList []accounts.Account
	if s.opts.Registry != nil {
		for _, a := range s.opts.Registry.List() {
			if a.Enabled {
				acctList = append(acctList, a)
			}
		}
	}
	forecast := quotaForecast(acctList, now)
	pool := map[string]any{}
	for _, x := range []struct {
		key string
		m   usagepool.Meter
	}{{"rolling", m.Rolling}, {"weekly", m.Weekly}, {"monthly", m.Monthly}} {
		if !x.m.Present {
			continue
		}
		e := map[string]any{"percent": x.m.Percent, "limited": x.m.Limited}
		if !x.m.ResetsAt.IsZero() {
			e["resetsAt"] = x.m.ResetsAt.UTC().Format(time.RFC3339)
		}
		if f, ok := forecast[x.key].(map[string]any); ok {
			if v, ok := f["fullAt"]; ok {
				e["fullAt"] = v
			}
			if v, ok := f["allOutAt"]; ok {
				e["allOutAt"] = v
			}
		}
		pool[x.key] = e
	}
	out := map[string]any{"pool": pool, "accounts": accts, "updated": now.UTC().Format(time.RFC3339)}
	if s.opts.Live != nil {
		if port := s.opts.Live.Get().Settings.AdminPort; port > 0 {
			host := r.Host
			if h, _, err := net.SplitHostPort(r.Host); err == nil {
				host = h
			}
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			out["dashboard"] = scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port)) + "/#/dashboard"
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// dshLoginWatch is how often an open websocket checks its GoProxy login.
var dshLoginWatch = 30 * time.Second

// dshStartSession turns a ticket into GoProxy's cookie for this PC's path and
// signs in to dsh on GoProxy's side.
func (s *Server) dshStartSession(w http.ResponseWriter, r *http.Request, b dshBackend, id, tok string) {
	webSession, ok := s.redeemDSHTicket(tok, id)
	if !ok {
		s.dshPage(w, r, http.StatusUnauthorized, "This link was already used or is too old",
			"Press Open DSH in GoProxy again.", id)
		return
	}
	listen, err := b.DSHTarget(r.Context(), id)
	if err != nil {
		s.dshPage(w, r, http.StatusBadGateway, "DSH is not reachable", err.Error(), id)
		return
	}
	ps := &dshProxySession{webSession: webSession, machine: id, exp: s.sessions.now().Add(dshProxySessionTTL),
		listen: listen, cookies: map[string]*http.Cookie{}}
	ps.ctx, ps.cancel = context.WithCancel(context.Background())
	ps.transport = dshTransport(b, ps)
	ps.rp = s.dshReverseProxy(b, ps)
	if err := s.dshSignIn(r.Context(), b, ps); err != nil {
		ps.end()
		s.dshPage(w, r, http.StatusBadGateway, "Could not sign in to DSH", err.Error(), id)
		return
	}
	sid := randomToken(32)
	if sid == "" {
		http.Error(w, "session allocation failed", http.StatusInternalServerError)
		return
	}
	st := s.dshState()
	now := s.sessions.now()
	st.mu.Lock()
	for k, old := range st.sessions {
		if now.After(old.exp) {
			old.end()
			delete(st.sessions, k)
		}
	}
	if len(st.sessions) >= dshMaxProxySession {
		var oldest string
		for k, old := range st.sessions {
			if oldest == "" || old.exp.Before(st.sessions[oldest].exp) {
				oldest = k
			}
		}
		st.sessions[oldest].end()
		delete(st.sessions, oldest)
	}
	st.sessions[sid] = ps
	st.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name: dshProxyCookie, Value: sid, Path: dshPrefix(id) + "/",
		MaxAge: int(dshProxySessionTTL.Seconds()), HttpOnly: true, Secure: r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
	})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, dshPrefix(id)+"/", http.StatusSeeOther)
}

// dshSessionFrom returns the live proxy session of the request's cookie for
// this PC; it ends with the GoProxy login it came from.
func (s *Server) dshSessionFrom(r *http.Request, id string) *dshProxySession {
	c, err := r.Cookie(dshProxyCookie)
	if err != nil || c.Value == "" {
		return nil
	}
	st := s.dshState()
	st.mu.Lock()
	ps := st.sessions[c.Value]
	if ps != nil && (ps.machine != id || s.sessions.now().After(ps.exp)) {
		if ps.machine == id {
			ps.end()
			delete(st.sessions, c.Value)
		}
		ps = nil
	}
	st.mu.Unlock()
	if ps == nil {
		return nil
	}
	// alive, not valid: using DSH must not keep an idle GoProxy login going.
	if ps.webSession != "" && !s.sessions.alive(ps.webSession) {
		ps.end()
		st.mu.Lock()
		delete(st.sessions, c.Value)
		st.mu.Unlock()
		return nil
	}
	return ps
}

// endDSHSessions ends the proxy sessions of a GoProxy login (logout).
func (s *Server) endDSHSessions(webSession string) {
	if webSession == "" {
		return
	}
	s.endDSHWhere(func(ps *dshProxySession) bool { return ps.webSession == webSession })
}

// endDSHSessionsExcept ends every proxy session of another login than keep
// (the admin password was changed).
func (s *Server) endDSHSessionsExcept(keep string) {
	s.endDSHWhere(func(ps *dshProxySession) bool { return ps.webSession != keep })
}

func (s *Server) endDSHWhere(match func(*dshProxySession) bool) {
	if s.dshProxy == nil {
		return
	}
	st := s.dshProxy
	st.mu.Lock()
	for k, ps := range st.sessions {
		if match(ps) {
			ps.end()
			delete(st.sessions, k)
		}
	}
	st.mu.Unlock()
}

// dshTransport dials the PC's web UI over SSH, whatever address it is given.
func dshTransport(b dshBackend, ps *dshProxySession) *http.Transport {
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			ps.mu.Lock()
			listen := ps.listen
			ps.mu.Unlock()
			return b.DSHDial(ctx, ps.machine, listen)
		},
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 0,
	}
}

// dshSignIn exchanges the web UI's current login token for dsh's cookie and
// keeps it in the session.
func (s *Server) dshSignIn(ctx context.Context, b dshBackend, ps *dshProxySession) error {
	link, err := b.DSHLoginLink(ctx, ps.machine)
	if err != nil {
		return err
	}
	u, err := url.Parse(link)
	if err != nil || u.Query().Get("token") == "" || u.Host == "" {
		return errors.New("the DSH login link is not usable")
	}
	// The link's address was checked against the PC's current status: use
	// it, not an older one.
	ps.mu.Lock()
	ps.listen = u.Host
	ps.mu.Unlock()
	client := &http.Client{
		Transport:     dshTransport(b, ps),
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	ps.mu.Lock()
	listen := ps.listen
	ps.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listen+"/?"+u.RawQuery, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("could not reach the DSH web UI on the PC")
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
	got := resp.Cookies()
	if resp.StatusCode >= 400 || len(got) == 0 {
		return fmt.Errorf("DSH refused the sign-in (HTTP %d); use Restart web UI on the PC's page", resp.StatusCode)
	}
	ps.mu.Lock()
	for _, c := range got {
		ps.cookies[c.Name] = c
	}
	ps.signIns++
	ps.mu.Unlock()
	return nil
}

const (
	// dshSignInPause is the least time between two sign-ins of a session.
	dshSignInPause = 5 * time.Second
	// dshReplayMax is the largest request body kept to send it a second time.
	dshReplayMax = 1 << 20
)

// errDSHStarting: dsh runs, but GoProxy cannot sign in yet.
var errDSHStarting = errors.New("DSH does not accept GoProxy's sign-in yet")

// dshRoundTripper sends requests to the PC's web UI with dsh's cookies. dsh
// forgets them when it restarts and answers 401: GoProxy then signs in again
// and sends the request once more, so an open page goes on.
type dshRoundTripper struct {
	s  *Server
	b  dshBackend
	ps *dshProxySession
}

func (rt dshRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	body, whole := []byte(nil), req.Body == nil || req.Body == http.NoBody
	if !whole && req.ContentLength > 0 && req.ContentLength <= dshReplayMax {
		var err error
		if body, err = io.ReadAll(req.Body); err != nil {
			return nil, err
		}
		whole = true
	}
	send := func() (*http.Response, int, error) {
		out := req.Clone(req.Context())
		if body != nil {
			// With GetBody the transport also replaces a kept connection that
			// ended in the restart.
			out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
			out.Body, _ = out.GetBody()
		}
		n := rt.ps.address(out)
		resp, err := rt.ps.transport.RoundTrip(out)
		return resp, n, err
	}
	resp, n, err := send()
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	if !rt.s.dshSignInAgain(rt.b, rt.ps, n) || !whole {
		return resp, nil
	}
	_ = resp.Body.Close()
	resp, _, err = send()
	return resp, err
}

// address points a request at dsh with its current cookies. It returns the
// number of the sign-in they are from.
func (ps *dshProxySession) address(out *http.Request) int {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	out.URL.Host, out.Host = ps.listen, ps.listen
	for _, c := range ps.cookies {
		out.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	if out.Header.Get("Origin") != "" {
		out.Header.Set("Origin", "http://"+ps.listen)
	}
	return ps.signIns
}

// dshSignInAgain signs in to dsh after a 401 for a request with the cookies of
// sign-in n. It reports whether there are newer ones to try. A page sends many
// requests at once: the first one signs in, the others wait for it.
func (s *Server) dshSignInAgain(b dshBackend, ps *dshProxySession, n int) bool {
	ps.againMu.Lock()
	defer ps.againMu.Unlock()
	ps.mu.Lock()
	newer := ps.signIns != n
	ps.mu.Unlock()
	if newer {
		return true
	}
	if time.Since(ps.triedAt) < s.dshSignInAgainAfter {
		return false
	}
	ps.triedAt = time.Now()
	ctx, cancel := context.WithTimeout(ps.ctx, 30*time.Second)
	defer cancel()
	return s.dshSignIn(ctx, b, ps) == nil
}

// dshWantsPage reports whether a person's browser asked for a page.
func dshWantsPage(r *http.Request) bool {
	return r.Method == http.MethodGet && r.Header.Get("Upgrade") == "" && strings.Contains(r.Header.Get("Accept"), "text/html")
}

// dshReverseProxy forwards to the PC's web UI: the GoProxy path prefix comes
// off, Host and Origin become the web UI's own, the browser's cookies and
// credentials stay here and dsh's cookies go in their place, and dsh's
// cookies never reach the browser.
func (s *Server) dshReverseProxy(b dshBackend, ps *dshProxySession) *httputil.ReverseProxy {
	prefix := dshPrefix(ps.machine)
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			p := strings.TrimPrefix(pr.In.URL.Path, prefix)
			if p == "" {
				p = "/"
			}
			pr.Out.URL.Path, pr.Out.URL.RawPath = p, ""
			q := pr.Out.URL.Query()
			if q.Has("gp_ticket") {
				q.Del("gp_ticket")
				pr.Out.URL.RawQuery = q.Encode()
			}
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Referer")
		},
		Transport:     dshRoundTripper{s, b, ps}, // address and cookies
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusUnauthorized && dshWantsPage(resp.Request) {
				return errDSHStarting
			}
			now := time.Now()
			ps.mu.Lock()
			for _, c := range resp.Cookies() {
				if c.MaxAge < 0 || (!c.Expires.IsZero() && c.Expires.Before(now)) {
					delete(ps.cookies, c.Name)
				} else {
					ps.cookies[c.Name] = c
				}
			}
			ps.mu.Unlock()
			// dsh's cookies stay with GoProxy, even lines that do not parse;
			// a page of the PC may not claim the gateway's origin for a
			// service worker or clear its data.
			resp.Header.Del("Set-Cookie")
			resp.Header.Del("Service-Worker-Allowed")
			resp.Header.Del("Clear-Site-Data")
			if loc := resp.Header.Get("Location"); loc != "" {
				resp.Header.Set("Location", dshRewriteLocation(loc, ps.listen, prefix))
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			if dshWantsPage(r) {
				w.Header().Set("Refresh", "5")
			}
			title := "DSH is not reachable"
			if errors.Is(err, errDSHStarting) {
				title = "DSH is starting"
			}
			s.dshPage(w, r, http.StatusBadGateway, title,
				"This page tries again every 5 seconds. If DSH does not come back, use Restart web UI on the PC's page in GoProxy.", ps.machine)
		},
	}
}

// dshRewriteLocation maps a redirect of the web UI to GoProxy's path: an
// absolute path or a URL on the web UI's own address gets the prefix;
// relative ones already work under it.
func dshRewriteLocation(loc, listen, prefix string) string {
	u, err := url.Parse(loc)
	if err != nil {
		return prefix + "/"
	}
	if u.IsAbs() {
		if u.Host != listen {
			return loc
		}
		u.Scheme, u.Host = "", ""
	}
	if strings.HasPrefix(u.Path, "/") {
		u.Path = prefix + u.Path
		return u.String()
	}
	return loc
}

// dshPage answers with a small page of GoProxy's own (errors and the sign-in
// hint), linking back to the PC's page.
func (s *Server) dshPage(w http.ResponseWriter, r *http.Request, code int, title, text, id string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	// The gateway listener only serves this PC's DSH path; the admin UI is on
	// its own port (settings.adminPort, default 4881), so link there.
	back := "/#/machines/" + url.PathEscape(id)
	if s.opts.Live != nil {
		if port := s.opts.Live.Get().Settings.AdminPort; port > 0 {
			host := r.Host
			if hh, _, err := net.SplitHostPort(r.Host); err == nil {
				host = hh
			}
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			back = scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port)) + back
		}
	}
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, `<!DOCTYPE html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>%s</title>
<style>body{font:15px system-ui,sans-serif;margin:15vh auto;max-width:34em;padding:0 1em;color:#1e293b}a{color:#1565c0}</style></head>
<body><h2>%s</h2><p>%s</p><p><a href="%s">Back to the PC in GoProxy</a></p></body></html>`,
		html.EscapeString(title), html.EscapeString(title), html.EscapeString(text), html.EscapeString(back))
}
