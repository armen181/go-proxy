package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/upstream"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/machines"
)

// fakeDSH is a dsh web UI as measured on a real one: the login token is
// exchanged at GET /?token=… for a SameSite=Strict cookie and a 303 to ./,
// other Host names get 403, and without the cookie the page is 401.
type fakeDSH struct {
	srv    *httptest.Server
	listen string
	mu     sync.Mutex
	seen   []http.Header
	// restarts changes the login token and forgets the cookies, as a restart
	// of dsh does. signIns counts the exchanged tokens. down makes GoProxy's
	// connections fail; noLink keeps the login link back.
	restarts, signIns int
	down, noLink      bool
}

// restart is dsh stopping and starting again.
func (f *fakeDSH) restart() {
	f.mu.Lock()
	f.restarts++
	f.mu.Unlock()
	f.srv.CloseClientConnections()
	time.Sleep(20 * time.Millisecond) // a real start takes seconds: GoProxy sees the end first
}

// now is s as it is since the last restart.
func (f *fakeDSH) now(s string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.restarts == 0 {
		return s
	}
	return s + strconv.Itoa(f.restarts)
}

func (f *fakeDSH) set(fn func()) { f.mu.Lock(); defer f.mu.Unlock(); fn() }

func newFakeDSH(t *testing.T) *fakeDSH {
	t.Helper()
	f := &fakeDSH{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.seen = append(f.seen, r.Header.Clone())
		f.mu.Unlock()
		if r.Host != f.listen {
			http.Error(w, "host not allowed", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/" && r.URL.Query().Get("token") != "" {
			if r.URL.Query().Get("token") != f.now("good") {
				http.Error(w, "bad token", http.StatusUnauthorized)
				return
			}
			f.set(func() { f.signIns++ })
			http.SetCookie(w, &http.Cookie{Name: "dsh-auth-x", Value: f.now("v1"), Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
			http.Redirect(w, r, "./", http.StatusSeeOther)
			return
		}
		if c, err := r.Cookie("dsh-auth-x"); err != nil || (c.Value != f.now("v1") && c.Value != f.now("v2")) {
			http.Error(w, "connect to this host", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/remote.mux":
			c, err := websocket.Accept(w, r, nil) // checks Origin against Host
			if err != nil {
				return
			}
			defer c.CloseNow()
			for {
				typ, msg, err := c.Read(r.Context())
				if err != nil {
					return
				}
				_ = c.Write(r.Context(), typ, append([]byte("echo:"), msg...))
			}
		case "/echo":
			_, _ = io.Copy(w, r.Body)
		case "/redirect-abs":
			http.Redirect(w, r, "/inner", http.StatusFound)
		default:
			// dsh renews its cookie on the way.
			http.SetCookie(w, &http.Cookie{Name: "dsh-auth-x", Value: f.now("v2"), Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
			_, _ = io.WriteString(w, `<!DOCTYPE html><html><head><base href="./"><title>DeepSeek Harness</title></head></html>`)
		}
	}))
	f.listen = f.srv.Listener.Addr().String()
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeDSH) lastHeader() http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seen[len(f.seen)-1]
}

// DSHLoginLink, DSHTarget and DSHDial fake the Remote PCs side.
func (f *fakeDSH) DSHLoginLink(context.Context, string) (string, error) {
	f.mu.Lock()
	no := f.noLink
	f.mu.Unlock()
	if no {
		return "", errors.New("the DSH web UI has not printed its login link yet")
	}
	return "http://" + f.listen + "/?token=" + f.now("good"), nil
}
func (f *fakeDSH) DSHTarget(context.Context, string) (string, error) { return f.listen, nil }
func (f *fakeDSH) DSHDial(ctx context.Context, _, listen string) (net.Conn, error) {
	f.mu.Lock()
	down := f.down
	f.mu.Unlock()
	if down {
		return nil, errors.New("connection refused")
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", listen)
}

type dshProxyFixture struct {
	*termFixture
	srv *Server
	dsh *fakeDSH
	gw  *httptest.Server // the DSH gateway listener
}

func newDSHProxyFixture(t *testing.T) *dshProxyFixture {
	t.Helper()
	cfg := config.New()
	seedTestAdminAuth(t, cfg)
	cfg.Machines = []config.Machine{{ID: "pc1", Name: "i5", Host: "127.0.0.1", Port: 22, User: "u"}, {ID: "pc2", Name: "other", Host: "127.0.0.1", Port: 22, User: "u"}}
	live := config.NewLiveConfig(cfg)
	ms := machines.New(machines.Options{Live: live, Comment: "goproxy@test"})
	cfg.Accounts = []config.Account{
		{ID: "a1", Name: "Work", Key: "sk-test-a1", Enabled: true, Provider: config.ProviderOpenCode},
		{ID: "a2", Name: "second", Key: "sk-test-a2", Enabled: true, Provider: config.ProviderOpenCode},
	}
	reg := accounts.NewRegistry(upstream.New("http://127.0.0.1:1"), nil)
	reg.ApplyConfig(cfg)
	soon := time.Now().Add(2 * time.Hour)
	reg.ApplyUsage("a1", quota.Usage{
		Rolling: quota.Window{Status: "ok", Percent: 40, ResetsAt: soon},
		Weekly:  quota.Window{Status: "ok", Percent: 60, ResetsAt: soon.Add(48 * time.Hour)},
	})
	reg.ApplyUsage("a2", quota.Usage{
		Rolling: quota.Window{Status: "ok", Percent: 20, ResetsAt: soon},
		Weekly:  quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: soon.Add(72 * time.Hour)},
	})
	srv := New(Options{Token: testToken, Live: live, Machines: ms, Registry: reg, Version: "test"})
	clk := &fakeClock{t: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)}
	srv.sessions.clock = clk.Now
	f := &dshProxyFixture{termFixture: &termFixture{live: live, clock: clk, svc: ms}, srv: srv, dsh: newFakeDSH(t)}
	srv.dshTestBackend = f.dsh
	f.ts = httptest.NewServer(srv.Handler())
	t.Cleanup(f.ts.Close)
	f.gw = httptest.NewServer(srv.DSHGatewayHandler())
	t.Cleanup(f.gw.Close)
	_, port, _ := net.SplitHostPort(f.gw.Listener.Addr().String())
	n, _ := strconv.Atoi(port)
	srv.SetDSHGateway(n)
	return f
}

// open asks for the one-time URL with a web login.
// The error page on the gateway must link to the admin UI's origin (the
// gateway listener only serves /pc/{id}/dsh/).
func TestDSHErrorPageLinksToAdminOrigin(t *testing.T) {
	f := newDSHProxyFixture(t)
	code, body := get(t, browser(t), f.gw.URL+"/pc/pc1/dsh/")
	if code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", code)
	}
	want := "http://127.0.0.1:" + strconv.Itoa(config.DefaultAdminPort) + "/#/machines/pc1"
	if !strings.Contains(body, `href="`+want+`"`) {
		t.Fatalf("back link missing %q:\n%s", want, body)
	}
	if strings.Contains(body, `href="/#/machines/`) {
		t.Fatalf("back link uses the gateway origin, which 404s:\n%s", body)
	}
}

func (f *dshProxyFixture) open(t *testing.T, id, session string) string {
	t.Helper()
	code, out := f.call(t, http.MethodPost, "/api/machines/"+id+"/dsh/open", session, nil)
	if code != http.StatusOK {
		t.Fatalf("dsh/open = %d %v", code, out)
	}
	u, _ := out["url"].(string)
	if !strings.HasPrefix(u, f.gw.URL+"/pc/"+id+"/dsh/?gp_ticket=") {
		t.Fatalf("url %q, want the gateway %s", u, f.gw.URL)
	}
	return u
}

func browser(t *testing.T) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, Timeout: 10 * time.Second}
}

