package admin

// E2E test for the web UI server surface (core/internal/web embedded SPA
// mounted on the admin mux). No browser needed: this drives the same HTTP
// endpoints the SPA calls — shell assets, login/lockout, sessions, SSE and
// admin-token backward compat.

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/console"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/upstream/upstreamtest"
	"github.com/goproxy/goproxy-core/internal/users"
	"github.com/goproxy/goproxy-core/internal/web"
)

// buildWebUITestServer wires an admin server exactly like the daemon does
// (Options{Token, WebUI: web.Gzip(web.Handler())}) but with a registry/store/
// bus so the state + accounts surfaces are live. It also seeds one account
// and three request records so the dashboard/statistics data is non-empty.
func buildWebUITestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	cfg := config.New()
	cfg.Accounts = []config.Account{{ID: "a1", Name: "Work", Key: "sk-abc12345", Enabled: true}}
	seedTestAdminAuth(t, cfg)
	live := config.NewLiveConfig(cfg)

	client := upstream.New(upstreamtest.NewFakeOpenCode(t).URL)
	reg := accounts.NewRegistry(client, nil)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	reg.SetOnChange(func() {
		c := live.Get()
		rtr.Rebuild(reg, c.Routing, c.Settings.SwitchThreshold)
	})

	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	// Seed three request records (two users) so /api/state requests + the
	// stats KPIs are non-empty.
	now := time.Now().UTC()
	seeds := []store.RequestRecord{
		{Time: now.Add(-3 * time.Minute), Model: "deepseek-v4-flash", AccountID: "a1",
			Provider: "opencode", UserID: "u1", UserName: "Alice", Status: 200,
			LatencyMS: 240, Tokens: store.Tokens{Input: 1500, Output: 900}},
		{Time: now.Add(-2 * time.Minute), Model: "glm-5.2", AccountID: "a1",
			Provider: "opencode", UserID: "u1", UserName: "Alice", Status: 200,
			LatencyMS: 180, Tokens: store.Tokens{Input: 700, Output: 300}},
		{Time: now.Add(-time.Minute), Model: "deepseek-v4-flash", AccountID: "a1",
			Provider: "opencode", UserID: "u2", UserName: "Bob", Status: 500,
			LatencyMS: 12, Tokens: store.Tokens{Input: 100, Output: 0}, Error: "upstream boom"},
	}
	for _, r := range seeds {
		if err := st.Log.Append(r); err != nil {
			t.Fatalf("append request: %v", err)
		}
	}

	bus := proxy.NewEventBus()
	userReg := users.NewRegistry()
	userReg.ApplyConfig(cfg)
	devices := console.NewDeviceStore(userReg.AddConsoleToken, time.Now)
	srv := New(Options{
		Token:    "tok",
		Registry: reg,
		Router:   rtr,
		Client:   client,
		Store:    st,
		Bus:      bus,
		Live:     live,
		Users:    userReg,
		Devices:  devices,
		Version:  "e2e",
		WebUI:    web.Gzip(web.Handler()),
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

// webUIReq issues a request against the test server and returns the raw body.
// (Distinct from the package-level doReq in session_test.go.)
func webUIReq(t *testing.T, ts *httptest.Server, method, path string, header map[string]string, body string) (*http.Response, string) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, ts.URL+path, rd)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, path, err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// loginResp decodes a POST /api/auth/login response body.
func loginResp(t *testing.T, body string) (ok bool, session string) {
	t.Helper()
	var v struct {
		OK      bool   `json:"ok"`
		Session string `json:"session"`
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("decode login: %v (body %.200s)", err, body)
	}
	return v.OK, v.Session
}

// TestWebUIE2E is the single comprehensive e2e test over the web UI's server
// surface. It is split into subtests so a failure pinpoints the phase.
func TestWebUIE2E(t *testing.T) {
	srv, ts := buildWebUITestServer(t)

	t.Run("SPA shell", func(t *testing.T) {
		resp, body := webUIReq(t, ts, http.MethodGet, "/", nil, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET / = %d, want 200", resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Fatalf("GET / Content-Type = %q, want text/html", ct)
		}
		for _, label := range []string{"Dashboard", "Statistics", "Accounts", "Routing", "Settings", "Models"} {
			if !strings.Contains(body, `data-view="`+strings.ToLower(label)+`"`) {
				t.Fatalf("shell missing nav label %q", label)
			}
		}
		// Login form (a real <form> with a submit handler is asserted in Part B
		// and in the browser journey; here we only need the static parts).
		for _, want := range []string{`id="login-form"`, `id="login-username"`, `id="login-password"`, `id="login-submit"`} {
			if !strings.Contains(body, want) {
				t.Fatalf("shell missing login form element %q", want)
			}
		}
		for _, script := range []string{"/app.js", "/api.js", "/state.js", "/format.js", "/charts.js", "/icons.js", "/models.js", "/routing.js", "/about.js"} {
			if !strings.Contains(body, `src="`+script+`"`) {
				t.Fatalf("shell missing script tag %q", script)
			}
		}
	})

	t.Run("styles", func(t *testing.T) {
		resp, body := webUIReq(t, ts, http.MethodGet, "/styles.css", nil, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /styles.css = %d, want 200", resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
			t.Fatalf("GET /styles.css Content-Type = %q, want text/css", ct)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "max-age=0" {
			t.Fatalf("styles Cache-Control = %q, want max-age=0", cc)
		}
		if !strings.Contains(body, "prefers-reduced-motion") {
			t.Fatalf("styles.css missing prefers-reduced-motion block")
		}
	})

	t.Run("api state unauth", func(t *testing.T) {
		resp, _ := webUIReq(t, ts, http.MethodGet, "/api/state", nil, "")
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated /api/state = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("versioned assets", func(t *testing.T) {
		old := web.Version
		web.Version = "e2e"
		defer func() { web.Version = old }()
		// Build the web handler AFTER setting Version (the daemon does the
		// same: web.Version is set before web.Handler()). A separate server
		// avoids touching the shared one.
		v := New(Options{
			Token:    "tok",
			Registry: srv.opts.Registry,
			Router:   srv.opts.Router,
			Client:   srv.opts.Client,
			Store:    srv.opts.Store,
			Bus:      srv.opts.Bus,
			Live:     srv.opts.Live,
			Version:  "e2e",
			WebUI:    web.Gzip(web.Handler()),
		})
		ts2 := httptest.NewServer(v.Handler())
		defer ts2.Close()
		// The gzip cache is keyed by path and never invalidated: if a prior
		// test already cached the plain (version-less) index under "/", the
		// versioned handler would serve stale bytes. Nuke the cache so the
		// versioned copy is actually generated.
		web.ResetGzipCacheForTest()
		resp0, body := webUIReq(t, ts2, http.MethodGet, "/", nil, "")
		if resp0.StatusCode != http.StatusOK {
			t.Fatalf("versioned GET / = %d", resp0.StatusCode)
		}
		for _, want := range []string{`href="/styles.css?v=e2e.`, `src="/app.js?v=e2e.`, `src="/api.js?v=e2e.`, `src="/state.js?v=e2e.`, `src="/charts.js?v=e2e.`, `src="/icons.js?v=e2e.`} {
			if !strings.Contains(body, want) {
				t.Fatalf("versioned index missing %q", want)
			}
		}
		// A versioned asset URL must still resolve to the real file.
		resp, _ := webUIReq(t, ts2, http.MethodGet, "/app.js?v=e2e", nil, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /app.js?v=e2e = %d, want 200", resp.StatusCode)
		}
	})

	t.Run("login session lockout", func(t *testing.T) {
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatalf("cookie jar: %v", err)
		}
		client := &http.Client{Jar: jar}

		login := func(body string) (*http.Response, string) {
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login",
				strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("login: %v", err)
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			return resp, string(b)
		}

		// 1st + 2nd wrong password → 401 (lock cookie rides the jar).
		for i := 0; i < maxFails-1; i++ {
			resp, body := login(`{"username":"test-admin","password":"wrong"}`)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("wrong password #%d = %d, want 401", i+1, resp.StatusCode)
			}
			if !strings.Contains(body, "Invalid token") {
				t.Fatalf("wrong password #%d body = %.200s", i+1, body)
			}
		}
		// maxFails-th wrong password → 429 with retryAfterSecs (this is what the SPA
		// shows as the lockout hint).
		resp, body := login(`{"username":"test-admin","password":"wrong"}`)
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("3rd wrong password = %d, want 429: %s", resp.StatusCode, body)
		}
		if !strings.Contains(body, "retryAfterSecs") {
			t.Fatalf("429 body missing retryAfterSecs: %s", body)
		}
		// Correct password while blocked → still 429.
		resp, body = login(`{"username":"test-admin","password":"test-admin-password"}`)
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("correct password while blocked = %d, want 429: %s", resp.StatusCode, body)
		}

		// The lock is per client IP and per username, not per cookie, so a
		// fresh cookie jar stays blocked too. Simulate the 15-minute lock
		// expiring, then correct credentials log in with a session.
		srv.sessions.resetFails("ip:127.0.0.1")
		srv.sessions.resetFails("user:test-admin")

		// Fresh cookie jar → correct credentials log in with a session.
		jar2, err := cookiejar.New(nil)
		if err != nil {
			t.Fatalf("cookie jar 2: %v", err)
		}
		client2 := &http.Client{Jar: jar2}
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login",
			strings.NewReader(`{"username":"test-admin","password":"test-admin-password"}`))
		req.Header.Set("Content-Type", "application/json")
		resp2, err := client2.Do(req)
		if err != nil {
			t.Fatalf("fresh login: %v", err)
		}
		body2, _ := io.ReadAll(resp2.Body)
		resp2.Body.Close()
		if resp2.StatusCode != http.StatusOK {
			t.Fatalf("fresh login = %d, want 200: %s", resp2.StatusCode, body2)
		}
		ok, session := loginResp(t, string(body2))
		if !ok || session == "" {
			t.Fatalf("fresh login ok=%v session=%q", ok, session)
		}

		// The session authorizes /api/state via the Authorization header only.
		for _, auth := range []string{"Bearer " + session} {
			hdr := map[string]string{"Authorization": auth}
			path := "/api/state"
			resp3, body3 := webUIReq(t, ts, http.MethodGet, path, hdr, "")
			if resp3.StatusCode != http.StatusOK {
				t.Fatalf("session auth %q = %d: %s", auth, resp3.StatusCode, body3)
			}
			if !strings.Contains(body3, `"accounts"`) {
				t.Fatalf("session state missing accounts: %.200s", body3)
			}
			// The state exposes the admin username for the login prefill (and
			// never the password hash/salt).
			if !strings.Contains(body3, `"adminUsername":"test-admin"`) {
				t.Fatalf("session state missing adminUsername: %.200s", body3)
			}
			if strings.Contains(body3, "passwordHash") || strings.Contains(body3, `"salt"`) {
				t.Fatalf("session state leaked password hash/salt: %.200s", body3)
			}
		}

		// Logout invalidates the session.
		_, _ = webUIReq(t, ts, http.MethodPost, "/api/auth/logout", map[string]string{"Authorization": "Bearer " + session}, "")
		resp4, _ := webUIReq(t, ts, http.MethodGet, "/api/state", map[string]string{"Authorization": "Bearer " + session}, "")
		if resp4.StatusCode != http.StatusUnauthorized {
			t.Fatalf("state after logout = %d, want 401", resp4.StatusCode)
		}
	})

	t.Run("token login backward compat", func(t *testing.T) {
		// The admin-token login ({"token": ...}) must keep working for the
		// desktop app / scripts.
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatalf("cookie jar: %v", err)
		}
		client := &http.Client{Jar: jar}
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login",
			strings.NewReader(`{"token":"tok"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("token login: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("token login = %d, want 200: %s", resp.StatusCode, b)
		}
		ok, session := loginResp(t, string(b))
		if !ok || session == "" {
			t.Fatalf("token login ok=%v session=%q", ok, session)
		}
		// The token session authorizes /api/state.
		resp2, _ := webUIReq(t, ts, http.MethodGet, "/api/state", map[string]string{
			"Authorization": "Bearer " + session,
		}, "")
		if resp2.StatusCode != http.StatusOK {
			t.Fatalf("token-session /api/state = %d, want 200", resp2.StatusCode)
		}
	})

	t.Run("sse with session", func(t *testing.T) {
		// New session on a fresh jar (the previous one was logged out).
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatalf("cookie jar: %v", err)
		}
		client := &http.Client{Jar: jar}
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login",
			strings.NewReader(`{"username":"test-admin","password":"test-admin-password"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("login: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		_, session := loginResp(t, string(b))

		req, _ = http.NewRequest(http.MethodGet, ts.URL+"/api/events", nil)
		req.Header.Set("Authorization", "Bearer "+session)
		sse, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("events: %v", err)
		}
		defer sse.Body.Close()
		if sse.StatusCode != http.StatusOK {
			t.Fatalf("events status = %d, want 200", sse.StatusCode)
		}
		if ct := sse.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
			t.Fatalf("events Content-Type = %q, want text/event-stream", ct)
		}
		// Read the first ~2KB: the initial frame must be the state snapshot.
		buf := make([]byte, 2048)
		type deadlineReader interface {
			io.Reader
			SetReadDeadline(time.Time) error
		}
		if dr, ok := sse.Body.(deadlineReader); ok {
			_ = dr.SetReadDeadline(time.Now().Add(3 * time.Second))
		}
		n, err := sse.Body.Read(buf)
		if err != nil && n == 0 {
			t.Fatalf("read first SSE frame: %v", err)
		}
		first := string(buf[:n])
		if !strings.Contains(first, "event: state") {
			t.Fatalf("first SSE frame missing event: state: %.300s", first)
		}
		if !strings.Contains(first, `"accounts"`) {
			t.Fatalf("first SSE frame missing state snapshot: %.300s", first)
		}
	})

	t.Run("admin token backward compat", func(t *testing.T) {
		resp, _ := webUIReq(t, ts, http.MethodGet, "/api/state", map[string]string{
			"Authorization": "Bearer tok",
		}, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("admin-token /api/state = %d, want 200", resp.StatusCode)
		}
	})

	// Unused-but-wired check: the SPA must not shadow /api/* with its
	// index.html fallback. Every /api/* prefix is registered explicitly (the
	// mux picks the most specific pattern), so an unknown /api path never
	// returns the app shell.
	t.Run("api not shadowed", func(t *testing.T) {
		for _, p := range []string{"/api/nope", "/api/nope/deep", "/api/statex"} {
			resp, body := webUIReq(t, ts, http.MethodGet, p, nil, "")
			if resp.StatusCode == http.StatusOK && strings.Contains(body, `data-view="dashboard"`) {
				t.Fatalf("%s served the SPA shell: %.200s", p, body)
			}
		}
	})
}

