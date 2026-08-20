package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// Session TTL and login lockout parameters (Phase 1 web UI auth).
const (
	sessionTTL  = 24 * time.Hour
	lockWindow  = 10 * time.Minute
	maxFails    = 3
	gpLockName  = "gp_lock"
	sessionDays = 86400
)

// lockState tracks failed login attempts for one client cookie id.
type lockState struct {
	fails int
	until time.Time
}

// sessionStore holds server-side web UI sessions plus per-client login
// lockout state. Sessions are stored in memory only (a daemon restart logs
// every browser out — acceptable for a single-user local tool).
type sessionStore struct {
	mu       sync.Mutex
	sessions map[string]time.Time // session token → expiry (UTC)
	locks    map[string]*lockState
}

func newSessionStore() *sessionStore {
	return &sessionStore{
		sessions: make(map[string]time.Time),
		locks:    make(map[string]*lockState),
	}
}

// createSession issues a new 32-byte random session token valid for sessionTTL.
func (s *sessionStore) createSession() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	tok := hex.EncodeToString(b)
	s.mu.Lock()
	s.sessions[tok] = time.Now().Add(sessionTTL)
	s.mu.Unlock()
	return tok
}

// valid reports whether token is a live session, deleting expired entries
// lazily on lookup.
func (s *sessionStore) valid(token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.sessions[token]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(s.sessions, token)
		return false
	}
	return true
}

// destroy removes a session token (idempotent).
func (s *sessionStore) destroy(token string) {
	s.mu.Lock()
	delete(s.sessions, token)
	s.mu.Unlock()
}

// checkLock reports whether the client cookie id is currently blocked and, if
// so, the seconds until the block lifts.
func (s *sessionStore) checkLock(cookieID string) (blocked bool, retryAfterSecs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.locks[cookieID]
	if !ok || st.until.IsZero() {
		return false, 0
	}
	if time.Now().After(st.until) {
		// Block expired: clear it and start fresh.
		delete(s.locks, cookieID)
		return false, 0
	}
	return true, int(time.Until(st.until).Seconds()) + 1
}

// recordFail increments the failed-attempt counter for a client; once it
// reaches maxFails the client is blocked for lockWindow. Returns the new
// counter and whether this failure just triggered a block.
func (s *sessionStore) recordFail(cookieID string) (fails int, blockedNow bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.locks[cookieID]
	if !ok {
		st = &lockState{}
		s.locks[cookieID] = st
	} else if !st.until.IsZero() && time.Now().After(st.until) {
		// Previous block expired: restart the failure counter.
		st = &lockState{}
		s.locks[cookieID] = st
	}
	st.fails++
	if st.fails >= maxFails {
		st.until = time.Now().Add(lockWindow)
		return st.fails, true
	}
	return st.fails, false
}

// resetFails clears the failure counter for a client (successful login).
func (s *sessionStore) resetFails(cookieID string) {
	s.mu.Lock()
	delete(s.locks, cookieID)
	s.mu.Unlock()
}

