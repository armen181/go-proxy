//go:build !windows

package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/console"
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/mcp"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
	"github.com/goproxy/goproxy-core/internal/terminal"
)

// fakeClock is a settable clock for session, password and ticket ages.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// termFixture is the admin API with a machines service over a loopback SSH
// server, a terminal manager and an injectable clock.
type termFixture struct {
	srv   *Server
	ts    *httptest.Server
	ssh   *sshtest.Server
	svc   *machines.Service
	live  *config.LiveConfig
	clock *fakeClock
	bus   *proxy.EventBus
	// models is what GoProxy would offer opencode.
	models []console.Model
}

func newTermFixture(t *testing.T) *termFixture {
	t.Helper()
	cfg := config.New()
	seedTestAdminAuth(t, cfg)
	live := config.NewLiveConfig(cfg)
	bus := proxy.NewEventBus()
	ms := machines.New(machines.Options{Live: live, Comment: "goproxy@test"})
	f := &termFixture{live: live}
	// The MCP server is wired but off (settings.mcp), as in a fresh install.
	h := mcp.NewHandler(mcp.Deps{
		Enabled: func() bool { m := live.Get().Settings.MCP; return m != nil && m.Enabled },
		Lookup: func(tok string) (mcp.Caller, bool) {
			k, ok := live.MatchMCPKey(tok)
			return mcp.Caller{KeyID: k.ID, Name: k.Name, Machines: k.Machines, AllMachines: k.AllMachines}, ok
		},
		Machines: ms,
	})
	srv := New(Options{
		OpencodeModels: f.listModels,
		Token:          testToken, Live: live, Bus: bus, Machines: ms, MCP: h, Version: "test",
		Terminals: terminal.NewManager(4, 30*time.Minute),
	})
	clk := &fakeClock{t: time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)}
	srv.sessions.clock = clk.Now
	f.srv = srv
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	f.ts, f.svc, f.clock, f.bus = ts, ms, clk, bus
	f.ssh = sshtest.Start(t, sshtest.Options{Password: testMachinePassword})
	return f
}

// call sends one request and decodes the JSON answer.
func (f *termFixture) call(t *testing.T, method, path, token string, body any) (int, map[string]any) {
	t.Helper()
	resp := authReq(t, method, f.ts.URL+path, token, body)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp.StatusCode, out
}

// addMachine adds the SSH test server as a PC, pins its host key and installs
// GoProxy's key, returning the PC id.
func (f *termFixture) addMachine(t *testing.T) string {
	t.Helper()
	host, portStr, err := net.SplitHostPort(f.ssh.Addr)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portStr)
	code, out := f.call(t, http.MethodPost, "/api/machines", testToken,
		map[string]any{"name": "Office", "host": host, "port": port, "user": "pcuser"})
	if code != http.StatusCreated {
		t.Fatalf("add = %d %v, want 201", code, out)
	}
	m := out["machine"].(map[string]any)
	id := m["id"].(string)
	fp := m["fingerprint"].(string)
	if code, out := f.call(t, http.MethodPost, "/api/machines/"+id+"/hostkey", testToken, map[string]any{"fingerprint": fp}); code != http.StatusOK {
		t.Fatalf("confirm = %d %v, want 200", code, out)
	}
	if code, out := f.call(t, http.MethodPost, "/api/machines/"+id+"/install-key", testToken, map[string]any{"password": testMachinePassword}); code != http.StatusOK {
		t.Fatalf("install-key = %d %v, want 200", code, out)
	}
	return id
}

// passwordLogin signs in with the seeded admin credentials and returns the
// web session token. Its passwordAt is the fake clock's current time.
func (f *termFixture) passwordLogin(t *testing.T) string {
	t.Helper()
	code, out := f.call(t, http.MethodPost, "/api/auth/login", "",
		map[string]any{"username": testAdminUsername, "password": testAdminPassword})
	if code != http.StatusOK {
		t.Fatalf("password login = %d %v, want 200", code, out)
	}
	tok, _ := out["session"].(string)
	if tok == "" {
		t.Fatalf("login returned no session: %v", out)
	}
	return tok
}

// wsURL returns the terminal websocket URL for a PC and ticket.
func (f *termFixture) wsURL(id, ticket string) string {
	return "ws" + strings.TrimPrefix(f.ts.URL, "http") + "/api/machines/" + id + "/terminal?ticket=" + ticket
}

// httpURL is the same terminal path over plain HTTP, for refusals that never
// upgrade.
func (f *termFixture) httpURL(id, ticket string) string {
	return f.ts.URL + "/api/machines/" + id + "/terminal?ticket=" + ticket
}

