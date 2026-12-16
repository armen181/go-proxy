//go:build !windows

package machines

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const setupPassword = "my web pass 1"

// webUI stands in for opencode's web UI on the PC: it wants the user
// "opencode" and the password that is in service.json.
func (af *actFixture) webUI(t *testing.T) int {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var doc struct{ Password string }
		raw, _ := os.ReadFile(filepath.Join(af.configDir(), "service.json"))
		_ = json.Unmarshal(raw, &doc)
		if u, p, ok := r.BasicAuth(); !ok || u != "opencode" || p != doc.Password || p == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("<html>opencode</html>"))
	}))
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	n, _ := strconv.Atoi(port)
	return n
}

func (af *actFixture) checkNoPassword(t *testing.T, job Job) {
	t.Helper()
	for _, s := range append(append([]string{job.Error}, job.Lines...), af.srv.Commands()...) {
		if strings.Contains(s, setupPassword) {
			t.Errorf("password shown in %q", s)
		}
	}
	for _, a := range af.svc.Activity(af.machineID) {
		if strings.Contains(a.Detail+a.Result, setupPassword) {
			t.Errorf("password in activity %+v", a)
		}
	}
}

// One button takes an old opencode all the way to a working web UI.
func TestSetupUpdatesConnectsAndOpensWebUI(t *testing.T) {
	af := newActFixture(t)
	af.fakeCurl(t, false)
	af.setVersion(t, "1.18.32")
	af.arm(t)
	port := af.webUI(t)
	job := af.run(t, ActionSetup, ActionParams{LAN: true, Port: port, Password: setupPassword})
	if !job.OK {
		t.Fatalf("job: %s\n%s", job.Error, strings.Join(job.Lines, "\n"))
	}
	if !strings.Contains(af.curlCalls(t), "v2/install") || !strings.Contains(af.calls(t), "auth login") || !strings.Contains(af.calls(t), "service restart") {
		t.Errorf("curl %q, opencode %q: want install, sign-in and web UI", af.curlCalls(t), af.calls(t))
	}
	if pw, _ := af.svc.WebUIPassword(af.machineID); pw != setupPassword {
		t.Errorf("stored password = %q", pw)
	}
	log := strings.Join(job.Lines, "\n")
	if !strings.Contains(log, "http://127.0.0.1:"+strconv.Itoa(port)) || !strings.Contains(log, `"opencode"`) {
		t.Errorf("log does not say where and as whom to sign in:\n%s", log)
	}
	af.checkNoPassword(t, job)
}

// Pressing it again on a finished PC repeats nothing but the web UI.
func TestSetupSkipsWhatIsDone(t *testing.T) {
	af := newActFixture(t)
	af.fakeCurl(t, false)
	af.arm(t)
	port := af.webUI(t)
	if job := af.run(t, ActionSetup, ActionParams{LAN: true, Port: port, Password: setupPassword}); !job.OK {
		t.Fatalf("first run: %s", job.Error)
	}
	before := strings.Count(af.calls(t), "auth login")
	job := af.run(t, ActionSetup, ActionParams{LAN: true, Port: port}) // keeps the password
	if !job.OK {
		t.Fatalf("second run: %s", job.Error)
	}
	if n := strings.Count(af.calls(t), "auth login"); n != before || af.curlCalls(t) != "" {
		t.Errorf("second run signed in or installed again (sign-ins %d -> %d, curl %q)", before, n, af.curlCalls(t))
	}
	if pw, _ := af.svc.WebUIPassword(af.machineID); pw != setupPassword {
		t.Errorf("second run changed the password to %q", pw)
	}
}

// Set up but blocked (a firewall on the PC) is not "ready".
func TestSetupSaysWhenWebUIIsNotReachable(t *testing.T) {
	af := newActFixture(t)
	af.arm(t)
	af.svc.webUIWait = 300 * time.Millisecond
	port, closeLn := listenLocal(t)
	closeLn()
	job := af.run(t, ActionSetup, ActionParams{LAN: true, Port: port, Password: setupPassword})
	if job.OK || !strings.Contains(job.Error, "firewall") || !strings.Contains(job.Error, strconv.Itoa(port)) {
		t.Fatalf("job = ok %v, error %q; want a firewall hint with the port", job.OK, job.Error)
	}
	af.checkNoPassword(t, job)
}

func TestSetupStopsOnFullDisk(t *testing.T) {
	af := newActFixture(t)
	af.fakeCurl(t, false)
	af.setVersion(t, "1.18.32")
	df := "#!/bin/sh\necho h\necho '/dev/x 1 1 91136 100% /'\n"
	if err := os.WriteFile(filepath.Join(af.srv.Bin, "df"), []byte(df), 0o755); err != nil {
		t.Fatal(err)
	}
	job := af.run(t, ActionSetup, ActionParams{LAN: true, Password: setupPassword})
	if job.OK || !strings.Contains(job.Error, "89 MB free") {
		t.Fatalf("job = %+v", job)
	}
	if _, err := os.Stat(filepath.Join(af.configDir(), "service.json")); err == nil || strings.Contains(af.calls(t), "auth login") {
		t.Error("setup went on after the install could not run")
	}
}

func TestWebUIPasswordRules(t *testing.T) {
	af := newActFixture(t)
	for _, a := range []Action{ActionSetup, ActionWebUI} {
		for _, pw := range []string{"abc1", "short12", "tab\tinside", "with\nnewline", "пароль-пароль", strings.Repeat("x", 129)} {
			_, err := af.svc.Start(af.machineID, a, ActionParams{LAN: true, Password: pw})
			if err == nil {
				t.Errorf("%s accepted %q", a, pw)
			} else if strings.Contains(err.Error(), pw) {
				t.Errorf("error repeats the password: %v", err)
			}
		}
	}
	if _, err := af.svc.Start(af.machineID, ActionSetup, ActionParams{LAN: true}); err == nil {
		t.Error("setup without any password was accepted")
	}
}

func TestSetupFirstStep(t *testing.T) {
	for _, c := range []struct {
		version   string
		installed bool
		want      Action
	}{{"", false, ActionInstall}, {"1.18.32", true, ActionUpdate}, {"2.5.1", true, ""}, {"", true, ""}} {
		if got := setupFirstStep(c.version, c.installed); got != c.want {
			t.Errorf("setupFirstStep(%q, %v) = %q, want %q", c.version, c.installed, got, c.want)
		}
	}
}
