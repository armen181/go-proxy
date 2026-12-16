package admin

import (
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/console"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/users"
)

// signinsDisabled answers the sign-in routes when no device store is wired.
func (s *Server) signinsDisabled(w http.ResponseWriter) bool {
	if s.opts.Devices == nil || s.opts.Users == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "opencode sign-in disabled"})
		return true
	}
	return false
}

// pendingIP returns the IP of the pending sign-in with this user code.
func (s *Server) pendingIP(userCode string) (string, bool) {
	want := strings.ToUpper(strings.TrimSpace(userCode))
	for _, p := range s.opts.Devices.List() {
		if p.UserCode == want {
			return p.IP, true
		}
	}
	return "", false
}

// handleOpencodeSignins implements GET: the pending sign-ins and the users
// with their console sign-in counts.
func (s *Server) handleOpencodeSignins(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	if s.signinsDisabled(w) {
		return
	}
	type pendingView struct {
		UserCode  string    `json:"userCode"`
		IP        string    `json:"ip"`
		UserAgent string    `json:"userAgent"`
		Created   time.Time `json:"created"`
		Expires   time.Time `json:"expires"`
	}
	type userRow struct {
		ID             string `json:"id"`
		Name           string `json:"name"`
		ConsoleSignins int    `json:"consoleSignins"`
	}
	pending := []pendingView{}
	for _, p := range s.opts.Devices.List() {
		pending = append(pending, pendingView{
			UserCode: p.UserCode, IP: p.IP, UserAgent: p.UserAgent,
			Created: p.Created, Expires: p.Expires,
		})
	}
	list := s.opts.Users.List()
	rows := make([]userRow, 0, len(list))
	for _, u := range list {
		rows = append(rows, userRow{ID: u.ID, Name: u.Name, ConsoleSignins: s.opts.Users.ConsoleTokenCount(u.ID)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"pending": pending, "users": rows})
}

// handleOpencodeApprove implements POST {userCode, userID | newUserName}. The
// sign-in is approved for an existing user, or for a new enabled user created
// with no limits.
func (s *Server) handleOpencodeApprove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	if s.signinsDisabled(w) {
		return
	}
	var body struct {
		UserCode    string `json:"userCode"`
		UserID      string `json:"userID"`
		NewUserName string `json:"newUserName"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if (body.UserID == "") == (body.NewUserName == "") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "set exactly one of userID or newUserName"})
		return
	}
	ip, ok := s.pendingIP(body.UserCode)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown or expired sign-in code"})
		return
	}

	userID := body.UserID
	created := false
	if body.NewUserName != "" {
		u, _, err := s.opts.Users.Create(body.NewUserName, true, 0, 0, 0, nil, nil)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		userID, created = u.ID, true
	} else if _, found := s.opts.Users.Get(userID); !found {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown user"})
		return
	}

	if err := s.opts.Devices.Approve(body.UserCode, userID, ip); err != nil {
		if created {
			_ = s.opts.Users.Delete(userID)
		}
		if errors.Is(err, console.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown or expired sign-in code"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not issue sign-in tokens"})
		return
	}
	if err := s.persistConfig(); err != nil {
		s.log.Printf("admin: persist config: %v", err)
	}
	s.publish(proxy.EventConfigChanged, userID, "opencode sign-in approved")
	writeJSON(w, http.StatusOK, map[string]any{"userID": userID})
}

// handleOpencodeDeny implements POST {userCode}.
func (s *Server) handleOpencodeDeny(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	if s.signinsDisabled(w) {
		return
	}
	var body struct {
		UserCode string `json:"userCode"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := s.opts.Devices.Deny(body.UserCode); err != nil {
		if errors.Is(err, console.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown or expired sign-in code"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleConsoleRevoke implements POST /api/users/{id}/console-revoke: every
// opencode sign-in of the user stops authenticating at once.
func (s *Server) handleConsoleRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	if s.opts.Users == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "user management disabled"})
		return
	}
	id := r.PathValue("id")
	if err := s.opts.Users.ClearConsoleTokens(id); err != nil {
		if errors.Is(err, users.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown user"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if err := s.persistConfig(); err != nil {
		s.log.Printf("admin: persist config: %v", err)
	}
	s.publish(proxy.EventConfigChanged, id, "opencode sign-ins revoked")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleOpencodeConnect implements GET: the server address and the one command
// that points opencode at it. The address is PublicURL when set, else the
// request's host name with the proxy port.
func (s *Server) handleOpencodeConnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	var set config.Settings
	if s.opts.Live != nil {
		set = s.opts.Live.Get().Settings
	}
	base := set.Opencode.Resolved().PublicURL
	if base == "" {
		port := set.ProxyPort
		if port <= 0 {
			port = config.DefaultProxyPort
		}
		base = "http://" + net.JoinHostPort(console.RequestHostName(r), strconv.Itoa(port))
	}
	server := base + "/console"
	writeJSON(w, http.StatusOK, map[string]any{
		"server":  server,
		"command": "opencode auth login opencode --method device --answer server=" + server,
	})
}
