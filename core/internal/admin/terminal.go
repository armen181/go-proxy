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
	keep       bool   // the shell goes on when the page goes away
	terminal   string // go on with this kept one instead of a new one
	exp        time.Time
}

// mintTerminalTicket issues a ticket for tk, valid for terminalTicketTTL.
// Expired tickets are pruned on each mint.
func (s *sessionStore) mintTerminalTicket(tk termTicket) string {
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
	tk.exp = now.Add(terminalTicketTTL)
	s.termTickets[tok] = tk
	return tok
}

// redeemTerminalTicket consumes a ticket. It is single use whether or not it
// matches, so a ticket tried against another PC is spent too.
func (s *sessionStore) redeemTerminalTicket(tok, machine string) (termTicket, bool) {
	if tok == "" {
		return termTicket{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tk, found := s.termTickets[tok]
	delete(s.termTickets, tok)
	if !found || s.now().After(tk.exp) || tk.machine != machine {
		return termTicket{}, false
	}
	if _, live := s.sessions[tk.session]; tk.session != "" && !live {
		return termTicket{}, false // that login has ended
	}
	return tk, true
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
// (operator token or web session). Body: {password?, cols?, rows?, keep?,
// terminal?}: with keep the shell goes on when the page goes away, and terminal
// is the id of a kept one to go on with instead of starting a new one. A web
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
		Keep     bool   `json:"keep"`
		Terminal string `json:"terminal"`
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
	ticket := s.sessions.mintTerminalTicket(termTicket{session: session, machine: id, cols: cols, rows: rows, keep: body.Keep, terminal: body.Terminal})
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
	tk, ok := s.sessions.redeemTerminalTicket(r.URL.Query().Get("ticket"), id)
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

	// login ends with the browser login the terminal belongs to; a kept one
	// outlives this request, but not that.
	login, endLogin := context.WithCancel(context.WithoutCancel(r.Context()))
	untrack, live := s.sessions.trackTerminal(tk.session, endLogin)
	if !live {
		endLogin()
		_ = conn.Close(websocket.StatusPolicyViolation, "login ended")
		return
	}
	bind := func(sh *terminal.Shell) {
		stop := context.AfterFunc(login, func() { sh.End(websocket.StatusGoingAway, "session ended") })
		sh.Bind(func() { stop(); untrack(); endLogin() })
	}
	giveUp := func(code websocket.StatusCode, reason string) {
		untrack()
		endLogin()
		_ = conn.Close(code, reason)
	}
	if tk.terminal != "" {
		sh := s.opts.Terminals.Find(id, tk.terminal)
		if sh == nil {
			giveUp(terminal.CloseGone, "the terminal has ended")
			return
		}
		bind(sh)
		s.opts.Machines.RecordActivity(id, "Terminal opened again", "ok", "")
		sh.Attach(r.Context(), conn, tk.cols, tk.rows)
		return
	}

	client, err := s.opts.Machines.Dial(login, id)
	if err != nil {
		var hk *sshx.HostKeyError
		if errors.As(err, &hk) {
			giveUp(closeHostKeyChanged, err.Error())
		} else {
			giveUp(terminal.CloseSSHFailed, "could not connect")
		}
		return
	}
	sh, err := s.opts.Terminals.Start(client.Raw(), terminal.Options{PC: id, Keep: tk.keep, Cols: tk.cols, Rows: tk.rows, Hooks: terminal.Hooks{
		Opened: func() {
			s.opts.Machines.RecordActivity(id, "Terminal opened", "ok", "")
		},
		Closed: func(d time.Duration, _ string) {
			_ = client.Close()
			s.opts.Machines.RecordActivity(id, "Terminal closed", "ok",
				fmt.Sprintf("after %s", d.Round(time.Second)))
			s.publishMachine(id)
		},
		Changed: func() { s.publishMachine(id) },
	}})
	if err != nil {
		_ = client.Close()
		if errors.Is(err, terminal.ErrBusy) {
			giveUp(terminal.CloseBusy, err.Error())
		} else {
			giveUp(terminal.CloseSSHFailed, "ssh failed")
		}
		return
	}
	bind(sh)
	sh.Attach(r.Context(), conn, 0, 0)
}

// handleTerminalEnd implements DELETE /api/machines/{id}/terminals/{terminal}:
// it ends a kept shell, and what runs in it.
func (s *Server) handleTerminalEnd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		methodNotAllowed(w, http.MethodDelete)
		return
	}
	var sh *terminal.Shell
	if s.opts.Terminals != nil {
		sh = s.opts.Terminals.Find(r.PathValue("id"), r.PathValue("terminal"))
	}
	if sh == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "the terminal has ended"})
		return
	}
	sh.End(websocket.StatusNormalClosure, "ended")
	w.WriteHeader(http.StatusNoContent)
}