// mintTicket asks for a terminal ticket and returns it (failing the test on
// anything but 200).
func (f *termFixture) mintTicket(t *testing.T, id, token string, body any) string {
	t.Helper()
	code, out := f.call(t, http.MethodPost, "/api/machines/"+id+"/terminal-ticket", token, body)
	if code != http.StatusOK {
		t.Fatalf("terminal-ticket = %d %v, want 200", code, out)
	}
	tk, _ := out["ticket"].(string)
	if tk == "" {
		t.Fatalf("terminal-ticket returned no ticket: %v", out)
	}
	return tk
}

// TestTerminalTicketNeedsRecentPassword: a web session whose password was
// entered more than 10 minutes ago needs the password again; a correct one
// refreshes it, a wrong one is refused.
func TestTerminalTicketNeedsRecentPassword(t *testing.T) {
	f := newTermFixture(t)
	id := f.addMachine(t)
	sess := f.passwordLogin(t)

	f.clock.Advance(11 * time.Minute)
	code, out := f.call(t, http.MethodPost, "/api/machines/"+id+"/terminal-ticket", sess, nil)
	if code != http.StatusUnauthorized || out["error"] != "password required" {
		t.Fatalf("stale session without password = %d %v, want 401 password required", code, out)
	}

	code, out = f.call(t, http.MethodPost, "/api/machines/"+id+"/terminal-ticket", sess,
		map[string]any{"password": "not-the-password"})
	if code != http.StatusUnauthorized {
		t.Fatalf("wrong password = %d %v, want 401", code, out)
	}

	code, out = f.call(t, http.MethodPost, "/api/machines/"+id+"/terminal-ticket", sess,
		map[string]any{"password": testAdminPassword})
	if code != http.StatusOK || out["ticket"] == nil {
		t.Fatalf("correct password = %d %v, want 200 with ticket", code, out)
	}

	// The re-check refreshed passwordAt: no password is needed right away.
	code, out = f.call(t, http.MethodPost, "/api/machines/"+id+"/terminal-ticket", sess, nil)
	if code != http.StatusOK {
		t.Fatalf("after re-check without password = %d %v, want 200", code, out)
	}
}

// TestTerminalTicketDeviceTokenForbidden: a phone token never gets a ticket.
func TestTerminalTicketDeviceTokenForbidden(t *testing.T) {
	f := newTermFixture(t)
	id := f.addMachine(t)
	_, devTok := createAPIToken(t, f.ts.URL, "phone")

	code, out := f.call(t, http.MethodPost, "/api/machines/"+id+"/terminal-ticket", devTok, nil)
	if code != http.StatusForbidden {
		t.Fatalf("device token = %d %v, want 403", code, out)
	}
}

// TestTerminalTicketSingleUseAndBound: a ticket is refused for another PC, is
// consumed by that attempt, and expires after 60 seconds.
func TestTerminalTicketSingleUseAndBound(t *testing.T) {
	f := newTermFixture(t)
	id := f.addMachine(t)

	// Wrong machine: refused, and the ticket is spent.
	tk := f.mintTicket(t, id, testToken, nil)
	resp, err := http.Get(f.httpURL("other-pc", tk))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("other machine = %d, want 401", resp.StatusCode)
	}
	resp, err = http.Get(f.httpURL(id, tk))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reuse after a bound mismatch = %d, want 401", resp.StatusCode)
	}

	// Expired: 61 seconds on the fake clock.
	tk = f.mintTicket(t, id, testToken, nil)
	f.clock.Advance(61 * time.Second)
	resp, err = http.Get(f.httpURL(id, tk))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("ticket after 61s = %d, want 401", resp.StatusCode)
	}
}

// TestTerminalEndToEnd: ticket, websocket, echo, exit. The activity log gets
// the opened and closed entries and never the terminal text.
func TestTerminalEndToEnd(t *testing.T) {
	f := newTermFixture(t)
	id := f.addMachine(t)
	tk := f.mintTicket(t, id, testToken, map[string]any{"cols": 100, "rows": 30})

	// A same-origin page (Origin equal to the admin listener) must be allowed.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, f.wsURL(id, tk), &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{f.ts.URL}},
	})
	if err != nil {
		t.Fatalf("dial terminal: %v", err)
	}
	defer ws.CloseNow()

	if err := ws.Write(ctx, websocket.MessageBinary, []byte("echo hi-term\n")); err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	for !strings.Contains(got.String(), "hi-term") {
		_, data, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("read before echo: %v (got %q)", err, got.String())
		}
		got.Write(data)
	}
	if err := ws.Write(ctx, websocket.MessageBinary, []byte("exit\n")); err != nil {
		t.Fatal(err)
	}
	for {
		_, _, err := ws.Read(ctx)
		if err != nil {
			if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
				t.Fatalf("close status = %d (%v), want 1000", websocket.CloseStatus(err), err)
			}
			break
		}
	}

	// The close hook runs after the socket closes; wait for it to be logged.
	var acts []machines.Activity
	deadline := time.Now().Add(10 * time.Second)
	for {
		acts = f.svc.Activity(id)
		if hasAction(acts, "Terminal closed") || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}
	if !hasAction(acts, "Terminal opened") || !hasAction(acts, "Terminal closed") {
		t.Fatalf("activity lacks terminal entries: %+v", acts)
	}
	_, raw := f.call(t, http.MethodGet, "/api/machines/"+id, testToken, nil)
	rawJSON, _ := json.Marshal(raw)
	if strings.Contains(string(rawJSON), "hi-term") {
		t.Fatal("machine activity leaks terminal output")
	}
}