// TestWebUIShellMarkers guards the fixed pieces the browser journey (Part C)
// and the shell tests depend on: nav labels, the login form, and the reduced
// motion styles.
func TestWebUIShellMarkers(t *testing.T) {
	_, ts := buildWebUITestServer(t)
	_, body := webUIReq(t, ts, http.MethodGet, "/", nil, "")
	if !strings.Contains(body, `<form id="login-form"`) {
		t.Fatalf("login form missing")
	}
	// The form must have a submit button so Enter submits (verified live in
	// the browser journey).
	if !strings.Contains(body, `type="submit"`) {
		t.Fatalf("login form has no submit button")
	}
	resp, css := webUIReq(t, ts, http.MethodGet, "/styles.css", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("styles = %d", resp.StatusCode)
	}
	if !strings.Contains(css, "@media (prefers-reduced-motion: reduce)") {
		t.Fatalf("reduced-motion block missing")
	}
	if !strings.Contains(css, "animation-duration: .01ms !important") {
		t.Fatalf("reduced-motion block incomplete")
	}
}

// TestWebUIMobileM2Markers guards the phone layout of statistics and
// sessions (M2): the card tables, the phone-only controls and the single
// phone breakpoint in mobile.css.
func TestWebUIMobileM2Markers(t *testing.T) {
	_, ts := buildWebUITestServer(t)
	resp, css := webUIReq(t, ts, http.MethodGet, "/mobile.css", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mobile.css = %d", resp.StatusCode)
	}
	if !strings.Contains(css, "/* ==== M2:") || !strings.Contains(css, "/* ==== end M2 ==== */") {
		t.Fatalf("mobile.css M2 section markers missing")
	}
	if !strings.Contains(css, "@media (max-width: 720px), (max-height: 500px) and (pointer: coarse)") {
		t.Fatalf("phone breakpoint missing from mobile.css")
	}
	resp, js := webUIReq(t, ts, http.MethodGet, "/app.js", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("app.js = %d", resp.StatusCode)
	}
	for _, m := range []string{
		"m-cards",        // statistics and sessions tables as cards
		"data-prio=",     // visible values and the ones behind Show details
		"m-toggle",       // Details button of a card (aria-expanded)
		"cardOpenState",  // open cards survive a live redraw
		"stats-sort-key", // Sort by select of the Sessions card
	} {
		if !strings.Contains(js, m) {
			t.Fatalf("app.js missing M2 marker %q", m)
		}
	}
	// CSP: no inline style or handler attributes in the markup.
	for _, file := range []string{"/app.js", "/models.js", "/routing.js", "/about.js"} {
		resp, js := webUIReq(t, ts, http.MethodGet, file, nil, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s = %d", file, resp.StatusCode)
		}
		for _, bad := range []string{` style="`, ` onclick="`} {
			if strings.Contains(js, bad) {
				t.Fatalf("%s contains inline %q", file, bad)
			}
		}
	}
}

