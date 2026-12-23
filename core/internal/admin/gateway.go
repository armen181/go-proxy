package admin

// Pages of a Remote PC that GoProxy shows on ports of its own: the PC's
// DeepSeek Harness (dshproxy.go) and its apps (pcapps.go). Every page has its
// own port and so its own origin: it can read neither the admin UI's login in
// localStorage nor another page. The browser gets in with a one-time ticket
// from the admin API, which becomes a cookie of that page alone, and gets out
// with the GoProxy login the ticket came from.

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

const (
	pageTicketTTL   = 60 * time.Second
	pageSessionTTL  = 12 * time.Hour
	maxPageSessions = 64
	// gatewayPorts is how many ports from the gateway's base on GoProxy uses:
	// one for each PC's DSH and for each app.
	gatewayPorts = 128
)

// pageLoginWatch is how often an open websocket checks its GoProxy login.
var pageLoginWatch = 30 * time.Second

// pageKey names a page: a PC's DSH, or with app one of its apps.
type pageKey struct{ machine, app string }

type pageTicket struct {
	session string
	page    pageKey
	exp     time.Time
}

// pageSession is one browser's way into one page.
type pageSession struct {
	page       pageKey
	webSession string
	exp        time.Time
	transport  *http.Transport
	https      bool // the browser came over https

	// ctx ends with the session (logout): open connections close with it.
	ctx    context.Context
	cancel context.CancelFunc

	dsh dshLogin // for a DSH page
}

type pageState struct {
	mu       sync.Mutex
	tickets  map[string]pageTicket
	sessions map[string]*pageSession
}

func (s *Server) pages() *pageState {
	s.pageOnce.Do(func() {
		s.pageStore = &pageState{tickets: map[string]pageTicket{}, sessions: map[string]*pageSession{}}
	})
	return s.pageStore
}

// ---- ports ----

// SetDSHGateway records the port the DSH gateway listens on (0 = none);
// with DSHGatewayPerPC it is the first port the pages' listeners try.
func (s *Server) SetDSHGateway(port int) { s.gatewayBase.Store(int32(port)) }

type gatewayListener struct {
	port   int
	server *http.Server
	ln     net.Listener
}

// close frees the port and ends the open pages. The listener is closed on its
// own too: the server does not know it before Serve has started.
func (l *gatewayListener) close() {
	_ = l.server.Close()
	_ = l.ln.Close()
}

// CloseDSHGateways closes the pages' listeners and their connections. An open
// DSH page keeps a stream open and connects again, so nothing is awaited.
func (s *Server) CloseDSHGateways() {
	s.gatewayMu.Lock()
	listeners := s.gateways
	s.gateways = nil
	s.gatewayMu.Unlock()
	for _, l := range listeners {
		l.close()
	}
}

// gatewayPortsOf are the ports the pages have been given.
func gatewayPortsOf(c *config.Config) map[pageKey]int {
	ports := map[pageKey]int{}
	for _, m := range c.Machines {
		ports[pageKey{machine: m.ID}] = m.DSHGatewayPort
		for _, a := range m.Apps {
			ports[pageKey{m.ID, a.ID}] = a.GatewayPort
		}
	}
	return ports
}

// StartDSHGateways opens the ports of the pages that have one, so a tab that
// is still open works again after a restart. A busy port is only logged: the
// next Open then moves the page to a free one.
func (s *Server) StartDSHGateways() {
	base := int(s.gatewayBase.Load())
	if base <= 0 || s.opts.Live == nil {
		return
	}
	s.gatewayMu.Lock()
	defer s.gatewayMu.Unlock()
	for page, port := range gatewayPortsOf(s.opts.Live.Get()) {
		if port < base || port >= base+gatewayPorts || s.gateways[page] != nil {
			continue
		}
		if err := s.listenGateway(page, port); err != nil {
			s.log.Printf("WARN gateway port %d of PC %s: %v (the next Open will use another port)", port, page.machine, err)
		}
	}
}

// ensureGateway returns the port of a page's own listener and starts it when it
// is not running. The page keeps its port (stored with the PC); a new one is
// the first free port from the gateway's base on that belongs to no other page.
func (s *Server) ensureGateway(page pageKey) (int, error) {
	base := int(s.gatewayBase.Load())
	if base <= 0 {
		return 0, errors.New("the DSH gateway is not running (settings.dshGatewayPort)")
	}
	s.gatewayMu.Lock()
	defer s.gatewayMu.Unlock()
	if l, ok := s.gateways[page]; ok {
		return l.port, nil
	}
	own, taken := 0, map[int]bool{}
	if s.opts.Live != nil {
		for p, port := range gatewayPortsOf(s.opts.Live.Get()) {
			switch {
			case p != page:
				taken[port] = true
			case port >= base && port < base+gatewayPorts:
				own = port
			}
		}
	}
	ports := make([]int, 0, gatewayPorts+1)
	if own != 0 {
		ports = append(ports, own)
	}
	for port := base; port < base+gatewayPorts && port <= 65535; port++ {
		if port != own && !taken[port] {
			ports = append(ports, port)
		}
	}
	lastErr := errors.New("no free port")
	for _, port := range ports {
		if err := s.listenGateway(page, port); err != nil {
			lastErr = err
			continue
		}
		if port != own {
			s.storeGatewayPort(page, port)
		}
		return port, nil
	}
	return 0, fmt.Errorf("could not open a port of GoProxy for this page: %w", lastErr)
}

