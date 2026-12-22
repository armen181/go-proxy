package vpn

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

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

// The reconciler notices a dead container without the status page being
// viewed, restarts it once, and backs off when restarts fail.
func TestDockerReconcileRestartsDeadContainerWithBackoff(t *testing.T) {
	m := NewDockerManager(t.TempDir(), nil)
	var mu sync.Mutex
	alive := true
	failRun := false
	runs := 0
	var runArgs []string
	m.SetExecFn(func(ctx context.Context, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		key := strings.Join(args, " ")
		switch {
		case args[0] == "run":
			if failRun {
				return []byte("boom"), errors.New("exit status 1")
			}
			runs++
			runArgs = append([]string(nil), args...)
			alive = true
			return []byte("cid-new"), nil
		case args[0] == "inspect" && strings.Contains(key, countryLabel):
			return []byte("\n"), nil
		case args[0] == "inspect" && strings.Contains(key, "HostPort"):
			return []byte(" 32768\n"), nil
		case args[0] == "inspect" && strings.Contains(key, ".State.Running"):
			if alive {
				return []byte("true\n"), nil
			}
			return []byte("false/1\n"), nil
		case args[0] == "inspect":
			return []byte("true\n"), nil
		case args[0] == "port":
			return []byte("127.0.0.1:32768\n"), nil
		case args[0] == "exec":
			return []byte("1.2.3.4"), nil
		default:
			return []byte(""), nil
		}
	})
	refs := []VPNAccountRef{{ID: "acct-a", Provider: config.ProviderOpenCode,
		VPN: &config.AccountVPNConfig{Enabled: true, OVPN: "client\nremote 1.2.3.4 1194\n"}, Enabled: true, State: "ok"}}
	if err := m.SyncAccounts(refs); err != nil {
		t.Fatalf("initial SyncAccounts: %v", err)
	}
	if !strings.Contains(strings.Join(runArgs, " "), "--restart on-failure:5") {
		t.Fatalf("docker run lacks the restart policy: %v", runArgs)
	}
	before := runs
	mu.Lock()
	alive = false
	mu.Unlock()
	m.ReconcileOnce(context.Background())
	if runs != before+1 {
		t.Fatalf("runs = %d after reconcile, want %d", runs, before+1)
	}
	st := m.GetStatus()["acct-a"]
	if !st.Connected {
		t.Fatalf("restarted container status = %+v, want connected", st)
	}

	// Now restarting fails; the reconciler retries once and then backs off.
	mu.Lock()
	alive = false
	failRun = true
	mu.Unlock()
	m.ReconcileOnce(context.Background())
	before = runs
	m.ReconcileOnce(context.Background())
	if runs != before {
		t.Fatalf("reconcile retried despite backoff: runs=%d", runs)
	}
	st = m.GetStatus()["acct-a"]
	if st.Connected || st.Error == "" {
		t.Fatalf("failed container status = %+v, want disconnected with an error", st)
	}
}
