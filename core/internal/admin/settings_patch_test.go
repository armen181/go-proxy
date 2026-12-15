package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

func parsePatch(t *testing.T, raw string) map[string]json.RawMessage {
	t.Helper()
	var p map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatalf("patch: %v", err)
	}
	return p
}

func TestSettingsPatchKeepsOmitted(t *testing.T) {
	cur := config.DefaultSettings()
	cur.ProxyToken = "tok-test-keep"
	next, _, err := applySettingsPatch(cur, parsePatch(t, `{"pollIntervalSec":30}`))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if next.ProxyToken != "tok-test-keep" {
		t.Fatalf("omitted proxyToken was reset to %q", next.ProxyToken)
	}
	if next.PollIntervalSec != 30 {
		t.Fatalf("pollIntervalSec = %d, want 30", next.PollIntervalSec)
	}
}

func TestSettingsPatchNullClearsProxyToken(t *testing.T) {
	cur := config.DefaultSettings()
	cur.ProxyToken = "tok-test-clear"
	cur.WebhookSecret = "whsec-test"
	next, _, err := applySettingsPatch(cur, parsePatch(t, `{"proxyToken":null,"webhookSecret":null}`))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if next.ProxyToken != "" || next.WebhookSecret != "" {
		t.Fatalf("null did not clear secrets: proxyToken=%q webhookSecret=%q", next.ProxyToken, next.WebhookSecret)
	}
}

func TestSettingsPatchBlankSecretKeepsCurrent(t *testing.T) {
	cur := config.DefaultSettings()
	cur.ProxyToken = "tok-test-blank"
	next, _, err := applySettingsPatch(cur, parsePatch(t, `{"proxyToken":""}`))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if next.ProxyToken != "tok-test-blank" {
		t.Fatalf("blank proxyToken must keep the current secret, got %q", next.ProxyToken)
	}
}

func TestSettingsPatchRestartRequired(t *testing.T) {
	cur := config.DefaultSettings()
	_, restart, err := applySettingsPatch(cur, parsePatch(t, `{"proxyPort":4999,"pollIntervalSec":30}`))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(restart) != 1 || restart[0] != "proxyPort" {
		t.Fatalf("restartRequired = %v, want [proxyPort]", restart)
	}
}

func TestSettingsRejectsLanBindWithoutConfirm(t *testing.T) {
	cur := config.DefaultSettings()
	if _, _, err := applySettingsPatch(cur, parsePatch(t, `{"adminBind":"0.0.0.0"}`)); err == nil {
		t.Fatalf("non-loopback adminBind accepted without confirmLanBind")
	}
	if _, restart, err := applySettingsPatch(cur, parsePatch(t, `{"adminBind":"0.0.0.0","confirmLanBind":true}`)); err != nil {
		t.Fatalf("confirmed adminBind rejected: %v", err)
	} else if len(restart) != 1 || restart[0] != "adminBind" {
		t.Fatalf("restartRequired = %v, want [adminBind]", restart)
	}
}

func TestSettingsPutLanProxyBindNeedsAuth(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	// No proxy token and no enabled user: a LAN proxy bind must be refused
	// even when confirmed.
	resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"proxyBind": "0.0.0.0", "confirmLanBind": true})
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "proxyToken") {
		t.Fatalf("LAN proxy bind without auth: status=%d body=%s", resp.StatusCode, body)
	}
}

// TestSettingsPutOmittedKeepsNewFields: a PUT that omits peakHours,
// cacheGuard, crossProviderFailover or device-secret fields keeps them.
func TestSettingsPutOmittedKeepsNewFields(t *testing.T) {
	srv, _, _, _, _, live := buildAdmin(t)
	off := false
	if _, err := live.Update(func(c *config.Config) error {
		c.Settings.ProxyToken = "tok-test-omit"
		c.Settings.PeakHours = &config.PeakHoursSettings{PauseNewSessions: true, Models: []string{"x"}}
		c.Settings.CacheGuard = &config.CacheGuardSettings{Enabled: &off, Threshold: 7}
		c.Settings.CrossProviderFailover = &off
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"pollIntervalSec": 30})
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT status = %d: %s", resp.StatusCode, body)
	}
	got := live.Get().Settings
	if got.ProxyToken != "tok-test-omit" {
		t.Fatalf("proxyToken reset by omission")
	}
	if got.PeakHours == nil || !got.PeakHours.PauseNewSessions || len(got.PeakHours.Models) != 1 {
		t.Fatalf("peakHours reset by omission: %+v", got.PeakHours)
	}
	if got.CacheGuard == nil || got.CacheGuard.Threshold != 7 {
		t.Fatalf("cacheGuard reset by omission: %+v", got.CacheGuard)
	}
	if got.CrossProviderFailover == nil || *got.CrossProviderFailover {
		t.Fatalf("crossProviderFailover reset by omission")
	}
	if !strings.Contains(body, `"restartRequired"`) {
		t.Fatalf("response lacks restartRequired: %s", body)
	}
}
