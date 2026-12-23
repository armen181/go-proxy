package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// auditFixture is an admin server that keeps its history in a data folder.
func auditFixture(t *testing.T) (*Server, *httptest.Server, string) {
	t.Helper()
	srv, _, _, _, _, live := buildAdmin(t)
	dir := t.TempDir()
	srv.opts.DataDir = dir
	srv.audit = openAudit(dir, srv.log)
	if _, err := live.Update(func(c *config.Config) error {
		c.APITokens = append(c.APITokens,
			config.APIToken{ID: "t1", Name: "Pixel", Hash: config.HashAPIToken("gpa_write"), CreatedAt: time.Now()},
			config.APIToken{ID: "t2", Name: "Tablet", Hash: config.HashAPIToken("gpa_read"), CreatedAt: time.Now(), ReadOnly: true})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts, dir
}

func auditCall(t *testing.T, method, url, token string, body any) int {
	t.Helper()
	resp := authReq(t, method, url, token, body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func auditEntries(t *testing.T, ts *httptest.Server) []AuditEntry {
	t.Helper()
	resp := authReq(t, http.MethodGet, ts.URL+"/api/audit", testToken, nil)
	defer resp.Body.Close()
	var out struct {
		Entries []AuditEntry `json:"entries"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/audit = %d, %v", resp.StatusCode, err)
	}
	return out.Entries
}

// Every change is one line in plain words: who, what, and which account, PC or
// setting. Newest first.
func TestAuditSaysWhoChangedWhat(t *testing.T) {
	srv, ts, _ := auditFixture(t)
	web := srv.sessions.createSession(false)
	for _, c := range []struct {
		method, path, token string
		body                any
		status              int
		who, action         string
	}{
		{"PUT", "/api/settings", testToken, map[string]any{"pollIntervalSec": 777, "switchThreshold": 91}, 200, "admin token", "Changed settings: pollIntervalSec, switchThreshold"},
		{"PUT", "/api/settings", web, map[string]any{"pollIntervalSec": 777}, 200, "web login", "Saved the settings without a change"},
		{"POST", "/api/accounts/a1/clear-cooldown", "gpa_write", nil, 200, "phone token Pixel", "Cleared the cooldown of account Work"},
		{"POST", "/api/actions/pause", "gpa_read", nil, 403, "phone token Tablet", "Paused routing"},
		{"POST", "/api/tokens", web, map[string]any{"name": "New phone"}, 201, "web login", "Created phone token New phone"},
		{"DELETE", "/api/accounts/a1", web, nil, 200, "web login", "Deleted account Work"},
		{"DELETE", "/api/accounts/gone", web, nil, 404, "web login", "Deleted account gone"},
		{"PUT", "/api/sessions/defaults", web, map[string]any{"pauseNewSessions": true}, 200, "web login", "Changed the peak pause for new sessions"},
		{"GET", "/api/state?showKeys=1", testToken, nil, 200, "admin token", "Showed the provider keys"},
	} {
		if got := auditCall(t, c.method, ts.URL+c.path, c.token, c.body); got != c.status {
			t.Fatalf("%s %s = %d, want %d", c.method, c.path, got, c.status)
		}
		e := auditEntries(t, ts)[0]
		if e.Who != c.who || e.Action != c.action || e.Status != c.status || e.From != "127.0.0.1" || time.Since(e.Time) > time.Minute {
			t.Errorf("%s %s: %+v, want %q by %q with status %d", c.method, c.path, e, c.action, c.who, c.status)
		}
	}
}

// Logins are in it, and a password guesser fills it with one line per address,
// not with thousands.
func TestAuditLogins(t *testing.T) {
	_, ts, _ := auditFixture(t)
	login := func(pw string) int {
		return auditCall(t, "POST", ts.URL+"/api/auth/login", "", map[string]any{"username": testAdminUsername, "password": pw})
	}
	if code := login(testAdminPassword); code != 200 {
		t.Fatalf("login = %d", code)
	}
	for range 4 {
		login("wrong")
	}
	for range 5 { // the fifth wrong password locks the address
		if code := login("wrong"); code != http.StatusTooManyRequests {
			t.Fatalf("a locked address got %d", code)
		}
	}
	var got []string
	for _, e := range auditEntries(t, ts) {
		got = append(got, e.Action)
	}
	want := []string{"Login refused: too many tries", "Failed login", "Failed login", "Failed login", "Failed login", "Logged in"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("entries %q, want %q", got, want)
	}
}

// Reads, the web UI's own background calls and callers without a login leave
// no line.
func TestAuditLeavesOutWhatChangesNothing(t *testing.T) {
	_, ts, _ := auditFixture(t)
	auditCall(t, "GET", ts.URL+"/api/state", testToken, nil)
	auditCall(t, "POST", ts.URL+"/api/auth/sse-ticket", testToken, nil)
	auditCall(t, "DELETE", ts.URL+"/api/accounts/a1", "nobody", nil)
	auditCall(t, "POST", ts.URL+"/api/nope", testToken, nil)
	if got := auditEntries(t, ts); len(got) != 0 {
		t.Errorf("entries: %+v", got)
	}
}

// The file is private, holds no secret, and is read again after a restart.
func TestAuditFile(t *testing.T) {
	srv, ts, dir := auditFixture(t)
	const secret = "sk-test-very-secret-value-0123456789"
	auditCall(t, "PUT", ts.URL+"/api/settings", testToken, map[string]any{"proxyToken": secret})
	auditCall(t, "POST", ts.URL+"/api/auth/login", "", map[string]any{"username": secret, "password": secret})
	auditCall(t, "POST", ts.URL+"/api/tokens", testToken, map[string]any{"name": "x", "token": secret})
	path := filepath.Join(dir, "audit.log")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), secret) || strings.Contains(string(b), testToken) || strings.Contains(string(b), "gpa_") {
		t.Errorf("a secret is in the audit log:\n%s", b)
	}
	if !strings.Contains(string(b), "Changed settings: proxyToken") {
		t.Errorf("the change is not on disk:\n%s", b)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, %v", fi.Mode(), err)
	}
	before := auditEntries(t, ts)
	srv.audit = openAudit(dir, srv.log)
	if after := auditEntries(t, ts); len(after) != 3 || len(after) != len(before) {
		t.Errorf("%d entries after a restart, %d before", len(after), len(before))
	}
}

// A new route that changes something needs a text (or "" when it is not worth
// a line).
func TestEveryChangeHasAnAuditText(t *testing.T) {
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(openAPIDocument, &doc); err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for path, ops := range doc.Paths {
		for method := range ops {
			key := strings.ToUpper(method) + " " + path
			if known[key] = true; method == "get" || method == "parameters" {
				continue
			}
			if _, ok := auditTexts[key]; !ok {
				t.Errorf("no audit text for %s", key)
			}
		}
	}
	for key := range auditTexts {
		if !known[key] {
			t.Errorf("audit text for a route that does not exist: %s", key)
		}
	}
}
