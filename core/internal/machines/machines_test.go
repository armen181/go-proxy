//go:build !windows

package machines

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx"
	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
	"golang.org/x/crypto/ssh"
)

const testPassword = "s3cret-PW-test-7741"

type fixture struct {
	srv   *sshtest.Server
	live  *config.LiveConfig
	svc   *Service
	path  string
	saves int
}

// newFixture starts a loopback SSH server with a fake opencode 2.5.1 and a
// Service whose config is saved to a temp file.
func newFixture(t *testing.T, o sshtest.Options, resolve sshx.Resolver) *fixture {
	t.Helper()
	srv := sshtest.Start(t, o)
	writeOpencode(t, srv.Bin, "2.5.1")
	f := &fixture{srv: srv, path: filepath.Join(t.TempDir(), "config.json")}
	f.live = config.NewLiveConfig(config.New())
	f.svc = New(Options{
		Live:    f.live,
		Save:    func() error { f.saves++; return f.live.Get().Save(f.path, "") },
		Resolve: resolve,
		Now:     time.Now,
		Comment: "goproxy@test",
	})
	return f
}

func writeOpencode(t *testing.T, bin, version string) {
	t.Helper()
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo opencode " + version + "; exit 0; fi\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) addr(t *testing.T) (string, int) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(f.srv.Addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return host, port
}

func (f *fixture) add(t *testing.T) View {
	t.Helper()
	host, port := f.addr(t)
	v, err := f.svc.Add(context.Background(), "Office PC", host, port, "alice")
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	return v
}

func (f *fixture) addAndConfirm(t *testing.T) View {
	t.Helper()
	v := f.add(t)
	if err := f.svc.ConfirmHostKey(v.ID, v.PendingKey.Fingerprint); err != nil {
		t.Fatalf("ConfirmHostKey: %v", err)
	}
	v, _ = f.svc.Get(v.ID)
	return v
}

func (f *fixture) authorizedKeys(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.srv.Home, ".ssh", "authorized_keys"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestAddProbesAndNeedsConfirm(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, sshtest.Options{Password: testPassword}, nil)
	v := f.add(t)

	if v.Confirmed {
		t.Fatal("machine confirmed right after Add")
	}
	if v.PendingKey == nil {
		t.Fatal("no pending host key after Add")
	}
	if want := ssh.FingerprintSHA256(f.srv.HostKey); v.PendingKey.Fingerprint != want {
		t.Fatalf("pending fingerprint = %q, want %q", v.PendingKey.Fingerprint, want)
	}

	st := f.svc.Check(ctx, v.ID)
	if st.Online || st.Error != "host key not confirmed" {
		t.Fatalf("Check before confirm = %+v, want offline 'host key not confirmed'", st)
	}
	if n := len(f.srv.Commands()); n != 0 {
		t.Fatalf("%d commands ran on an unconfirmed PC", n)
	}
}

func TestConfirmWrongFingerprintRejected(t *testing.T) {
	f := newFixture(t, sshtest.Options{Password: testPassword}, nil)
	v := f.add(t)

	if err := f.svc.ConfirmHostKey(v.ID, "SHA256:not-the-key"); err == nil {
		t.Fatal("wrong fingerprint accepted")
	}
	if got, _ := f.svc.Get(v.ID); got.Confirmed {
		t.Fatal("wrong fingerprint pinned the host key")
	}

	if err := f.svc.ConfirmHostKey(v.ID, v.PendingKey.Fingerprint); err != nil {
		t.Fatalf("matching fingerprint rejected: %v", err)
	}
	if got, _ := f.svc.Get(v.ID); !got.Confirmed {
		t.Fatal("matching fingerprint did not pin the host key")
	}
}

