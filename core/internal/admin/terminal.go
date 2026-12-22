package admin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/sshx"
	"github.com/goproxy/goproxy-core/internal/terminal"
)

// Terminal access parameters. A web session may open a terminal without a
// new password check for terminalPasswordAge after its last password entry.
const (
	terminalPasswordAge                      = 10 * time.Minute
	terminalTicketTTL                        = 60 * time.Second
	closeHostKeyChanged websocket.StatusCode = 4003
	termDefCols                              = 80
	termDefRows                              = 24
	termMaxCols                              = 500
	termMaxRows                              = 200
)

// termTicket is a one-shot grant to open a terminal on one PC at one size.
type termTicket struct {
	session    string // web session that asked for it; "" = operator token
	machine    string
	cols, rows int
	exp        time.Time
}

// mintTerminalTicket issues a ticket bound to machine and size, valid for
// terminalTicketTTL. Expired tickets are pruned on each mint.
func (s *sessionStore) mintTerminalTicket(session, machine string, cols, rows int) string {
	tok := randomToken(32)
	if tok == "" {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for t, tk := range s.termTickets {
		if now.After(tk.exp) {
			delete(s.termTickets, t)
		}
	}
	s.termTickets[tok] = termTicket{session: session, machine: machine, cols: cols, rows: rows, exp: now.Add(terminalTicketTTL)}
	return tok
}

// redeemTerminalTicket consumes a ticket. It is single use whether or not it
// matches, so a ticket tried against another PC is spent too.
func (s *sessionStore) redeemTerminalTicket(tok, machine string) (session string, cols, rows int, ok bool) {
	if tok == "" {
		return "", 0, 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tk, found := s.termTickets[tok]
	delete(s.termTickets, tok)
	if !found || s.now().After(tk.exp) || tk.machine != machine {
		return "", 0, 0, false
	}
	if _, live := s.sessions[tk.session]; tk.session != "" && !live {
		return "", 0, 0, false // that login has ended
	}
	return tk.session, tk.cols, tk.rows, true
}

// clampTermSize applies the default 80x24 for unset sizes and limits the rest
// to the range the terminal accepts.
func clampTermSize(cols, rows int) (int, int) {
	if cols <= 0 {
		cols = termDefCols
	}
	if rows <= 0 {
		rows = termDefRows
	}
	if cols > termMaxCols {
		cols = termMaxCols
	}
	if rows > termMaxRows {
		rows = termMaxRows
	}
	return cols, rows
}

// handleTerminalTicket implements POST /api/machines/{id}/terminal-ticket
// (operator token or web session). Body: {password?, cols?, rows?}. A web
// session whose password is older than terminalPasswordAge must send the
// password; the operator token never does.
func (s *Server) handleTerminalTicket(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	if s.opts.Terminals == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "terminals disabled"})
		return
	}
	id := r.PathValue("id")
	if _, ok := s.opts.Machines.Get(id); !ok {
		machineErr(w, machines.ErrNotFound)
		return
	}
	var body struct {
		Password string `json:"password"`
		Cols     int    `json:"cols"`
		Rows     int    `json:"rows"`
	}
	if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	password := body.Password
	body.Password = ""
	if !s.requireRecentPassword(w, r, password) {
		return
	}

	cols, rows := clampTermSize(body.Cols, body.Rows)
	// Tie the ticket to the web login that asked for it (not to the
	// operator token), so logout ends it.
	session := bearer(r.Header.Get("Authorization"))
	if callerOf(r) == callerOperator {
		session = ""
	}
	ticket := s.sessions.mintTerminalTicket(session, id, cols, rows)
	if ticket == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "ticket allocation failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ticket": ticket, "expiresIn": int(terminalTicketTTL.Seconds())})
}

// requireRecentPassword is the password re-check for sensitive routes (the
// terminal ticket and the web UI password). The operator token passes. A web
// session passes when its password was entered within terminalPasswordAge,
// or when this request carries the right password, which then refreshes the
// session. Otherwise it writes the failure answer and returns false.
func (s *Server) requireRecentPassword(w http.ResponseWriter, r *http.Request, password string) bool {
	tok := bearer(r.Header.Get("Authorization"))
	if s.opts.Token != "" && equal(tok, s.opts.Token) {
		return true
	}
	// Not the operator: authWeb has already accepted a live web session.
	info, ok := s.sessions.lookup(tok)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "web login required"})
		return false
	}
	switch {
	case password != "":
		if !s.checkTerminalPassword(w, r, password) {
			return false
		}
		s.sessions.markPassword(tok)
		return true
	case !s.passwordFresh(info):
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "password required"})
		return false
	}
	return true
}