// listenGateway starts the listener of one page. s.gatewayMu is held.
func (s *Server) listenGateway(page pageKey, port int) error {
	bind := s.opts.DSHGatewayBind
	if bind == "" {
		bind = "127.0.0.1"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(bind, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	h := s.DSHGatewayHandlerFor(page.machine)
	if page.app != "" {
		h = s.appGatewayHandler(page)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	if s.gateways == nil {
		s.gateways = make(map[pageKey]*gatewayListener)
	}
	s.gateways[page] = &gatewayListener{port: port, server: srv, ln: ln}
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// storeGatewayPort keeps a page's port in the config. A failed save is only
// logged: the port works now, it may just change at the next start.
func (s *Server) storeGatewayPort(page pageKey, port int) {
	if s.opts.Live == nil {
		return
	}
	if _, err := s.opts.Live.Update(func(c *config.Config) error {
		for i := range c.Machines {
			m := &c.Machines[i]
			switch {
			case m.ID != page.machine:
			case page.app == "":
				m.DSHGatewayPort = port
			default:
				for j := range m.Apps {
					if m.Apps[j].ID == page.app {
						m.Apps[j].GatewayPort = port
					}
				}
			}
		}
		return nil
	}); err != nil {
		s.log.Printf("WARN gateway port of PC %s: %v", page.machine, err)
		return
	}
	if err := s.persistConfig(); err != nil {
		s.log.Printf("admin: persist config: %v", err)
	}
}

// closeStaleGateways closes the listeners of pages that are gone (removed, or
// replaced by an import), open pages included.
func (s *Server) closeStaleGateways() {
	if s.opts.Live == nil {
		return
	}
	known := gatewayPortsOf(s.opts.Live.Get())
	s.gatewayMu.Lock()
	for page, l := range s.gateways {
		if _, ok := known[page]; !ok {
			l.close()
			delete(s.gateways, page)
		}
	}
	s.gatewayMu.Unlock()
	s.endPagesWhere(func(ps *pageSession) bool { _, ok := known[ps.page]; return !ok })
}

// ---- tickets and sessions ----

// openPage answers POST …/open {password?}: a one-time URL (valid
// pageTicketTTL) that opens the page, signed in, at path. The admin password
// re-check is the terminal's.
func (s *Server) openPage(w http.ResponseWriter, r *http.Request, page pageKey, path string) {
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
	port := int(s.gatewayBase.Load())
	if port == 0 {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "the DSH gateway is not running (settings.dshGatewayPort); see GoProxy's log"})
		return
	}
	if s.opts.DSHGatewayPerPC || page.app != "" {
		var err error
		if port, err = s.ensureGateway(page); err != nil {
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
	st := s.pages()
	now := s.sessions.now()
	st.mu.Lock()
	for t, tk := range st.tickets {
		if now.After(tk.exp) {
			delete(st.tickets, t)
		}
	}
	st.tickets[tok] = pageTicket{session: session, page: page, exp: now.Add(pageTicketTTL)}
	st.mu.Unlock()
	// The page is on the host the caller used for GoProxy, at its own port.
	host := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		host = h
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"url":       schemeOf(r) + "://" + net.JoinHostPort(host, strconv.Itoa(port)) + path + "?gp_ticket=" + url.QueryEscape(tok),
		"expiresIn": int(pageTicketTTL.Seconds()),
	})
}

func schemeOf(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// ownOrigin refuses a request that a page of another origin sent: the page's
// own Origin check is answered for it, so another page must not get that far.
func ownOrigin(w http.ResponseWriter, r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" && o != schemeOf(r)+"://"+r.Host {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return false
	}
	return true
}

// redeemPageTicket consumes a ticket (single use, even when it does not match).
func (s *Server) redeemPageTicket(tok string, page pageKey) (string, bool) {
	st := s.pages()
	st.mu.Lock()
	tk, found := st.tickets[tok]
	delete(st.tickets, tok)
	st.mu.Unlock()
	if !found || s.sessions.now().After(tk.exp) || tk.page != page {
		return "", false
	}
	if tk.session != "" && !s.sessions.valid(tk.session) {
		return "", false
	}
	return tk.session, true
}

func (s *Server) newPageSession(page pageKey, webSession string) *pageSession {
	ps := &pageSession{page: page, webSession: webSession, exp: s.sessions.now().Add(pageSessionTTL)}
	ps.ctx, ps.cancel = context.WithCancel(context.Background())
	return ps
}

// startPage gives the browser the cookie of a new session and sends it to the
// page without the ticket in the address.
func (s *Server) startPage(w http.ResponseWriter, r *http.Request, ps *pageSession, cookie, path string, sameSite http.SameSite) {
	ps.https = r.TLS != nil
	sid := randomToken(32)
	if sid == "" {
		ps.end()
		http.Error(w, "session allocation failed", http.StatusInternalServerError)
		return
	}
	st := s.pages()
	now := s.sessions.now()
	st.mu.Lock()
	for k, old := range st.sessions {
		if now.After(old.exp) {
			old.end()
			delete(st.sessions, k)
		}
	}
	if len(st.sessions) >= maxPageSessions {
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
		Name: cookie, Value: sid, Path: path,
		MaxAge: int(pageSessionTTL.Seconds()), HttpOnly: true, Secure: r.TLS != nil,
		SameSite: sameSite,
	})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, path, http.StatusSeeOther)
}