// newLockID generates a new 16-byte random client cookie id.
func newLockID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// equal reports whether a and b are equal in constant time. The inputs are
// hashed first so the comparison length is fixed — a plain length
// short-circuit would leak token length before the constant-time compare.
func equal(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

// --- auth handlers (registered without s.auth) ---

// handleLogin implements POST /api/auth/login. Accepts {"token": string}
// (the admin token — backward compatible for the desktop app / scripts) and
// {"username": string, "password": string} (the web UI login). On success it
// issues a 24h server-side session token. Failed attempts are counted per
// client cookie id; three failures block the client for 10 minutes (even with
// the correct credentials).
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Token    string `json:"token"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}

	// Client cookie id: reuse when present, else mint a fresh one and ship it.
	cookieID := ""
	if c, err := r.Cookie(gpLockName); err == nil && c.Value != "" {
		cookieID = c.Value
	} else {
		cookieID = newLockID()
		if cookieID != "" {
			http.SetCookie(w, &http.Cookie{
				Name:     gpLockName,
				Value:    cookieID,
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteLaxMode,
				MaxAge:   3600,
			})
		}
	}

	if cookieID == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to allocate client id"})
		return
	}

	// Lockout identity = cookie id AND remote host. Keying on the cookie alone
	// is bypassable (a scripted client simply discards Set-Cookie and gets a
	// fresh identity per request → unlimited brute force). The IP component
	// keeps the counter effective against such clients.
	lockKey := cookieID + "|" + remoteHost(r)

	// Blocked clients are rejected before any credential comparison.
	if blocked, retry := s.sessions.checkLock(lockKey); blocked {
		s.lockedOut(w, retry)
		return
	}

	// Token path: the admin token (desktop app / scripts). Unchanged, and
	// independent of the web UI AdminAuth.
	if body.Token != "" {
		// No admin token configured → there is nothing to authenticate
		// against (the password path below still works — the web UI login
		// does not need an admin token).
		if s.opts.Token == "" {
			s.authFail(w, lockKey)
			return
		}
		if equal(body.Token, s.opts.Token) {
			s.loginOK(w, lockKey)
			return
		}
		s.authFail(w, lockKey)
		return
	}

	// Password path: the web UI login (username + password) against the live
	// config's AdminAuth.
	if body.Username != "" {
		cfg := s.opts.Live.Get()
		aa := cfg.AdminAuth
		if aa == nil || aa.Username == "" || len(aa.PasswordHash) == 0 || len(aa.Salt) == 0 {
			s.authFail(w, lockKey)
			return
		}
		if subtle.ConstantTimeCompare([]byte(body.Username), []byte(aa.Username)) != 1 ||
			!config.VerifyPassword(body.Password, aa.PasswordHash, aa.Salt) {
			s.authFail(w, lockKey)
			return
		}
		mustChange := body.Username == "admin" && body.Password == "admin" &&
			aa.Username == "admin" && config.VerifyPassword("admin", aa.PasswordHash, aa.Salt)
		s.loginOKWithMustChange(w, lockKey, mustChange)
		return
	}

	// Neither token nor username → nothing to authenticate.
	s.authFail(w, lockKey)
}

// remoteHost returns the client host (port stripped) for lockout keying.
func remoteHost(r *http.Request) string {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return host
}

// loginOK clears the failure counter and issues a session (shared by the
// token and password login paths).
func (s *Server) loginOK(w http.ResponseWriter, cookieID string) {
	s.loginOKWithMustChange(w, cookieID, false)
}

func (s *Server) loginOKWithMustChange(w http.ResponseWriter, cookieID string, mustChange bool) {
	s.sessions.resetFails(cookieID)
	tok := s.sessions.createSession()
	if tok == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "session allocation failed"})
		return
	}
	resp := map[string]any{"ok": true, "session": tok, "expiresIn": sessionDays}
	if mustChange {
		resp["mustChangePassword"] = true
	}
	writeJSON(w, http.StatusOK, resp)
}

// authFail counts the failed attempt for a client; the third one blocks the
// client (even with the correct credentials). Shared by the token and
// password paths.
func (s *Server) authFail(w http.ResponseWriter, cookieID string) {
	if _, blockedNow := s.sessions.recordFail(cookieID); blockedNow {
		s.lockedOut(w, int(lockWindow.Seconds()))
		return
	}
	writeJSON(w, http.StatusUnauthorized, map[string]any{
		"error": map[string]any{"type": "AuthError", "message": "Invalid token."},
	})
}

// handleLogout implements POST /api/auth/logout: destroys the presented
// session token. Idempotent — an unknown/absent token still yields 200.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tok := r.URL.Query().Get("token")
	if tok == "" {
		tok = bearer(r.Header.Get("Authorization"))
	}
	if tok != "" {
		s.sessions.destroy(tok)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleSession implements GET /api/auth/session: reports whether the
// presented token (bearer or ?token=) is a valid session. Never 401 — the web
// app uses this to decide whether to show the login screen.
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tok := r.URL.Query().Get("token")
	if tok == "" {
		tok = bearer(r.Header.Get("Authorization"))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "valid": tok != "" && s.sessions.valid(tok),
	})
}

// handleChangePassword implements POST /api/auth/change-password. The caller
// must present a valid session (bearer or ?token=). Body: {currentPassword,
// newPassword}. On success the admin-credentials.json file is rewritten and
// the live config's AdminAuth is replaced.
func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tok := r.URL.Query().Get("token")
	if tok == "" {
		tok = bearer(r.Header.Get("Authorization"))
	}
	if !s.sessions.valid(tok) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]any{"type": "AuthError", "message": "Invalid session."},
		})
		return
	}
	var body struct {
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	if len(body.NewPassword) < 8 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "new password must be at least 8 characters"})
		return
	}
	if body.NewPassword == "admin" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "new password must not be 'admin'"})
		return
	}
	cfg := s.opts.Live.Get()
	aa := cfg.AdminAuth
	if aa == nil || !config.VerifyPassword(body.CurrentPassword, aa.PasswordHash, aa.Salt) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "current password is incorrect"})
		return
	}
	hash, salt, err := config.HashPassword(body.NewPassword)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to hash password"})
		return
	}
	newAuth := &config.AdminAuth{Username: aa.Username, PasswordHash: hash, Salt: salt}
	if _, err := s.opts.Live.Update(func(c *config.Config) error {
		c.AdminAuth = newAuth
		return nil
	}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if s.opts.DataDir != "" {
		if err := config.WriteAdminCredentials(s.opts.DataDir, aa.Username, body.NewPassword); err != nil {
			// Config already updated — log but don't fail the request.
			if s.opts.Logger != nil {
				s.opts.Logger.Printf("admin: persist credentials file: %v", err)
			}
		}
	}
	if err := s.opts.Save(); err != nil {
		if s.opts.Logger != nil {
			s.opts.Logger.Printf("admin: persist config: %v", err)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// lockedOut writes the standard 429 lockout response.
func (s *Server) lockedOut(w http.ResponseWriter, retryAfterSecs int) {
	writeJSON(w, http.StatusTooManyRequests, map[string]any{
		"error": map[string]any{
			"type":           "RateLimitExceededError",
			"message":        "Too many failed attempts. Try again in 10 minutes.",
			"retryAfterSecs": retryAfterSecs,
		},
	})
}

// bearer extracts the token from an Authorization header ("Bearer x",
// case-insensitive on the scheme).
func bearer(h string) string {
	const prefix = "bearer "
	if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
		return h[len(prefix):]
	}
	return ""
}