// passwordFresh reports whether the login entered its password within
// terminalPasswordAge.
func (s *Server) passwordFresh(info sessionInfo) bool {
	return !info.passwordAt.IsZero() && s.sessions.now().Sub(info.passwordAt) <= terminalPasswordAge
}

// checkTerminalPassword re-checks the admin password for a terminal ticket. A
// wrong password counts toward the same lockout as a login (per client IP and
// per username). It writes the failure response and returns false when the
// check does not pass.
func (s *Server) checkTerminalPassword(w http.ResponseWriter, r *http.Request, password string) bool {
	var aa *config.AdminAuth
	if s.opts.Live != nil {
		aa = s.opts.Live.Get().AdminAuth
	}
	usable := aa != nil && aa.Username != "" && len(aa.PasswordHash) > 0 && len(aa.Salt) > 0
	keys := []string{"ip:" + remoteHost(r)}
	if usable {
		keys = append(keys, "user:"+strings.ToLower(strings.TrimSpace(aa.Username)))
	}
	for _, k := range keys {
		if blocked, retry := s.sessions.checkLock(k); blocked {
			s.lockedOut(w, retry)
			return false
		}
	}
	hash, salt := dummyCredentials()
	if usable {
		hash, salt = aa.PasswordHash, aa.Salt
	}
	ok, busy := s.sessions.verifyLimited(password, hash, salt)
	if busy {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "server busy, retry shortly"})
		return false
	}
	if usable && ok {
		for _, k := range keys {
			s.sessions.resetFails(k)
		}
		return true
	}
	locked := false
	for _, k := range keys {
		if _, blockedNow := s.sessions.recordFail(k); blockedNow {
			locked = true
		}
	}
	if locked {
		s.lockedOut(w, int(lockDuration.Seconds()))
		return false
	}
	writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "wrong password"})
	return false
}

// handleTerminal implements GET /api/machines/{id}/terminal?ticket=…. The
// ticket is the only credential: browsers cannot set headers on a websocket.
// The ticket is checked before the upgrade, so a refused request gets a plain
// HTTP answer. Origin is checked by netguard on this listener. websocket.Accept
// then allows only a same-origin upgrade (the request's own Host) and refuses
// any other Origin.
func (s *Server) handleTerminal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	if s.opts.Terminals == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "terminals disabled"})
		return
	}
	id := r.PathValue("id")
	session, cols, rows, ok := s.sessions.redeemTerminalTicket(r.URL.Query().Get("ticket"), id)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]any{"type": "AuthError", "message": "Invalid or used terminal ticket."},
		})
		return
	}
	if _, found := s.opts.Machines.Get(id); !found {
		machineErr(w, machines.ErrNotFound)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return // Accept has already answered the request
	}

	// Cancelled when the browser login that opened this terminal ends.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	untrack, live := s.sessions.trackTerminal(session, cancel)
	defer untrack()
	if !live {
		_ = conn.Close(websocket.StatusPolicyViolation, "login ended")
		return
	}
	client, err := s.opts.Machines.Dial(ctx, id)
	if err != nil {
		var hk *sshx.HostKeyError
		if errors.As(err, &hk) {
			_ = conn.Close(closeHostKeyChanged, err.Error())
		} else {
			_ = conn.Close(terminal.CloseSSHFailed, "could not connect")
		}
		return
	}
	defer func() { _ = client.Close() }()

	hooks := terminal.Hooks{
		Opened: func() {
			s.opts.Machines.RecordActivity(id, "Terminal opened", "ok", "")
		},
		Closed: func(d time.Duration, _ string) {
			s.opts.Machines.RecordActivity(id, "Terminal closed", "ok",
				fmt.Sprintf("after %s", d.Round(time.Second)))
		},
	}
	_ = s.opts.Terminals.Serve(ctx, conn, client.Raw(), cols, rows, hooks)
}
