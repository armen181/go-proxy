//go:build !windows

package admin

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/goproxy/goproxy-core/internal/machines"
)

// pcApp is a dev server on the PC's localhost.
type pcApp struct {
	*httptest.Server
	port int
	last chan *http.Request // the newest request it got
}

func newPCApp(t *testing.T, text string) *pcApp {
	t.Helper()
	a := &pcApp{last: make(chan *http.Request, 1)}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-a.last:
		default:
		}
		a.last <- r.Clone(context.Background())
		switch r.URL.Path {
		case "/go":
			http.Redirect(w, r, fmt.Sprintf("http://localhost:%d/there?x=1", a.port), http.StatusFound)
		case "/login":
			w.Header().Add("Set-Cookie", "session=abc; Path=/; HttpOnly; Secure; SameSite=None; Domain=localhost")
			w.Header().Add("Set-Cookie", "csrf=k; Path=/")
			w.Header().Add("Set-Cookie", "gp_dsh=stolen; Path=/")
			w.Header().Set("Clear-Site-Data", `"cookies"`)
			w.Header().Set("Alt-Svc", `h2="evil.example:443"`)
			w.Header().Set("Strict-Transport-Security", "max-age=1000")
			w.Header().Set("Service-Worker-Allowed", "/")
		case "/ws":
			ws, err := websocket.Accept(w, r, nil) // checks Origin against Host
			if err != nil {
				return
			}
			defer func() { _ = ws.CloseNow() }()
			for {
				typ, b, err := ws.Read(r.Context())
				if err != nil {
					return
				}
				_ = ws.Write(r.Context(), typ, append([]byte("echo "), b...))
			}
		default:
			_, _ = io.WriteString(w, text)
		}
	}))
	t.Cleanup(a.Close)
	a.port = a.Listener.Addr().(*net.TCPAddr).Port
	return a
}

// appsFixture is a GoProxy with one PC and ports for its pages.
func appsFixture(t *testing.T) (*termFixture, string) {
	t.Helper()
	f := newTermFixture(t)
	f.srv.opts.DSHGatewayBind = "127.0.0.1"
	f.srv.SetDSHGateway(freeBase(t))
	t.Cleanup(f.srv.CloseDSHGateways)
	return f, f.addMachine(t)
}

func (f *termFixture) addApp(t *testing.T, pc, session, name string, port int) string {
	t.Helper()
	code, out := f.call(t, http.MethodPost, "/api/machines/"+pc+"/apps", session, map[string]any{"name": name, "port": port})
	id, _ := out["id"].(string)
	if code != http.StatusOK || id == "" {
		t.Fatalf("add app = %d %v", code, out)
	}
	return id
}

func (f *termFixture) openApp(t *testing.T, pc, app, session string) *url.URL {
	t.Helper()
	code, out := f.call(t, http.MethodPost, "/api/machines/"+pc+"/apps/"+app+"/open", session, nil)
	s, _ := out["url"].(string)
	u, err := url.Parse(s)
	if code != http.StatusOK || err != nil || u.Path != "/" || u.Query().Get("gp_ticket") == "" {
		t.Fatalf("open app = %d %v", code, out)
	}
	return u
}

func cookieOf(t *testing.T, b *http.Client, u *url.URL, name string) string {
	t.Helper()
	for _, c := range b.Jar.Cookies(&url.URL{Scheme: "http", Host: u.Host, Path: "/"}) {
		if c.Name == name {
			return c.Value
		}
	}
	t.Fatalf("no cookie %s", name)
	return ""
}

func origin(u *url.URL) string { return u.Scheme + "://" + u.Host }

