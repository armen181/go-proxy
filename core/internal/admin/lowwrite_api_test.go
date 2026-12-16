package admin

import (
	"encoding/json"

	"github.com/goproxy/goproxy-core/internal/config"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSettingsLowWritePartialPatchKeepsMemory(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"lowWrite": map[string]any{"memoryMB": 64}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("set memoryMB: %d", resp.StatusCode)
	}
	resp = authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"lowWrite": map[string]any{"enabled": true}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable: %d", resp.StatusCode)
	}
	resp = authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	defer resp.Body.Close()
	var state struct {
		Settings struct {
			LowWrite struct {
				Enabled  bool `json:"enabled"`
				MemoryMB int  `json:"memoryMB"`
			} `json:"lowWrite"`
		} `json:"settings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		t.Fatal(err)
	}
	if !state.Settings.LowWrite.Enabled || state.Settings.LowWrite.MemoryMB != 64 {
		t.Fatalf("state lowWrite = %+v, want enabled with 64 MB", state.Settings.LowWrite)
	}
}

func TestSettingsLowWriteMemoryOutOfRangeIs400(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"lowWrite": map[string]any{"enabled": true, "memoryMB": 500}})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "memoryMB") {
		t.Fatalf("memoryMB 500 = %d %s, want 400 naming memoryMB", resp.StatusCode, body)
	}
}

func TestSettingsChangeCallsHook(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	var got []bool
	srv.opts.OnSettingsChanged = func(s config.Settings) { got = append(got, s.LowWriteOn()) }
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"lowWrite": map[string]any{"enabled": true}})
	resp.Body.Close()
	if len(got) != 1 || !got[0] {
		t.Fatalf("hook calls = %v, want one call with low-write on", got)
	}
}

func TestDaemonLogEndpoint(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodGet, ts.URL+"/api/logs?n=500", testToken, nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"lines"`) {
		t.Fatalf("operator GET /api/logs = %d %s", resp.StatusCode, body)
	}
	for _, n := range []string{"0", "5001", "abc"} {
		resp = authReq(t, http.MethodGet, ts.URL+"/api/logs?n="+n, testToken, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("n=%s = %d, want 400", n, resp.StatusCode)
		}
	}
	_, devTok := createAPIToken(t, ts.URL, "phone")
	resp = authReq(t, http.MethodGet, ts.URL+"/api/logs", devTok, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("device token = %d, want 403", resp.StatusCode)
	}
	resp = authReq(t, http.MethodPost, ts.URL+"/api/logs", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/logs = %d, want 405", resp.StatusCode)
	}
}