// TestWebUIMobileM3Markers guards the phone layout of settings, accounts and
// the Remote PC pages (M3): the section headers that open and close, the
// grouped settings list, the move actions of the account menu and the Models
// list, all in the M3 section of mobile.css.
func TestWebUIMobileM3Markers(t *testing.T) {
	_, ts := buildWebUITestServer(t)
	resp, css := webUIReq(t, ts, http.MethodGet, "/mobile.css", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mobile.css = %d", resp.StatusCode)
	}
	if !strings.Contains(css, "/* ==== M3:") || !strings.Contains(css, "/* ==== end M3 ==== */") {
		t.Fatalf("mobile.css M3 section markers missing")
	}
	for _, m := range []string{
		".sec-body[hidden] { display: none !important; }", // a closed section stays closed
		".disc-btn[aria-expanded=\"true\"]",               // the open state shows in the header
		"data-grp=\"conn\"",                               // the settings groups order the cards
		"#mach-models .mm-list",                           // the Models list scrolls inside its card
		".drag-handle { display: none; }",                 // no drag on touch
	} {
		if !strings.Contains(css, m) {
			t.Fatalf("mobile.css missing M3 rule %q", m)
		}
	}
	resp, js := webUIReq(t, ts, http.MethodGet, "/app.js", nil, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("app.js = %d", resp.StatusCode)
	}
	for _, m := range []string{
		"discloseSections", // cards become sections on phones
		"phoneOpen",        // open sections survive a redraw
		"aria-controls",    // the header button names the section it opens
		"set-group",        // Settings group headings
		"move-up",          // Move up in the account menu
		"move-down",        // Move down in the account menu
		"saveVisibleOrder", // the same save as a drop
		"syncMoveButtons",  // the first row has no Move up
		"ar-break",         // badges start a second line in an account row
		"machineCheckChoices",
	} {
		if !strings.Contains(js, m) {
			t.Fatalf("app.js missing M3 marker %q", m)
		}
	}
	for _, bad := range []string{` style="`, ` onclick="`} {
		if strings.Contains(js, bad) {
			t.Fatalf("app.js contains inline %q", bad)
		}
	}
}

