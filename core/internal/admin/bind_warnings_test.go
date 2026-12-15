package admin

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestStateReportsBindWarning: a listener the daemon had to fall back from
// (no auth configured) is surfaced in GET /api/state "warnings".
func TestStateReportsBindWarning(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	srv.opts.Warnings = []string{"proxyBind 0.0.0.0 ignored: LAN access requires proxyToken or at least one enabled API user; listening on 127.0.0.1"}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/state", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var st struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatalf("state not JSON: %v", err)
	}
	if len(st.Warnings) != 1 || st.Warnings[0] != srv.opts.Warnings[0] {
		t.Fatalf("warnings = %#v", st.Warnings)
	}
}

// TestStateWarningsEmptyArray: no warnings is an empty array, not null, so the
// web UI can iterate it without a guard.
func TestStateWarningsEmptyArray(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/state", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var st map[string]json.RawMessage
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatal(err)
	}
	if string(st["warnings"]) != "[]" {
		t.Fatalf("warnings = %s, want []", st["warnings"])
	}
}

// TestAdminGuardRejectsForeignHost: a DNS-rebinding style Host on the admin
// port is refused before any route runs.
func TestAdminGuardRejectsForeignHost(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	req := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	req.Host = "evil.example:4881"
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMisdirectedRequest {
		t.Fatalf("status = %d, want 421", rec.Code)
	}
}
