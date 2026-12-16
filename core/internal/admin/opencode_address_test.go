package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// publicURL is where every connected opencode sends its key and prompts, so
// a phone token must not be able to change it; its other opencode settings
// stay available to phone tokens.
func TestOpencodeAddressNeedsWebLogin(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	_, device := createAPIToken(t, ts.URL, "phone")

	resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", device, map[string]any{"opencode": map[string]any{"publicURL": "http://192.168.5.66:4880"}})
	if body := bodyOf(t, resp); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "web login required") {
		t.Fatalf("device publicURL change: %d %s, want 403", resp.StatusCode, body)
	}
	resp = authReq(t, http.MethodPut, ts.URL+"/api/settings", device, map[string]any{"opencode": map[string]any{"workspaceName": "Home GoProxy"}})
	if body := bodyOf(t, resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("device workspaceName change: %d %s, want 200", resp.StatusCode, body)
	}
	resp = authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"opencode": map[string]any{"publicURL": "http://192.168.5.144:4880"}})
	if body := bodyOf(t, resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator publicURL change: %d %s, want 200", resp.StatusCode, body)
	}
	// "opencode" is one settings key and is replaced as a whole, so a client
	// sends the full object: the same address with another name is fine.
	resp = authReq(t, http.MethodPut, ts.URL+"/api/settings", device, map[string]any{"opencode": map[string]any{"publicURL": "http://192.168.5.144:4880", "workspaceName": "Home GoProxy"}})
	if body := bodyOf(t, resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("device change keeping the address: %d %s, want 200", resp.StatusCode, body)
	}
	if got := srv.opts.Live.Get().Settings.Opencode; got.PublicURL != "http://192.168.5.144:4880" || got.WorkspaceName != "Home GoProxy" {
		t.Fatalf("settings = %+v", got)
	}
	// Dropping the address is a change too.
	resp = authReq(t, http.MethodPut, ts.URL+"/api/settings", device, map[string]any{"opencode": map[string]any{"workspaceName": "X"}})
	if body := bodyOf(t, resp); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("device clearing the address: %d %s, want 403", resp.StatusCode, body)
	}
}
