//go:build !windows

package admin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
)

// installFakeOpencode puts a fake opencode in the test host's Bin and in
// $HOME/.opencode/bin, so no real opencode ever runs. The script handles the
// few commands these tests use; "service restart" sleeps while ctl/slow exists.
// It returns the control directory.
func installFakeOpencode(t *testing.T, ssh *sshtest.Server) string {
	t.Helper()
	ctl := t.TempDir()
	script := `#!/bin/sh
CTL='` + ctl + `'
case "$*" in
  --version) echo "opencode 2.5.1"; exit 0 ;;
  "service restart"*) if [ -f "$CTL/slow" ]; then sleep 1; fi; exit 0 ;;
  upgrade*) exit 0 ;;
esac
exit 1
`
	dirs := []string{ssh.Bin, filepath.Join(ssh.Home, ".opencode", "bin")}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "opencode"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(ssh.Home, ".config", "opencode"), 0o700); err != nil {
		t.Fatal(err)
	}
	return ctl
}

// newActionsFixture is the terminal fixture (admin API, SSH test server,
// injectable clock) with a PC added and a fake opencode installed.
func newActionsFixture(t *testing.T) (*termFixture, string, string) {
	t.Helper()
	f := newTermFixture(t)
	ctl := installFakeOpencode(t, f.ssh)
	return f, f.addMachine(t), ctl
}

// startJob posts to an action route with the operator token and returns the
// job id from the 202 answer.
func (f *termFixture) startJob(t *testing.T, path string, body any) string {
	t.Helper()
	code, out := f.call(t, http.MethodPost, path, testToken, body)
	if code != http.StatusAccepted {
		t.Fatalf("POST %s = %d %v, want 202", path, code, out)
	}
	jobID, _ := out["jobId"].(string)
	if jobID == "" {
		t.Fatalf("POST %s returned no jobId: %v", path, out)
	}
	return jobID
}

