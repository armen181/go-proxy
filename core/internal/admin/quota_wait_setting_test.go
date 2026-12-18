package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestSettingsQuotaWaitHours: PUT /api/settings takes quotaWaitHours from 0
// (never wait) to 72, or null for the default of 12 hours; other values are
// refused and leave the stored value as it was. GET /api/state shows it.
func TestSettingsQuotaWaitHours(t *testing.T) {
	srv, _, _, _, _, live := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	put := func(body map[string]any) int {
		t.Helper()
		resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, body)
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if got := live.Get().Settings.QuotaWait(); got != 12*time.Hour {
		t.Fatalf("default = %v, want 12h", got)
	}
	for _, ok := range []int{0, 1, 72} {
		if code := put(map[string]any{"quotaWaitHours": ok}); code != http.StatusOK {
			t.Fatalf("PUT %d = %d, want 200", ok, code)
		}
		if got := live.Get().Settings.QuotaWait(); got != time.Duration(ok)*time.Hour {
			t.Fatalf("stored %d read back as %v", ok, got)
		}
	}
	for _, bad := range []int{-1, 73} {
		if code := put(map[string]any{"quotaWaitHours": bad}); code != http.StatusBadRequest {
			t.Fatalf("PUT %d = %d, want 400", bad, code)
		}
	}
	if got := live.Get().Settings.QuotaWait(); got != 72*time.Hour {
		t.Fatalf("a refused value changed the setting to %v", got)
	}
	if code := put(map[string]any{"quotaWaitHours": nil}); code != http.StatusOK {
		t.Fatalf("PUT null = %d, want 200", code)
	}
	if got := live.Get().Settings.QuotaWait(); got != 12*time.Hour {
		t.Fatalf("null read back as %v, want the default 12h", got)
	}
	_, st := stateOf(t, ts)
	if v := st["settings"].(map[string]any)["quotaWaitHours"]; v != float64(12) {
		t.Fatalf("state quotaWaitHours = %v, want 12", v)
	}
}
