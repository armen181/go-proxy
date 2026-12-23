package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
)

// The audit log is the history of changes made through the admin API: who,
// what, when. It has names of accounts, PCs and settings, never their values.

// AuditEntry is one line of the audit log.
type AuditEntry struct {
	Time time.Time `json:"time"`
	// Who is "web login", "admin token" or "phone token <name>"; empty for a
	// login that failed. From is the caller's address.
	Who    string `json:"who,omitempty"`
	From   string `json:"from,omitempty"`
	Action string `json:"action"`
	// Status is the answer's HTTP status: below 400 the change was made.
	Status int `json:"status"`
}

const (
	auditFile = "audit.log"
	// auditMaxBytes is roughly 7000 changes; auditKeep is how long they stay.
	auditMaxBytes = 1 << 20
	auditKeep     = 365 * 24 * time.Hour
	auditListMax  = 1000
	// auditBodyPeek is how much of a request is searched for a name or an id.
	auditBodyPeek = 64 << 10
)

// auditTexts has one text for each route that changes something, and for the
// reads that show keys. "" leaves the route out: it changes nothing worth a
// line, or the web UI calls it by itself. The words in braces are filled in by
// auditTarget.
var auditTexts = map[string]string{
	"GET /api/state":         "Showed the provider keys",
	"GET /api/export/config": "Exported the config with its keys",

	"POST /api/auth/login":           "Logged in",
	"POST /api/auth/logout":          "Logged out",
	"POST /api/auth/change-password": "Changed the admin password",
	"POST /api/auth/verify-password": "",
	"POST /api/auth/sse-ticket":      "",

	"POST /api/accounts":                     "Added account {name}",
	"PUT /api/accounts":                      "Changed account {account}",
	"PUT /api/accounts/order":                "Changed the order of the accounts",
	"POST /api/accounts/order":               "Changed the order of the accounts",
	"DELETE /api/accounts/{id}":              "Deleted account {account}",
	"POST /api/accounts/{id}/clear-cooldown": "Cleared the cooldown of account {account}",
	"POST /api/accounts/{id}/od-login":       "Started the usage sign-in of account {account}",
	"DELETE /api/accounts/{id}/od-login":     "Stopped the usage sign-in of account {account}",
	"POST /api/accounts/{id}/amr-probe":      "",
	"POST /api/accounts/{id}/test":           "",

	"POST /api/actions/encrypt-config":  "Encrypted the config file",
	"POST /api/actions/fix-permissions": "Made GoProxy's files private",
	"POST /api/actions/aging/purge":     "Deleted old tool results",
	"POST /api/actions/clear-errors":    "Cleared the errors",
	"POST /api/actions/pause":           "Paused routing",
	"POST /api/actions/resume":          "Resumed routing",
	"POST /api/actions/recheck":         "",
	"POST /api/actions/refresh-catalog": "",
	"POST /api/actions/refresh-models":  "",

	"PUT /api/settings":       "Changed settings: {settings}",
	"PUT /api/routing":        "Changed the routing rules",
	"PUT /api/models/pin":     "Changed the pinned models",
	"POST /api/groups":        "Added group {name}",
	"PUT /api/groups":         "Changed group {group}",
	"DELETE /api/groups/{id}": "Deleted group {group}",
	"POST /api/import/config": "Imported a config",

	"POST /api/backup/create":  "Made a full backup",
	"POST /api/backup/check":   "",
	"POST /api/backup/restore": "Restored a backup",
	"PUT /api/backup/nightly":  "Changed the nightly backup",

	"POST /api/cache-guard/sessions/{id}/unblock": "Unblocked a session the cache guard had stopped",
	"PUT /api/sessions/defaults":                  "Changed the peak pause for new sessions",
	"PUT /api/sessions/{id}":                      "Changed the pause of a session",
	"POST /api/sessions/{id}/resume":              "Resumed a session",
	"POST /api/requests/active/{id}/resume":       "Resumed a waiting request",
	"POST /api/requests/active/{id}/cancel":       "Cancelled a request",
	"POST /api/requests/{id}/replay":              "Sent a stored request again",

	"POST /api/tokens":                      "Created phone token {name}",
	"DELETE /api/tokens/{id}":               "Revoked phone token {token}",
	"POST /api/users":                       "Added user {name}",
	"PATCH /api/users/{id}":                 "Changed user {user}",
	"PUT /api/users/{id}":                   "Changed user {user}",
	"DELETE /api/users/{id}":                "Deleted user {user}",
	"POST /api/users/{id}/regenerate-token": "Made a new token for user {user}",
	"POST /api/users/{id}/console-revoke":   "Ended the opencode sign-ins of user {user}",
	"POST /api/opencode/signins/approve":    "Approved an opencode sign-in",
	"POST /api/opencode/signins/deny":       "Denied an opencode sign-in",

	"POST /api/machines":                             "Added PC {name}",
	"PATCH /api/machines/{id}":                       "Changed PC {pc}",
	"DELETE /api/machines/{id}":                      "Removed PC {pc}",
	"POST /api/machines/{id}/hostkey":                "Confirmed the host key of PC {pc}",
	"POST /api/machines/{id}/install-key":            "Installed GoProxy's key on PC {pc}",
	"POST /api/machines/{id}/check":                  "",
	"POST /api/machines/{id}/actions/{action}":       "Started {action} on PC {pc}",
	"POST /api/machines/{id}/jobs/{jobId}":           "Ended the wait of an action on PC {pc}",
	"POST /api/machines/update-all":                  "Started an update of every PC",
	"POST /api/machines/{id}/dsh/open":               "Opened DSH on PC {pc}",
	"POST /api/machines/{id}/dsh/login":              "Opened DSH on PC {pc}",
	"POST /api/machines/{id}/webui":                  "Changed the opencode web UI of PC {pc}",
	"POST /api/machines/{id}/webui/password":         "Showed the web UI password of PC {pc}",
	"POST /api/machines/{id}/terminal-ticket":        "Opened a terminal on PC {pc}",
	"DELETE /api/machines/{id}/terminals/{terminal}": "Ended a terminal on PC {pc}",
	"POST /api/machines/{id}/apps":                   "Added an app on PC {pc}",
	"DELETE /api/machines/{id}/apps/{app}":           "Removed an app from the list of PC {pc}",
	"POST /api/machines/{id}/apps/{app}/open":        "Opened an app on PC {pc}",
	"PUT /api/machines/{id}/header-timeout":          "Changed the wait for the first answer on PC {pc}",
	"PUT /api/machines/{id}/models":                  "Changed the models of PC {pc}",

	"PUT /api/mcp":              "Changed the MCP server",
	"POST /api/mcp/keys":        "Created MCP key {name}",
	"PATCH /api/mcp/keys/{id}":  "Changed MCP key {mcpkey}",
	"DELETE /api/mcp/keys/{id}": "Deleted MCP key {mcpkey}",
}