func get(t *testing.T, c *http.Client, u string) (int, string) {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// Open DSH through GoProxy: the ticket gives GoProxy's cookie for the PC's
// path, GoProxy signs in to dsh itself, and the page loads at once (no
// SameSite reload). dsh's cookie and token never reach the browser; the
// browser's GoProxy cookie and credentials never reach dsh.
func TestDSHProxyOpensSignedIn(t *testing.T) {
	f := newDSHProxyFixture(t)
	session := f.passwordLogin(t)
	b := browser(t)
	code, body := get(t, b, f.open(t, "pc1", session))
	if code != http.StatusOK || !strings.Contains(body, "DeepSeek Harness") {
		t.Fatalf("page = %d %q", code, body)
	}
	base, _ := url.Parse(f.gw.URL + "/pc/pc1/dsh/")
	cookies := b.Jar.Cookies(base)
	if len(cookies) != 1 || cookies[0].Name != dshProxyCookie {
		t.Fatalf("browser cookies %v, want only GoProxy's", cookies)
	}
	// The renewed dsh cookie stays with GoProxy and is the one sent next.
	if code, _ := get(t, b, f.gw.URL+"/pc/pc1/dsh/"); code != http.StatusOK || len(b.Jar.Cookies(base)) != 1 {
		t.Fatalf("second page = %d, browser cookies %v", code, b.Jar.Cookies(base))
	}
	if got := f.dsh.lastHeader().Get("Cookie"); !strings.Contains(got, "dsh-auth-x=v2") {
		t.Fatalf("renewed dsh cookie not used: %q", got)
	}
	if other, _ := url.Parse(f.gw.URL + "/api/state"); len(b.Jar.Cookies(other)) != 0 {
		t.Fatal("GoProxy's DSH cookie is sent outside the PC's path")
	}
	h := f.dsh.lastHeader()
	if got := h.Get("Cookie"); !strings.Contains(got, "dsh-auth-x=v") || strings.Contains(got, dshProxyCookie) {
		t.Fatalf("cookie sent to dsh: %q", got)
	}
	if h.Get("Authorization") != "" {
		t.Fatal("a GoProxy credential reached dsh")
	}

	// Redirects to an absolute path stay under GoProxy's path.
	nr := &http.Client{Jar: b.Jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := nr.Get(f.gw.URL + "/pc/pc1/dsh/redirect-abs")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if loc := resp.Header.Get("Location"); loc != "/pc/pc1/dsh/inner" {
		t.Fatalf("Location %q", loc)
	}

	// dsh's live connection works through GoProxy, Origin rewritten.
	hdr := http.Header{"Origin": {f.gw.URL}}
	for _, c := range cookies {
		hdr.Add("Cookie", c.Name+"="+c.Value)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.gw.URL, "http")+"/pc/pc1/dsh/api/remote.mux", &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("websocket: %v", err)
	}
	defer ws.CloseNow()
	if err := ws.Write(ctx, websocket.MessageText, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := ws.Read(ctx); err != nil || string(msg) != "echo:hi" {
		t.Fatalf("websocket read %q %v", msg, err)
	}

	// Logout ends it: the page and the open websocket.
	if code, _ := f.call(t, http.MethodPost, "/api/auth/logout", session, nil); code != http.StatusOK {
		t.Fatalf("logout = %d", code)
	}
	rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer rcancel()
	if _, _, err := ws.Read(rctx); err == nil || rctx.Err() != nil {
		t.Fatalf("the websocket stayed open after logout (err %v)", err)
	}
	if code, _ := get(t, b, f.gw.URL+"/pc/pc1/dsh/"); code != http.StatusUnauthorized {
		t.Fatalf("after logout = %d, want 401", code)
	}
}

// Tickets are single use, bound to the PC, and short-lived; a page without
// GoProxy's cookie is refused.
func TestDSHProxyTicketRules(t *testing.T) {
	f := newDSHProxyFixture(t)
	session := f.passwordLogin(t)
	if code, _ := get(t, browser(t), f.gw.URL+"/pc/pc1/dsh/"); code != http.StatusUnauthorized {
		t.Fatalf("no cookie = %d, want 401", code)
	}
	u := f.open(t, "pc1", session)
	if code, _ := get(t, browser(t), strings.Replace(u, "/pc/pc1/", "/pc/pc2/", 1)); code != http.StatusUnauthorized {
		t.Fatalf("ticket used for another PC = %d, want 401", code)
	}
	if code, _ := get(t, browser(t), u); code != http.StatusUnauthorized {
		t.Fatalf("ticket used twice = %d, want 401", code)
	}
	u = f.open(t, "pc1", session)
	f.clock.Advance(pageTicketTTL + time.Second)
	if code, _ := get(t, browser(t), u); code != http.StatusUnauthorized {
		t.Fatalf("old ticket = %d, want 401", code)
	}
}

// Opening needs the web login (not a device token) and, after 10 minutes,
// the admin password again, as the terminal does.
func TestDSHProxyOpenAuth(t *testing.T) {
	f := newDSHProxyFixture(t)
	session := f.passwordLogin(t)
	f.clock.Advance(11 * time.Minute)
	code, out := f.call(t, http.MethodPost, "/api/machines/pc1/dsh/open", session, nil)
	if code != http.StatusUnauthorized || out["error"] != "password required" {
		t.Fatalf("stale login = %d %v, want 401 password required", code, out)
	}
	code, _ = f.call(t, http.MethodPost, "/api/machines/pc1/dsh/open", session, map[string]any{"password": testAdminPassword})
	if code != http.StatusOK {
		t.Fatalf("with the password = %d", code)
	}
	_, devTok := createAPIToken(t, f.ts.URL, "phone")
	if code, _ := f.call(t, http.MethodPost, "/api/machines/pc1/dsh/open", devTok, nil); code != http.StatusForbidden {
		t.Fatalf("device token = %d, want 403", code)
	}
	if code, _ := f.call(t, http.MethodPost, "/api/machines/nope/dsh/open", session, map[string]any{"password": testAdminPassword}); code != http.StatusNotFound {
		t.Fatalf("unknown PC = %d, want 404", code)
	}
}

func TestDSHRewriteLocation(t *testing.T) {
	for in, want := range map[string]string{
		"./":                         "./",
		"/inner?x=1":                 "/pc/a/dsh/inner?x=1",
		"http://10.0.0.5:3080/a/b":   "/pc/a/dsh/a/b",
		"https://elsewhere.example/": "https://elsewhere.example/",
	} {
		if got := dshRewriteLocation(in, "10.0.0.5:3080", "/pc/a/dsh"); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
}

// Review: DSH's pages never run on the admin UI's origin (whose localStorage
// holds the GoProxy login): the admin listener does not serve them, and the
// one-time link points at the gateway's own port.
func TestDSHProxyOnlyOnTheGateway(t *testing.T) {
	f := newDSHProxyFixture(t)
	session := f.passwordLogin(t)
	u := f.open(t, "pc1", session)
	adminURL := strings.Replace(u, f.gw.URL, f.ts.URL, 1)
	if code, body := get(t, browser(t), adminURL); strings.Contains(body, "DeepSeek Harness") || code == http.StatusOK && strings.Contains(body, "<base") {
		t.Fatalf("the admin listener served DSH (%d)", code)
	}
	f.srv.SetDSHGateway(0)
	if code, _ := f.call(t, http.MethodPost, "/api/machines/pc1/dsh/open", session, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("open without a gateway = %d, want 503", code)
	}
}

// Review: another page (another port of the same host, for one) cannot use
// the gateway with the browser's cookie: its Origin is refused.
func TestDSHProxyRefusesOtherOrigins(t *testing.T) {
	f := newDSHProxyFixture(t)
	session := f.passwordLogin(t)
	b := browser(t)
	if code, _ := get(t, b, f.open(t, "pc1", session)); code != http.StatusOK {
		t.Fatalf("open = %d", code)
	}
	base, _ := url.Parse(f.gw.URL + "/pc/pc1/dsh/")
	hdr := http.Header{"Origin": {f.ts.URL}} // the admin UI's origin: another port
	for _, c := range b.Jar.Cookies(base) {
		hdr.Add("Cookie", c.Name+"="+c.Value)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if ws, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.gw.URL, "http")+"/pc/pc1/dsh/api/remote.mux", &websocket.DialOptions{HTTPHeader: hdr}); err == nil {
		ws.CloseNow()
		t.Fatal("a websocket from another origin was let through")
	} else if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("other origin: %v", err)
	}
}

// Review: using DSH does not keep an idle GoProxy login going.
func TestDSHProxyDoesNotKeepLoginAlive(t *testing.T) {
	f := newDSHProxyFixture(t)
	session := f.passwordLogin(t)
	b := browser(t)
	if code, _ := get(t, b, f.open(t, "pc1", session)); code != http.StatusOK {
		t.Fatalf("open = %d", code)
	}
	f.clock.Advance(sessionIdle - time.Minute)
	if code, _ := get(t, b, f.gw.URL+"/pc/pc1/dsh/"); code != http.StatusOK {
		t.Fatalf("within the idle time = %d", code)
	}
	f.clock.Advance(2 * time.Minute) // idle since the last GoProxy use
	if code, _ := get(t, b, f.gw.URL+"/pc/pc1/dsh/"); code != http.StatusUnauthorized {
		t.Fatalf("after the login went idle = %d, want 401", code)
	}
}

// GoProxy's DSH plugin reads the quota from the gateway, behind the same
// cookie; GoProxy answers it itself (the PC never sees the path).
func TestDSHProxyServesQuota(t *testing.T) {
	f := newDSHProxyFixture(t)
	session := f.passwordLogin(t)
	b := browser(t)
	if code, _ := get(t, b, f.open(t, "pc1", session)); code != http.StatusOK {
		t.Fatalf("open = %d", code)
	}
	before := len(f.dsh.seen)
	resp, err := b.Get(f.gw.URL + "/pc/pc1/dsh/goproxy/quota.json")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var q struct {
		Pool map[string]struct {
			Percent  float64 `json:"percent"`
			Limited  bool    `json:"limited"`
			ResetsAt string  `json:"resetsAt"`
		} `json:"pool"`
		Accounts []struct {
			Name, State, BenchedUntil string
		} `json:"accounts"`
		Dashboard string `json:"dashboard"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&q) != nil {
		t.Fatalf("quota = %d", resp.StatusCode)
	}
	if len(f.dsh.seen) != before {
		t.Fatal("the quota request went to the PC")
	}
	// The second account's 7-day window is full, so it is benched: none of its windows can
	// be used, and the pool counts them as used (as opencode's usage does).
	if r := q.Pool["rolling"]; r.Percent != 70 || r.Limited || r.ResetsAt == "" {
		t.Fatalf("rolling %+v, want 70%% (40 and a benched 100)", r)
	}
	if w := q.Pool["weekly"]; w.Percent != 80 || w.Limited {
		t.Fatalf("weekly %+v, want 80%%, not full (one account left)", w)
	}
	if len(q.Accounts) != 2 || !strings.HasSuffix(q.Dashboard, "/#/dashboard") {
		t.Fatalf("accounts %+v dashboard %q", q.Accounts, q.Dashboard)
	}
	if code, _ := get(t, browser(t), f.gw.URL+"/pc/pc1/dsh/goproxy/quota.json"); code != http.StatusUnauthorized {
		t.Fatalf("without GoProxy's cookie = %d, want 401", code)
	}
}

// Each PC's DSH gets its own gateway port/origin, so one PC's page cannot
// reach another PC's DSH session by sharing the origin.
func TestDSHGatewayPerPCHasOwnOrigins(t *testing.T) {
	f := newDSHProxyFixture(t)
	f.srv.opts.DSHGatewayPerPC = true
	f.srv.opts.DSHGatewayBind = "127.0.0.1"
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base, _ := strconv.Atoi(strings.TrimPrefix(ln.Addr().String(), "127.0.0.1:"))
	_ = ln.Close()
	f.srv.SetDSHGateway(base)
	t.Cleanup(f.srv.CloseDSHGateways)
	session := f.passwordLogin(t)
	openURL := func(id string) string {
		code, out := f.call(t, http.MethodPost, "/api/machines/"+id+"/dsh/open", session, nil)
		if code != http.StatusOK {
			t.Fatalf("open %s = %d %v", id, code, out)
		}
		u, _ := out["url"].(string)
		return u
	}
	u1, u2 := openURL("pc1"), openURL("pc2")
	p1, _ := url.Parse(u1)
	p2, _ := url.Parse(u2)
	if p1.Port() == p2.Port() {
		t.Fatalf("pc1 and pc2 share the gateway port %s", p1.Port())
	}
	b := browser(t)
	for _, u := range []string{u1, u2} {
		if code, body := get(t, b, u); code != http.StatusOK || !strings.Contains(body, "DeepSeek Harness") {
			t.Fatalf("GET %s = %d %q", u, code, body)
		}
	}
}

// gatewayServer is an admin server with per-PC DSH ports over live, as after
// a daemon start.
func gatewayServer(t *testing.T, live *config.LiveConfig, base int, saved *int) *Server {
	t.Helper()
	srv := New(Options{Token: testToken, Live: live, Version: "test", DSHGatewayPerPC: true, DSHGatewayBind: "127.0.0.1",
		Save: func() error { *saved++; return nil }})
	srv.SetDSHGateway(base)
	t.Cleanup(srv.CloseDSHGateways)
	return srv
}

func gatewayLive(ids ...string) *config.LiveConfig {
	cfg := config.New()
	for _, id := range ids {
		cfg.Machines = append(cfg.Machines, config.Machine{ID: id, Name: id, Host: "127.0.0.1", Port: 22, User: "u"})
	}
	return config.NewLiveConfig(cfg)
}

// freeBase returns a port with free ports after it.
func freeBase(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func mustGateway(t *testing.T, srv *Server, id string) int {
	t.Helper()
	port, err := srv.ensureGateway(pageKey{machine: id})
	if err != nil {
		t.Fatalf("gateway for %s: %v", id, err)
	}
	return port
}

func answers(port int) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// A PC keeps its DSH port across restarts, in whatever order the PCs are
// opened, and the port answers right after the start: an open DSH tab must
// not get "connection refused" until someone presses Open DSH.
func TestDSHGatewayPortIsFixedPerPC(t *testing.T) {
	live, saved := gatewayLive("pc1", "pc2"), 0
	first := gatewayServer(t, live, freeBase(t), &saved)
	base := int(first.gatewayBase.Load())
	p2, p1 := mustGateway(t, first, "pc2"), mustGateway(t, first, "pc1")
	if p1 == p2 || saved == 0 {
		t.Fatalf("ports %d and %d, saved %d times; want two ports, saved", p1, p2, saved)
	}
	first.CloseDSHGateways()

	second := gatewayServer(t, live, base, &saved)
	second.StartDSHGateways()
	if !answers(p1) || !answers(p2) {
		t.Fatalf("ports %d, %d do not answer after a restart", p1, p2)
	}
	if got := mustGateway(t, second, "pc1"); got != p1 {
		t.Fatalf("pc1 moved from port %d to %d", p1, got)
	}
}

// A port that belongs to a PC is not given to another one, also while the
// first PC's listener is not running.
func TestDSHGatewayPortStaysReserved(t *testing.T) {
	live, saved := gatewayLive("pc1", "pc2"), 0
	srv := gatewayServer(t, live, freeBase(t), &saved)
	p1 := mustGateway(t, srv, "pc1")
	srv.CloseDSHGateways()
	if got := mustGateway(t, srv, "pc2"); got == p1 {
		t.Fatalf("pc2 got pc1's port %d", p1)
	}
}

// Another program took the PC's port: Open DSH moves to a free one and keeps
// that.
func TestDSHGatewayPortTakenByAnotherProgram(t *testing.T) {
	live, saved := gatewayLive("pc1"), 0
	srv := gatewayServer(t, live, freeBase(t), &saved)
	p1 := mustGateway(t, srv, "pc1")
	srv.CloseDSHGateways()
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p1)))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv.StartDSHGateways()
	got := mustGateway(t, srv, "pc1")
	if got == p1 || !answers(got) {
		t.Fatalf("port = %d (was %d), want a free one that answers", got, p1)
	}
	if m := live.Get().Machines[0]; m.DSHGatewayPort != got {
		t.Fatalf("stored port = %d, want %d", m.DSHGatewayPort, got)
	}
}

// Removing a PC closes its port.
func TestDSHGatewayClosesWithThePC(t *testing.T) {
	f := newDSHProxyFixture(t)
	f.srv.opts.DSHGatewayPerPC = true
	f.srv.opts.DSHGatewayBind = "127.0.0.1"
	f.srv.SetDSHGateway(freeBase(t))
	t.Cleanup(f.srv.CloseDSHGateways)
	port := mustGateway(t, f.srv, "pc1")
	other := mustGateway(t, f.srv, "pc2")
	if code, out := f.call(t, http.MethodGet, "/api/machines/pc1", testToken, nil); code != http.StatusOK || !strings.Contains(fmt.Sprint(out), fmt.Sprintf("dshGatewayPort:%d", port)) {
		t.Fatalf("GET pc1 = %d %v, want dshGatewayPort %d", code, out, port)
	}
	if code, out := f.call(t, http.MethodDelete, "/api/machines/pc1", testToken, nil); code >= 300 {
		t.Fatalf("remove = %d %v", code, out)
	}
	if answers(port) {
		t.Fatalf("port %d still answers after its PC was removed", port)
	}
	if !answers(other) {
		t.Fatal("the other PC's port closed too")
	}
}

// browse returns a browser with DSH of pc1 open.
func (f *dshProxyFixture) browse(t *testing.T) (*http.Client, string) {
	t.Helper()
	c := browser(t)
	if code, body := get(t, c, f.open(t, "pc1", f.passwordLogin(t))); code != http.StatusOK {
		t.Fatalf("open: %d %s", code, body)
	}
	return c, f.gw.URL + "/pc/pc1/dsh"
}

// After a restart of dsh its cookie is worthless. GoProxy signs in again and
// repeats the request: the open page goes on.
func TestDSHProxySignsInAgainAfterARestart(t *testing.T) {
	f := newDSHProxyFixture(t)
	c, base := f.browse(t)

	f.dsh.restart()
	if code, body := get(t, c, base+"/"); code != http.StatusOK || !strings.Contains(body, "DeepSeek Harness") {
		t.Fatalf("page after a restart: %d %s", code, body)
	}

	f.dsh.restart()
	f.srv.dshSignInAgainAfter = 0
	resp, err := c.Post(base+"/echo", "application/json", strings.NewReader(`{"text":"kept"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(b) != `{"text":"kept"}` {
		t.Fatalf("post after a restart: %d %q", resp.StatusCode, b)
	}

	f.dsh.restart()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+"/api/remote.mux", &websocket.DialOptions{
		HTTPClient: c, HTTPHeader: http.Header{"Origin": {f.gw.URL}},
	})
	if err != nil {
		t.Fatalf("websocket after a restart: %v", err)
	}
	defer ws.CloseNow()
	_ = ws.Write(ctx, websocket.MessageText, []byte("hi"))
	if _, msg, err := ws.Read(ctx); err != nil || string(msg) != "echo:hi" {
		t.Fatalf("websocket: %q %v", msg, err)
	}
	if f.dsh.signIns != 4 {
		t.Fatalf("%d sign-ins for an open and 3 restarts", f.dsh.signIns)
	}
}

// A page asks for many things at once: one sign-in serves them all.
func TestDSHProxySignsInOnceForManyRequests(t *testing.T) {
	f := newDSHProxyFixture(t)
	c, base := f.browse(t)
	f.dsh.restart()
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if resp, err := c.Get(base + "/"); err != nil || resp.StatusCode != http.StatusOK {
				t.Errorf("got %v %v", resp, err)
			} else {
				_ = resp.Body.Close()
			}
		})
	}
	wg.Wait()
	if f.dsh.signIns != 2 {
		t.Fatalf("%d sign-ins, want the first and one more", f.dsh.signIns)
	}
}

