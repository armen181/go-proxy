package admin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// Session, lockout and login-cost parameters (web UI auth).
const (
	sessionTTL     = 24 * time.Hour // absolute lifetime of a web session
	sessionIdle    = 2 * time.Hour  // a session unused this long is dropped
	lockWindow     = 15 * time.Minute
	lockDuration   = 15 * time.Minute
	maxFails       = 5 // failures within lockWindow that trigger a lock
	maxLocks       = 10000
	lockRetention  = time.Hour // lock entries older than this are pruned
	ticketTTL      = 60 * time.Second
	kdfSlots       = 2 // concurrent password verifications (each ~64 MiB)
	kdfWait        = 2 * time.Second
	minPasswordLen = 12
	sessionDays    = 86400
)

// defaultAdminPassword is the old compiled-in password; a session created
// while the password still is this one is forced into a change.
const defaultAdminPassword = "admin"

// verifyPassword is config.VerifyPassword behind a seam so tests can observe
// the concurrency of password verification.
var verifyPassword = config.VerifyPassword

var (
	dummyOnce sync.Once
	dummyHash []byte
	dummySalt []byte
)

// dummyCredentials returns a fixed Argon2 hash used when the username does not
// match, so a wrong username costs the same as a wrong password.
func dummyCredentials() ([]byte, []byte) {
	dummyOnce.Do(func() {
		dummyHash, dummySalt, _ = config.HashPassword("goproxy-timing-dummy")
	})
	return dummyHash, dummySalt
}

// sessionInfo is the server-side state of one web session.
type sessionInfo struct {
	exp        time.Time // absolute expiry
	lastSeen   time.Time // last successful use (idle timeout)
	mustChange bool      // password must be changed before anything else
	// passwordAt is when the admin password was last entered in this
	// session (password login or a terminal re-check). Zero: never.
	passwordAt time.Time
}

// lockState tracks failed logins for one lockout key ("ip:<addr>" or
// "user:<name>").
type lockState struct {
	fails       int
	windowStart time.Time
	until       time.Time // zero unless locked
	seen        time.Time // last failure, for pruning and eviction
}

// sessionStore holds server-side web sessions, one-shot SSE tickets and login
// lockout state. Everything lives in memory (a daemon restart logs every
// browser out — acceptable for a single-user local tool).
type sessionStore struct {
	mu       sync.Mutex
	clock    func() time.Time // nil: time.Now (tests inject)
	sessions map[string]sessionInfo
	locks    map[string]*lockState
	tickets  map[string]sseTicket // ticket → expiry and who asked for it
	// termTickets are the one-shot terminal tickets (terminal.go).
	// terminals are the open terminals of each web session (trackTerminal).
	terminals   map[string]map[int]context.CancelFunc
	terminalSeq int
	termTickets map[string]termTicket
	kdf         chan struct{} // bounds concurrent password verification
}

func newSessionStore() *sessionStore {
	return &sessionStore{
		sessions:    make(map[string]sessionInfo),
		locks:       make(map[string]*lockState),
		tickets:     make(map[string]sseTicket),
		termTickets: make(map[string]termTicket),
		kdf:         make(chan struct{}, kdfSlots),
	}
}

func (s *sessionStore) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// randomToken returns n random bytes, base64url encoded ("" on failure).
func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// createSession issues a new session token valid for sessionTTL (idle timeout
// sessionIdle). mustChange forces a password change before other use.
func (s *sessionStore) createSession(mustChange bool) string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	tok := hex.EncodeToString(b)
	s.mu.Lock()
	now := s.now()
	for old, info := range s.sessions { // nobody asks for these again
		if now.After(info.exp) || now.Sub(info.lastSeen) > sessionIdle {
			delete(s.sessions, old)
		}
	}
	s.sessions[tok] = sessionInfo{exp: now.Add(sessionTTL), lastSeen: now, mustChange: mustChange}
	s.mu.Unlock()
	return tok
}

