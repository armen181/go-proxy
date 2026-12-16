package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestSettingsMachineCheckSec: PUT /api/settings takes machineCheckSec as 0
// (never), 15..3600, or null (default); other values are refused and the
// stored value is unchanged.
func TestSettingsMachineCheckSec(t *testing.T) {
	srv, _, _, _, _, live := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	put := func(body map[string]any) int {
		t.Helper()
		resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, body)
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if code := put(map[string]any{"machineCheckSec": 0}); code != http.StatusOK {
		t.Fatalf("PUT 0 = %d, want 200", code)
	}
	if got := live.Get().Settings.MachineCheckInterval(); got != 0 {
		t.Fatalf("stored 0 read back as %d", got)
	}
	if code := put(map[string]any{"machineCheckSec": 300}); code != http.StatusOK {
		t.Fatalf("PUT 300 = %d, want 200", code)
	}
	if got := live.Get().Settings.MachineCheckInterval(); got != 300 {
		t.Fatalf("stored 300 read back as %d", got)
	}
	for _, bad := range []int{5, 14, 3601} {
		if code := put(map[string]any{"machineCheckSec": bad}); code != http.StatusBadRequest {
			t.Fatalf("PUT %d = %d, want 400", bad, code)
		}
	}
	if got := live.Get().Settings.MachineCheckInterval(); got != 300 {
		t.Fatalf("refused value changed the setting to %d", got)
	}
	if code := put(map[string]any{"machineCheckSec": nil}); code != http.StatusOK {
		t.Fatalf("PUT null = %d, want 200", code)
	}
	if got := live.Get().Settings.MachineCheckInterval(); got != 60 {
		t.Fatalf("null read back as %d, want default 60", got)
	}
}
