package vpn

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// An account out of quota keeps its tunnel: a settings save syncs the tunnels,
// and nothing would start it again when the quota is back.
func TestDockerLimitedAccountKeepsItsTunnel(t *testing.T) {
	for _, state := range []string{"rate-limited", "invalid", "no-api-access"} {
		m, f := newFakeDocker(t)
		refs := vpnRefs("a")
		if err := m.SyncAccounts(refs); err != nil {
			t.Fatal(err)
		}
		refs[0].State = state
		if err := m.SyncAccounts(refs); err != nil {
			t.Fatal(err)
		}
		if _, ok := m.ProxyURLForAccount("a"); !ok || f.startCount() != 1 {
			t.Errorf("%s: tunnel %v, %d starts", state, ok, f.startCount())
		}
	}
}

// With more accounts than tunnels, the usable accounts come first, and a
// limited one without a tunnel is no error.
func TestDockerUsableAccountsGetTheTunnels(t *testing.T) {
	m, f := newFakeDocker(t)
	refs := vpnRefs("a", "b", "c", "d")
	refs[0].State = "rate-limited"
	if err := m.SyncAccounts(refs); err != nil {
		t.Errorf("sync: %v", err)
	}
	if got := strings.Join(f.runningNames(), " "); got != "goproxy-vpn-b goproxy-vpn-c goproxy-vpn-d" {
		t.Errorf("tunnels: %s", got)
	}
}

// A tunnel that takes traffic and gives nothing back is replaced. An idle one,
// and one that answers, are left alone.
func TestDockerStuckTunnelIsReplaced(t *testing.T) {
	old := vpnStuckAfter
	vpnStuckAfter = 30 * time.Millisecond
	t.Cleanup(func() { vpnStuckAfter = old })
	for _, tc := range []struct {
		name   string
		tx, rx int // packets per round
		starts int
	}{{"stuck", 10, 0, 2}, {"idle", 0, 0, 1}, {"working", 10, 10, 1}} {
		m, f := newFakeDocker(t)
		tx, rx := 100, 100
		base := f.exec
		m.SetExecFn(func(ctx context.Context, args ...string) ([]byte, error) {
			if strings.Contains(strings.Join(args, " "), "statistics") {
				tx, rx = tx+tc.tx, rx+tc.rx
				return fmt.Appendf(nil, "%d\n%d\n", tx, rx), nil
			}
			return base(ctx, args...)
		})
		if err := m.SyncAccounts(vpnRefs("a")); err != nil {
			t.Fatal(err)
		}
		m.ReconcileOnce(context.Background())
		m.ReconcileOnce(context.Background())
		if n := f.startCount(); n != 1 {
			t.Errorf("%s: replaced after a moment", tc.name)
		}
		time.Sleep(40 * time.Millisecond)
		m.ReconcileOnce(context.Background())
		if _, ok := m.ProxyURLForAccount("a"); !ok || f.startCount() != tc.starts {
			t.Errorf("%s: tunnel %v, %d starts, want %d", tc.name, ok, f.startCount(), tc.starts)
		}
	}
}

// The first packets after a quiet time may still be waiting for their answer.
func TestDockerQuietTunnelIsNotStuck(t *testing.T) {
	old := vpnStuckAfter
	vpnStuckAfter = 30 * time.Millisecond
	t.Cleanup(func() { vpnStuckAfter = old })
	m, f := newFakeDocker(t)
	tx := 100
	base := f.exec
	m.SetExecFn(func(ctx context.Context, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "statistics") {
			return fmt.Appendf(nil, "%d\n100\n", tx), nil
		}
		return base(ctx, args...)
	})
	if err := m.SyncAccounts(vpnRefs("a")); err != nil {
		t.Fatal(err)
	}
	m.ReconcileOnce(context.Background())
	time.Sleep(40 * time.Millisecond)
	m.ReconcileOnce(context.Background())
	tx += 10
	m.ReconcileOnce(context.Background())
	if n := f.startCount(); n != 1 {
		t.Errorf("replaced (%d starts)", n)
	}
}