// pageSessionFrom returns the live session of the request's cookie for this
// page; it ends with the GoProxy login it came from.
func (s *Server) pageSessionFrom(r *http.Request, cookie string, page pageKey) *pageSession {
	c, err := r.Cookie(cookie)
	if err != nil || c.Value == "" {
		return nil
	}
	st := s.pages()
	st.mu.Lock()
	defer st.mu.Unlock()
	ps := st.sessions[c.Value]
	if ps == nil || ps.page != page {
		return nil
	}
	// alive, not valid: using the page must not keep an idle GoProxy login going.
	if s.sessions.now().After(ps.exp) || ps.webSession != "" && !s.sessions.alive(ps.webSession) {
		ps.end()
		delete(st.sessions, c.Value)
		return nil
	}
	return ps
}

// end stops the session: its open connections close, idle ones too.
func (ps *pageSession) end() {
	ps.cancel()
	if ps.transport != nil {
		ps.transport.CloseIdleConnections()
	}
}

// endPages ends the pages of a GoProxy login (logout).
func (s *Server) endPages(webSession string) {
	if webSession == "" {
		return
	}
	s.endPagesWhere(func(ps *pageSession) bool { return ps.webSession == webSession })
}

// endPagesExcept ends every page of another login than keep (the admin password
// was changed).
func (s *Server) endPagesExcept(keep string) {
	s.endPagesWhere(func(ps *pageSession) bool { return ps.webSession != keep })
}

func (s *Server) endPagesWhere(match func(*pageSession) bool) {
	st := s.pages()
	st.mu.Lock()
	defer st.mu.Unlock()
	for k, ps := range st.sessions {
		if match(ps) {
			ps.end()
			delete(st.sessions, k)
		}
	}
}

// servePage runs h for a request of the session and stops it with the session.
func (s *Server) servePage(w http.ResponseWriter, r *http.Request, ps *pageSession, h http.Handler) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(ps.ctx, cancel)
	defer stop()
	if (r.Header.Get("Upgrade") != "" || strings.Contains(r.Header.Get("Accept"), "text/event-stream")) && ps.webSession != "" {
		// A websocket or event stream outlives the request checks: watch the
		// login.
		go func() {
			t := time.NewTicker(pageLoginWatch)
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
	h.ServeHTTP(w, r.WithContext(ctx))
}

// ---- GoProxy's own pages ----

// wantsPage reports whether a person's browser asked for a page.
func wantsPage(r *http.Request) bool {
	return r.Method == http.MethodGet && r.Header.Get("Upgrade") == "" && strings.Contains(r.Header.Get("Accept"), "text/html")
}

// gatewayPage answers with a small page of GoProxy's own (errors and the sign-in
// hint), linking back to the PC's page.
func (s *Server) gatewayPage(w http.ResponseWriter, r *http.Request, code int, title, text, id string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	// This port only serves the one page; the admin UI is on its own port
	// (settings.adminPort, default 4881), so link there.
	back := "/#/machines/" + url.PathEscape(id)
	if s.opts.Live != nil {
		if port := s.opts.Live.Get().Settings.AdminPort; port > 0 {
			host := r.Host
			if hh, _, err := net.SplitHostPort(r.Host); err == nil {
				host = hh
			}
			back = schemeOf(r) + "://" + net.JoinHostPort(host, strconv.Itoa(port)) + back
		}
	}
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, `<!DOCTYPE html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>%s</title>
<style>body{font:15px system-ui,sans-serif;margin:15vh auto;max-width:34em;padding:0 1em;color:#1e293b}a{color:#1565c0}</style></head>
<body><h2>%s</h2><p>%s</p><p><a href="%s">Back to the PC in GoProxy</a></p></body></html>`,
		html.EscapeString(title), html.EscapeString(title), html.EscapeString(text), html.EscapeString(back))
}
