package admin

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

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
}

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
			if r.URL.Query().Get("token") != "good" {
				http.Error(w, "bad token", http.StatusUnauthorized)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "dsh-auth-x", Value: "v1", Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
			http.Redirect(w, r, "./", http.StatusSeeOther)
			return
		}
		if c, err := r.Cookie("dsh-auth-x"); err != nil || (c.Value != "v1" && c.Value != "v2") {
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
		case "/redirect-abs":
			http.Redirect(w, r, "/inner", http.StatusFound)
		default:
			// dsh renews its cookie on the way.
			http.SetCookie(w, &http.Cookie{Name: "dsh-auth-x", Value: "v2", Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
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
	return "http://" + f.listen + "/?token=good", nil
}
func (f *fakeDSH) DSHTarget(context.Context, string) (string, error) { return f.listen, nil }
func (f *fakeDSH) DSHDial(ctx context.Context, _, listen string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", listen)
}

type dshProxyFixture struct {
	*termFixture
	srv *Server
	dsh *fakeDSH
}

func newDSHProxyFixture(t *testing.T) *dshProxyFixture {
	t.Helper()
	cfg := config.New()
	seedTestAdminAuth(t, cfg)
	cfg.Machines = []config.Machine{{ID: "pc1", Name: "i5", Host: "127.0.0.1", Port: 22, User: "u"}, {ID: "pc2", Name: "other", Host: "127.0.0.1", Port: 22, User: "u"}}
	live := config.NewLiveConfig(cfg)
	ms := machines.New(machines.Options{Live: live, Comment: "goproxy@test"})
	srv := New(Options{Token: testToken, Live: live, Machines: ms, Version: "test"})
	clk := &fakeClock{t: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)}
	srv.sessions.clock = clk.Now
	f := &dshProxyFixture{termFixture: &termFixture{live: live, clock: clk, svc: ms}, srv: srv, dsh: newFakeDSH(t)}
	srv.dshTestBackend = f.dsh
	f.ts = httptest.NewServer(srv.Handler())
	t.Cleanup(f.ts.Close)
	return f
}

// open asks for the one-time URL with a web login.
func (f *dshProxyFixture) open(t *testing.T, id, session string) string {
	t.Helper()
	code, out := f.call(t, http.MethodPost, "/api/machines/"+id+"/dsh/open", session, nil)
	if code != http.StatusOK {
		t.Fatalf("dsh/open = %d %v", code, out)
	}
	u, _ := out["url"].(string)
	if !strings.HasPrefix(u, "/pc/"+id+"/dsh/?gp_ticket=") {
		t.Fatalf("url %q", u)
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
	code, body := get(t, b, f.ts.URL+f.open(t, "pc1", session))
	if code != http.StatusOK || !strings.Contains(body, "DeepSeek Harness") {
		t.Fatalf("page = %d %q", code, body)
	}
	base, _ := url.Parse(f.ts.URL + "/pc/pc1/dsh/")
	cookies := b.Jar.Cookies(base)
	if len(cookies) != 1 || cookies[0].Name != dshProxyCookie {
		t.Fatalf("browser cookies %v, want only GoProxy's", cookies)
	}
	// The renewed dsh cookie stays with GoProxy and is the one sent next.
	if code, _ := get(t, b, f.ts.URL+"/pc/pc1/dsh/"); code != http.StatusOK || len(b.Jar.Cookies(base)) != 1 {
		t.Fatalf("second page = %d, browser cookies %v", code, b.Jar.Cookies(base))
	}
	if got := f.dsh.lastHeader().Get("Cookie"); !strings.Contains(got, "dsh-auth-x=v2") {
		t.Fatalf("renewed dsh cookie not used: %q", got)
	}
	if other, _ := url.Parse(f.ts.URL + "/api/state"); len(b.Jar.Cookies(other)) != 0 {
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
	resp, err := nr.Get(f.ts.URL + "/pc/pc1/dsh/redirect-abs")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if loc := resp.Header.Get("Location"); loc != "/pc/pc1/dsh/inner" {
		t.Fatalf("Location %q", loc)
	}

	// dsh's live connection works through GoProxy, Origin rewritten.
	hdr := http.Header{"Origin": {f.ts.URL}}
	for _, c := range cookies {
		hdr.Add("Cookie", c.Name+"="+c.Value)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.ts.URL, "http")+"/pc/pc1/dsh/api/remote.mux", &websocket.DialOptions{HTTPHeader: hdr})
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
	if code, _ := get(t, b, f.ts.URL+"/pc/pc1/dsh/"); code != http.StatusUnauthorized {
		t.Fatalf("after logout = %d, want 401", code)
	}
}

// Tickets are single use, bound to the PC, and short-lived; a page without
// GoProxy's cookie is refused.
func TestDSHProxyTicketRules(t *testing.T) {
	f := newDSHProxyFixture(t)
	session := f.passwordLogin(t)
	if code, _ := get(t, browser(t), f.ts.URL+"/pc/pc1/dsh/"); code != http.StatusUnauthorized {
		t.Fatalf("no cookie = %d, want 401", code)
	}
	u := f.open(t, "pc1", session)
	if code, _ := get(t, browser(t), f.ts.URL+strings.Replace(u, "/pc/pc1/", "/pc/pc2/", 1)); code != http.StatusUnauthorized {
		t.Fatalf("ticket used for another PC = %d, want 401", code)
	}
	if code, _ := get(t, browser(t), f.ts.URL+u); code != http.StatusUnauthorized {
		t.Fatalf("ticket used twice = %d, want 401", code)
	}
	u = f.open(t, "pc1", session)
	f.clock.Advance(dshTicketTTL + time.Second)
	if code, _ := get(t, browser(t), f.ts.URL+u); code != http.StatusUnauthorized {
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