// request sends one request without following redirects.
func request(t *testing.T, c *http.Client, method, u string, h map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range h {
		req.Header.Set(k, v)
		if k == "Host" {
			req.Host = v
		}
	}
	once := *c
	once.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := once.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// An app on the PC's localhost opens on a port of GoProxy and thinks it talks
// to a browser on the PC. GoProxy's cookies stay with GoProxy.
func TestAppThroughGoProxy(t *testing.T) {
	f, pc := appsFixture(t)
	session := f.passwordLogin(t)
	app := newPCApp(t, "the shop")
	u := f.openApp(t, pc, f.addApp(t, pc, session, "Shop", app.port), session)
	b := browser(t)
	// Lax: a login page elsewhere may send the browser back to the app.
	resp, _ := request(t, b, http.MethodGet, u.String(), nil)
	if c := resp.Cookies(); resp.StatusCode != http.StatusSeeOther || len(c) != 1 || !c[0].HttpOnly || c[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("start = %d %v", resp.StatusCode, c)
	}
	if code, body := get(t, b, origin(u)); code != http.StatusOK || body != "the shop" {
		t.Fatalf("GET = %d %q", code, body)
	}
	if acts := f.svc.Activity(pc); !slices.ContainsFunc(acts, func(a machines.Activity) bool { return a.Action == "App opened: Shop" }) {
		t.Errorf("the PC's log: %+v", acts)
	}
	resp, _ = request(t, b, http.MethodPost, origin(u)+"/save?a=1", map[string]string{
		"Origin": origin(u), "Referer": origin(u) + "/form", "Authorization": "Bearer of-the-app",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST = %d", resp.StatusCode)
	}
	r := <-app.last
	local := fmt.Sprintf("localhost:%d", app.port)
	if r.Host != local || r.Header.Get("Origin") != "http://"+local || r.URL.RequestURI() != "/save?a=1" ||
		r.Header.Get("Authorization") != "Bearer of-the-app" || r.Header.Get("Referer") != "" || r.Header.Get("Cookie") != "" ||
		r.Header.Get("X-Forwarded-For") != "" {
		t.Errorf("the app got %s %s %v", r.Host, r.URL.RequestURI(), r.Header)
	}
	if resp, _ := request(t, b, http.MethodGet, origin(u)+"/go", nil); resp.Header.Get("Location") != "/there?x=1" {
		t.Errorf("redirect to %q", resp.Header.Get("Location"))
	}

	// The app's own cookies work, also over plain http, and nothing it sends
	// reaches GoProxy's other pages on this host.
	resp, _ = request(t, b, http.MethodGet, origin(u)+"/login", nil)
	for _, h := range []string{"Clear-Site-Data", "Strict-Transport-Security", "Service-Worker-Allowed", "Alt-Svc"} {
		if resp.Header.Get(h) != "" {
			t.Errorf("%s reached the browser", h)
		}
	}
	for _, c := range resp.Cookies() {
		if c.Name == "gp_dsh" || c.Secure || c.Domain != "" {
			t.Errorf("cookie %v", c)
		}
	}
	<-app.last
	request(t, b, http.MethodGet, origin(u)+"/", nil)
	if got := (<-app.last).Header.Get("Cookie"); got != "session=abc; csrf=k" && got != "csrf=k; session=abc" {
		t.Errorf("the app's cookies: %q", got)
	}
}

// Every app is a page of its own.
func TestAppsAreApart(t *testing.T) {
	f, pc := appsFixture(t)
	session := f.passwordLogin(t)
	one, two := newPCApp(t, "one"), newPCApp(t, "two")
	id1, id2 := f.addApp(t, pc, session, "One", one.port), f.addApp(t, pc, session, "Two", two.port)
	u1, u2 := f.openApp(t, pc, id1, session), f.openApp(t, pc, id2, session)
	dsh := mustGateway(t, f.srv, pc)
	if u1.Port() == u2.Port() || u1.Port() == fmt.Sprint(dsh) || u2.Port() == fmt.Sprint(dsh) {
		t.Fatalf("ports %s, %s and %d", u1.Port(), u2.Port(), dsh)
	}
	b := browser(t)
	// A ticket works for its own app only, and only once.
	other := *u1
	other.Host = u2.Host
	if resp, _ := request(t, b, http.MethodGet, other.String(), nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("app one's ticket at app two = %d", resp.StatusCode)
	}
	if resp, _ := request(t, b, http.MethodGet, u1.String(), nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("the ticket a second time = %d", resp.StatusCode)
	}
	u1 = f.openApp(t, pc, id1, session)
	if code, body := get(t, b, u1.String()); code != http.StatusOK || body != "one" {
		t.Fatalf("one = %d %q", code, body)
	}
	if resp, body := request(t, b, http.MethodGet, origin(u2)+"/", nil); resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "/#/machines/"+pc) {
		t.Errorf("two without its own ticket = %d %q", resp.StatusCode, body)
	}
	if resp, _ := request(t, b, http.MethodGet, origin(u2)+"/", map[string]string{"Cookie": appSessionCookie(id2) + "=" + cookieOf(t, b, u1, appSessionCookie(id1))}); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("two with app one's session = %d", resp.StatusCode)
	}
	if resp, _ := request(t, b, http.MethodGet, origin(u1)+"/", map[string]string{"Host": "evil.example"}); resp.StatusCode != http.StatusMisdirectedRequest {
		t.Errorf("another host name = %d", resp.StatusCode)
	}
	// Both keep their port over a restart.
	for i, u := range []*url.URL{u1, u2} {
		if got := f.live.Get().Machines[0].Apps[i].GatewayPort; fmt.Sprint(got) != u.Port() {
			t.Errorf("saved port %d, used %s", got, u.Port())
		}
	}
	f.srv.CloseDSHGateways()
	f.srv.StartDSHGateways()
	if code, body := get(t, b, origin(u1)); code != http.StatusOK || body != "one" {
		t.Errorf("one after a restart of the ports = %d %q", code, body)
	}
	// The HttpOnly login cookie of one app does not go to the other.
	request(t, b, http.MethodGet, origin(u1)+"/login", nil)
	if code, _ := get(t, b, u2.String()); code != http.StatusOK {
		t.Fatalf("two = %d", code)
	}
	if got := (<-two.last).Header.Get("Cookie"); strings.Contains(got, "abc") || strings.Contains(got, "gp_") {
		t.Errorf("app two got %q", got)
	}
	// Another page may not send requests to the app, or install a service
	// worker that outlives it.
	for name, h := range map[string]map[string]string{"another app": {"Origin": origin(u2)}, "service worker": {"Service-Worker": "script"}} {
		if resp, _ := request(t, b, http.MethodGet, origin(u1)+"/", h); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s = %d", name, resp.StatusCode)
		}
	}
}