func hasAction(acts []machines.Activity, action string) bool {
	for _, a := range acts {
		if a.Action == action {
			return true
		}
	}
	return false
}

// TestTerminalHostKeyChangedCloses4003: a PC whose host key changed after the
// pin is refused with close code 4003 and nothing runs on it.
// Browsers send Accept-Encoding: gzip on the websocket handshake too. The JSON
// gzip wrapper must leave that request alone, or the terminal answers 501.
func TestTerminalOpensWithAcceptEncodingGzip(t *testing.T) {
	f := newTermFixture(t)
	id := f.addMachine(t)
	tk := f.mintTicket(t, id, testToken, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ws, resp, err := websocket.Dial(ctx, f.wsURL(id, tk), &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Origin":          []string{f.ts.URL},
			"Accept-Encoding": []string{"gzip, deflate, br"},
		},
	})
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial terminal with Accept-Encoding gzip: status %d, %v", status, err)
	}
	defer ws.CloseNow()
	if err := ws.Write(ctx, websocket.MessageBinary, []byte("echo gz-term\n")); err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	for !strings.Contains(got.String(), "gz-term") {
		_, data, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("read before echo: %v (got %q)", err, got.String())
		}
		got.Write(data)
	}
}

func TestTerminalHostKeyChangedCloses4003(t *testing.T) {
	f := newTermFixture(t)
	id := f.addMachine(t)
	f.ssh.RotateHostKey()
	tk := f.mintTicket(t, id, testToken, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, f.wsURL(id, tk), nil)
	if err != nil {
		t.Fatalf("dial terminal: %v", err)
	}
	defer ws.CloseNow()
	_, _, err = ws.Read(ctx)
	if got := websocket.CloseStatus(err); got != 4003 {
		t.Fatalf("close status = %d (%v), want 4003", got, err)
	}
}

// TestTerminalRefusesForeignOrigin: a websocket upgrade from another site is
// refused before any ticket is used.
func TestTerminalRefusesForeignOrigin(t *testing.T) {
	f := newTermFixture(t)
	id := f.addMachine(t)
	tk := f.mintTicket(t, id, testToken, nil)

	req, err := http.NewRequest(http.MethodGet, f.httpURL(id, tk), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign origin = %d, want 403", resp.StatusCode)
	}
}

// Logging out (and changing the password, which ends every other login) must
// also end that login's terminals and unused tickets: a shell is the most
// powerful thing a session can hold.
func TestLogoutEndsItsTerminals(t *testing.T) {
	f := newTermFixture(t)
	id := f.addMachine(t)
	sess := f.passwordLogin(t)
	tk := f.mintTicket(t, id, sess, map[string]any{})
	spare := f.mintTicket(t, id, sess, map[string]any{})
	opTicket := f.mintTicket(t, id, testToken, map[string]any{})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	open := func(ticket string) *websocket.Conn {
		t.Helper()
		ws, _, err := websocket.Dial(ctx, f.wsURL(id, ticket), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{f.ts.URL}}})
		if err != nil {
			t.Fatalf("dial terminal: %v", err)
		}
		if err := ws.Write(ctx, websocket.MessageBinary, []byte("echo up\n")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ws.Read(ctx); err != nil {
			t.Fatal(err)
		}
		return ws
	}
	ws := open(tk)
	defer ws.CloseNow()
	opWS := open(opTicket)
	defer opWS.CloseNow()

	if code, body := f.call(t, http.MethodPost, "/api/auth/logout", sess, nil); code != http.StatusOK && code != http.StatusNoContent {
		t.Fatalf("logout: %d %v", code, body)
	}
	closed := make(chan error, 1)
	go func() {
		for {
			if _, _, err := ws.Read(ctx); err != nil {
				closed <- err
				return
			}
		}
	}()
	select {
	case err := <-closed:
		if websocket.CloseStatus(err) == -1 {
			t.Fatalf("terminal ended without a close frame: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("terminal still open 5 s after logout")
	}
	resp, err := http.Get(f.httpURL(id, spare))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("ticket of a logged-out session: %d, want 401", resp.StatusCode)
	}
	// The operator token's terminal is not part of that login.
	if err := opWS.Write(ctx, websocket.MessageBinary, []byte("echo still-here\n")); err != nil {
		t.Fatalf("operator terminal ended with the other login: %v", err)
	}
}
