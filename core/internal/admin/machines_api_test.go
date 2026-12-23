//go:build !windows

package admin

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
)

const testMachinePassword = "s3cret-PW-admin-5521"

// machinesFixture is the admin API with a machines service over a loopback
// SSH server.
type machinesFixture struct {
	ts   *httptest.Server
	ssh  *sshtest.Server
	live *config.LiveConfig
	bus  *proxy.EventBus
}

func newMachinesFixture(t *testing.T, o sshtest.Options) *machinesFixture {
	t.Helper()
	cfg := config.New()
	live := config.NewLiveConfig(cfg)
	bus := proxy.NewEventBus()
	ms := machines.New(machines.Options{Live: live, Comment: "goproxy@test"})
	srv := New(Options{Token: testToken, Live: live, Bus: bus, Machines: ms, Version: "test"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &machinesFixture{ts: ts, ssh: sshtest.Start(t, o), live: live, bus: bus}
}

// target returns the SSH server's host and port as the admin API takes them.
func (f *machinesFixture) target(t *testing.T) (string, int) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(f.ssh.Addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return host, port
}

// call sends one request as the operator and decodes the JSON answer.
func (f *machinesFixture) call(t *testing.T, method, path, token string, body any) (int, map[string]any) {
	t.Helper()
	resp := authReq(t, method, f.ts.URL+path, token, body)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%s %s: body is not JSON: %s", method, path, raw)
		}
	}
	return resp.StatusCode, out
}

// TestMachinesAPIAddConfirmInstallCheck runs the whole flow against the test
// SSH server: add, pin the host key, install the key with the password, check,
// rename, and see that every action announced machine.updated.
func TestMachinesAPIAddConfirmInstallCheck(t *testing.T) {
	f := newMachinesFixture(t, sshtest.Options{Password: testMachinePassword})
	events, cancel := f.bus.Subscribe()
	defer cancel()
	host, port := f.target(t)

	code, out := f.call(t, http.MethodPost, "/api/machines", testToken,
		map[string]any{"name": "Office", "host": host, "port": port, "user": "pcuser"})
	if code != http.StatusCreated {
		t.Fatalf("add = %d %v, want 201", code, out)
	}
	m, _ := out["machine"].(map[string]any)
	id, _ := m["id"].(string)
	fp, _ := m["fingerprint"].(string)
	if id == "" || fp == "" {
		t.Fatalf("add response lacks id or fingerprint: %v", out)
	}
	if m["confirmed"] != false {
		t.Fatalf("new PC must not be confirmed yet: %v", m)
	}

	code, out = f.call(t, http.MethodPost, "/api/machines/"+id+"/hostkey", testToken, map[string]any{"fingerprint": fp})
	if code != http.StatusOK {
		t.Fatalf("confirm = %d %v, want 200", code, out)
	}

	code, out = f.call(t, http.MethodPost, "/api/machines/"+id+"/install-key", testToken, map[string]any{"password": testMachinePassword})
	if code != http.StatusOK {
		t.Fatalf("install-key = %d %v, want 200", code, out)
	}

	code, out = f.call(t, http.MethodPost, "/api/machines/"+id+"/check", testToken, nil)
	if code != http.StatusOK {
		t.Fatalf("check = %d %v, want 200", code, out)
	}
	st, _ := out["status"].(map[string]any)
	if st["online"] != true {
		t.Fatalf("check status = %v, want online", st)
	}

	code, out = f.call(t, http.MethodPatch, "/api/machines/"+id, testToken, map[string]any{"name": "Office 2"})
	if code != http.StatusOK {
		t.Fatalf("rename = %d %v, want 200", code, out)
	}

	code, out = f.call(t, http.MethodGet, "/api/machines/"+id, testToken, nil)
	if code != http.StatusOK {
		t.Fatalf("get = %d %v, want 200", code, out)
	}
	if acts, _ := out["activity"].([]any); len(acts) == 0 {
		t.Fatalf("get returned no activity: %v", out)
	}
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), testMachinePassword) {
		t.Fatal("machine detail leaks the install password")
	}

	seen := 0
	for {
		select {
		case e := <-events:
			if e.Type == proxy.EventMachineUpdated && e.MachineID == id {
				seen++
			}
			continue
		default:
		}
		break
	}
	// add (no id yet), confirm, install, check, rename: at least the four
	// actions on this PC after add must have been announced.
	if seen < 4 {
		t.Fatalf("machine.updated events for %s = %d, want at least 4", id, seen)
	}
}