// lookup reports the session for token if it is live, refreshing its idle
// timer. Expired or idle sessions are deleted on lookup.
func (s *sessionStore) lookup(token string) (sessionInfo, bool) {
	if token == "" {
		return sessionInfo{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	info, ok := s.sessions[token]
	if !ok {
		return sessionInfo{}, false
	}
	now := s.now()
	if now.After(info.exp) || now.Sub(info.lastSeen) > sessionIdle {
		delete(s.sessions, token)
		return sessionInfo{}, false
	}
	info.lastSeen = now
	s.sessions[token] = info
	return info, true
}

// alive reports whether token is a live session without counting it as use
// (for watchers that must not keep a login from going idle).
func (s *sessionStore) alive(token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, ok := s.sessions[token]
	now := s.now()
	return ok && !now.After(info.exp) && now.Sub(info.lastSeen) <= sessionIdle
}

// valid reports whether token is a live session.
func (s *sessionStore) valid(token string) bool {
	_, ok := s.lookup(token)
	return ok
}

// destroy removes a session token (idempotent).
func (s *sessionStore) destroy(token string) {
	s.mu.Lock()
	delete(s.sessions, token)
	ended := s.takeTerminalsLocked(token)
	s.mu.Unlock()
	for _, cancel := range ended {
		cancel()
	}
}

// destroyAllExcept removes every session except keep, and ends all terminals
// but keep's, also those of a session that expired before.
func (s *sessionStore) destroyAllExcept(keep string) {
	s.mu.Lock()
	var ended []context.CancelFunc
	for tok := range s.sessions {
		if tok != keep {
			delete(s.sessions, tok)
		}
	}
	for tok := range s.terminals {
		if tok != keep {
			ended = append(ended, s.takeTerminalsLocked(tok)...)
		}
	}
	s.mu.Unlock()
	for _, cancel := range ended {
		cancel()
	}
}

// trackTerminal ties a terminal to the web session that used it last, so
// logout and a password change end it. A session that only expires does not: a
// kept terminal waits for the next login. The operator token ("") is never
// tied. It returns false when that session has already ended. untrack must
// be called when the terminal ends.
func (s *sessionStore) trackTerminal(session string, cancel context.CancelFunc) (untrack func(), ok bool) {
	if session == "" {
		return func() {}, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, live := s.sessions[session]; !live {
		return func() {}, false
	}
	if s.terminals == nil {
		s.terminals = map[string]map[int]context.CancelFunc{}
	}
	if s.terminals[session] == nil {
		s.terminals[session] = map[int]context.CancelFunc{}
	}
	s.terminalSeq++
	id := s.terminalSeq
	s.terminals[session][id] = cancel
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.terminals[session], id)
		if len(s.terminals[session]) == 0 {
			delete(s.terminals, session)
		}
	}, true
}

// takeTerminalsLocked removes and returns the cancels of a session's open
// terminals. s.mu is held; the caller runs them after unlocking.
func (s *sessionStore) takeTerminalsLocked(session string) []context.CancelFunc {
	var out []context.CancelFunc
	for _, c := range s.terminals[session] {
		out = append(out, c)
	}
	delete(s.terminals, session)
	return out
}

// markPassword records that the admin password was just entered in token's
// session.
func (s *sessionStore) markPassword(token string) {
	s.mu.Lock()
	if info, ok := s.sessions[token]; ok {
		info.passwordAt = s.now()
		s.sessions[token] = info
	}
	s.mu.Unlock()
}

// clearMustChange lifts the forced-password-change flag on a session.
func (s *sessionStore) clearMustChange(token string) {
	s.mu.Lock()
	if info, ok := s.sessions[token]; ok {
		info.mustChange = false
		s.sessions[token] = info
	}
	s.mu.Unlock()
}

// mintTicket issues a single-use token for opening /api/events (SSE cannot set
// headers, so the browser uses a short ticket instead of the session).
// sseTicket is a one-shot event-stream ticket. It remembers how its caller
// logged in, so a phone's stream is still treated as a phone's.
type sseTicket struct {
	exp    time.Time
	caller callerKind
}

func (s *sessionStore) mintTicket(caller callerKind) string {
	tok := randomToken(32)
	if tok == "" {
		return ""
	}
	s.mu.Lock()
	now := s.now()
	for t, tk := range s.tickets {
		if now.After(tk.exp) {
			delete(s.tickets, t)
		}
	}
	s.tickets[tok] = sseTicket{exp: now.Add(ticketTTL), caller: caller}
	s.mu.Unlock()
	return tok
}

// redeemTicket consumes a ticket. It is single use whether or not it is still
// valid, so a replayed ticket never works.
func (s *sessionStore) redeemTicket(tok string) (caller callerKind, ok bool) {
	if tok == "" {
		return callerUnknown, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tk, found := s.tickets[tok]
	delete(s.tickets, tok)
	if !found || s.now().After(tk.exp) {
		return callerUnknown, false
	}
	return tk.caller, true
}

// checkLock reports whether key is currently locked and, if so, the seconds
// until the lock lifts.
func (s *sessionStore) checkLock(key string) (blocked bool, retryAfterSecs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.locks[key]
	if !ok || st.until.IsZero() {
		return false, 0
	}
	now := s.now()
	if !now.Before(st.until) {
		delete(s.locks, key)
		return false, 0
	}
	return true, int(st.until.Sub(now).Seconds()) + 1
}

// recordFail counts one failed login against key. maxFails failures within
// lockWindow lock the key for lockDuration. Returns the failure count and
// whether this failure triggered the lock.
func (s *sessionStore) recordFail(key string) (fails int, blockedNow bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	st, ok := s.locks[key]
	if !ok {
		if len(s.locks) >= maxLocks {
			s.pruneLocks(now)
		}
		st = &lockState{windowStart: now}
		s.locks[key] = st
	}
	if !st.until.IsZero() && !now.Before(st.until) {
		// Lock expired: start over.
		*st = lockState{windowStart: now}
	}
	if now.Sub(st.windowStart) > lockWindow {
		st.fails = 0
		st.windowStart = now
	}
	st.fails++
	st.seen = now
	if st.fails >= maxFails && st.until.IsZero() {
		st.until = now.Add(lockDuration)
		return st.fails, true
	}
	return st.fails, false
}

// pruneLocks drops entries idle for lockRetention and, if the map is still
// full, evicts the least recently seen entry. Caller holds s.mu.
func (s *sessionStore) pruneLocks(now time.Time) {
	for k, st := range s.locks {
		if now.Sub(st.seen) > lockRetention && (st.until.IsZero() || !now.Before(st.until)) {
			delete(s.locks, k)
		}
	}
	for len(s.locks) >= maxLocks {
		var oldestKey string
		var oldest time.Time
		first := true
		for k, st := range s.locks {
			if first || st.seen.Before(oldest) {
				oldestKey, oldest, first = k, st.seen, false
			}
		}
		delete(s.locks, oldestKey)
	}
}

// resetFails clears the failure counter for key (successful login).
func (s *sessionStore) resetFails(key string) {
	s.mu.Lock()
	delete(s.locks, key)
	s.mu.Unlock()
}

// verifyLimited runs a password verification under the concurrency bound.
// ok is false when the password is wrong; busy is true when no slot freed up
// within kdfWait (the attempt was not evaluated).
func (s *sessionStore) verifyLimited(password string, hash, salt []byte) (ok, busy bool) {
	timer := time.NewTimer(kdfWait)
	defer timer.Stop()
	select {
	case s.kdf <- struct{}{}:
	case <-timer.C:
		return false, true
	}
	defer func() { <-s.kdf }()
	return verifyPassword(password, hash, salt), false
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
// (the admin token — backward compatible for scripts) and {"username",
// "password"} (the web UI login). On success it issues a web session.
// Failures are counted per client IP only: locking a username globally would
// let anyone on the LAN keep the owner out. A locked IP is refused before
// any password is checked.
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

	keys := []string{"ip:" + remoteHost(r)}
	for _, k := range keys {
		if blocked, retry := s.sessions.checkLock(k); blocked {
			s.lockedOut(w, retry)
			return
		}
	}

	// Token path: the admin token (scripts). Independent of the web UI login.
	if body.Token != "" {
		if s.opts.Token == "" || !equal(body.Token, s.opts.Token) {
			s.authFail(w, keys)
			return
		}
		s.loginOK(w, keys, false, false)
		return
	}

	// Password path: the web UI login against the live config's AdminAuth.
	if body.Username != "" {
		aa := s.opts.Live.Get().AdminAuth
		usable := aa != nil && aa.Username != "" && len(aa.PasswordHash) > 0 && len(aa.Salt) > 0
		nameOK := usable && subtle.ConstantTimeCompare([]byte(body.Username), []byte(aa.Username)) == 1
		hash, salt := dummyCredentials()
		if nameOK {
			hash, salt = aa.PasswordHash, aa.Salt
		}
		ok, busy := s.sessions.verifyLimited(body.Password, hash, salt)
		if busy {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error": map[string]any{"type": "RateLimitExceededError", "message": "Server busy, retry shortly.", "retryAfterSecs": 2},
			})
			return
		}
		if !nameOK || !ok {
			s.authFail(w, keys)
			return
		}
		s.loginOK(w, keys, aa.MustChange, true)
		return
	}

	// Neither token nor username → nothing to authenticate.
	s.authFail(w, keys)
}

