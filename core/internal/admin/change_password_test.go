package admin

import (
	"bytes"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// changePasswordReq sends POST /api/auth/change-password with the given raw
// body and session token.
func changePasswordReq(t *testing.T, ts *httptest.Server, sess, rawBody string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/change-password", strings.NewReader(rawBody))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+sess)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("change-password: %v", err)
	}
	return resp
}

// TestChangePasswordRejectsOtherMethods: only POST is accepted, and the 405
// names the allowed method.
func TestChangePasswordRejectsOtherMethods(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := doReq(t, ts, http.MethodGet, "/api/auth/change-password", sessionFromLogin(t, ts), nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET change-password = %d, want 405", resp.StatusCode)
	}
	if got := resp.Header.Get("Allow"); got != "POST" {
		t.Errorf("Allow = %q, want POST", got)
	}
}

// TestChangePasswordRequiresSession: without a valid session bearer the request
// is refused before the body is read.
func TestChangePasswordRequiresSession(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	for _, sess := range []string{"", "not-a-session"} {
		resp := changePasswordReq(t, ts, sess, `{"currentPassword":"x","newPassword":"a-brand-new-passphrase"}`)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("session %q: status = %d, want 401", sess, resp.StatusCode)
		}
	}
}

// TestChangePasswordRejectsBadRequests: a malformed body and a new password
// shorter than the minimum are both 400, and neither changes the credentials.
func TestChangePasswordRejectsBadRequests(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	sess := sessionFromLogin(t, ts)

	tests := []struct {
		name     string
		body     string
		wantText string
	}{
		{"malformed json", `{"currentPassword":`, "invalid request body"},
		{"new password of 11 characters", `{"currentPassword":"` + testAdminPassword + `","newPassword":"12345678901"}`, "at least 12 characters"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := changePasswordReq(t, ts, sess, tc.body)
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", resp.StatusCode)
			}
			buf := new(bytes.Buffer)
			_, _ = buf.ReadFrom(resp.Body)
			if !strings.Contains(buf.String(), tc.wantText) {
				t.Errorf("body = %s, want it to mention %q", buf, tc.wantText)
			}
		})
	}

	// The original password still works: nothing was changed.
	resp := passwordLoginReq(t, ts, testAdminUsername, testAdminPassword, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("login after rejected changes = %d, want 200", resp.StatusCode)
	}
}

// TestChangePasswordWrongCurrentPassword: the current password must verify.
func TestChangePasswordWrongCurrentPassword(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := changePasswordReq(t, ts, sessionFromLogin(t, ts),
		`{"currentPassword":"not-the-password","newPassword":"a-brand-new-passphrase"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

// TestChangePasswordWithoutStoredCredentials: a config with no admin hash or
// salt cannot be verified, so the change is refused as an incorrect password.
func TestChangePasswordWithoutStoredCredentials(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	sess := sessionFromLogin(t, ts)

	if _, err := srv.opts.Live.Update(func(c *config.Config) error {
		c.AdminAuth = nil
		return nil
	}); err != nil {
		t.Fatalf("clear admin auth: %v", err)
	}

	resp := changePasswordReq(t, ts, sess,
		`{"currentPassword":"`+testAdminPassword+`","newPassword":"a-brand-new-passphrase"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

// TestChangePasswordPersistsAndSaves: a valid change rewrites the live config,
// writes the credentials file, persists the config and the new password logs in.
func TestChangePasswordPersistsAndSaves(t *testing.T) {
	srv, _, _, _, _, live := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	dataDir := t.TempDir()
	srv.opts.DataDir = dataDir
	saves := 0
	srv.opts.Save = func() error { saves++; return nil }
	sess := sessionFromLogin(t, ts)
	oldHash := append([]byte(nil), live.Get().AdminAuth.PasswordHash...)

	const next = "a-brand-new-passphrase"
	resp := changePasswordReq(t, ts, sess,
		`{"currentPassword":"`+testAdminPassword+`","newPassword":"`+next+`"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if saves != 1 {
		t.Errorf("config saved %d times, want 1", saves)
	}
	if bytes.Equal(live.Get().AdminAuth.PasswordHash, oldHash) {
		t.Error("live config still holds the old password hash")
	}
	if live.Get().AdminAuth.Username != testAdminUsername {
		t.Errorf("username = %q, want it kept", live.Get().AdminAuth.Username)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "admin-credentials.json")); err != nil {
		t.Errorf("credentials file not written: %v", err)
	}
	if login := passwordLoginReq(t, ts, testAdminUsername, next, nil); login.StatusCode != http.StatusOK {
		t.Errorf("login with the new password = %d, want 200", login.StatusCode)
	}
}

// TestChangePasswordPersistFailuresAreLogged: a failed credentials write or a
// failed config save is logged and never fails the request, because the live
// config is already updated.
func TestChangePasswordPersistFailuresAreLogged(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// A regular file where the data directory should be makes MkdirAll fail.
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	srv.opts.DataDir = filepath.Join(blocker, "data")
	srv.opts.Save = func() error { return errors.New("disk full") }
	var logs bytes.Buffer
	srv.opts.Logger = log.New(&logs, "", 0)
	sess := sessionFromLogin(t, ts)

	resp := changePasswordReq(t, ts, sess,
		`{"currentPassword":"`+testAdminPassword+`","newPassword":"a-brand-new-passphrase"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 despite persist errors", resp.StatusCode)
	}
	out := logs.String()
	if !strings.Contains(out, "persist credentials file") {
		t.Errorf("credentials failure not logged: %q", out)
	}
	if !strings.Contains(out, "persist config") {
		t.Errorf("config save failure not logged: %q", out)
	}
	if strings.Contains(out, "a-brand-new-passphrase") || strings.Contains(out, testAdminPassword) {
		t.Errorf("log leaked a password: %q", out)
	}
}
