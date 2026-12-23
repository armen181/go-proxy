package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// testDaemon is a real goproxyd in its own process, with one account. All it
// can reach is the provider given.
type testDaemon struct {
	cmd   *exec.Cmd
	log   syncBuffer
	ended chan error
	proxy string
}

func startDaemon(t *testing.T, configDir, dataDir string, cfg *config.Config, provider string, env ...string) *testDaemon {
	t.Helper()
	d := &testDaemon{ended: make(chan error, 1), proxy: net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.Settings.ProxyPort))}
	d.cmd = exec.Command(os.Args[0], "--config", filepath.Join(configDir, "config.json"), "--data-dir", dataDir, "--upstream", provider,
		"--commandcode-upstream", provider, "--open-design-upstream", provider, "--open-design-control-upstream", provider)
	d.cmd.Env = append(os.Environ(), "GOPROXYD_TEST=daemon", "GOPROXYD_TEST_PARENT="+strconv.Itoa(os.Getpid()), "HOME="+dataDir,
		"GOPROXY_PASSWORD=test-config-password", "GOPROXY_ADMIN_TOKEN=test-admin-token",
		"HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY=127.0.0.1", "NOTIFY_SOCKET=", "WATCHDOG_USEC=")
	d.cmd.Env = append(d.cmd.Env, env...)
	d.cmd.Stdout, d.cmd.Stderr = &d.log, &d.log
	if err := d.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { d.ended <- d.cmd.Wait() }()
	t.Cleanup(func() {
		_ = d.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-d.ended:
		case <-time.After(20 * time.Second):
			_ = d.cmd.Process.Kill()
			<-d.ended
		}
		if t.Failed() {
			t.Logf("log of goproxyd:\n%s", d.log.String())
		}
	})
	return d
}

func (d *testDaemon) waitUp(t *testing.T) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if resp, err := http.Get("http://" + d.proxy + "/healthz"); err == nil {
			_ = resp.Body.Close()
			return
		}
		select {
		case err := <-d.ended:
			d.ended <- err
			t.Fatalf("goproxyd ended: %v", err)
		default:
		}
	}
	t.Fatal("goproxyd did not start")
}

func daemonConfig(t *testing.T, dir string) *config.Config {
	t.Helper()
	cfg := config.New()
	cfg.Settings.ProxyPort, cfg.Settings.AdminPort = freePort(t), freePort(t)
	cfg.Accounts = []config.Account{{ID: "a1", Name: "a1", Key: "sk-test-a1-000000", Enabled: true, Provider: config.ProviderOpenCode}}
	if err := cfg.Save(filepath.Join(dir, "config.json"), "test-config-password"); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// A daemon that finds its port taken ends before it does anything: no call to a
// provider, no write into the folder of the one that runs.
func TestSecondDaemonDoesNothing(t *testing.T) {
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.NotFound(w, r)
	}))
	defer provider.Close()
	dir := t.TempDir()
	cfg := daemonConfig(t, dir)
	taken, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.Settings.AdminPort)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	d := startDaemon(t, dir, dir, cfg, provider.URL)
	select {
	case err := <-d.ended:
		d.ended <- err
		if err == nil {
			t.Error("a start with a taken port counts as a success")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the second daemon keeps running")
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("%d calls to the provider", n)
	}
	for _, f := range []string{"state.json", "requests.log", "usage-hours.jsonl"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Errorf("it wrote %s", f)
		}
	}
}

// With a full disk (here: a folder that takes no new files) the config cannot
// be saved at the start. It was read, so GoProxy works.
func TestStartsWhenTheConfigCannotBeSaved(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may write anywhere")
	}
	provider := httptest.NewServer(http.NotFoundHandler())
	defer provider.Close()
	dir, data := t.TempDir(), t.TempDir()
	cfg := daemonConfig(t, dir)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	d := startDaemon(t, dir, data, cfg, provider.URL)
	d.waitUp(t)
	if !strings.Contains(d.log.String(), "WARN config save") {
		t.Error("the log does not say that the config was not saved")
	}
}

// systemd's watchdog hears from a daemon that works.
func TestWatchdogReportsToSystemd(t *testing.T) {
	provider := httptest.NewServer(http.NotFoundHandler())
	defer provider.Close()
	dir := t.TempDir()
	cfg := daemonConfig(t, dir)
	sockDir, err := os.MkdirTemp("", "wd") // t.TempDir is too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(sockDir) }()
	socket := filepath.Join(sockDir, "s")
	l, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: socket, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	startDaemon(t, dir, dir, cfg, provider.URL, "NOTIFY_SOCKET="+socket, "WATCHDOG_USEC=2000000")
	_ = l.SetReadDeadline(time.Now().Add(30 * time.Second))
	buf := make([]byte, 100)
	for range 2 {
		n, err := l.Read(buf)
		if err != nil || string(buf[:n]) != "WATCHDOG=1" {
			t.Fatalf("got %q, %v", buf[:n], err)
		}
	}
}

// A daemon that hangs stops reporting, so that systemd restarts it.
func TestWatchdogIsSilentWhileUnhealthy(t *testing.T) {
	socket := filepath.Join(os.TempDir(), "goproxy-wd-"+strconv.Itoa(os.Getpid()))
	l, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: socket, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close(); _ = os.Remove(socket) }()
	var hangs atomic.Bool
	hangs.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runWatchdog(ctx, socket, 20*time.Millisecond, func(context.Context) error {
			if hangs.Load() {
				return errors.New("hangs")
			}
			return nil
		})
	}()
	defer func() { cancel(); <-done }()
	buf := make([]byte, 100)
	_ = l.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if n, err := l.Read(buf); err == nil {
		t.Fatalf("a daemon that hangs reported %q", buf[:n])
	}
	hangs.Store(false)
	_ = l.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := l.Read(buf); err != nil {
		t.Errorf("no report after it recovered: %v", err)
	}
}