func openAppSocket(t *testing.T, b *http.Client, u *url.URL) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws://"+u.Host+"/ws", &websocket.DialOptions{HTTPClient: b, HTTPHeader: http.Header{"Origin": {origin(u)}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	if err := ws.Write(ctx, websocket.MessageText, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if _, got, err := ws.Read(ctx); err != nil || string(got) != "echo hi" {
		t.Fatalf("websocket: %q, %v", got, err)
	}
	return ws
}

func socketEnds(t *testing.T, ws *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, _, err := ws.Read(ctx); err == nil || ctx.Err() != nil {
		t.Errorf("the websocket is still open: %v", err)
	}
}

// A dev server's live reload works, and ends with the GoProxy login.
func TestAppWebsocketEndsAtLogout(t *testing.T) {
	f, pc := appsFixture(t)
	session := f.passwordLogin(t)
	u := f.openApp(t, pc, f.addApp(t, pc, session, "", newPCApp(t, "x").port), session)
	b := browser(t)
	get(t, b, u.String())
	ws := openAppSocket(t, b, u)
	if code, _ := f.call(t, http.MethodPost, "/api/auth/logout", session, nil); code >= 300 {
		t.Fatalf("logout = %d", code)
	}
	socketEnds(t, ws)
	if resp, _ := request(t, b, http.MethodGet, origin(u)+"/", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("after the logout = %d", resp.StatusCode)
	}
}

func TestRemovedAppCloses(t *testing.T) {
	f, pc := appsFixture(t)
	session := f.passwordLogin(t)
	id := f.addApp(t, pc, session, "Shop", newPCApp(t, "x").port)
	u := f.openApp(t, pc, id, session)
	b := browser(t)
	get(t, b, u.String())
	ws := openAppSocket(t, b, u)
	if code, _ := f.call(t, http.MethodDelete, "/api/machines/"+pc+"/apps/"+id, session, nil); code != http.StatusNoContent {
		t.Fatalf("remove = %d", code)
	}
	socketEnds(t, ws)
	if c, err := net.Dial("tcp", u.Host); err == nil {
		_ = c.Close()
		t.Error("its port is still open")
	}
	for _, c := range []struct{ method, path string }{{http.MethodDelete, ""}, {http.MethodPost, "/open"}} {
		if code, _ := f.call(t, c.method, "/api/machines/"+pc+"/apps/"+id+c.path, session, nil); code != http.StatusNotFound {
			t.Errorf("%s%s of a removed app = %d", c.method, c.path, code)
		}
	}
}

// The page says that the app is not running, and shows it once it is.
func TestAppIsNotRunning(t *testing.T) {
	f, pc := appsFixture(t)
	session := f.passwordLogin(t)
	port := freeBase(t)
	u := f.openApp(t, pc, f.addApp(t, pc, session, "Shop", port), session)
	b := browser(t)
	page := map[string]string{"Accept": "text/html"}
	request(t, b, http.MethodGet, u.String(), page)
	resp, body := request(t, b, http.MethodGet, origin(u)+"/", page)
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get("Refresh") != "5" || !strings.Contains(body, "Shop is not running") || !strings.Contains(body, fmt.Sprint(port)) {
		t.Fatalf("GET = %d %v %q", resp.StatusCode, resp.Header, body)
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Skip("the port was taken meanwhile")
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "up") })}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	if resp, body := request(t, b, http.MethodGet, origin(u)+"/", page); resp.StatusCode != http.StatusOK || body != "up" {
		t.Errorf("once it runs = %d %q", resp.StatusCode, body)
	}
}