// waitJob polls a job until it is done and returns it.
func (f *termFixture) waitJob(t *testing.T, machineID, jobID string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		code, out := f.call(t, http.MethodGet, "/api/machines/"+machineID+"/jobs/"+jobID, testToken, nil)
		if code != http.StatusOK {
			t.Fatalf("job = %d %v, want 200", code, out)
		}
		job, _ := out["job"].(map[string]any)
		if job["done"] == true {
			return job
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s did not finish", jobID)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestActionsDeviceTokenForbidden: a phone token gets 403 on every new route,
// and unknown action names are 404 for the operator.
func TestActionsDeviceTokenForbidden(t *testing.T) {
	f, id, _ := newActionsFixture(t)
	_, devTok := createAPIToken(t, f.ts.URL, "phone")

	cases := []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/api/machines/" + id + "/actions/update", nil},
		{http.MethodPost, "/api/machines/" + id + "/actions/connect", nil},
		{http.MethodPost, "/api/machines/" + id + "/webui", map[string]any{"lan": true}},
		{http.MethodGet, "/api/machines/" + id + "/jobs/whatever", nil},
		{http.MethodPost, "/api/machines/" + id + "/webui/password", nil},
	}
	for _, c := range cases {
		code, out := f.call(t, c.method, c.path, devTok, c.body)
		if code != http.StatusForbidden || out["error"] != "web login required" {
			t.Fatalf("%s %s with device token = %d %v, want 403 web login required", c.method, c.path, code, out)
		}
	}

	for _, path := range []string{"/api/machines/" + id + "/actions/webui", "/api/machines/" + id + "/actions/nope"} {
		if code, out := f.call(t, http.MethodPost, path, testToken, nil); code != http.StatusNotFound {
			t.Fatalf("POST %s = %d %v, want 404", path, code, out)
		}
	}
}

// TestActionBusyIs409: a second action on the same PC while one runs gets 409
// with the busy text; once the first job ends, the PC accepts actions again.
func TestActionBusyIs409(t *testing.T) {
	f, id, ctl := newActionsFixture(t)
	if err := os.WriteFile(filepath.Join(ctl, "slow"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	first := f.startJob(t, "/api/machines/"+id+"/webui", map[string]any{"lan": false})
	code, out := f.call(t, http.MethodPost, "/api/machines/"+id+"/actions/update", testToken, nil)
	if code != http.StatusConflict || out["error"] != "another action is running on this PC" {
		t.Fatalf("second action = %d %v, want 409 busy", code, out)
	}
	if job := f.waitJob(t, id, first); job["ok"] != true {
		t.Fatalf("first job = %v, want ok", job)
	}

	second := f.startJob(t, "/api/machines/"+id+"/actions/update", nil)
	if job := f.waitJob(t, id, second); job["ok"] != true {
		t.Fatalf("update after the busy PC freed = %v, want ok", job)
	}
}

// TestWebUIPasswordNeedsRecheck: the web UI password comes back only after the
// same re-check as the terminal. The operator token needs none. A wrong
// password is refused.
func TestWebUIPasswordNeedsRecheck(t *testing.T) {
	f, id, _ := newActionsFixture(t)
	sess := f.passwordLogin(t)
	pwPath := "/api/machines/" + id + "/webui/password"

	if code, out := f.call(t, http.MethodPost, pwPath, testToken, nil); code != http.StatusNotFound {
		t.Fatalf("password before any web UI job = %d %v, want 404", code, out)
	}
	job := f.waitJob(t, id, f.startJob(t, "/api/machines/"+id+"/webui",
		map[string]any{"lan": true, "port": 49400, "rotatePassword": true}))
	if job["ok"] != true {
		t.Fatalf("webui job = %v, want ok", job)
	}

	f.clock.Advance(11 * time.Minute)
	code, out := f.call(t, http.MethodPost, pwPath, sess, nil)
	if code != http.StatusUnauthorized || out["error"] != "password required" {
		t.Fatalf("stale session without password = %d %v, want 401 password required", code, out)
	}
	code, out = f.call(t, http.MethodPost, pwPath, sess, map[string]any{"password": "not-the-password"})
	if code != http.StatusUnauthorized {
		t.Fatalf("wrong password = %d %v, want 401", code, out)
	}
	code, out = f.call(t, http.MethodPost, pwPath, sess, map[string]any{"password": testAdminPassword})
	if code != http.StatusOK {
		t.Fatalf("correct password = %d %v, want 200", code, out)
	}
	pw, _ := out["password"].(string)
	if pw == "" {
		t.Fatalf("correct password returned no password: %v", out)
	}
	code, out = f.call(t, http.MethodPost, pwPath, sess, nil)
	if code != http.StatusOK || out["password"] != pw {
		t.Fatalf("after re-check without password = %d %v, want 200 with the same password", code, out)
	}
	code, out = f.call(t, http.MethodPost, pwPath, testToken, nil)
	if code != http.StatusOK || out["password"] != pw {
		t.Fatalf("operator token = %d %v, want 200 with the same password", code, out)
	}

	_, devTok := createAPIToken(t, f.ts.URL, "phone")
	if code, out := f.call(t, http.MethodPost, pwPath, devTok, nil); code != http.StatusForbidden {
		t.Fatalf("device token = %d %v, want 403", code, out)
	}
}

// TestMachinesListHasNoPassword: the PC list and the PC detail never carry the
// web UI password, under either key name or as a value.
func TestMachinesListHasNoPassword(t *testing.T) {
	f, id, _ := newActionsFixture(t)
	f.waitJob(t, id, f.startJob(t, "/api/machines/"+id+"/webui", map[string]any{"lan": true}))
	code, out := f.call(t, http.MethodPost, "/api/machines/"+id+"/webui/password", testToken, nil)
	if code != http.StatusOK {
		t.Fatalf("password = %d %v, want 200", code, out)
	}
	pw, _ := out["password"].(string)
	if pw == "" {
		t.Fatal("no web UI password was set")
	}

	for _, path := range []string{"/api/machines", "/api/machines/" + id} {
		resp := authReq(t, http.MethodGet, f.ts.URL+path, testToken, nil)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		body := string(raw)
		for _, key := range []string{"webUIPassword", "WebUIPassword"} {
			if strings.Contains(body, key) {
				t.Fatalf("GET %s has the key %q", path, key)
			}
		}
		if strings.Contains(body, pw) {
			t.Fatalf("GET %s leaks the web UI password", path)
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatalf("GET %s is not JSON: %v", path, err)
		}
	}
}

// TestMachineJobEvents: each job line and the end of the job are announced as
// machine.job on the event bus, carrying the PC and job ids but no output.
func TestMachineJobEvents(t *testing.T) {
	f, id, _ := newActionsFixture(t)
	events, cancel := f.bus.Subscribe()
	defer cancel()

	jobID := f.startJob(t, "/api/machines/"+id+"/webui", map[string]any{"lan": false})
	lines, done := 0, false
	timeout := time.After(15 * time.Second)
	for !done {
		select {
		case e := <-events:
			if e.Type != proxy.EventMachineJob || e.JobID != jobID {
				continue
			}
			if e.MachineID != id {
				t.Fatalf("machine.job machineId = %q, want %q", e.MachineID, id)
			}
			if e.Done {
				if !e.OK {
					t.Fatalf("final machine.job ok = false, want true")
				}
				done = true
			} else {
				lines++
			}
		case <-timeout:
			t.Fatal("no machine.job end event")
		}
	}
	if lines == 0 {
		t.Fatal("no machine.job line event before the end")
	}
}

// The setup button: web login only, the owner's password is checked before
// anything starts and never comes back in an answer.
func TestSetupActionRoute(t *testing.T) {
	f, id, _ := newActionsFixture(t)
	path := "/api/machines/" + id + "/actions/setup"
	_, devTok := createAPIToken(t, f.ts.URL, "phone")
	if code, _ := f.call(t, http.MethodPost, path, devTok, map[string]any{"password": "long enough 1"}); code != http.StatusForbidden {
		t.Fatalf("device token = %d, want 403", code)
	}
	for _, body := range []map[string]any{{"password": "short"}, {}} {
		code, out := f.call(t, http.MethodPost, path, testToken, body)
		if code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "password") {
			t.Errorf("%v = %d %v, want 400 about the password", body, code, out)
		}
	}
	code, out := f.call(t, http.MethodPost, path, testToken, map[string]any{"password": "long enough 1", "port": 49374})
	if code != http.StatusAccepted || out["jobId"] == nil {
		t.Fatalf("setup = %d %v, want 202 with a job", code, out)
	}
	_, job := f.call(t, http.MethodGet, "/api/machines/"+id+"/jobs/"+fmt.Sprint(out["jobId"]), testToken, nil)
	_, pc := f.call(t, http.MethodGet, "/api/machines/"+id, testToken, nil)
	for _, v := range []any{job, pc} {
		if raw, _ := json.Marshal(v); strings.Contains(string(raw), "long enough 1") {
			t.Fatalf("answer contains the password: %s", raw)
		}
	}
}