// TestWebUISSEFirstFrameGuards the SSE first-frame contract independently
// (the browser EventSource relies on it to skip the initial state fetch).
func TestWebUISSEFirstFrame(t *testing.T) {
	_, ts := buildWebUITestServer(t)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookie jar: %v", err)
	}
	client := &http.Client{Jar: jar}
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login",
		strings.NewReader(`{"username":"test-admin","password":"test-admin-password"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	_, session := loginResp(t, string(b))

	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/api/events", nil)
	req.Header.Set("Authorization", "Bearer "+session)
	sse, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	defer sse.Body.Close()
	rd := bufio.NewReader(sse.Body)
	// The first non-empty line must be the event name of the snapshot.
	var firstEvent string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		line, err := rd.ReadString('\n')
		if err != nil {
			break
		}
		if strings.HasPrefix(line, "event:") {
			firstEvent = strings.TrimSpace(line)
			break
		}
	}
	if firstEvent != "event: state" {
		t.Fatalf("first SSE event = %q, want \"event: state\"", firstEvent)
	}
}

// TestWebUIOpencodeSignin covers the opencode pieces of the web UI: the static
// markers of the approve view, the Settings card, the Models checkbox and the
// Users revoke line, plus the API calls those views make (sign-in list,
// approve, settings save with the Show-in-opencode list, console revoke).
func TestWebUIOpencodeSignin(t *testing.T) {
	srv, ts := buildWebUITestServer(t)
	auth := map[string]string{"Authorization": "Bearer tok"}

	t.Run("static markers", func(t *testing.T) {
		_, appJS := webUIReq(t, ts, http.MethodGet, "/app.js", nil, "")
		for _, want := range []string{
			"opencode-approve", // approve view route
			"Approved. opencode on that PC is now signed in to GoProxy.",
			"New user: ",               // default new-user choice
			"Connect opencode by hand", // Settings card
			"Address opencode uses to reach GoProxy",
			"Provider name in opencode",
			"Workspace name",
			"Revoke",           // Users revoke
			"wants to sign in", // toast on the SSE event
		} {
			if !strings.Contains(appJS, want) {
				t.Fatalf("app.js missing %q", want)
			}
		}
		if _, js := webUIReq(t, ts, http.MethodGet, "/models.js", nil, ""); !strings.Contains(js, "Show in opencode") {
			t.Fatal("models.js has no Show in opencode")
		}
		_, apiJS := webUIReq(t, ts, http.MethodGet, "/api.js", nil, "")
		if !strings.Contains(apiJS, "opencode.signin.pending") {
			t.Fatalf("api.js does not subscribe to opencode.signin.pending")
		}
	})

	t.Run("pending sign-in is listed and approved", func(t *testing.T) {
		_, userCode, err := srv.opts.Devices.Start("192.168.1.20", "opencode/2.5.1")
		if err != nil {
			t.Fatalf("start sign-in: %v", err)
		}
		resp, body := webUIReq(t, ts, http.MethodGet, "/api/opencode/signins", auth, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET signins = %d: %s", resp.StatusCode, body)
		}
		var list struct {
			Pending []struct {
				UserCode string `json:"userCode"`
				IP       string `json:"ip"`
			} `json:"pending"`
			Users []struct {
				ID             string `json:"id"`
				ConsoleSignins int    `json:"consoleSignins"`
			} `json:"users"`
		}
		if err := json.Unmarshal([]byte(body), &list); err != nil {
			t.Fatalf("decode signins: %v", err)
		}
		if len(list.Pending) != 1 || list.Pending[0].UserCode != userCode || list.Pending[0].IP != "192.168.1.20" {
			t.Fatalf("pending = %+v, want one sign-in %s from 192.168.1.20", list.Pending, userCode)
		}

		// The approve view's default choice: a new user named after the PC.
		resp, body = webUIReq(t, ts, http.MethodPost, "/api/opencode/signins/approve", auth,
			`{"userCode":"`+userCode+`","newUserName":"opencode on 192.168.1.20"}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("approve = %d: %s", resp.StatusCode, body)
		}
		var approved struct {
			UserID string `json:"userID"`
		}
		if err := json.Unmarshal([]byte(body), &approved); err != nil || approved.UserID == "" {
			t.Fatalf("approve reply %q: %v", body, err)
		}
		_, body = webUIReq(t, ts, http.MethodGet, "/api/opencode/signins", auth, "")
		if !strings.Contains(body, `"pending":[]`) {
			t.Fatalf("sign-in still pending after approve: %.300s", body)
		}
		if !strings.Contains(body, `"consoleSignins":1`) {
			t.Fatalf("approved user has no console sign-in: %.300s", body)
		}

		// Users page: revoke clears the user's console sign-ins.
		resp, body = webUIReq(t, ts, http.MethodPost, "/api/users/"+approved.UserID+"/console-revoke", auth, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("console-revoke = %d: %s", resp.StatusCode, body)
		}
		_, body = webUIReq(t, ts, http.MethodGet, "/api/opencode/signins", auth, "")
		if !strings.Contains(body, `"consoleSignins":0`) {
			t.Fatalf("revoke did not clear sign-ins: %.300s", body)
		}
	})

	t.Run("settings and Show in opencode round-trip", func(t *testing.T) {
		resp, body := webUIReq(t, ts, http.MethodPut, "/api/settings", auth,
			`{"opencode":{"providerID":"my-goproxy","workspaceName":"Home","models":["deepseek-v4-flash"],"modelsSet":true}}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT opencode settings = %d: %s", resp.StatusCode, body)
		}
		// The UI reads the opencode card and the Models checkboxes from
		// GET /api/settings (the state snapshot does not carry them).
		resp, body = webUIReq(t, ts, http.MethodGet, "/api/settings", auth, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET settings = %d", resp.StatusCode)
		}
		for _, want := range []string{`"providerID":"my-goproxy"`, `"workspaceName":"Home"`, `"modelsSet":true`, `"models":["deepseek-v4-flash"]`} {
			if !strings.Contains(body, want) {
				t.Fatalf("settings.opencode missing %s: %.400s", want, body)
			}
		}
		resp, body = webUIReq(t, ts, http.MethodGet, "/api/opencode/connect", auth, "")
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, "opencode auth login opencode --method device --answer server=") {
			t.Fatalf("connect = %d: %s", resp.StatusCode, body)
		}
	})
}

// TestWebUIRemotePCs covers the Remote PCs pages: the nav entry, the list,
// the add dialog and the PC page. The UI is vanilla JS, so the checks are the
// markers the views render and the API paths they call.
func TestWebUIRemotePCs(t *testing.T) {
	_, ts := buildWebUITestServer(t)

	_, indexHTML := webUIReq(t, ts, http.MethodGet, "/", nil, "")
	if !strings.Contains(indexHTML, `data-view="machines"`) || !strings.Contains(indexHTML, "Remote PCs") {
		t.Fatalf("nav entry for Remote PCs missing from index.html")
	}

	_, appJS := webUIReq(t, ts, http.MethodGet, "/app.js", nil, "")
	for _, want := range []string{
		"Remote PCs",
		"Add PC",
		"Not confirmed",
		"Online",
		"Offline",
		"untested version",
		"Check now",
		"Last checked", // list column
		"/api/machines",
		"/api/machines/ssh-key",
		"/hostkey",
		"/install-key",
		"/check",
		"Confirm this is the PC's key: ",
		"I'll add GoProxy's key myself",
		"Use my SSH password once",
		"Also remove GoProxy's key from the PC",
		"This PC's identity changed. Confirm only if you reinstalled it.",
		"opencode",
		"Web UI",
		"Usage",
		"Terminal",
		"web login required",
		// PC setup options (Task 4): opencode, Web UI and Usage sections.
		"/actions/",
		"/webui",
		"/webui/password",
		"/jobs/",
		"/console-revoke",
		"Not installed",
		"Installed ",
		"Connected to GoProxy",
		"Web UI on",
		"Install",
		"Update",
		"Connect to GoProxy",
		"Disconnect",
		"This signs opencode on ",
		"GoProxy becomes the active one",
		"The goproxy block in its config file is removed after a backup.",
		"machine-job-log",
		"machine-spin",
		"Off",
		"On at http://",
		"Configured but not reachable",
		"Reachable from the local network",
		"Apply",
		"Show password",
		"New password",
		"Open",
		"Anyone with this password can run commands on ",
		"Revoke sign-in",
		"Today",
		"Last 7 days",
		"Admin password",
		"New web UI password",
		// Browser terminal (Task 3): the button, the ticket and socket paths,
		// the password re-check, the panel controls and the close texts.
		"Open terminal",
		"data-term=",
		"for a new terminal",
		"data-job-close",
		"Search models",
		"mm-result",
		"minimumContrastRatio",
		"Default model",
		"'/models'",
		"Setup OpenCode",
		"/actions/setup",
		// Setup can give the PC's opencode the Remote PCs (MCP).
		"wp-mcp-pc",
		"mcpMachines",
		"adminPassword",
		"Untick everything to take the access away.",
		// DSH's own web settings replacing GoProxy's provider.
		"st.dshOverridden",
		"replace GoProxy\\'s provider.",
		// A key for all PCs, also ones added later: the switch in the key
		// dialog, Setup OpenCode and the DSH section, and the key list.
		"All PCs, also ones added later",
		"mcp-all-toggle",
		"mcpAllMachines",
		"dshMCPAllMachines",
		"allMachines: all",
		"return 'All PCs'",
		"k.allMachines ||",
		"/terminal-ticket",
		"/terminal",
		"?ticket=",
		"password required",
		"Admin password",
		"Full screen",
		"Reconnect",
		"Connected to ",
		"Closed: ",
		"Shell exited",
		"Closed after 30 minutes idle",
		"Too many terminals open. End one on its PC's page first",
		"Back to terminal",
		"keep: true",
		"/terminals/",
		"Apps on this PC",
		"'/apps/' + encodeURIComponent(app.id) + '/open'",
		"Couldn't connect",
		// AI access to Remote PCs (MCP) settings card, key dialogs and the PC page.
		"AI access to Remote PCs (MCP)",
		"AI tools with a key can run commands and long jobs and change files on the PCs you choose.",
		"Whoever has a key can do what the PC\\'s user can do, and text that a model reads can trick it. ",
		"Start with a PC you can afford to lose.",
		"Allow AI tools to use Remote PCs",
		"Turn off AI access?",
		"Turn on AI access",
		"Address for AI tools",
		"New key",
		"running now",
		"no PCs",
		"never",
		"Edit key",
		"Delete key",
		"New AI key",
		"Key created",
		"This is the only time you see it.",
		"The key itself cannot be shown again.",
		"GOPROXY_MCP_KEY",
		"claude mcp add --transport http goproxy-pcs ",
		"[mcp_servers.goproxy-pcs]",
		"tool_timeout_sec = 620",
		"'/api/mcp'",
		"'/api/mcp/keys'",
		"/api/mcp/keys/",
		"'password required'",
		"AI access:",
		"mach-mcp-access",
		"mcp-detail",
		"Command by ",
		"SSH access by ",
		"Job started by ",
		"File written by ",
		"'/api/mcp/history?limit=200&pc='",
	} {
		if !strings.Contains(appJS, want) {
			t.Fatalf("app.js missing %q", want)
		}
	}

	for _, want := range []string{
		`href="vendor/xterm/xterm.css"`,
		`src="vendor/xterm/xterm.js"`,
		`src="vendor/xterm/addon-fit.js"`,
	} {
		if !strings.Contains(indexHTML, want) {
			t.Fatalf("index.html missing %s", want)
		}
	}
	for _, path := range []string{"/vendor/xterm/xterm.js", "/vendor/xterm/addon-fit.js", "/vendor/xterm/xterm.css"} {
		resp, body := webUIReq(t, ts, http.MethodGet, path, nil, "")
		if resp.StatusCode != http.StatusOK || len(body) == 0 {
			t.Fatalf("GET %s = %d, %d bytes", path, resp.StatusCode, len(body))
		}
	}

	_, stateJS := webUIReq(t, ts, http.MethodGet, "/state.js", nil, "")
	if !strings.Contains(stateJS, "machine.updated") {
		t.Fatalf("state.js does not handle machine.updated")
	}
	if !strings.Contains(stateJS, "machine.job") {
		t.Fatalf("state.js does not handle machine.job")
	}
	if strings.Contains(appJS, "Coming in a later update") {
		t.Fatalf("app.js still shows the Coming in a later update placeholder")
	}
}

// TestWebUITerminalInputChunked: the server reads at most 64 KiB per websocket
// message and closes the terminal on more, so terminal input is sent in
// frames of at most 16 KiB and never splits a UTF-8 sequence.
func TestWebUITerminalInputChunked(t *testing.T) {
	_, ts := buildWebUITestServer(t)
	_, appJS := webUIReq(t, ts, http.MethodGet, "/app.js", nil, "")
	for _, want := range []string{
		"TERM_CHUNK_BYTES = 16 * 1024",
		"new TextEncoder().encode(s)",
		"(bytes[end] & 0xc0) === 0x80",
	} {
		if !strings.Contains(appJS, want) {
			t.Fatalf("app.js missing %q", want)
		}
	}
}

// TestWebUIApproveFirstUserNote: the first approval creates an enabled API
// user, after which the proxy requires a key from every client. The approve
// view says so while there are no API users and no proxy token.
func TestWebUIApproveFirstUserNote(t *testing.T) {
	_, ts := buildWebUITestServer(t)
	_, appJS := webUIReq(t, ts, http.MethodGet, "/app.js", nil, "")
	for _, want := range []string{
		"Approving creates the first API user. From then on, every client must send a key; clients that send none will be refused.",
		"oc-first-user-note",
	} {
		if !strings.Contains(appJS, want) {
			t.Fatalf("app.js missing %q", want)
		}
	}
}

// TestWebUILowWriteAndLogCards checks the markers of the low-write card and the
// daemon log card in the Settings page, and the calls they make.
func TestWebUILowWriteAndLogCards(t *testing.T) {
	_, ts := buildWebUITestServer(t)
	_, appJS := webUIReq(t, ts, http.MethodGet, "/app.js", nil, "")
	for _, want := range []string{
		"Low-write mode (SD card)",
		"Memory for data kept in RAM (MB)",
		"Saved at once:",
		"Saved every 30 minutes:",
		"Kept only in memory, lost on restart:",
		"set-lowwrite-mb",
		"/api/logs?n=500",
		"set-log-refresh",
	} {
		if !strings.Contains(appJS, want) {
			t.Fatalf("app.js missing %q", want)
		}
	}
	if strings.Contains(appJS, "Memory must be 32 to 200 MB") == false {
		t.Fatal("app.js must check the 32 to 200 MB range before saving")
	}
	_, css := webUIReq(t, ts, http.MethodGet, "/styles.css", nil, "")
	if !strings.Contains(css, ".log-view") || !strings.Contains(css, ".lowwrite-list") {
		t.Fatal("styles.css missing the low-write or log rules")
	}
}

// TestWebUIAlignedCardsAndCheckInterval: account cards keep six parts in a
// fixed order (subgrid rows), the Remote PC "Open web UI" button sits between
// Open terminal and Check now, and the Remote PC check interval is a Settings
// select that drives the periodic check.
func TestWebUIAlignedCardsAndCheckInterval(t *testing.T) {
	_, ts := buildWebUITestServer(t)
	_, appJS := webUIReq(t, ts, http.MethodGet, "/app.js", nil, "")
	for _, want := range []string{
		"accountSlot('account-bench'",
		"accountSlot('account-plan'",
		"accountSlot('account-tracked'",
		"accountSlot('account-bars'",
		"aria-hidden=\"true\"",
		"Open web UI",
		"machOpenWebHTML(",
		"Turn the web UI on in this PC's settings",
		"machine-webui",
		"rel=\"noopener\"",
		"id=\"mach-webui-slot\"",
		"machineCheckSec",
		"set-machine-check",
		"Check Remote PCs",
		"Off (only Check now)",
		"Every minute",
		"machineCheckOptions(",
		"checkMachine(id, true)",
		"machineAutoTick",
		"refreshMachinePage(",
		"paintMachineStatus",
		"document.hidden",
	} {
		if !strings.Contains(appJS, want) {
			t.Fatalf("app.js missing %q", want)
		}
	}
	if strings.Contains(appJS, "openRequestLog()") {
		t.Fatal("the request log dialog needs a title")
	}
	if strings.Contains(appJS, "MACHINE_RECHECK_MS") {
		t.Fatal("app.js still uses the fixed MACHINE_RECHECK_MS constant")
	}
	if strings.Contains(appJS, "'Open'") {
		t.Fatal("the old Open link in the Web UI section must be removed")
	}
	_, css := webUIReq(t, ts, http.MethodGet, "/styles.css", nil, "")
	for _, want := range []string{"subgrid", ".account-bars { margin-top: auto; }", ".btn.is-disabled"} {
		if !strings.Contains(css, want) {
			t.Fatalf("styles.css missing %q", want)
		}
	}
}

// TestWebUIPhoneMarkers guards the phone layout (mobile.css, the tab bar, the
// sheets, the terminal keys and the home-screen links) against silent drops:
// each marker is a piece the browser checks depend on.
func TestWebUIPhoneMarkers(t *testing.T) {
	_, ts := buildWebUITestServer(t)
	_, page := webUIReq(t, ts, http.MethodGet, "/", nil, "")
	for _, want := range []string{
		`viewport-fit=cover`,
		`name="theme-color"`,
		`rel="manifest" href="/manifest.webmanifest`,
		`rel="apple-touch-icon"`,
		`<nav class="tabbar" id="tabbar" aria-label="Main">`,
		`id="tab-more"`,
		`Lockout: 5 failed attempts within 15 min`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("index.html missing %q", want)
		}
	}
	_, css := webUIReq(t, ts, http.MethodGet, "/mobile.css", nil, "")
	for _, want := range []string{
		"@media (max-width: 720px), (max-height: 500px) and (pointer: coarse)",
		"env(safe-area-inset-bottom",
		".tabbar {",
		"#app-shell.kbd-open .tabbar",
		"--vvh",
		"sheetUp",
		"/* ==== M1: shell and basics ==== */",
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("mobile.css missing %q", want)
		}
	}
	_, appJS := webUIReq(t, ts, http.MethodGet, "/app.js", nil, "")
	for _, want := range []string{
		"syncVisualViewport",
		"setProperty('--vvh'",
		"MORE_VIEWS",
		"aria-current",
		"termPaste(t)",
		"data-key=\"ctrlc\"",
		"TERM_KEYS_APP = { up: '\\x1bOA', down: '\\x1bOB', right: '\\x1bOC', left: '\\x1bOD' }",
	} {
		if !strings.Contains(appJS, want) {
			t.Fatalf("app.js missing %q", want)
		}
	}
	resp, _ := webUIReq(t, ts, http.MethodGet, "/manifest.webmanifest", nil, "")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/manifest+json") {
		t.Fatalf("manifest = %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
}
