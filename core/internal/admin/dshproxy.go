package admin

// DeepSeek Harness (dsh) web UI through GoProxy: /pc/{id}/dsh/ on the PC's own
// gateway port (gateway.go) serves the PC's dsh web UI over GoProxy's SSH
// connection to the PC. GoProxy signs in to dsh itself (the token from the PC,
// dsh's cookie kept here), so the browser holds only GoProxy's cookie for that
// path, given in exchange for a one-time ticket from
// POST /api/machines/{id}/dsh/open. That path is the same site as GoProxy's
// page, so dsh's SameSite=Strict cookie never gets in the way, and the web UI
// can stay on the PC's loopback.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/netguard"
	"github.com/goproxy/goproxy-core/internal/usagepool"
)

const dshProxyCookie = "gp_dsh"

// dshLogin is GoProxy's login at a PC's dsh, for one page session.
type dshLogin struct {
	mu      sync.Mutex
	listen  string
	cookies map[string]*http.Cookie // dsh's own cookies, never sent to the browser
	signIns int                     // counts the sign-ins to dsh
	rp      *httputil.ReverseProxy

	againMu sync.Mutex // one sign-in at a time
	triedAt time.Time  // the last try of dshSignInAgain
}

// dshBackend is what the proxy needs from the Remote PCs (tests fake it).
type dshBackend interface {
	DSHLoginLink(ctx context.Context, id string) (string, error)
	DSHTarget(ctx context.Context, id string) (string, error)
	DSHDial(ctx context.Context, id, listen string) (net.Conn, error)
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

// DSHGatewayHandlerFor serves only one PC's DSH on its own origin (port).
func (s *Server) DSHGatewayHandlerFor(id string) http.Handler {
	h := func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != id {
			http.NotFound(w, r)
			return
		}
		s.handleDSHProxy(w, r)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/pc/{id}/dsh", h)
	mux.HandleFunc("/pc/{id}/dsh/", h)
	mux.HandleFunc("/", http.NotFound)
	return netguard.Guard(mux, netguard.AllowLocal(s.allowedHosts))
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

// handleMachineDSHOpen implements POST /api/machines/{id}/dsh/open
// {password?}: a one-time URL on GoProxy (valid pageTicketTTL) that opens the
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
	s.openPage(w, r, pageKey{machine: id}, dshPrefix(id)+"/")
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
	if !ownOrigin(w, r) {
		return
	}
	if tok := r.URL.Query().Get("gp_ticket"); tok != "" {
		s.dshStartSession(w, r, b, id, tok)
		return
	}
	ps := s.pageSessionFrom(r, dshProxyCookie, pageKey{machine: id})
	if ps == nil {
		s.gatewayPage(w, r, http.StatusUnauthorized, "Open DSH from GoProxy",
			"This page needs a fresh start from GoProxy: open the PC's page there and press Open DSH.", id)
		return
	}
	// GoProxy's own answer for its DSH plugin; never sent to the PC.
	if strings.TrimPrefix(r.URL.Path, prefix) == dshQuotaPath {
		s.serveDSHQuota(w, r)
		return
	}
	ps.dsh.mu.Lock()
	rp := ps.dsh.rp
	ps.dsh.mu.Unlock()
	s.servePage(w, r, ps, rp)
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

// dshStartSession turns a ticket into GoProxy's cookie for this PC's path and
// signs in to dsh on GoProxy's side.
func (s *Server) dshStartSession(w http.ResponseWriter, r *http.Request, b dshBackend, id, tok string) {
	webSession, ok := s.redeemPageTicket(tok, pageKey{machine: id})
	if !ok {
		s.gatewayPage(w, r, http.StatusUnauthorized, "This link was already used or is too old",
			"Press Open DSH in GoProxy again.", id)
		return
	}
	listen, err := b.DSHTarget(r.Context(), id)
	if err != nil {
		s.gatewayPage(w, r, http.StatusBadGateway, "DSH is not reachable", err.Error(), id)
		return
	}
	ps := s.newPageSession(pageKey{machine: id}, webSession)
	ps.dsh.listen, ps.dsh.cookies = listen, map[string]*http.Cookie{}
	ps.transport = dshTransport(b, ps)
	ps.dsh.rp = s.dshReverseProxy(b, ps)
	if err := s.dshSignIn(r.Context(), b, ps); err != nil {
		ps.end()
		s.gatewayPage(w, r, http.StatusBadGateway, "Could not sign in to DSH", err.Error(), id)
		return
	}
	s.startPage(w, r, ps, dshProxyCookie, dshPrefix(id)+"/", http.SameSiteStrictMode)
}

// dshTransport dials the PC's web UI over SSH, whatever address it is given.
func dshTransport(b dshBackend, ps *pageSession) *http.Transport {
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			ps.dsh.mu.Lock()
			listen := ps.dsh.listen
			ps.dsh.mu.Unlock()
			return b.DSHDial(ctx, ps.page.machine, listen)
		},
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 0,
	}
}

