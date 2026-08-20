package admin

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// --- helpers ---

// loginReq posts {"token": t} to /api/auth/login, carrying (and returning)
// the gp_lock cookie.
func loginReq(t *testing.T, ts *httptest.Server, token string, jar map[string]string) *http.Response {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"token": token})
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("login req: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if jar != nil {
		if id, ok := jar[gpLockName]; ok && id != "" {
			req.AddCookie(&http.Cookie{Name: gpLockName, Value: id})
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if jar != nil && resp.StatusCode != http.StatusTooManyRequests {
		for _, c := range resp.Cookies() {
			if c.Name == gpLockName {
				jar[gpLockName] = c.Value
			}
		}
	}
	return resp
}

// passwordLoginReq posts {"username": u, "password": p} to /api/auth/login,
// carrying (and returning) the gp_lock cookie.
func passwordLoginReq(t *testing.T, ts *httptest.Server, username, password string, jar map[string]string) *http.Response {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": username, "password": password})
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("password login req: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if jar != nil {
		if id, ok := jar[gpLockName]; ok && id != "" {
			req.AddCookie(&http.Cookie{Name: gpLockName, Value: id})
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("password login: %v", err)
	}
	if jar != nil && resp.StatusCode != http.StatusTooManyRequests {
		for _, c := range resp.Cookies() {
			if c.Name == gpLockName {
				jar[gpLockName] = c.Value
			}
		}
	}
	return resp
}

// doReq runs a request with an optional bearer token / cookie jar and returns
// the response (body left open for the caller).
func doReq(t *testing.T, ts *httptest.Server, method, path, token string, jar map[string]string, body any) *http.Response {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, ts.URL+path, rd)
	if err != nil {
		t.Fatalf("req %s %s: %v", method, path, err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if jar != nil {
		if id, ok := jar[gpLockName]; ok && id != "" {
			req.AddCookie(&http.Cookie{Name: gpLockName, Value: id})
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

func decodeBody(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	defer resp.Body.Close()
	var v map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return v
}

// --- tests ---

func TestSessionLoginAndProtectedAccess(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jar := map[string]string{}

	// No token → 401 on a protected route.
	resp := doReq(t, ts, http.MethodGet, "/api/state", "", jar, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/state = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()

	// Login sets the lock cookie and returns a session.
	resp = loginReq(t, ts, testToken, jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d, want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	if body["ok"] != true {
		t.Fatalf("login ok = %v", body["ok"])
	}
	sess, _ := body["session"].(string)
	if sess == "" {
		t.Fatalf("login returned no session: %v", body)
	}
	if jar[gpLockName] == "" {
		t.Fatalf("login did not set gp_lock cookie")
	}

	// Bearer session → 200 on /api/state.
	resp = doReq(t, ts, http.MethodGet, "/api/state", sess, jar, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bearer-session /api/state = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	// ?token= session → 200 too.
	resp = doReq(t, ts, http.MethodGet, "/api/state?token="+sess, "", jar, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("query-session /api/state = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestSessionLoginLockout(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jar := map[string]string{}

	// Two wrong tokens → 401.
	for i := 0; i < 2; i++ {
		resp := loginReq(t, ts, "wrong", jar)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong login %d = %d, want 401", i+1, resp.StatusCode)
		}
		resp.Body.Close()
	}

	// Third wrong → 429 with retryAfterSecs.
	resp := loginReq(t, ts, "wrong", jar)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("3rd wrong login = %d, want 429", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	errObj, _ := body["error"].(map[string]any)
	if errObj["type"] != "RateLimitExceededError" {
		t.Fatalf("429 error type = %v", errObj["type"])
	}
	if retry, _ := errObj["retryAfterSecs"].(float64); retry <= 0 {
		t.Fatalf("retryAfterSecs = %v, want > 0", retry)
	}

	// Correct token during block → still 429.
	resp = loginReq(t, ts, testToken, jar)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("correct-token-during-block = %d, want 429", resp.StatusCode)
	}
	resp.Body.Close()

	// No session was created by any attempt.
	if n := len(srv.sessions.sessions); n != 0 {
		t.Fatalf("session store has %d sessions after failed logins, want 0", n)
	}
}

func TestSessionLockExpiresThenLoginSucceeds(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jar := map[string]string{}

	for i := 0; i < 3; i++ {
		resp := loginReq(t, ts, "wrong", jar)
		resp.Body.Close()
	}

	// Block is active. The lockout key is cookie id + remote host (IP
	// component makes the lock unbypassable by cookie-dropping clients);
	// httptest clients connect from 127.0.0.1.
	lockKey := jar[gpLockName] + "|127.0.0.1"
	if blocked, _ := srv.sessions.checkLock(lockKey); !blocked {
		t.Fatalf("expected client to be blocked")
	}

	// Backdate the lock window so the block is over.
	srv.sessions.mu.Lock()
	if st, ok := srv.sessions.locks[lockKey]; ok {
		st.until = time.Now().Add(-time.Second)
	}
	srv.sessions.mu.Unlock()

	resp := loginReq(t, ts, testToken, jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login after block expiry = %d, want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	if sess, _ := body["session"].(string); sess == "" {
		t.Fatalf("no session returned after block expiry: %v", body)
	}
}

func TestSessionLogoutInvalidates(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jar := map[string]string{}

	resp := loginReq(t, ts, testToken, jar)
	sess := decodeBody(t, resp)["session"].(string)

	// Logout destroys the session (idempotent: repeat is fine).
	for i := 0; i < 2; i++ {
		resp = doReq(t, ts, http.MethodPost, "/api/auth/logout", sess, jar, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("logout %d = %d, want 200", i+1, resp.StatusCode)
		}
		resp.Body.Close()
	}

	// Subsequent /api/state with the dead session → 401.
	resp = doReq(t, ts, http.MethodGet, "/api/state", sess, jar, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("dead-session /api/state = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestSessionStatusEndpoint(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jar := map[string]string{}

	// No session → valid:false (still 200).
	resp := doReq(t, ts, http.MethodGet, "/api/auth/session", "", jar, nil)
	body := decodeBody(t, resp)
	if body["ok"] != true || body["valid"] != false {
		t.Fatalf("empty session check = %v, want ok+valid:false", body)
	}

	// Login, then bearer + query token both report valid.
	resp = loginReq(t, ts, testToken, jar)
	sess := decodeBody(t, resp)["session"].(string)

	resp = doReq(t, ts, http.MethodGet, "/api/auth/session", sess, jar, nil)
	if b := decodeBody(t, resp); b["valid"] != true {
		t.Fatalf("bearer session check valid = %v, want true", b["valid"])
	}
	resp = doReq(t, ts, http.MethodGet, "/api/auth/session?token="+sess, "", jar, nil)
	if b := decodeBody(t, resp); b["valid"] != true {
		t.Fatalf("query session check valid = %v, want true", b["valid"])
	}

	// Destroyed session → valid:false.
	doReq(t, ts, http.MethodPost, "/api/auth/logout", sess, jar, nil).Body.Close()
	resp = doReq(t, ts, http.MethodGet, "/api/auth/session", sess, jar, nil)
	if b := decodeBody(t, resp); b["valid"] != false {
		t.Fatalf("post-logout session check valid = %v, want false", b["valid"])
	}
}

func TestAdminTokenStillWorks(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Admin token via bearer and via ?token= both still pass on /api/state.
	resp := doReq(t, ts, http.MethodGet, "/api/state", testToken, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bearer admin token = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doReq(t, ts, http.MethodGet, "/api/state?token="+testToken, "", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("query admin token = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	// Wrong token → 401.
	resp = doReq(t, ts, http.MethodGet, "/api/state", "wrong", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestSessionWrongTokenCreatesNoSession(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := loginReq(t, ts, "wrong", nil)
	resp.Body.Close()

	if n := len(srv.sessions.sessions); n != 0 {
		t.Fatalf("wrong token created %d sessions, want 0", n)
	}
}

func TestSessionLoginNoAdminTokenConfigured(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	// No admin token configured → login always fails.
	srv.opts.Token = ""
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := loginReq(t, ts, testToken, map[string]string{})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("login with no admin token = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestSessionStoreLifetime(t *testing.T) {
	st := newSessionStore()

	// Fresh store: nothing valid, nothing blocked.
	if st.valid("nope") {
		t.Fatalf("unknown token reported valid")
	}
	if blocked, _ := st.checkLock("client"); blocked {
		t.Fatalf("fresh client reported blocked")
	}

	// Create + validate + destroy.
	tok := st.createSession()
	if tok == "" || len(tok) != 64 {
		t.Fatalf("session token = %q, want 64 hex chars", tok)
	}
	if !st.valid(tok) {
		t.Fatalf("created session not valid")
	}
	st.destroy(tok)
	if st.valid(tok) {
		t.Fatalf("destroyed session still valid")
	}
	st.destroy(tok) // idempotent

	// Expiry: a backdated session is invalid and gets cleaned up.
	tok = st.createSession()
	st.mu.Lock()
	st.sessions[tok] = time.Now().Add(-time.Second)
	st.mu.Unlock()
	if st.valid(tok) {
		t.Fatalf("expired session reported valid")
	}
	st.mu.Lock()
	_, still := st.sessions[tok]
	st.mu.Unlock()
	if still {
		t.Fatalf("expired session not deleted lazily")
	}

	// Lockout: 3 fails block; 2 don't.
	if _, blocked := st.recordFail("c2"); blocked {
		t.Fatalf("1st fail blocked")
	}
	if _, blocked := st.recordFail("c2"); blocked {
		t.Fatalf("2nd fail blocked")
	}
	if _, blocked := st.recordFail("c2"); !blocked {
		t.Fatalf("3rd fail did not block")
	}
	if blocked, retry := st.checkLock("c2"); !blocked || retry <= 0 {
		t.Fatalf("blocked client checkLock = %v,%v", blocked, retry)
	}
	st.resetFails("c2")
	if blocked, _ := st.checkLock("c2"); blocked {
		t.Fatalf("reset client still blocked")
	}

	// newLockID shape.
	id := newLockID()
	if len(id) != 32 {
		t.Fatalf("lock id = %q, want 32 hex chars", id)
	}
	if id == newLockID() {
		t.Fatalf("two lock ids collided")
	}
}

// Benchmark-free sanity of the constant-time compare used by login: a wrong
// token never yields a session (already covered by TestSessionWrongTokenCreatesNoSession);
// here we just confirm the helper behaves for equal/unequal inputs.
func TestEqualHelper(t *testing.T) {
	if !equal("abc123", "abc123") {
		t.Fatalf("equal returned false for identical strings")
	}
	if equal("abc123", "abc124") {
		t.Fatalf("equal returned true for different strings")
	}
	if equal("abc", "abcd") {
		t.Fatalf("equal returned true for different lengths")
	}
}

// TestSessionPasswordLogin verifies the web UI username+password login: the
// default credentials (seeded by Normalize) yield a session that works on
// /api/state; wrong username/password are rejected.
func TestSessionPasswordLogin(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jar := map[string]string{}

	// Default login (Normalize seeded AdminAuth).
	resp := passwordLoginReq(t, ts, testAdminUsername, testAdminPassword, jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d, want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	sess, _ := body["session"].(string)
	if sess == "" {
		t.Fatalf("password login returned no session: %v", body)
	}
	if jar[gpLockName] == "" {
		t.Fatalf("password login did not set the lock cookie")
	}

	// The session authorizes /api/state.
	resp = doReq(t, ts, http.MethodGet, "/api/state", sess, jar, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("session /api/state = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
}

// TestSessionPasswordLoginWrongPassword: a wrong password is a 401 (and
// counts toward lockout).
func TestSessionPasswordLoginWrongPassword(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jar := map[string]string{}

	resp := passwordLoginReq(t, ts, testAdminUsername, "wrong-password", jar)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()
	if n := len(srv.sessions.sessions); n != 0 {
		t.Fatalf("wrong password created %d sessions, want 0", n)
	}
}

// TestSessionPasswordLoginWrongUsername: a wrong username is a 401 (even with
// the correct password).
func TestSessionPasswordLoginWrongUsername(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jar := map[string]string{}

	resp := passwordLoginReq(t, ts, "SomeoneElse", testAdminPassword, jar)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong username = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()
}

// TestSessionPasswordLoginLockout: three wrong passwords block the client;
// even the correct password stays 429 while blocked.
func TestSessionPasswordLoginLockout(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jar := map[string]string{}

	for i := 0; i < 2; i++ {
		resp := passwordLoginReq(t, ts, testAdminUsername, "wrong", jar)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong password %d = %d, want 401", i+1, resp.StatusCode)
		}
		resp.Body.Close()
	}
	// Third wrong → 429.
	resp := passwordLoginReq(t, ts, testAdminUsername, "wrong", jar)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("3rd wrong password = %d, want 429", resp.StatusCode)
	}
	resp.Body.Close()

	// Correct password during the block → still 429.
	resp = passwordLoginReq(t, ts, testAdminUsername, testAdminPassword, jar)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("correct password during block = %d, want 429", resp.StatusCode)
	}
	resp.Body.Close()
	if n := len(srv.sessions.sessions); n != 0 {
		t.Fatalf("session store has %d sessions after blocked attempts, want 0", n)
	}
}

// TestSessionPasswordLoginWithoutAdminToken: the password login works even
// when no admin token is configured (the token path 401s, the password path
// does not depend on opts.Token).
func TestSessionPasswordLoginWithoutAdminToken(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	srv.opts.Token = ""
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jar := map[string]string{}

	// Token path with no admin token → 401 (existing behavior).
	resp := loginReq(t, ts, "anything", jar)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("token login with no admin token = %d, want 401", resp.StatusCode)
	}
	resp.Body.Close()

	// Password path → 200.
	resp = passwordLoginReq(t, ts, testAdminUsername, testAdminPassword, jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("password login with no admin token = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
}

// TestSessionTokenLoginStillWorks: the admin-token login path is unchanged.
func TestSessionTokenLoginStillWorks(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jar := map[string]string{}

	resp := loginReq(t, ts, testToken, jar)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("token login = %d, want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	if sess, _ := body["session"].(string); sess == "" {
		t.Fatalf("token login returned no session: %v", body)
	}
}