func TestInstallKeyWithPasswordOnce(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, sshtest.Options{Password: testPassword}, nil)
	v := f.addAndConfirm(t)

	if err := f.svc.InstallKey(ctx, v.ID, testPassword); err != nil {
		t.Fatalf("InstallKey: %v", err)
	}
	// From now on only the installed key may log in.
	f.srv.SetPassword("")
	st := f.svc.Check(ctx, v.ID)
	if !st.Online {
		t.Fatalf("Check with key only = %+v, want online", st)
	}

	cfgJSON, err := json.Marshal(f.live.Get())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cfgJSON), testPassword) {
		t.Fatal("password found in config JSON")
	}
	for _, a := range f.svc.Activity(v.ID) {
		if strings.Contains(a.Action+a.Result+a.Detail, testPassword) {
			t.Fatalf("password found in activity %+v", a)
		}
	}
}

func TestInstallKeyTwiceNoDuplicate(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, sshtest.Options{Password: testPassword}, nil)
	v := f.addAndConfirm(t)

	for i := 0; i < 2; i++ {
		if err := f.svc.InstallKey(ctx, v.ID, testPassword); err != nil {
			t.Fatalf("InstallKey #%d: %v", i+1, err)
		}
	}
	line, err := f.svc.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(f.authorizedKeys(t), line); n != 1 {
		t.Fatalf("authorized_keys has %d copies of GoProxy's key, want 1", n)
	}
}

func TestCheckParsesStatus(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, sshtest.Options{Password: testPassword}, nil)
	v := f.addAndConfirm(t)
	if err := f.svc.InstallKey(ctx, v.ID, testPassword); err != nil {
		t.Fatalf("InstallKey: %v", err)
	}

	st := f.svc.Check(ctx, v.ID)
	if !st.Online || st.Error != "" {
		t.Fatalf("Check = %+v, want online without error", st)
	}
	if st.OS == "" || st.Arch == "" {
		t.Errorf("OS/Arch not parsed: %+v", st)
	}
	if st.OpencodeVersion != "2.5.1" {
		t.Errorf("OpencodeVersion = %q, want 2.5.1", st.OpencodeVersion)
	}
	if st.OpencodeUntested {
		t.Error("2.5.1 reported as untested")
	}
	if st.OpencodePath == "" {
		t.Error("OpencodePath empty")
	}
	if st.Checked.IsZero() {
		t.Error("Checked not set")
	}
	if got := f.svc.List(); len(got) != 1 || got[0].Status.OpencodeVersion != "2.5.1" {
		t.Errorf("List did not carry the stored status: %+v", got)
	}
}

func TestChangedHostKeyBlocksActions(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, sshtest.Options{Password: testPassword}, nil)
	v := f.addAndConfirm(t)
	if err := f.svc.InstallKey(ctx, v.ID, testPassword); err != nil {
		t.Fatalf("InstallKey: %v", err)
	}

	f.srv.RotateHostKey()
	before := len(f.srv.Commands())

	st := f.svc.Check(ctx, v.ID)
	if st.Online || st.Error != "host key changed" {
		t.Fatalf("Check after rotation = %+v, want offline 'host key changed'", st)
	}
	got, _ := f.svc.Get(v.ID)
	if got.PendingKey == nil || got.PendingKey.Fingerprint != ssh.FingerprintSHA256(f.srv.HostKey) {
		t.Fatalf("new key not offered for confirmation: %+v", got.PendingKey)
	}

	if err := f.svc.InstallKey(ctx, v.ID, testPassword); err == nil {
		t.Error("InstallKey succeeded against a changed host key")
	}
	if err := f.svc.Remove(ctx, v.ID, true); err == nil {
		t.Error("Remove with key removal succeeded against a changed host key")
	}
	if _, ok := f.svc.Get(v.ID); !ok {
		t.Error("machine forgotten although key removal failed")
	}
	if n := len(f.srv.Commands()); n != before {
		t.Errorf("%d commands ran against a changed host key", n-before)
	}
}

