package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

// TestDisableCaptureBodiesPurgesLog verifies that turning captureBodies from
// true to false through the settings PUT deletes the stored bodies, while a
// PUT that keeps capture on leaves them alone.
func TestDisableCaptureBodiesPurgesLog(t *testing.T) {
	srv, _, _, st, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"captureBodies": true})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable capture status = %d: %s", resp.StatusCode, bodyOf(t, resp))
	}
	if err := st.AppendBody(store.BodyRecord{ID: "kept-body", Time: time.Now(), Method: "POST", Path: "/v1/chat/completions", RequestJSON: []byte(`{"model":"m"}`)}); err != nil {
		t.Fatalf("append body: %v", err)
	}

	// A settings PUT that leaves capture on must not purge.
	resp = authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"captureBodies": true, "redactEnabled": false})
	bodyOf(t, resp)
	if _, ok := st.GetBody("kept-body"); !ok {
		t.Fatalf("body purged although captureBodies stayed on")
	}

	resp = authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"captureBodies": false})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disable capture status = %d: %s", resp.StatusCode, bodyOf(t, resp))
	}
	if _, ok := st.GetBody("kept-body"); ok {
		t.Fatalf("disabling captureBodies must purge the bodies log")
	}
}

// TestBodiesRetentionSettingKeptWhenAbsent verifies bodiesRetentionHours is
// validated and that a settings PUT which omits it keeps the stored value
// (the web UI sends a whitelist of keys, so an omitted field must not reset
// the retention to its default).
func TestBodiesRetentionSettingKeptWhenAbsent(t *testing.T) {
	srv, _, _, _, _, live := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"bodiesRetentionHours": 72})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("set retention status = %d: %s", resp.StatusCode, bodyOf(t, resp))
	}
	if got := live.Get().Settings.BodiesRetentionHours; got != 72 {
		t.Fatalf("bodiesRetentionHours = %d, want 72", got)
	}

	resp = authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"redactEnabled": true})
	bodyOf(t, resp)
	if got := live.Get().Settings.BodiesRetentionHours; got != 72 {
		t.Fatalf("absent bodiesRetentionHours reset to %d, want 72 kept", got)
	}

	resp = authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"bodiesRetentionHours": 9999})
	bodyOf(t, resp)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bodiesRetentionHours 9999 status = %d, want 400", resp.StatusCode)
	}
}
