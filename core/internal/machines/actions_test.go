//go:build !windows

package machines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/console"
	"github.com/goproxy/goproxy-core/internal/sshx"
	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
	"github.com/goproxy/goproxy-core/internal/users"
)

const testAuthList = `[{"id":"opencode","name":"OpenCode","connections":[{"type":"credential","id":"cred_abc","label":"GoProxy","method":"oauth"},{"type":"credential","id":"cred_other","label":"Work","method":"oauth"}]}]`

// writeFakeOpencode writes a shell script standing in for opencode 2.5.1. Its control
// files live in ctl: code (the user code it prints), approved (created by the
// approval hook), fail (exit before printing a code), slow (restart sleeps),
// and calls (a log of arguments). "models" prints the file served (what GoProxy
// offers) once a restart has loaded it; stale keeps the old list, late counts
// the empty answers right after a restart, active is the working sessions.
func writeFakeOpencode(t *testing.T, bin, ctl, authList string) {
	t.Helper()
	script := `#!/bin/sh
CTL='` + ctl + `'
echo "$*" >> "$CTL/calls"
if [ "$1" = --version ]; then echo "opencode 2.5.1"; exit 0; fi
case "$*" in
  "auth login"*)
    if [ -f "$CTL/fail" ]; then echo "sign-in aborted"; exit 1; fi
    echo "Enter code: $(cat "$CTL/code")"
    i=0
    while [ ! -f "$CTL/approved" ] && [ "$i" -lt 100 ]; do sleep 0.1; i=$((i+1)); done
    if [ ! -f "$CTL/approved" ]; then echo "approval timed out"; exit 1; fi
    echo "Connected to OpenCode"
    echo "Done"
    exit 0 ;;
  "auth list"*) printf '%s\n' '` + authList + `'; exit 0 ;;
  "auth logout"*) exit 0 ;;
  "service restart"*)
    if [ -f "$CTL/slow" ]; then sleep 2; fi
    if [ ! -f "$CTL/stale" ]; then : > "$CTL/loaded"; fi
    exit 0 ;;
  models*)
    if [ -s "$CTL/late" ]; then
      n=$(cat "$CTL/late"); if [ "$n" -gt 0 ]; then echo $((n-1)) > "$CTL/late"; exit 0; fi
    fi
    echo "acct-a/acct-a-deep"
    if [ -f "$CTL/loaded" ]; then cat "$CTL/served"; else echo "goproxy/old-model"; fi
    exit 0 ;;
  "api GET /api/model/default"*)
    if [ -f "$CTL/default" ]; then cat "$CTL/default"; exit 0; fi
    id=$(cat "$HOME"/.config/opencode/opencode.json* 2>/dev/null | sed -n 's/.*"model": *"goproxy\/\([^"]*\)".*/\1/p' | head -n 1)
    printf '{"location":{"directory":"/"},"data":{"id":"%s","providerID":"goproxy"}}\n' "$id"
    exit 0 ;;
  "api GET /api/session/active"*)
    if [ -f "$CTL/active" ]; then cat "$CTL/active"; else echo '{"data":{}}'; fi
    exit 0 ;;
  "api GET /api/config"*)
    if [ -f "$CTL/loaded" ]; then printf '[{"type":"document","info":{"policies":[],"providers":{"goproxy":{"name":"GoProxy","settings":{"headerTimeout":%s}}}}},{"type":"directory","path":"/home/x/.config/opencode"}]\n' "$(cat "$CTL/served_timeout" 2>/dev/null || echo 600000)"; else echo '[]'; fi
    exit 0 ;;
  upgrade*) [ ! -f "$CTL/upgrade-fails" ]; exit $? ;;
esac
exit 1
`
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

type actFixture struct {
	*fixture
	ctl       string
	machineID string
	users     *users.Registry
	devices   *console.DeviceStore
	seeded    [][]string
	server    string
}

func newActFixture(t *testing.T) *actFixture {
	t.Helper()
	ctx := context.Background()
	f := newFixture(t, sshtest.Options{Password: testPassword}, nil)
	v := f.addAndConfirm(t)
	if err := f.svc.InstallKey(ctx, v.ID, testPassword); err != nil {
		t.Fatalf("InstallKey: %v", err)
	}
	af := &actFixture{
		fixture:   f,
		ctl:       t.TempDir(),
		machineID: v.ID,
		users:     users.NewRegistry(),
		server:    "http://192.168.1.10:4880/console",
	}
	af.devices = console.NewDeviceStore(func(uid, label string) (string, string, error) {
		if err := os.WriteFile(filepath.Join(af.ctl, "approved"), nil, 0o600); err != nil {
			return "", "", err
		}
		return af.users.AddConsoleToken(uid, label)
	}, time.Now)
	f.svc.liveWait = 2 * time.Second
	f.svc.SetOpencodeDeps(OpencodeDeps{
		Users:     af.users,
		Devices:   af.devices,
		Server:    func(net.IP) string { return af.server },
		Workspace: func() string { return "GoProxy" },
		SeedModels: func(ids []string) {
			af.seeded = append(af.seeded, ids)
		},
		Offered: func(_ context.Context, uid string) []string {
			ids, _ := f.svc.ModelsForUser(uid)
			var b strings.Builder
			for _, id := range ids {
				b.WriteString("goproxy/" + id + "\n")
			}
			af.writeCtl(t, "served", b.String())
			return ids
		},
	})
	writeFakeOpencode(t, f.srv.Bin, af.ctl, testAuthList)
	if err := os.MkdirAll(filepath.Join(f.srv.Home, ".config", "opencode"), 0o700); err != nil {
		t.Fatal(err)
	}
	return af
}

func (af *actFixture) configDir() string {
	return filepath.Join(af.srv.Home, ".config", "opencode")
}

// arm starts a sign-in on the GoProxy side and writes its user code where
// the fake opencode prints it from.
func (af *actFixture) arm(t *testing.T) string {
	t.Helper()
	_, uc, err := af.devices.Start("127.0.0.1", "test")
	if err != nil {
		t.Fatalf("Devices.Start: %v", err)
	}
	af.writeCtl(t, "code", uc)
	af.resetApproval(t)
	return uc
}

func (af *actFixture) writeCtl(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(af.ctl, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (af *actFixture) resetApproval(t *testing.T) {
	t.Helper()
	_ = os.Remove(filepath.Join(af.ctl, "approved"))
}

func (af *actFixture) calls(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(af.ctl, "calls"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func (af *actFixture) pendingHas(code string) bool {
	for _, p := range af.devices.List() {
		if strings.EqualFold(p.UserCode, code) {
			return true
		}
	}
	return false
}

func (af *actFixture) run(t *testing.T, a Action, p ActionParams) Job {
	t.Helper()
	jobID, err := af.svc.Start(af.machineID, a, p)
	if err != nil {
		t.Fatalf("Start(%s): %v", a, err)
	}
	return waitJob(t, af.svc, af.machineID, jobID)
}

func waitJob(t *testing.T, svc *Service, id, jobID string) Job {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if j, ok := svc.Job(id, jobID); ok && j.Done {
			return j
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("job did not finish")
	return Job{}
}

func (af *actFixture) writeServiceJSON(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(af.configDir(), "service.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (af *actFixture) setConsoleUser(t *testing.T, uid string) {
	t.Helper()
	if err := af.svc.updateMachine(af.machineID, func(m *config.Machine) { m.ConsoleUserID = uid }); err != nil {
		t.Fatal(err)
	}
}

func listenLocal(t *testing.T) (int, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln.Addr().(*net.TCPAddr).Port, func() { _ = ln.Close() }
}

func TestConnectApprovesOnlyItsOwnCode(t *testing.T) {
	af := newActFixture(t)
	_, other, err := af.devices.Start("10.0.0.9", "other")
	if err != nil {
		t.Fatal(err)
	}
	own := af.arm(t)

	job := af.run(t, ActionConnect, ActionParams{})
	if !job.OK {
		t.Fatalf("connect failed: %s (lines %v)", job.Error, job.Lines)
	}
	if !af.pendingHas(other) {
		t.Error("another pending sign-in was approved or dropped")
	}
	if af.pendingHas(own) {
		t.Error("the printed code is still pending after connect")
	}
}

func TestConnectSeedsModelsAndRemovesBlock(t *testing.T) {
	af := newActFixture(t)
	original := []byte(`{
  "$schema": "https://opencode.ai/config.json",
  "model": "openai/gpt-x",
  "provider": {
    "openai": {"models": {"gpt-x": {}}},
    "goproxy": {"npm": "@ai-sdk/openai-compatible", "models": {"qwen": {}, "deepseek-v4": {}, "kimi-k2": {}}},
    "other": {"models": {"o1": {}}}
  }
}
`)
	cfg := filepath.Join(af.configDir(), "config.json")
	if err := os.WriteFile(cfg, original, 0o600); err != nil {
		t.Fatal(err)
	}
	af.arm(t)

	job := af.run(t, ActionConnect, ActionParams{})
	if !job.OK {
		t.Fatalf("connect failed: %s (lines %v)", job.Error, job.Lines)
	}

	got, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Model    string                     `json:"model"`
		Provider map[string]json.RawMessage `json:"provider"`
	}
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatalf("edited config is not JSON: %v\n%s", err, got)
	}
	if _, ok := doc.Provider["goproxy"]; ok {
		t.Error("goproxy block still present")
	}
	if _, ok := doc.Provider["openai"]; !ok {
		t.Error("openai provider was dropped")
	}
	if _, ok := doc.Provider["other"]; !ok {
		t.Error("other provider was dropped")
	}
	if doc.Model != "openai/gpt-x" {
		t.Errorf("model = %q, want it kept", doc.Model)
	}

	backups, _ := filepath.Glob(filepath.Join(af.configDir(), "config.json.bak-goproxy-*"))
	if len(backups) != 1 {
		t.Fatalf("backups = %v, want exactly one", backups)
	}
	bak, err := os.ReadFile(backups[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(bak) != string(original) {
		t.Error("backup is not the original file")
	}

	if len(af.seeded) != 1 {
		t.Fatalf("SeedModels called %d times, want 1", len(af.seeded))
	}
	want := []string{"deepseek-v4", "kimi-k2", "qwen"}
	if fmt.Sprint(af.seeded[0]) != fmt.Sprint(want) {
		t.Errorf("seeded = %v, want %v", af.seeded[0], want)
	}

	if machineUserID(t, af) == "" {
		t.Error("machine not linked to a console user")
	}
	if !af.isConnected(t) {
		t.Error("status does not show the PC as connected")
	}
}

func (af *actFixture) isConnected(t *testing.T) bool {
	t.Helper()
	m, ok := af.svc.Get(af.machineID)
	if !ok {
		t.Fatal("machine missing")
	}
	return m.ConsoleUserID != "" && af.users.ConsoleTokenCount(m.ConsoleUserID) > 0 && m.Status.Connected
}

func TestConnectJSONCNotEdited(t *testing.T) {
	af := newActFixture(t)
	original := []byte(`{
  // my own notes
  "provider": {
    "goproxy": {"models": {"qwen": {}}} /* block */
  }
}
`)
	jsonc := filepath.Join(af.configDir(), "opencode.jsonc")
	if err := os.WriteFile(jsonc, original, 0o600); err != nil {
		t.Fatal(err)
	}
	af.arm(t)

	job := af.run(t, ActionConnect, ActionParams{})
	if !job.OK {
		t.Fatalf("connect failed: %s (lines %v)", job.Error, job.Lines)
	}
	got, err := os.ReadFile(jsonc)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(original) {
		t.Error("the .jsonc file was edited")
	}
	if backups, _ := filepath.Glob(filepath.Join(af.configDir(), "opencode.jsonc.bak-*")); len(backups) != 0 {
		t.Errorf("backup made for a .jsonc file: %v", backups)
	}
	found := false
	for _, l := range job.Lines {
		if strings.Contains(l, "by hand") && strings.Contains(l, "opencode.jsonc") {
			found = true
		}
	}
	if !found {
		t.Errorf("no by-hand instruction in job lines: %v", job.Lines)
	}
}

func TestConnectTimeoutLeavesNothing(t *testing.T) {
	af := newActFixture(t)
	code := af.arm(t)
	af.writeCtl(t, "fail", "")

	job := af.run(t, ActionConnect, ActionParams{})
	if job.OK {
		t.Fatal("connect succeeded although the sign-in never printed a code")
	}
	if !af.pendingHas(code) {
		t.Error("the code was approved or dropped by a failed sign-in")
	}
	if n := af.users.ConsoleTokenCount(machineUserID(t, af)); n != 0 {
		t.Errorf("failed sign-in left %d console tokens", n)
	}

	// A retry with the same pending code works.
	if err := os.Remove(filepath.Join(af.ctl, "fail")); err != nil {
		t.Fatal(err)
	}
	job = af.run(t, ActionConnect, ActionParams{})
	if !job.OK {
		t.Fatalf("retry failed: %s (lines %v)", job.Error, job.Lines)
	}
	if af.pendingHas(code) {
		t.Error("retry did not approve the printed code")
	}
}

func machineUserID(t *testing.T, af *actFixture) string {
	t.Helper()
	m, _ := af.svc.Get(af.machineID)
	return m.ConsoleUserID
}

func TestConnectReusesUser(t *testing.T) {
	af := newActFixture(t)
	af.arm(t)
	if job := af.run(t, ActionConnect, ActionParams{}); !job.OK {
		t.Fatalf("first connect: %s", job.Error)
	}
	first := machineUserID(t, af)

	af.arm(t)
	if job := af.run(t, ActionConnect, ActionParams{}); !job.OK {
		t.Fatalf("second connect: %s", job.Error)
	}
	if second := machineUserID(t, af); second != first {
		t.Errorf("second connect changed the user from %s to %s", first, second)
	}
	if n := len(af.users.List()); n != 1 {
		t.Errorf("users = %d, want 1", n)
	}
}

func TestConnectRejectsBadServerURL(t *testing.T) {
	af := newActFixture(t)
	af.server = "http://192.168.1.10:4880/console';rm -rf ~;'"
	job := af.run(t, ActionConnect, ActionParams{})
	if job.OK || job.Error != invalidServerText {
		t.Fatalf("job = %+v, want the invalid-address error", job)
	}
	if strings.Contains(af.calls(t), "auth login") {
		t.Error("sign-in ran with an invalid address")
	}
}

func TestDisconnectLogsOutAndRevokes(t *testing.T) {
	af := newActFixture(t)
	uid, _, err := af.users.Create("opencode on Office PC", true, 0, 0, 0, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, _, err := af.users.AddConsoleToken(uid.ID, "GoProxy"); err != nil {
			t.Fatal(err)
		}
	}
	af.setConsoleUser(t, uid.ID)

	job := af.run(t, ActionDisconnect, ActionParams{})
	if !job.OK {
		t.Fatalf("disconnect failed: %s (lines %v)", job.Error, job.Lines)
	}
	calls := af.calls(t)
	if !strings.Contains(calls, "auth logout opencode cred_abc") {
		t.Errorf("calls = %q, want logout of cred_abc", calls)
	}
	if strings.Contains(calls, "cred_other") {
		t.Error("a sign-in with another label was logged out")
	}
	if n := af.users.ConsoleTokenCount(uid.ID); n != 0 {
		t.Errorf("console tokens left = %d, want 0", n)
	}
}

func TestWebUIPasswordNeverInCommands(t *testing.T) {
	af := newActFixture(t)
	port, closeLn := listenLocal(t)
	defer closeLn()

	job := af.run(t, ActionWebUI, ActionParams{LAN: true, Port: port, RotatePassword: true})
	if !job.OK {
		t.Fatalf("webui failed: %s (lines %v)", job.Error, job.Lines)
	}
	pw, ok := af.svc.WebUIPassword(af.machineID)
	if !ok || len(pw) != webUIPasswordLen {
		t.Fatalf("WebUIPassword = %q, %v; want a %d-character password", pw, ok, webUIPasswordLen)
	}
	for _, cmd := range af.srv.Commands() {
		if strings.Contains(cmd, pw) {
			t.Errorf("password in remote command: %q", cmd)
		}
	}
	for _, l := range job.Lines {
		if strings.Contains(l, pw) {
			t.Errorf("password in job line %q", l)
		}
	}
	// The script text travels on stdin, which sshtest does not record. The
	// password is only ever base64 inside it.
	script, err := sshx.WriteFileScript("opencode/service.json", []byte(`{"password":"`+pw+`"}`), "600")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(script, pw) {
		t.Error("plain password in the write script")
	}

	info, err := os.Stat(filepath.Join(af.configDir(), "service.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("service.json mode = %v, want 600", info.Mode().Perm())
	}
	data, err := os.ReadFile(filepath.Join(af.configDir(), "service.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["password"] != pw || doc["hostname"] != "0.0.0.0" {
		t.Errorf("service.json = %v", doc)
	}
}

func TestWebUIKeepsOtherServiceKeys(t *testing.T) {
	af := newActFixture(t)
	af.writeServiceJSON(t, `{"hostname":"127.0.0.1","port":5000,"password":"old-pw-1234","logLevel":"debug"}`)

	job := af.run(t, ActionWebUI, ActionParams{LAN: true})
	if !job.OK {
		t.Fatalf("webui failed: %s (lines %v)", job.Error, job.Lines)
	}
	data, err := os.ReadFile(filepath.Join(af.configDir(), "service.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"hostname": "0.0.0.0", "port": float64(5000), "password": "old-pw-1234", "logLevel": "debug"}
	for k, v := range want {
		if doc[k] != v {
			t.Errorf("service.json[%s] = %v, want %v", k, doc[k], v)
		}
	}
	if pw, _ := af.svc.WebUIPassword(af.machineID); pw != "old-pw-1234" {
		t.Errorf("stored password = %q, want the kept one", pw)
	}
}

func TestOneActionPerPC(t *testing.T) {
	af := newActFixture(t)
	af.writeCtl(t, "slow", "")
	jobID, err := af.svc.Start(af.machineID, ActionWebUI, ActionParams{})
	if err != nil {
		t.Fatalf("first Start: %v", err)
	}
	if _, err := af.svc.Start(af.machineID, ActionDisconnect, ActionParams{}); !errors.Is(err, ErrBusy) {
		t.Fatalf("second Start err = %v, want ErrBusy", err)
	}
	if job := waitJob(t, af.svc, af.machineID, jobID); !job.OK {
		t.Fatalf("first job failed: %s", job.Error)
	}
	if _, err := af.svc.Start(af.machineID, ActionWebUI, ActionParams{}); err != nil {
		t.Errorf("Start after the first job finished: %v", err)
	}
}

func TestStatusReadsServiceJSONWithoutPassword(t *testing.T) {
	ctx := context.Background()
	af := newActFixture(t)
	port, closeLn := listenLocal(t)
	defer closeLn()

	af.writeServiceJSON(t, fmt.Sprintf(`{"hostname":"0.0.0.0","port":%d,"password":"pw-status-1234"}`, port))
	st := af.svc.Check(ctx, af.machineID)
	if st.WebUIHost != "0.0.0.0" || st.WebUIPort != port || !st.WebUIOn {
		t.Errorf("status = %+v, want web UI on at %d", st, port)
	}
	if strings.Contains(fmt.Sprintf("%+v", st), "pw-status-1234") {
		t.Error("status carries the web UI password")
	}

	af.writeServiceJSON(t, `{"hostname":"127.0.0.1"}`)
	st = af.svc.Check(ctx, af.machineID)
	if st.WebUIHost != "127.0.0.1" || st.WebUIPort != defaultWebUIPort || st.WebUIOn {
		t.Errorf("status = %+v, want local-only web UI on the default port", st)
	}
}

func TestViewJSONHasNoWebUIPassword(t *testing.T) {
	af := newActFixture(t)
	if err := af.svc.updateMachine(af.machineID, func(m *config.Machine) { m.WebUIPassword = "view-secret-9988" }); err != nil {
		t.Fatal(err)
	}
	v, ok := af.svc.Get(af.machineID)
	if !ok {
		t.Fatal("machine missing")
	}
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "view-secret-9988") || strings.Contains(string(data), "webUIPassword") {
		t.Errorf("View JSON carries the web UI password: %s", data)
	}
	if _, ok := af.svc.WebUIPassword(af.machineID); !ok {
		t.Error("the stored password is gone")
	}
}

func TestJobLinesDropSecretsAndKeepLast100(t *testing.T) {
	s := New(Options{Live: config.NewLiveConfig(config.New())})
	job := &Job{ID: "j"}
	s.addLine(job, "Enter code: ABCD-EFGH")
	s.addLine(job, "password=hunter2")
	s.addLine(job, "Authorization: Bearer abc")
	s.addLine(job, "api token printed")
	s.addLine(job, "my SECRET value")
	if len(job.Lines) != 1 || job.Lines[0] != "Enter code: ABCD-EFGH" {
		t.Fatalf("lines = %v, want only the code line", job.Lines)
	}
	for i := range 150 {
		s.addLine(job, "line "+strconv.Itoa(i))
	}
	if len(job.Lines) != jobLineKeep || job.Lines[len(job.Lines)-1] != "line 149" {
		t.Errorf("kept %d lines, last %q", len(job.Lines), job.Lines[len(job.Lines)-1])
	}
}

func TestSignInServerPattern(t *testing.T) {
	ok := []string{
		"http://192.168.1.10:4880/console",
		"https://goproxy.local/console",
		"http://[fe80::1]:4880/console",
	}
	bad := []string{
		"http://192.168.1.10:4880/console/",
		"http://x/console'; rm -rf ~; '",
		"http://x y/console",
		"ftp://x/console",
		"http://x/v1",
	}
	for _, u := range ok {
		if !serverRe.MatchString(u) {
			t.Errorf("%q rejected", u)
		}
	}
	for _, u := range bad {
		if serverRe.MatchString(u) {
			t.Errorf("%q accepted", u)
		}
	}
}

func TestStatusScriptNeverReadsPasswordOut(t *testing.T) {
	if strings.Contains(StatusScript, "password") {
		t.Error("status script mentions the password")
	}
	st := ParseStatus([]byte("webui_hostname=0.0.0.0\nwebui_port=5000\n"))
	if st.WebUIHost != "0.0.0.0" || st.WebUIPort != 5000 {
		t.Errorf("ParseStatus = %+v", st)
	}
	if st := ParseStatus([]byte("os=Linux\n")); st.WebUIPort != defaultWebUIPort {
		t.Errorf("default port = %d", st.WebUIPort)
	}
}

func TestCredentialIDsForWorkspace(t *testing.T) {
	ids, err := credentialIDs([]byte("noise\n"+testAuthList+"\n"), "GoProxy")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(ids) != "[cred_abc]" {
		t.Errorf("ids = %v", ids)
	}
	if _, err := credentialIDs([]byte("no json"), "GoProxy"); err == nil {
		t.Error("no error for output without JSON")
	}
}