// remoteHost returns the client host (port stripped) for lockout keying.
func remoteHost(r *http.Request) string {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return host
}

// loginOK clears the failure counters for keys and issues a session.
// byPassword is true for a password login (it starts the terminal re-check
// clock); the token login never does.
func (s *Server) loginOK(w http.ResponseWriter, keys []string, mustChange, byPassword bool) {
	for _, k := range keys {
		s.sessions.resetFails(k)
	}
	tok := s.sessions.createSession(mustChange)
	if tok == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "session allocation failed"})
		return
	}
	if byPassword {
		s.sessions.markPassword(tok)
	}
	resp := map[string]any{"ok": true, "session": tok, "expiresIn": sessionDays}
	if mustChange {
		resp["mustChangePassword"] = true
	}
	writeJSON(w, http.StatusOK, resp)
}

// authFail counts a failed attempt against every key; reaching the threshold
// on any of them answers with the lockout response.
func (s *Server) authFail(w http.ResponseWriter, keys []string) {
	locked := false
	for _, k := range keys {
		if _, blockedNow := s.sessions.recordFail(k); blockedNow {
			locked = true
		}
	}
	if locked {
		s.lockedOut(w, int(lockDuration.Seconds()))
		return
	}
	writeJSON(w, http.StatusUnauthorized, map[string]any{
		"error": map[string]any{"type": "AuthError", "message": "Invalid token."},
	})
}