func TestAppsAPI(t *testing.T) {
	f, pc := appsFixture(t)
	session := f.passwordLogin(t)
	app := newPCApp(t, "x")
	id := f.addApp(t, pc, session, "", app.port)
	want := []any{map[string]any{"id": id, "name": fmt.Sprintf("Port %d", app.port), "port": float64(app.port)}}
	_, out := f.call(t, http.MethodGet, "/api/machines/"+pc, session, nil)
	if m, _ := out["machine"].(map[string]any); !reflect.DeepEqual(m["apps"], want) {
		t.Errorf("the PC's apps: %v", out)
	}
	other := newPCApp(t, "y")
	code, out := f.call(t, http.MethodGet, "/api/machines/"+pc+"/apps", session, nil)
	if code != http.StatusOK || !reflect.DeepEqual(out["apps"], want) {
		t.Errorf("GET apps = %d %v", code, out)
	}
	found := fmt.Sprint(out["found"])
	if !strings.Contains(found, fmt.Sprintf("port:%d", other.port)) {
		t.Errorf("the other running app is not in %s", found)
	}
	if strings.Contains(found, fmt.Sprintf("port:%d", app.port)) {
		t.Errorf("a saved app is offered again: %s", found)
	}
	if code, out := f.call(t, http.MethodPost, "/api/machines/"+pc+"/apps", session, map[string]any{"port": app.port}); code != http.StatusBadRequest {
		t.Errorf("the same port twice = %d %v", code, out)
	}
	for _, path := range []string{"/api/machines/nope/apps", "/api/machines/nope/apps/x/open"} {
		if code, _ := f.call(t, http.MethodPost, path, session, map[string]any{"port": 1}); code != http.StatusNotFound {
			t.Errorf("POST %s = %d", path, code)
		}
	}
	// Opening needs a recent admin password, as a terminal does.
	f.clock.Advance(11 * time.Minute)
	if code, _ := f.call(t, http.MethodPost, "/api/machines/"+pc+"/apps/"+id+"/open", session, nil); code != http.StatusUnauthorized {
		t.Errorf("open without a recent password = %d", code)
	}
}

func TestAppCookies(t *testing.T) {
	for in, want := range map[string]string{
		"a=1; Path=/x; Secure; SameSite=None":     "a=1; Path=/x; SameSite=Lax",
		"a=1; httponly; max-age=5; samesite=Lax":  "gp_app1_a=1; httponly; max-age=5; samesite=Lax",
		"__Host-a=1; Path=/; Secure":              "gp_app1___Host-a=1; Path=/",
		`a="x y"; Domain=.localhost; Partitioned`: `a="x y"`,
		"gp_app_app1=1":                           "",
		" gp_dsh=1; HttpOnly":                     "",
		"no-name":                                 "",
	} {
		if got := appSetCookie(in, "app1", false); got != want {
			t.Errorf("Set-Cookie %q = %q, want %q", in, got, want)
		}
	}
	if got := appSetCookie("a=1; Secure; SameSite=None", "app1", true); got != "a=1; Secure; SameSite=None" {
		t.Errorf("over https: %q", got)
	}
	if got := appCookieHeader([]string{"b=2; gp_app_app1=s; gp_app1_a=1", "gp_dsh=x; gp_app2_a=9;c=3; gp_app1___Host-d=4"}, "app1"); got != "b=2; a=1; c=3; __Host-d=4" {
		t.Errorf("Cookie = %q", got)
	}
}

func TestAppLocation(t *testing.T) {
	for in, want := range map[string]string{
		"/x": "/x", "x?y=1": "x?y=1", "http://localhost:3000/a?b=c#d": "/a?b=c#d", "http://127.0.0.1:3000": "/", "//[::1]:3000/z": "/z",
		"http://localhost:3001/a": "http://localhost:3001/a", "https://example.com/login": "https://example.com/login", "http://localhost/": "http://localhost/",
		"http://localhost:3000//evil.example/": "/evil.example/", "http://localhost:3000/a%2Fb": "/a%2Fb",
	} {
		if got := appLocation(in, 3000); got != want {
			t.Errorf("%q = %q, want %q", in, got, want)
		}
	}
	if got := appLocation("http://localhost/a", 80); got != "/a" {
		t.Errorf("port 80: %q", got)
	}
}
