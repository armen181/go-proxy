package vpn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// The VPN image is pinned to a supported Alpine and the entrypoint stops the
// container when OpenVPN exits instead of leaving tinyproxy up without a tunnel.
func TestVPNImagePinnedAndEntrypointSupervises(t *testing.T) {
	df, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(df), "FROM alpine:3.24") || strings.Contains(string(df), "alpine:3.19") {
		t.Fatalf("Dockerfile must pin Alpine 3.24:\n%s", df)
	}
	ep, err := os.ReadFile("entrypoint.sh")
	if err != nil {
		t.Fatal(err)
	}
	s := string(ep)
	if strings.Contains(s, "exec tinyproxy") {
		t.Fatalf("entrypoint must not replace itself with tinyproxy (openvpn would die unnoticed)")
	}
	for _, want := range []string{"openvpn exited; stopping tinyproxy", "tinyproxy exited; stopping openvpn", "TINY_PID"} {
		if !strings.Contains(s, want) {
			t.Fatalf("entrypoint misses %q", want)
		}
	}
}

// fakeDocker stands in for docker: containers start alive, each start
// publishes a new host port, and tun0 exists while tunnel says so.
type fakeDocker struct {
	mu      sync.Mutex
	running map[string]bool
	port    map[string]int
	starts  int
	failRun bool
	// tunnel reports whether the VPN of a container is up (nil = always).
	tunnel func(name string) bool
	// block, when set, is called for every command before it runs.
	block func(args []string)
}

func (f *fakeDocker) exec(_ context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	block := f.block
	f.mu.Unlock()
	if block != nil {
		block(args)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key, name := strings.Join(args, " "), args[len(args)-1]
	switch args[0] {
	case "run":
		f.starts++
		if f.failRun {
			return []byte("boom"), errors.New("exit status 1")
		}
		if strings.Contains(key, "--restart") {
			return nil, errors.New("a docker restart policy changes the port behind GoProxy's back")
		}
		for i, a := range args {
			if a == "--name" {
				name = args[i+1]
			}
		}
		f.running[name] = true
		f.port[name] = 40000 + f.starts
		return []byte("cid"), nil
	case "rm":
		for _, n := range args[1:] {
			delete(f.running, n)
		}
	case "port":
		return []byte(fmt.Sprintf("127.0.0.1:%d\n", f.port[args[1]])), nil
	case "exec":
		if f.tunnel != nil && !f.tunnel(args[1]) {
			return []byte("Device \"tun0\" does not exist."), errors.New("exit status 1")
		}
	case "inspect":
		if strings.Contains(key, countryLabel) {
			return []byte("\n"), nil
		}
		if up, ok := f.running[name]; !ok {
			return []byte("Error: No such object"), errors.New("exit status 1")
		} else if !up {
			return []byte("false/1\n"), nil
		}
		if strings.Contains(key, "ExitCode") {
			return []byte("true/0\n"), nil
		}
		return []byte("true\n"), nil
	}
	return nil, nil
}

func (f *fakeDocker) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeDocker) startCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts
}

