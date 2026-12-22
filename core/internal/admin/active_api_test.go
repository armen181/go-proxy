package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestActiveRequestsAPIEmptyAndUnknown(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	// Read with the device/operator auth: empty list is valid.
	resp := authReq(t, http.MethodGet, ts.URL+"/api/requests/active", testToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET active status = %d", resp.StatusCode)
	}
	resp.Body.Close()
	resp = authReq(t, http.MethodPost, ts.URL+"/api/requests/active/nope/cancel", testToken, map[string]any{})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cancel unknown status = %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()
	resp = authReq(t, http.MethodPost, ts.URL+"/api/requests/active/nope/resume", testToken, map[string]any{})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("resume unknown status = %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()
}
