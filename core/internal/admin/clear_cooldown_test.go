package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

func TestClearCooldownEndpoint(t *testing.T) {
	srv, reg, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	a := reg.AddKnown("od", "sk-test-a", true, config.ProviderOpenDesign)
	reg.MarkBenched(a.ID, time.Now().Add(96*time.Hour), "", "quota exhausted")

	// The account view carries the bench reason.
	resp := authReq(t, http.MethodGet, ts.URL+"/api/accounts/"+a.ID, testToken, nil)
	var view map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if view["cooldownReason"] != "quota exhausted" {
		t.Fatalf("view cooldownReason = %v", view["cooldownReason"])
	}

	resp = authReq(t, http.MethodGet, ts.URL+"/api/accounts/"+a.ID+"/clear-cooldown", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != "POST" {
		t.Fatalf("GET status=%d allow=%q", resp.StatusCode, resp.Header.Get("Allow"))
	}

	resp = authReq(t, http.MethodPost, ts.URL+"/api/accounts/nope/clear-cooldown", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown id status=%d", resp.StatusCode)
	}

	resp = authReq(t, http.MethodPost, ts.URL+"/api/accounts/"+a.ID+"/clear-cooldown", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST status=%d", resp.StatusCode)
	}
	got, _ := reg.Get(a.ID)
	if !got.CooldownUntil.IsZero() || got.CooldownReason != "" {
		t.Fatalf("not cleared: until=%v reason=%q", got.CooldownUntil, got.CooldownReason)
	}
}