func TestRemoveWithKeyRemoval(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, sshtest.Options{Password: testPassword}, nil)
	v := f.addAndConfirm(t)
	if err := f.svc.InstallKey(ctx, v.ID, testPassword); err != nil {
		t.Fatalf("InstallKey: %v", err)
	}
	line, err := f.svc.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.authorizedKeys(t), line) {
		t.Fatal("key not installed before removal")
	}

	if err := f.svc.Remove(ctx, v.ID, true); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if strings.Contains(f.authorizedKeys(t), line) {
		t.Fatal("GoProxy's key still in authorized_keys")
	}
	if _, ok := f.svc.Get(v.ID); ok {
		t.Fatal("machine still listed after Remove")
	}
	if n := len(f.live.Get().Machines); n != 0 {
		t.Fatalf("%d machines left in config", n)
	}
}

func TestPublicKeyPersistedOnce(t *testing.T) {
	f := newFixture(t, sshtest.Options{}, nil)

	first, err := f.svc.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.svc.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("PublicKey changed between calls: %q vs %q", first, second)
	}
	if f.saves != 1 {
		t.Fatalf("Save called %d times, want 1", f.saves)
	}
	if id := f.live.Get().SSHIdentity; id == nil || id.PublicKey != first {
		t.Fatalf("identity not persisted: %+v", id)
	}
}

func TestAddRefusesPublicAddress(t *testing.T) {
	public := func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("8.8.8.8")}, nil
	}
	f := newFixture(t, sshtest.Options{Password: testPassword}, public)

	_, err := f.svc.Add(context.Background(), "Cloud box", "pc.example.com", 22, "alice")
	if !errors.Is(err, sshx.ErrAddressNotAllowed) {
		t.Fatalf("Add = %v, want ErrAddressNotAllowed", err)
	}
	if _, err := f.svc.Add(context.Background(), "Cloud box", "8.8.8.8", 22, "alice"); !errors.Is(err, sshx.ErrAddressNotAllowed) {
		t.Fatalf("Add literal public IP = %v, want ErrAddressNotAllowed", err)
	}
	if n := len(f.svc.List()); n != 0 {
		t.Fatalf("%d machines stored after refusal", n)
	}
	if f.saves != 0 {
		t.Fatalf("config saved after refusal (%d saves)", f.saves)
	}
}