// auditRoutes are the split keys of auditTexts, those without a wildcard
// first, so that /api/accounts/order is not taken for an account.
var auditRoutes = func() [][]string {
	var out [][]string
	for key := range auditTexts {
		method, path, _ := strings.Cut(key, " ")
		out = append(out, append([]string{key, method}, strings.Split(path, "/")...))
	}
	slices.SortFunc(out, func(a, b []string) int { return strings.Count(a[0], "{") - strings.Count(b[0], "{") })
	return out
}()

// auditRoute finds the text for a request and the values of the route's
// wildcards, "" when the request is not recorded.
func auditRoute(method, path string) (text string, vars map[string]string) {
	parts := strings.Split(path, "/")
next:
	for _, route := range auditRoutes {
		if route[1] != method || len(route)-2 != len(parts) {
			continue
		}
		vars = map[string]string{}
		for i, want := range route[2:] {
			if strings.HasPrefix(want, "{") {
				vars[strings.Trim(want, "{}")] = parts[i]
			} else if want != parts[i] {
				continue next
			}
		}
		return auditTexts[route[0]], vars
	}
	return "", nil
}

// auditLog writes the entries. A nil *auditLog records nothing.
type auditLog struct {
	mu   sync.Mutex
	file *store.RequestLog
	last AuditEntry
	log  *log.Logger
}

// openAudit opens the audit log in the data folder (nil without one).
func openAudit(dataDir string, logger *log.Logger) *auditLog {
	if dataDir == "" {
		return nil
	}
	f, err := store.NewRequestLogWithRetention(filepath.Join(dataDir, auditFile), auditMaxBytes, auditKeep)
	if err != nil {
		logger.Printf("WARN admin: the audit log cannot be written: %v", err)
		return nil
	}
	return &auditLog{file: f, log: logger}
}

func (a *auditLog) add(e AuditEntry) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	// Tries of a locked-out address are one line, not one each.
	if e.Status == http.StatusTooManyRequests && a.last.Status == e.Status && a.last.From == e.From && a.last.Action == e.Action {
		return
	}
	a.last = e
	if err := a.file.AppendRaw(e); err != nil {
		a.log.Printf("WARN admin: audit log: %v", err)
	}
}

// auditNote collects what the handlers know about the caller of a request.
type auditNote struct {
	who      string
	showKeys bool
}

type auditNoteKey struct{}

func auditNoteOf(r *http.Request) *auditNote {
	if n, ok := r.Context().Value(auditNoteKey{}).(*auditNote); ok {
		return n
	}
	return &auditNote{}
}