// handleLogout implements POST /api/auth/logout: destroys the presented
// session (Authorization: Bearer). Idempotent.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if tok := bearer(r.Header.Get("Authorization")); tok != "" {
		s.sessions.destroy(tok)
		s.endPages(tok)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleSession implements GET /api/auth/session: reports whether the bearer
// token is a valid session. Never 401 — the web app uses this to decide
// whether to show the login screen.
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tok := bearer(r.Header.Get("Authorization"))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "valid": s.sessions.valid(tok),
	})
}

// handleSSETicket implements POST /api/auth/sse-ticket (behind auth): mints a
// single-use, 60-second ticket for opening GET /api/events?ticket=….
func (s *Server) handleSSETicket(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tok := s.sessions.mintTicket(callerOf(r))
	if tok == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "ticket allocation failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ticket": tok, "expiresIn": int(ticketTTL.Seconds())})
}

// handleVerifyPassword implements POST /api/auth/verify-password
// {password}: a web session re-enters the admin password so that the
// recent-password checks (raw keys, export with keys, terminal, PC actions)
// accept it for the next 10 minutes. The operator token needs no password.
func (s *Server) handleVerifyPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	password := body.Password
	body.Password = ""
	if !s.requireRecentPassword(w, r, password) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleChangePassword implements POST /api/auth/change-password. The caller
// must present a valid session (Authorization: Bearer). Body:
// {currentPassword, newPassword}. On success the credentials file and the
// live config are rewritten, every other session is revoked, and the current
// session's forced-change flag is lifted.
func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tok := bearer(r.Header.Get("Authorization"))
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
	if len(body.NewPassword) < minPasswordLen {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "new password must be at least 12 characters"})
		return
	}
	if body.NewPassword == defaultAdminPassword {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "new password must not be 'admin'"})
		return
	}
	cfg := s.opts.Live.Get()
	aa := cfg.AdminAuth
	if aa == nil || len(aa.PasswordHash) == 0 || len(aa.Salt) == 0 {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "current password is incorrect"})
		return
	}
	ok, busy := s.sessions.verifyLimited(body.CurrentPassword, aa.PasswordHash, aa.Salt)
	if busy {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "server busy, retry shortly"})
		return
	}
	if !ok {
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
	if s.opts.Save != nil {
		if err := s.opts.Save(); err != nil && s.opts.Logger != nil {
			s.opts.Logger.Printf("admin: persist config: %v", err)
		}
	}
	s.sessions.destroyAllExcept(tok)
	s.endPagesExcept(tok)
	s.sessions.clearMustChange(tok)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// lockedOut writes the standard 429 lockout response.
func (s *Server) lockedOut(w http.ResponseWriter, retryAfterSecs int) {
	writeJSON(w, http.StatusTooManyRequests, map[string]any{
		"error": map[string]any{
			"type":           "RateLimitExceededError",
			"message":        "Too many failed attempts. Try again in 15 minutes.",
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