// A Windows PC is refused with a clear text before anything is stored. One that
// is in the list already says the same instead of "check failed".
func TestWindowsPCIsNotSupported(t *testing.T) {
	const greeting, want = "SSH-2.0-OpenSSH_for_Windows_9.5", "this PC runs Windows; GoProxy can only manage Linux and macOS PCs"
	f := newFixture(t, sshtest.Options{Password: testPassword, Version: greeting}, nil)
	host, port, _ := net.SplitHostPort(f.srv.Addr)
	n, _ := strconv.Atoi(port)
	if _, err := f.svc.Add(context.Background(), "Office", host, n, "alice"); err == nil || err.Error() != want {
		t.Errorf("Add = %v", err)
	}
	if n := len(f.svc.List()); n != 0 {
		t.Errorf("%d PCs stored", n)
	}
	key := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(f.srv.HostKey)))
	if _, err := f.svc.live.Update(func(c *config.Config) error {
		c.Machines = []config.Machine{{ID: "w1", Name: "Office", Host: host, Port: n, User: "alice", HostKey: key}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if st := f.svc.Check(context.Background(), "w1"); st.Online || st.Error != want {
		t.Errorf("Check = %+v", st)
	}
	if err := f.svc.InstallKey(context.Background(), "w1", testPassword); err == nil || err.Error() != want {
		t.Errorf("InstallKey = %v", err)
	}
	if c := f.srv.Commands(); len(c) != 0 {
		t.Errorf("commands ran on the PC: %q", c)
	}
}

func TestMachinesSurviveConfigReload(t *testing.T) {
	f := newFixture(t, sshtest.Options{Password: testPassword}, nil)
	v := f.addAndConfirm(t)
	if err := f.svc.Rename(v.ID, "Kitchen"); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(f.path, "")
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	svc := New(Options{Live: config.NewLiveConfig(cfg), Save: func() error { return nil }, Comment: "goproxy@test"})
	got := svc.List()
	if len(got) != 1 {
		t.Fatalf("%d machines after reload, want 1", len(got))
	}
	if got[0].Name != "Kitchen" || got[0].HostKey != v.HostKey || !got[0].Confirmed {
		t.Fatalf("machine changed across reload: %+v", got[0])
	}
}

// A PC with opencode both on the system PATH (an older package) and in the
// user's ~/.opencode/bin (the official installer, which the owner's shell runs
// first) must report the user install: that is the opencode the owner uses.
func TestCheckPrefersUserOpencodeInstall(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, sshtest.Options{Password: testPassword}, nil)
	writeOpencode(t, f.srv.Bin, "2.5.0")
	userBin := filepath.Join(f.srv.Home, ".opencode", "bin")
	if err := os.MkdirAll(userBin, 0o755); err != nil {
		t.Fatal(err)
	}
	writeOpencode(t, userBin, "2.5.1")
	v := f.addAndConfirm(t)
	if err := f.svc.InstallKey(ctx, v.ID, testPassword); err != nil {
		t.Fatalf("InstallKey: %v", err)
	}
	st := f.svc.Check(ctx, v.ID)
	if st.OpencodeVersion != "2.5.1" || st.OpencodePath != filepath.Join(userBin, "opencode") {
		t.Fatalf("got %q at %q, want the user install 2.5.1 at %s", st.OpencodeVersion, st.OpencodePath, filepath.Join(userBin, "opencode"))
	}
}

// TestCheckAutoStoresStatusWithoutActivity: the periodic check updates the
// stored status but writes no "Checked" entry; Check still does.
func TestCheckAutoStoresStatusWithoutActivity(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, sshtest.Options{Password: testPassword}, nil)
	v := f.addAndConfirm(t)
	if err := f.svc.InstallKey(ctx, v.ID, testPassword); err != nil {
		t.Fatalf("InstallKey: %v", err)
	}
	countChecked := func() int {
		n := 0
		for _, a := range f.svc.Activity(v.ID) {
			if a.Action == "Checked" {
				n++
			}
		}
		return n
	}

	st := f.svc.CheckAuto(ctx, v.ID)
	if !st.Online {
		t.Fatalf("CheckAuto = %+v, want online", st)
	}
	if got, _ := f.svc.Get(v.ID); !got.Status.Online || got.Status.Checked.IsZero() {
		t.Fatalf("CheckAuto did not store the status: %+v", got.Status)
	}
	if n := countChecked(); n != 0 {
		t.Fatalf("CheckAuto logged %d Checked entries, want 0", n)
	}

	f.svc.Check(ctx, v.ID)
	if n := countChecked(); n != 1 {
		t.Fatalf("Check logged %d Checked entries, want 1", n)
	}
}

// A check that was given up because the page was closed says nothing about the
// PC. One that ran out of time does.
func TestCancelledCheckKeepsTheStatus(t *testing.T) {
	f := newFixture(t, sshtest.Options{Password: testPassword}, nil)
	v := f.addAndConfirm(t)
	if err := f.svc.InstallKey(context.Background(), v.ID, testPassword); err != nil {
		t.Fatal(err)
	}
	if st := f.svc.CheckAuto(context.Background(), v.ID); !st.Online {
		t.Fatalf("status = %+v", st)
	}
	online := func() bool { got, _ := f.svc.Get(v.ID); return got.Status.Online }
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if st := f.svc.CheckAuto(gone, v.ID); !st.Online || !online() {
		t.Errorf("cancelled check: %+v, stored online %v", st, online())
	}
	late, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if st := f.svc.CheckAuto(late, v.ID); st.Online || online() {
		t.Errorf("check without an answer in time: %+v, stored online %v", st, online())
	}
}