// audited records the changes made through next.
func (s *Server) audited(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		text, vars := auditRoute(r.Method, r.URL.Path)
		if text == "" {
			next.ServeHTTP(w, r)
			return
		}
		note := &auditNote{}
		// Names are looked up now: a deleted account has none afterwards.
		text = s.auditFill(text, vars, r)
		if strings.HasPrefix(r.URL.Path, "/api/auth/") {
			if _, ok := s.sessions.lookup(bearer(r.Header.Get("Authorization"))); ok {
				note.who = "web login"
			}
		}
		before := s.auditSettings(text)
		sw := &auditWriter{ResponseWriter: w}
		var out http.ResponseWriter = sw
		if r.Method == http.MethodGet {
			out = w
		}
		next.ServeHTTP(out, r.WithContext(context.WithValue(r.Context(), auditNoteKey{}, note)))

		e := AuditEntry{Time: time.Now().UTC(), Who: note.who, From: remoteHost(r), Action: text, Status: sw.code()}
		switch {
		case r.Method == http.MethodGet && !note.showKeys:
			return
		case r.URL.Path == "/api/auth/login":
			switch {
			case e.Status < http.StatusBadRequest:
				e.Who = "web login"
			case e.Status == http.StatusTooManyRequests:
				e.Action = "Login refused: too many tries"
			default:
				e.Action = "Failed login"
			}
		case e.Who == "":
			return // no valid login: nothing was changed
		}
		if before != nil {
			e.Action = "Saved the settings without a change"
			if keys := changedKeys(before, s.auditSettings(text)); len(keys) > 0 {
				e.Action = strings.Replace(text, "{settings}", strings.Join(keys, ", "), 1)
			}
		}
		s.audit.add(e)
	})
}

// auditFill puts the names into a text. {settings} is left for later.
func (s *Server) auditFill(text string, vars map[string]string, r *http.Request) string {
	start, end := strings.Index(text, "{"), strings.Index(text, "}")
	if start < 0 || end < start || text[start:end+1] == "{settings}" {
		return text
	}
	kind := text[start+1 : end]
	id := vars["id"]
	if len(vars) == 0 {
		var body struct{ ID, Name string }
		peekJSON(r, &body)
		id = body.ID
		if kind == "name" {
			id = body.Name
		}
	}
	name := id
	if kind == "action" {
		name = vars["action"]
	} else if known := s.auditName(kind, id); known != "" {
		name = known
	}
	// What is left of the text has at most one more name (a PC's).
	return text[:start] + auditClean(name) + s.auditFill(text[end+1:], vars, r)
}

// auditName is the name the owner gave to the thing with this id.
func (s *Server) auditName(kind, id string) string {
	if s.opts.Live == nil {
		return ""
	}
	c := s.opts.Live.Get()
	switch kind {
	case "account":
		return nameByID(c.Accounts, id, func(a config.Account) (string, string) { return a.ID, a.Name })
	case "group":
		return nameByID(c.Groups, id, func(g config.ProviderGroup) (string, string) { return g.ID, g.Name })
	case "user":
		return nameByID(c.Users, id, func(u config.User) (string, string) { return u.ID, u.Name })
	case "pc":
		return nameByID(c.Machines, id, func(m config.Machine) (string, string) { return m.ID, m.Name })
	case "token":
		return nameByID(c.APITokens, id, func(t config.APIToken) (string, string) { return t.ID, t.Name })
	case "mcpkey":
		return nameByID(c.MCPKeys, id, func(k config.MCPKey) (string, string) { return k.ID, k.Name })
	}
	return ""
}

func nameByID[T any](list []T, id string, of func(T) (string, string)) string {
	for _, v := range list {
		if i, name := of(v); i == id {
			return name
		}
	}
	return ""
}

// auditClean keeps a name on one line and short.
func auditClean(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 80 {
		s = string(r[:80]) + "…"
	}
	return s
}

// peekJSON decodes the start of a request's body and leaves the body as it was.
func peekJSON(r *http.Request, into any) {
	if r.Body == nil {
		return
	}
	head, _ := io.ReadAll(io.LimitReader(r.Body, auditBodyPeek))
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), r.Body), r.Body}
	_ = json.Unmarshal(head, into)
}

// auditSettings is the settings as JSON values by name, for a text that wants
// to know which ones changed (else nil).
func (s *Server) auditSettings(text string) map[string]json.RawMessage {
	if s.opts.Live == nil || !strings.Contains(text, "{settings}") {
		return nil
	}
	out := map[string]json.RawMessage{}
	if b, err := json.Marshal(s.opts.Live.Get().Settings); err == nil {
		_ = json.Unmarshal(b, &out)
	}
	return out
}

func changedKeys(before, after map[string]json.RawMessage) []string {
	var keys []string
	for k, v := range after {
		if !bytes.Equal(before[k], v) {
			keys = append(keys, k)
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

// auditWriter notes the status of an answer.
type auditWriter struct {
	http.ResponseWriter
	status int
}

func (w *auditWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *auditWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *auditWriter) code() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

// handleAudit implements GET /api/audit?limit=200, newest first.
func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit <= 0 {
		limit = 200
	}
	entries := []map[string]any{}
	if s.audit != nil {
		if entries, err = s.audit.file.RecentRaw(min(limit, auditListMax)); err != nil {
			s.log.Printf("WARN admin: audit log: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "the audit log could not be read"})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}