// TestMachinesAPIDeviceTokenReadOnly: a phone token can read the list, one PC
// and the key command, but every write gets 403.
func TestMachinesAPIDeviceTokenReadOnly(t *testing.T) {
	f := newMachinesFixture(t, sshtest.Options{Password: testMachinePassword})
	host, port := f.target(t)
	code, out := f.call(t, http.MethodPost, "/api/machines", testToken,
		map[string]any{"name": "Office", "host": host, "port": port, "user": "pcuser"})
	if code != http.StatusCreated {
		t.Fatalf("add = %d %v", code, out)
	}
	id := out["machine"].(map[string]any)["id"].(string)
	_, devTok := createAPIToken(t, f.ts.URL, "phone")

	for _, path := range []string{"/api/machines", "/api/machines/" + id, "/api/machines/ssh-key", "/api/machines/" + id + "/dsh"} {
		if code, out := f.call(t, http.MethodGet, path, devTok, nil); code != http.StatusOK {
			t.Fatalf("GET %s with device token = %d %v, want 200", path, code, out)
		}
	}
	writes := []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/api/machines", map[string]any{"name": "x", "host": "127.0.0.1", "port": 22, "user": "u"}},
		{http.MethodPost, "/api/machines/" + id + "/hostkey", map[string]any{"fingerprint": "SHA256:x"}},
		{http.MethodPost, "/api/machines/" + id + "/install-key", map[string]any{"password": "p"}},
		{http.MethodPost, "/api/machines/" + id + "/check", nil},
		{http.MethodPatch, "/api/machines/" + id, map[string]any{"name": "y"}},
		{http.MethodDelete, "/api/machines/" + id + "?removeKey=1", nil},
		// DeepSeek Harness: the login link carries dsh's token, and the
		// actions change the PC.
		{http.MethodPost, "/api/machines/" + id + "/dsh/login", nil},
		{http.MethodPost, "/api/machines/" + id + "/actions/dsh-setup", nil},
		{http.MethodPost, "/api/machines/" + id + "/actions/dsh-disconnect", nil},
	}
	for _, w := range writes {
		code, out := f.call(t, w.method, w.path, devTok, w.body)
		if code != http.StatusForbidden || out["error"] != "web login required" {
			t.Fatalf("%s %s with device token = %d %v, want 403 web login required", w.method, w.path, code, out)
		}
	}
	if n := len(f.live.Get().Machines); n != 1 {
		t.Fatalf("machines = %d after device-token writes, want 1", n)
	}
	// With the web login: a PC never set up has no dsh and says why there is
	// no link.
	code, out = f.call(t, http.MethodGet, "/api/machines/"+id+"/dsh", testToken, nil)
	if code != http.StatusOK || out["installed"] != false || out["port"] != float64(3080) {
		t.Fatalf("GET dsh = %d %v", code, out)
	}
	if _, has := out["url"]; has {
		t.Fatal("the status must not carry the login link")
	}
	if code, out := f.call(t, http.MethodPost, "/api/machines/"+id+"/dsh/login", testToken, nil); code != http.StatusConflict || out["error"] == "" {
		t.Fatalf("login link without dsh = %d %v, want 409 with the reason", code, out)
	}
	if code, _ := f.call(t, http.MethodGet, "/api/machines/nope/dsh", testToken, nil); code != http.StatusNotFound {
		t.Fatalf("GET dsh of an unknown PC = %d, want 404", code)
	}
}

// TestMachinesAPIRefusesPublicHost: a public address is refused before any
// connection, with the fixed address text.
func TestMachinesAPIRefusesPublicHost(t *testing.T) {
	f := newMachinesFixture(t, sshtest.Options{})
	code, out := f.call(t, http.MethodPost, "/api/machines", testToken,
		map[string]any{"name": "Public", "host": "8.8.8.8", "port": 22, "user": "u"})
	if code != http.StatusBadRequest {
		t.Fatalf("add public host = %d %v, want 400", code, out)
	}
	msg, _ := out["error"].(string)
	if !strings.HasPrefix(msg, "address not allowed") {
		t.Fatalf("error = %q, want address not allowed", msg)
	}
	if n := len(f.live.Get().Machines); n != 0 {
		t.Fatalf("machines = %d, want 0", n)
	}
}

