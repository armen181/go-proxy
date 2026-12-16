//go:build !windows

package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// A PC's own wait is in its detail and saved by its own route; the general
// wait it falls back to is read here from the live config.
func TestHeaderTimeoutGeneralAndPCAPI(t *testing.T) {
	f, id, _ := newActionsFixture(t)
	f.live.Update(func(c *config.Config) error {
		c.Settings.Opencode.HeaderTimeoutSec = 300
		return nil
	})

	detail := func() map[string]any {
		t.Helper()
		code, out := f.call(t, http.MethodGet, "/api/machines/"+id, testToken, nil)
		if code != http.StatusOK {
			t.Fatalf("GET PC = %d %v", code, out)
		}
		return out["machine"].(map[string]any)
	}
	if m := detail(); m["headerTimeoutSec"] != float64(0) || m["headerTimeoutEffectiveSec"] != float64(300) {
		t.Fatalf("PC without own value: %v", m)
	}

	path := "/api/machines/" + id + "/header-timeout"
	_, phone := createAPIToken(t, f.ts.URL, "phone")
	if code, _ := f.call(t, http.MethodPut, path, phone, map[string]any{"headerTimeoutSec": 900}); code != http.StatusForbidden {
		t.Fatalf("phone PUT = %d, want 403", code)
	}
	for _, bad := range []map[string]any{{"headerTimeoutSec": 59}, {"headerTimeoutSec": 3601}, {}} {
		if code, out := f.call(t, http.MethodPut, path, testToken, bad); code != http.StatusBadRequest {
			t.Errorf("PUT %v = %d %v, want 400", bad, code, out)
		}
	}
	code, out := f.call(t, http.MethodPut, path, testToken, map[string]any{"headerTimeoutSec": 900})
	if code != http.StatusAccepted {
		t.Fatalf("PUT 900 = %d %v, want 202", code, out)
	}
	// This PC is not connected, so the job says when the value applies.
	job := f.waitJob(t, id, out["jobId"].(string))
	if lines, _ := job["lines"].([]any); job["ok"] != true || len(lines) == 0 || !strings.Contains(lines[len(lines)-1].(string), "next start of opencode") {
		t.Fatalf("job = %v", job)
	}
	if m := detail(); m["headerTimeoutSec"] != float64(900) || m["headerTimeoutEffectiveSec"] != float64(900) {
		t.Fatalf("PC with own value: %v", m)
	}

	// null resets the PC to the general value.
	if code, _ := f.call(t, http.MethodPut, path, testToken, map[string]any{"headerTimeoutSec": nil}); code != http.StatusAccepted {
		t.Fatalf("PUT null = %d, want 202", code)
	}
	if m := detail(); m["headerTimeoutSec"] != float64(0) || m["headerTimeoutEffectiveSec"] != float64(300) {
		t.Fatalf("after null: %v", m)
	}
}

// PUT /api/settings keeps the general wait when the patch leaves it out, and
// resets it with null or 0.
func TestSettingsPatchKeepsHeaderTimeout(t *testing.T) {
	cur := config.New().Settings
	cur.Opencode.HeaderTimeoutSec = 900
	cur.Opencode.Models = []string{"a"}
	cur.Opencode.ModelsSet = true

	for name, tc := range map[string]struct {
		patch string
		want  int
	}{
		"absent":      {`{"opencode":{"publicURL":"http://192.168.1.10:4880"}}`, 900},
		"set":         {`{"opencode":{"headerTimeoutSec":1500}}`, 1500},
		"zero resets": {`{"opencode":{"headerTimeoutSec":0}}`, 0},
		"null resets": {`{"opencode":{"headerTimeoutSec":null}}`, 0},
		"object null": {`{"opencode":null}`, 0},
		"no opencode": {`{"pollIntervalSec":30}`, 900},
	} {
		t.Run(name, func(t *testing.T) {
			next, _, err := applySettingsPatch(cur, parsePatch(t, tc.patch))
			if err != nil {
				t.Fatal(err)
			}
			if next.Opencode.HeaderTimeoutSec != tc.want {
				t.Fatalf("headerTimeoutSec = %d, want %d", next.Opencode.HeaderTimeoutSec, tc.want)
			}
		})
	}
	next, _, err := applySettingsPatch(cur, parsePatch(t, `{"opencode":{"publicURL":"http://192.168.1.10:4880"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if next.Opencode.PublicURL != "http://192.168.1.10:4880" {
		t.Fatalf("publicURL not applied: %q", next.Opencode.PublicURL)
	}
}

// GET /api/state shows the stored general wait and the one that applies.
func TestAdminStateShowsHeaderTimeout(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	get := func() map[string]any {
		t.Helper()
		resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
		defer resp.Body.Close()
		var st map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
			t.Fatal(err)
		}
		return st["settings"].(map[string]any)["opencode"].(map[string]any)
	}
	if o := get(); o["headerTimeoutSec"] != float64(0) || o["headerTimeoutEffectiveSec"] != float64(600) {
		t.Fatalf("default = %v, want 0 and effective 600", o)
	}
	if resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"opencode": map[string]any{"headerTimeoutSec": 59}}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT general 59 = %d, want 400", resp.StatusCode)
	}
	if resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{"opencode": map[string]any{"headerTimeoutSec": 1800}}); resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT general 1800 = %d", resp.StatusCode)
	}
	if o := get(); o["headerTimeoutSec"] != float64(1800) || o["headerTimeoutEffectiveSec"] != float64(1800) {
		t.Fatalf("after 1800 = %v", o)
	}
}
