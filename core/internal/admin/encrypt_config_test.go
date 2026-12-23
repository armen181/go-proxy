package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestEncryptConfigAction(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	// Without a password recheck the operator token passes; a web login
	// without a recent password is tested by the shared password rules.
	encrypted := false
	calls := 0
	srv.opts.EncryptConfig = func() (string, error) {
		calls++
		encrypted = true
		return "/tmp/config-password", nil
	}
	srv.opts.ConfigEncrypted = func() bool { return encrypted }

	resp := authReq(t, http.MethodPost, ts.URL+"/api/actions/encrypt-config", testToken, map[string]any{})
	if resp.StatusCode != http.StatusOK || calls != 1 {
		t.Fatalf("encrypt status=%d calls=%d", resp.StatusCode, calls)
	}
	resp.Body.Close()
	resp = authReq(t, http.MethodPost, ts.URL+"/api/actions/encrypt-config", testToken, map[string]any{})
	if resp.StatusCode != http.StatusOK || calls != 1 {
		t.Fatalf("second encrypt status=%d calls=%d (already encrypted should not call again)", resp.StatusCode, calls)
	}
	resp.Body.Close()
	resp = authReq(t, http.MethodGet, ts.URL+"/api/actions/encrypt-config", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET status=%d, want 405", resp.StatusCode)
	}
}