// While dsh is down or not ready, the page says so and tries again by itself;
// a program's request gets the plain error.
func TestDSHProxyPageWaitsForDSH(t *testing.T) {
	f := newDSHProxyFixture(t)
	c, base := f.browse(t)
	ask := func(accept string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, base+"/", nil)
		req.Header.Set("Accept", accept)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp
	}
	f.dsh.restart()
	for name, set := range map[string]func(){
		"down":      func() { f.dsh.down, f.dsh.noLink = true, false },
		"not ready": func() { f.dsh.down, f.dsh.noLink = false, true },
	} {
		f.dsh.set(set)
		if resp := ask("text/html,*/*"); resp.StatusCode != http.StatusBadGateway || resp.Header.Get("Refresh") == "" {
			t.Errorf("%s: %d, Refresh %q", name, resp.StatusCode, resp.Header.Get("Refresh"))
		}
		if resp := ask("application/json"); resp.StatusCode < 400 || resp.Header.Get("Refresh") != "" {
			t.Errorf("%s, a program: %d, Refresh %q", name, resp.StatusCode, resp.Header.Get("Refresh"))
		}
	}
	f.dsh.set(func() { f.dsh.down, f.dsh.noLink = false, false })
	f.srv.dshSignInAgainAfter = 0
	if resp := ask("text/html"); resp.StatusCode != http.StatusOK {
		t.Fatalf("ready again: %d", resp.StatusCode)
	}
}

// A 401 that has nothing to do with the cookie must not sign in on every
// request (each one makes a new device in dsh's list).
func TestDSHProxySignInHasALimit(t *testing.T) {
	f := newDSHProxyFixture(t)
	c, base := f.browse(t)
	f.dsh.restart()
	f.dsh.set(func() { f.dsh.noLink = true })
	get(t, c, base+"/")
	f.dsh.set(func() { f.dsh.noLink = false })
	if code, _ := get(t, c, base+"/"); code != http.StatusUnauthorized || f.dsh.signIns != 1 {
		t.Fatalf("a second try at once: %d, %d sign-ins", code, f.dsh.signIns)
	}
}