func (f *fakeDocker) runningNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for name, up := range f.running {
		if up {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// newFakeDocker returns a manager on a fakeDocker, with short waits.
func newFakeDocker(t *testing.T) (*DockerManager, *fakeDocker) {
	t.Helper()
	poll, wait, auth, gap := vpnPollInterval, vpnStartWait, vpnAuthRetryPause, vpnStartGap
	vpnPollInterval, vpnStartWait, vpnAuthRetryPause, vpnStartGap = time.Millisecond, 20*time.Millisecond, time.Millisecond, time.Millisecond
	t.Cleanup(func() { vpnPollInterval, vpnStartWait, vpnAuthRetryPause, vpnStartGap = poll, wait, auth, gap })
	f := &fakeDocker{running: map[string]bool{}, port: map[string]int{}}
	m := NewDockerManager(t.TempDir(), log.New(io.Discard, "", 0))
	m.SetExecFn(f.exec)
	return m, f
}

func vpnRefs(ids ...string) []VPNAccountRef {
	var out []VPNAccountRef
	for _, id := range ids {
		out = append(out, VPNAccountRef{ID: id, Provider: config.ProviderOpenCode, Enabled: true, State: "ok",
			VPN: &config.AccountVPNConfig{Enabled: true, OVPN: "client\nremote 1.2.3.4 1194\n"}})
	}
	return out
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// The reconciler notices a dead container without the status page being
// viewed and replaces it. Requests then use the port of the new container.
func TestDockerReconcileReplacesDeadContainer(t *testing.T) {
	m, f := newFakeDocker(t)
	if err := m.SyncAccounts(vpnRefs("a")); err != nil {
		t.Fatal(err)
	}
	if u, ok := m.ProxyURLForAccount("a"); !ok || u.Port() != "40001" {
		t.Fatalf("proxy %v, %v; want port 40001", u, ok)
	}
	f.set(func() { f.running["goproxy-vpn-a"] = false })
	m.ReconcileOnce(context.Background())
	if u, ok := m.ProxyURLForAccount("a"); !ok || u.Port() != "40002" {
		t.Fatalf("after the restart: proxy %v, %v; want port 40002", u, ok)
	}
	if len(m.restart) != 0 {
		t.Fatalf("a tunnel that is up must end the backoff: %v", m.restart)
	}
	m.ReconcileOnce(context.Background())
	if n := f.startCount(); n != 2 {
		t.Fatalf("%d starts, want 2: a healthy container was replaced", n)
	}
}

// A container found running, for example after a crash of GoProxy, may have
// been restarted by hand: its port is read again.
func TestDockerSyncReadsPortOfRunningContainer(t *testing.T) {
	m, f := newFakeDocker(t)
	if err := m.SyncAccounts(vpnRefs("a")); err != nil {
		t.Fatal(err)
	}
	f.set(func() { f.port["goproxy-vpn-a"] = 40777 })
	if err := m.SyncAccounts(vpnRefs("a")); err != nil {
		t.Fatal(err)
	}
	if u, ok := m.ProxyURLForAccount("a"); !ok || u.Port() != "40777" {
		t.Fatalf("proxy %v, %v; want port 40777", u, ok)
	}
}

// Failed starts and containers whose tunnel never comes up both count as
// failures: every attempt doubles the wait, and only a tunnel ends it.
func TestDockerReconcileBackoffGrowsUntilTunnelIsUp(t *testing.T) {
	for _, tc := range []struct {
		name   string
		broken func(f *fakeDocker)
	}{
		{"start fails", func(f *fakeDocker) { f.failRun = true }},
		{"no tunnel", func(f *fakeDocker) { f.tunnel = func(string) bool { return false } }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f := newFakeDocker(t)
			f.set(func() { tc.broken(f) })
			_ = m.SyncAccounts(vpnRefs("a"))
			if _, ok := m.ProxyURLForAccount("a"); ok {
				t.Fatal("an account without a tunnel got a proxy")
			}
			die := func() { f.set(func() { f.running["goproxy-vpn-a"] = false }) }
			for attempt := 1; attempt <= 3; attempt++ {
				die()
				before, start := f.startCount(), time.Now()
				m.ReconcileOnce(context.Background())
				if n := f.startCount(); n != before+1 {
					t.Fatalf("attempt %d: %d starts, want 1", attempt, n-before)
				}
				want := vpnRestartBackoff << (attempt - 1)
				if got := m.restart["a"].next.Sub(start); got < want || got > want+5*time.Second {
					t.Fatalf("attempt %d: next try in %v, want %v", attempt, got, want)
				}
				die()
				m.ReconcileOnce(context.Background())
				if n := f.startCount(); n != before+1 {
					t.Fatalf("attempt %d: started again during the backoff", attempt)
				}
				m.restart["a"].next = time.Time{}
			}
			f.set(func() { f.failRun, f.tunnel = false, nil })
			m.ReconcileOnce(context.Background())
			if st := m.GetStatus()["a"]; !st.Connected || len(m.restart) != 0 {
				t.Fatalf("tunnel is up: status %+v, backoff %v", st, m.restart)
			}
		})
	}
}

// The reconciler leaves the backoff of other accounts alone.
func TestDockerReconcileStartsOnlyWhatIsDue(t *testing.T) {
	m, f := newFakeDocker(t)
	if err := m.SyncAccounts(vpnRefs("a", "b")); err != nil {
		t.Fatal(err)
	}
	m.restart["a"] = &restartState{failures: 5, next: time.Now().Add(time.Hour)}
	f.set(func() { f.running["goproxy-vpn-a"], f.running["goproxy-vpn-b"] = false, false })
	m.ReconcileOnce(context.Background())
	if got := f.runningNames(); len(got) != 1 || got[0] != "goproxy-vpn-b" {
		t.Fatalf("running %v, want only b: a waits for its next try", got)
	}
}

// A tunnel that needs longer than the start wait is "connecting", without an
// error, and becomes usable once tun0 is there.
func TestDockerSlowTunnelConnectsLater(t *testing.T) {
	m, f := newFakeDocker(t)
	f.set(func() { f.tunnel = func(string) bool { return false } })
	if err := m.SyncAccounts(vpnRefs("a")); err != nil {
		t.Fatal(err)
	}
	if st := m.GetStatus()["a"]; !st.Enabled || st.Connected || st.Error != "" {
		t.Fatalf("status %+v, want connecting", st)
	}
	m.ReconcileOnce(context.Background())
	f.set(func() { f.tunnel = nil })
	m.ReconcileOnce(context.Background())
	if u, ok := m.ProxyURLForAccount("a"); !ok || u.Port() != "40001" || f.startCount() != 1 {
		t.Fatalf("proxy %v, %v after %d starts; want the first container", u, ok, f.startCount())
	}
}

// A status check that saw the old container dead must not mark the new one.
func TestDockerStatusCheckIgnoresReplacedContainer(t *testing.T) {
	m, f := newFakeDocker(t)
	if err := m.SyncAccounts(vpnRefs("a")); err != nil {
		t.Fatal(err)
	}
	f.set(func() { f.running["goproxy-vpn-a"] = false })
	entered, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool // a sync.Once would also hold up the second caller
	m.SetExecFn(func(ctx context.Context, args ...string) ([]byte, error) {
		out, err := f.exec(ctx, args...)
		if args[0] == "inspect" && first.CompareAndSwap(false, true) {
			close(entered)
			<-release // the answer is on its way
		}
		return out, err
	})
	checked := make(chan struct{})
	go func() { defer close(checked); m.GetStatus() }()
	<-entered
	if err := m.SyncAccounts(vpnRefs("a")); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-checked
	if u, ok := m.ProxyURLForAccount("a"); !ok || u.Port() != "40002" {
		t.Fatalf("proxy %v, %v; want the new container", u, ok)
	}
}

// Every proxied request asks for the account's proxy. That answer must not
// wait for docker, whatever the containers of other accounts do.
func TestDockerRequestsDoNotWaitForContainers(t *testing.T) {
	m, f := newFakeDocker(t)
	if err := m.SyncAccounts(vpnRefs("a")); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"run", "exec", "inspect", "port", "rm"} {
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		f.set(func() {
			f.block = func(args []string) {
				if args[0] == command && strings.Contains(strings.Join(args, " "), "goproxy-vpn-b") {
					once.Do(func() { close(entered); <-release })
				}
			}
		})
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = m.SyncAccounts(vpnRefs("a", "b"))
			_ = m.SyncAccounts(vpnRefs("a"))
		}()
		<-entered
		answered := make(chan bool, 1)
		go func() {
			_, ok := m.ProxyURLForAccount("a")
			answered <- ok && !m.GlobalVPNEnabled()
		}()
		select {
		case ok := <-answered:
			if !ok {
				t.Errorf("docker %s: account a lost its tunnel", command)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("docker %s blocks every request", command)
		}
		close(release)
		<-done
	}
}

// Turning a VPN off while the reconciler restarts its container: the old
// account list must not win.
func TestDockerReconcileNeverBringsBackATurnedOffVPN(t *testing.T) {
	for _, command := range []string{"inspect", "run", "exec"} {
		t.Run(command, func(t *testing.T) {
			m, f := newFakeDocker(t)
			if err := m.SyncAccounts(vpnRefs("a", "b")); err != nil {
				t.Fatal(err)
			}
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			f.set(func() {
				f.running["goproxy-vpn-a"] = false
				f.block = func(args []string) {
					if args[0] == command {
						once.Do(func() { close(entered); <-release })
					}
				}
			})
			reconciled := make(chan struct{})
			go func() { defer close(reconciled); m.ReconcileOnce(context.Background()) }()
			<-entered
			synced := make(chan struct{})
			gen := m.refsGen
			go func() { defer close(synced); _ = m.SyncAccounts(vpnRefs("b")) }()
			waitFor(t, "the new list", func() bool { return m.outdated(gen) })
			close(release)
			<-reconciled
			<-synced
			m.ReconcileOnce(context.Background())
			if got := f.runningNames(); len(got) != 1 || got[0] != "goproxy-vpn-b" {
				t.Fatalf("running %v, want only b", got)
			}
			if st, ok := m.GetStatus()["a"]; ok {
				t.Fatalf("status of the removed account: %+v", st)
			}
		})
	}
}

// Stopping GoProxy does not wait for a tunnel that never comes up, and leaves
// no container behind.
func TestDockerCloseEndsAStartInProgress(t *testing.T) {
	m, f := newFakeDocker(t)
	vpnStartWait = time.Hour
	f.set(func() { f.tunnel = func(string) bool { return false } })
	synced := make(chan struct{})
	go func() { defer close(synced); _ = m.SyncAccounts(vpnRefs("a", "b")) }()
	waitFor(t, "the first start", func() bool { return f.startCount() == 1 })
	m.Close()
	<-synced
	if got := f.runningNames(); len(got) != 0 || f.startCount() != 1 {
		t.Fatalf("after Close: running %v, %d starts", got, f.startCount())
	}
}
