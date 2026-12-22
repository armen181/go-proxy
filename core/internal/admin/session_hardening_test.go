package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// gpLockName is the legacy lockout cookie. Lockout no longer keys on it; the
// helpers still carry it so older call sites keep compiling.
const gpLockName = "gp_lock"

// loginFrom posts a password login directly to the handler with a chosen
// RemoteAddr, so tests can present several client IPs.
func loginFrom(t *testing.T, srv *Server, remote, username, password string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": username, "password": password})
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = remote
	req.Host = "127.0.0.1:4881" // a loopback Host, as a real browser or curl sends
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func setMustChange(t *testing.T, srv *Server, v bool) {
	t.Helper()
	if _, err := srv.opts.Live.Update(func(c *config.Config) error {
		c.AdminAuth.MustChange = v
		return nil
	}); err != nil {
		t.Fatalf("set mustChange: %v", err)
	}
}

// TestMustChangeSessionBlocked: a session created while the password must be
// changed gets 403 on protected routes until it changes the password.
func TestMustChangeSessionBlocked(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	setMustChange(t, srv, true)

	resp := passwordLoginReq(t, ts, testAdminUsername, testAdminPassword, nil)
	body := decodeBody(t, resp)
	sess, _ := body["session"].(string)
	if sess == "" || body["mustChangePassword"] != true {
		t.Fatalf("login = %v, want session + mustChangePassword", body)
	}
	resp = doReq(t, ts, http.MethodGet, "/api/state", sess, nil, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("mustChange /api/state = %d, want 403", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doReq(t, ts, http.MethodPost, "/api/auth/change-password", sess, nil, map[string]string{
		"currentPassword": testAdminPassword, "newPassword": "a-brand-new-passphrase",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("change-password = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doReq(t, ts, http.MethodGet, "/api/state", sess, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("after change /api/state = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
}

// TestLoginLockoutWithoutCookie: dropping the cookie does not reset the
// lockout; five bad logins from one IP lock it even for the right password.
func TestLoginLockoutWithoutCookie(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	for i := 0; i < 5; i++ {
		resp := passwordLoginReq(t, ts, testAdminUsername, "wrong", nil)
		resp.Body.Close()
	}
	resp := passwordLoginReq(t, ts, testAdminUsername, testAdminPassword, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("correct password after 5 cookieless failures = %d, want 429", resp.StatusCode)
	}
}

// TestLoginLockoutPerIP: five failures from one address lock that address
// only; another address (for example the owner on the LAN) still logs in.
// Locking a username globally would let anyone keep the owner out.
func TestLoginLockoutPerIP(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	attacker := "10.0.0.50:5000"
	for i := 1; i <= maxFails; i++ {
		rec := loginFrom(t, srv, attacker, testAdminUsername, "wrong")
		want := http.StatusUnauthorized
		if i == maxFails {
			want = http.StatusTooManyRequests // the threshold failure locks this IP
		}
		if rec.Code != want {
			t.Fatalf("failure %d = %d, want %d", i, rec.Code, want)
		}
	}
	rec := loginFrom(t, srv, attacker, testAdminUsername, testAdminPassword)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("correct password from locked IP = %d, want 429", rec.Code)
	}
	rec = loginFrom(t, srv, "10.0.0.99:5000", testAdminUsername, testAdminPassword)
	if rec.Code != http.StatusOK {
		t.Fatalf("login from another IP after attacker locked theirs = %d, want 200", rec.Code)
	}
}

// TestLoginLockMapBounded: the lock map never grows past its cap.
func TestLoginLockMapBounded(t *testing.T) {
	st := newSessionStore()
	for i := 0; i < 20000; i++ {
		st.recordFail(fmt.Sprintf("ip:10.%d.%d.%d", i/65536, (i/256)%256, i%256))
	}
	st.mu.Lock()
	n := len(st.locks)
	st.mu.Unlock()
	if n > maxLocks {
		t.Fatalf("len(locks) = %d, want <= %d", n, maxLocks)
	}
}

// TestLoginArgonConcurrencyBounded: at most two password verifications run at
// once, whatever the number of parallel logins.
func TestLoginArgonConcurrencyBounded(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	var inflight, peak int32
	orig := verifyPassword
	verifyPassword = func(pw string, hash, salt []byte) bool {
		n := atomic.AddInt32(&inflight, 1)
		for {
			p := atomic.LoadInt32(&peak)
			if n <= p || atomic.CompareAndSwapInt32(&peak, p, n) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		atomic.AddInt32(&inflight, -1)
		return orig(pw, hash, salt)
	}
	defer func() { verifyPassword = orig }()

	var wg sync.WaitGroup
	for i := 1; i <= 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			loginFrom(t, srv, fmt.Sprintf("10.1.0.%d:5000", i), testAdminUsername, testAdminPassword)
		}(i)
	}
	wg.Wait()
	if p := atomic.LoadInt32(&peak); p > kdfSlots {
		t.Fatalf("peak concurrent verifications = %d, want <= %d", p, kdfSlots)
	}
}

// TestChangePasswordRevokesOtherSessions: changing the password from one
// session revokes every other session but keeps the current one.
func TestChangePasswordRevokesOtherSessions(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	sessA := sessionFromLogin(t, ts)
	sessB := sessionFromLogin(t, ts)

	resp := doReq(t, ts, http.MethodPost, "/api/auth/change-password", sessA, nil, map[string]string{
		"currentPassword": testAdminPassword, "newPassword": "a-brand-new-passphrase",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("change-password = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doReq(t, ts, http.MethodGet, "/api/state", sessB, nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("other session after change = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()
	resp = doReq(t, ts, http.MethodGet, "/api/state", sessA, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("current session after change = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
}

func sessionFromLogin(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	resp := passwordLoginReq(t, ts, testAdminUsername, testAdminPassword, nil)
	body := decodeBody(t, resp)
	sess, _ := body["session"].(string)
	if sess == "" {
		t.Fatalf("login returned no session: %v", body)
	}
	return sess
}

// TestAuthRejectsQueryToken: ?token= no longer authenticates anything; the
// Authorization header does.
func TestAuthRejectsQueryToken(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp := doReq(t, ts, http.MethodGet, "/api/state?token="+testToken, "", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("?token= admin token = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()
	resp = doReq(t, ts, http.MethodGet, "/api/state", testToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bearer admin token = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
}

// TestSSETicketSingleUse: a minted ticket opens /api/events once; reuse fails.
func TestSSETicketSingleUse(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	sess := sessionFromLogin(t, ts)

	resp := doReq(t, ts, http.MethodPost, "/api/auth/sse-ticket", sess, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sse-ticket = %d, want 200", resp.StatusCode)
	}
	ticket, _ := decodeBody(t, resp)["ticket"].(string)
	if len(ticket) < 40 {
		t.Fatalf("ticket %q too short", ticket)
	}

	open := func(q string) int {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/events?ticket="+q, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("events: %v", err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := open(ticket); code != http.StatusOK {
		t.Fatalf("first ticket use = %d, want 200", code)
	}
	if code := open(ticket); code != http.StatusUnauthorized {
		t.Fatalf("second ticket use = %d, want 401", code)
	}
	if code := open(sess); code != http.StatusUnauthorized {
		t.Fatalf("session as ticket = %d, want 401", code)
	}
}

// TestSSETicketExpires: a ticket is dead after 60 s.
func TestSSETicketExpires(t *testing.T) {
	st := newSessionStore()
	clock := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	st.clock = func() time.Time { return clock }
	tok := st.mintTicket(callerSession)
	clock = clock.Add(ticketTTL + time.Second)
	if _, ok := st.redeemTicket(tok); ok {
		t.Fatalf("expired ticket redeemed")
	}
}

// TestSessionIdleTimeout: a session dies after 2 h without use, but an active
// session is kept alive (absolute TTL still 24 h).
func TestSessionIdleTimeout(t *testing.T) {
	st := newSessionStore()
	clock := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	st.clock = func() time.Time { return clock }
	idle := st.createSession(false)
	active := st.createSession(false)

	for i := 0; i < 3; i++ {
		clock = clock.Add(90 * time.Minute)
		if !st.valid(active) {
			t.Fatalf("active session expired at step %d", i)
		}
	}
	if st.valid(idle) {
		// idle was never touched: 4.5 h later it must be gone
		t.Fatalf("idle session still valid after 4.5 h")
	}
	if !st.valid(active) {
		t.Fatalf("active session expired within its absolute TTL")
	}
	clock = clock.Add(sessionTTL)
	if st.valid(active) {
		t.Fatalf("session outlived absolute TTL")
	}
}

// TestLockExpires: a lock lifts after lockDuration.
func TestLockExpires(t *testing.T) {
	st := newSessionStore()
	clock := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	st.clock = func() time.Time { return clock }
	for i := 0; i < maxFails; i++ {
		st.recordFail("ip:1.2.3.4")
	}
	if blocked, _ := st.checkLock("ip:1.2.3.4"); !blocked {
		t.Fatalf("not locked after %d failures", maxFails)
	}
	clock = clock.Add(lockDuration + time.Second)
	if blocked, _ := st.checkLock("ip:1.2.3.4"); blocked {
		t.Fatalf("still locked after lockDuration")
	}
}