// dshSignIn exchanges the web UI's current login token for dsh's cookie and
// keeps it in the session.
func (s *Server) dshSignIn(ctx context.Context, b dshBackend, ps *pageSession) error {
	link, err := b.DSHLoginLink(ctx, ps.page.machine)
	if err != nil {
		return err
	}
	u, err := url.Parse(link)
	if err != nil || u.Query().Get("token") == "" || u.Host == "" {
		return errors.New("the DSH login link is not usable")
	}
	// The link's address was checked against the PC's current status: use
	// it, not an older one.
	ps.dsh.mu.Lock()
	ps.dsh.listen = u.Host
	ps.dsh.mu.Unlock()
	client := &http.Client{
		Transport:     dshTransport(b, ps),
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	ps.dsh.mu.Lock()
	listen := ps.dsh.listen
	ps.dsh.mu.Unlock()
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
	ps.dsh.mu.Lock()
	for _, c := range got {
		ps.dsh.cookies[c.Name] = c
	}
	ps.dsh.signIns++
	ps.dsh.mu.Unlock()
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
	ps *pageSession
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
func (ps *pageSession) address(out *http.Request) int {
	ps.dsh.mu.Lock()
	defer ps.dsh.mu.Unlock()
	out.URL.Host, out.Host = ps.dsh.listen, ps.dsh.listen
	for _, c := range ps.dsh.cookies {
		out.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	if out.Header.Get("Origin") != "" {
		out.Header.Set("Origin", "http://"+ps.dsh.listen)
	}
	return ps.dsh.signIns
}

// dshSignInAgain signs in to dsh after a 401 for a request with the cookies of
// sign-in n. It reports whether there are newer ones to try. A page sends many
// requests at once: the first one signs in, the others wait for it.
func (s *Server) dshSignInAgain(b dshBackend, ps *pageSession, n int) bool {
	ps.dsh.againMu.Lock()
	defer ps.dsh.againMu.Unlock()
	ps.dsh.mu.Lock()
	newer := ps.dsh.signIns != n
	ps.dsh.mu.Unlock()
	if newer {
		return true
	}
	if time.Since(ps.dsh.triedAt) < s.dshSignInAgainAfter {
		return false
	}
	ps.dsh.triedAt = time.Now()
	ctx, cancel := context.WithTimeout(ps.ctx, 30*time.Second)
	defer cancel()
	return s.dshSignIn(ctx, b, ps) == nil
}

// dshReverseProxy forwards to the PC's web UI: the GoProxy path prefix comes
// off, Host and Origin become the web UI's own, the browser's cookies and
// credentials stay here and dsh's cookies go in their place, and dsh's
// cookies never reach the browser.
func (s *Server) dshReverseProxy(b dshBackend, ps *pageSession) *httputil.ReverseProxy {
	prefix := dshPrefix(ps.page.machine)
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
			if resp.StatusCode == http.StatusUnauthorized && wantsPage(resp.Request) {
				return errDSHStarting
			}
			now := time.Now()
			ps.dsh.mu.Lock()
			for _, c := range resp.Cookies() {
				if c.MaxAge < 0 || (!c.Expires.IsZero() && c.Expires.Before(now)) {
					delete(ps.dsh.cookies, c.Name)
				} else {
					ps.dsh.cookies[c.Name] = c
				}
			}
			ps.dsh.mu.Unlock()
			// dsh's cookies stay with GoProxy, even lines that do not parse;
			// a page of the PC may not claim the gateway's origin for a
			// service worker or clear its data.
			resp.Header.Del("Set-Cookie")
			resp.Header.Del("Service-Worker-Allowed")
			resp.Header.Del("Clear-Site-Data")
			if loc := resp.Header.Get("Location"); loc != "" {
				resp.Header.Set("Location", dshRewriteLocation(loc, ps.dsh.listen, prefix))
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			if wantsPage(r) {
				w.Header().Set("Refresh", "5")
			}
			title := "DSH is not reachable"
			if errors.Is(err, errDSHStarting) {
				title = "DSH is starting"
			}
			s.gatewayPage(w, r, http.StatusBadGateway, title,
				"This page tries again every 5 seconds. If DSH does not come back, use Restart web UI on the PC's page in GoProxy.", ps.page.machine)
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