// TestInstallKeyErrorHasNoPassword: a wrong password fails with a fixed text
// that never contains the password, and a malformed body does not echo it.
func TestInstallKeyErrorHasNoPassword(t *testing.T) {
	f := newMachinesFixture(t, sshtest.Options{Password: testMachinePassword})
	host, port := f.target(t)
	code, out := f.call(t, http.MethodPost, "/api/machines", testToken,
		map[string]any{"name": "Office", "host": host, "port": port, "user": "pcuser"})
	if code != http.StatusCreated {
		t.Fatalf("add = %d %v", code, out)
	}
	m := out["machine"].(map[string]any)
	id, fp := m["id"].(string), m["fingerprint"].(string)
	if code, out := f.call(t, http.MethodPost, "/api/machines/"+id+"/hostkey", testToken, map[string]any{"fingerprint": fp}); code != http.StatusOK {
		t.Fatalf("confirm = %d %v", code, out)
	}

	const wrong = "wrong-PW-leak-canary-8812"
	resp := authReq(t, http.MethodPost, f.ts.URL+"/api/machines/"+id+"/install-key", testToken, map[string]any{"password": wrong})
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatal("install with a wrong password succeeded")
	}
	if strings.Contains(string(raw), wrong) {
		t.Fatalf("install error leaks the password: %s", raw)
	}

	// Malformed JSON: the decoder error must not echo any of the body.
	req, _ := http.NewRequest(http.MethodPost, f.ts.URL+"/api/machines/"+id+"/install-key", strings.NewReader(`{"password": "`+wrong+`" `))
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed body = %d, want 400", resp2.StatusCode)
	}
	if strings.Contains(string(raw2), wrong) {
		t.Fatalf("decode error echoes the password: %s", raw2)
	}
}

// TestMachineCheckAutoFlag: a periodic check ({"auto": true}) stores the
// status but adds no "Checked" entry to the activity list; Check now does.
func TestMachineCheckAutoFlag(t *testing.T) {
	f := newMachinesFixture(t, sshtest.Options{Password: testMachinePassword})
	host, port := f.target(t)
	code, out := f.call(t, http.MethodPost, "/api/machines", testToken,
		map[string]any{"name": "Office", "host": host, "port": port, "user": "pcuser"})
	if code != http.StatusCreated {
		t.Fatalf("add = %d %v, want 201", code, out)
	}
	m, _ := out["machine"].(map[string]any)
	id, _ := m["id"].(string)
	fp, _ := m["fingerprint"].(string)
	if code, out = f.call(t, http.MethodPost, "/api/machines/"+id+"/hostkey", testToken, map[string]any{"fingerprint": fp}); code != http.StatusOK {
		t.Fatalf("confirm = %d %v", code, out)
	}
	if code, out = f.call(t, http.MethodPost, "/api/machines/"+id+"/install-key", testToken, map[string]any{"password": testMachinePassword}); code != http.StatusOK {
		t.Fatalf("install-key = %d %v", code, out)
	}

	checked := func() int {
		_, got := f.call(t, http.MethodGet, "/api/machines/"+id, testToken, nil)
		n := 0
		acts, _ := got["activity"].([]any)
		for _, a := range acts {
			if am, _ := a.(map[string]any); am["action"] == "Checked" {
				n++
			}
		}
		return n
	}

	if code, out = f.call(t, http.MethodPost, "/api/machines/"+id+"/check", testToken, map[string]any{"auto": true}); code != http.StatusOK {
		t.Fatalf("auto check = %d %v, want 200", code, out)
	}
	if st, _ := out["status"].(map[string]any); st["online"] != true {
		t.Fatalf("auto check status = %v, want online", st)
	}
	if n := checked(); n != 0 {
		t.Fatalf("auto check added %d Checked entries, want 0", n)
	}

	if code, out = f.call(t, http.MethodPost, "/api/machines/"+id+"/check", testToken, nil); code != http.StatusOK {
		t.Fatalf("manual check = %d %v, want 200", code, out)
	}
	if n := checked(); n != 1 {
		t.Fatalf("manual check added %d Checked entries, want 1", n)
	}

	// An automatic check that finds nothing new announces nothing: the event
	// makes an open PC page draw itself again and drops what is being typed.
	events, cancel := f.bus.Subscribe()
	defer cancel()
	announced := func() bool {
		for {
			select {
			case e := <-events:
				if e.Type == proxy.EventMachineUpdated && e.MachineID == id {
					return true
				}
			default:
				return false
			}
		}
	}
	auto := map[string]any{"auto": true}
	f.call(t, http.MethodPost, "/api/machines/"+id+"/check", testToken, auto)
	if announced() {
		t.Error("an automatic check without a change announced the PC")
	}
	f.ssh.RotateHostKey() // the PC no longer passes its host key check
	f.call(t, http.MethodPost, "/api/machines/"+id+"/check", testToken, auto)
	if !announced() {
		t.Error("an automatic check that found a new problem announced nothing")
	}

	if code, _ = f.call(t, http.MethodPost, "/api/machines/"+id+"/check", testToken, map[string]any{"auto": "yes"}); code != http.StatusBadRequest {
		t.Fatalf("non-boolean auto = %d, want 400", code)
	}
}