func TestWatchdogEvery(t *testing.T) {
	env := func(kv ...string) func(string) string {
		return func(k string) string {
			for i := 0; i < len(kv); i += 2 {
				if kv[i] == k {
					return kv[i+1]
				}
			}
			return ""
		}
	}
	for _, c := range []struct {
		name string
		env  func(string) string
		want time.Duration
	}{
		{"no systemd", env(), 0},
		{"on", env("WATCHDOG_USEC", "180000000", "NOTIFY_SOCKET", "/run/x"), 45 * time.Second},
		{"for this process", env("WATCHDOG_USEC", "180000000", "NOTIFY_SOCKET", "/run/x", "WATCHDOG_PID", "7"), 45 * time.Second},
		{"for another process", env("WATCHDOG_USEC", "180000000", "NOTIFY_SOCKET", "/run/x", "WATCHDOG_PID", "8"), 0},
		{"no socket", env("WATCHDOG_USEC", "180000000"), 0},
	} {
		if got := watchdogEvery(c.env, 7); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// The probe fails when the page does not answer, and when a lock that every
// request needs is not free.
func TestHealthProbe(t *testing.T) {
	stuck := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer ts.Close()
	probe := func(addr string, touch func()) error {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		return healthProbe(addr, touch)(ctx)
	}
	addr := ts.Listener.Addr().String()
	if err := probe(addr, func() {}); err != nil {
		t.Errorf("healthy: %v", err)
	}
	if probe(addr, func() { <-stuck }) == nil {
		t.Error("a lock that is never free counts as healthy")
	}
	close(stuck)
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer hang.Close()
	if probe(hang.Listener.Addr().String(), func() {}) == nil {
		t.Error("a page that does not answer counts as healthy")
	}
	all, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = all.Close() }()
	if got := probeAddr(all); !strings.HasPrefix(got, "127.0.0.1:") {
		t.Errorf("address of a listener on all addresses: %s", got)
	}
}

// Paused routing and the preferred account are the owner's choice; a restart
// (also a crash at night) must not undo them.
func TestPauseAndPreferredSurviveARestart(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	cfg := config.New()
	cfg.Accounts = []config.Account{
		{ID: "a1", Name: "a1", Key: "sk-test-a1", Enabled: true, Provider: config.ProviderOpenCode},
		{ID: "a2", Name: "a2", Key: "sk-test-a2", Enabled: true, Provider: config.ProviderOpenCode},
	}
	start := func() (*accounts.Registry, *router.Router) {
		reg, rtr := accounts.NewRegistry(upstream.New("http://127.0.0.1:1"), nil), router.New()
		reg.ApplyConfig(cfg)
		rtr.RebuildFull(reg, cfg.Routing, cfg.Settings.SwitchThreshold, cfg.Groups)
		// As in main: every change of the registry is saved.
		reg.SetOnChange(func() { saveState(st, reg, rtr) })
		return reg, rtr
	}
	reg, rtr := start()
	rtr.SetPaused(true)
	if err := rtr.SetPreferred("a2"); err != nil {
		t.Fatal(err)
	}
	saveState(st, reg, rtr)

	for range 2 { // the first start writes the state again
		snap, err := st.LoadState()
		if err != nil {
			t.Fatal(err)
		}
		reg, rtr = start()
		restoreState(reg, rtr, snap)
		if now := rtr.Snapshot(); !now.Paused || now.Preferred != "a2" {
			t.Fatalf("after a restart: paused %v, preferred %q", now.Paused, now.Preferred)
		}
	}
	// An account that is gone is no reason to fail.
	cfg.Accounts = cfg.Accounts[:1]
	snap, _ := st.LoadState()
	reg, rtr = start()
	restoreState(reg, rtr, snap)
	if now := rtr.Snapshot(); !now.Paused || now.Preferred != "" {
		t.Errorf("without the account: paused %v, preferred %q", now.Paused, now.Preferred)
	}
}

func TestLogRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "goproxyd.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if got := logFilePath(f); got != path {
		t.Fatalf("path of the log = %q, want %q", got, path)
	}
	for i := range logKeep + 2 {
		_, _ = f.WriteString(strings.Repeat(strconv.Itoa(i), 100))
		if err := rotateLog(path, 100); err != nil { // not larger than the limit
			t.Fatal(err)
		}
		if fi, _ := os.Stat(path); fi.Size() != 100 {
			t.Fatalf("round %d: a log at the limit was emptied", i)
		}
		if err := rotateLog(path, 99); err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString("next") // still the same open file
		if b, _ := os.ReadFile(path); string(b) != "next" {
			t.Fatalf("round %d: the log holds %q", i, b)
		}
		if err := os.Truncate(path, 0); err != nil {
			t.Fatal(err)
		}
	}
	kept, _ := filepath.Glob(path + ".*")
	if len(kept) != logKeep {
		t.Errorf("kept %v, want %d", kept, logKeep)
	}
	for n, want := range map[int]string{1: "6", logKeep: "2"} {
		if b, _ := os.ReadFile(path + "." + strconv.Itoa(n)); string(b) != strings.Repeat(want, 100) {
			t.Errorf("file %d holds %.5s…, want %s", n, b, want)
		}
	}
	if fi, _ := os.Stat(path + ".1"); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = r.Close(), w.Close() }()
	if got := logFilePath(w); got != "" {
		t.Errorf("a pipe has the path %q", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := logFilePath(f); got != "" {
		t.Errorf("a deleted file has the path %q", got)
	}
}
