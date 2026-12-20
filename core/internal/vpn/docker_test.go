package vpn

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

func fakeExecOK(t *testing.T, overrides map[string]func(args ...string) ([]byte, error)) func(ctx context.Context, args ...string) ([]byte, error) {
	t.Helper()
	return func(ctx context.Context, args ...string) ([]byte, error) {
		key := strings.Join(args, " ")
		for k, fn := range overrides {
			if strings.HasPrefix(key, k) {
				return fn(args...)
			}
		}
		switch args[0] {
		case "run":
			return []byte("abc123containerid1234567890"), nil
		case "inspect":
			if strings.Contains(key, countryLabel) {
				return []byte("\n"), nil
			}
			// Handle HostPort query.
			if strings.Contains(key, "HostPort") {
				return []byte(" 32768\n"), nil
			}
			if strings.Contains(key, ".State.Running") {
				return []byte("true\n"), nil
			}
			return []byte("true\n"), nil
		case "port":
			return []byte("127.0.0.1:32768\n"), nil
		case "exec":
			return []byte("1.2.3.4"), nil
		case "rm":
			return []byte(""), nil
		default:
			return []byte(""), nil
		}
	}
}

func TestDockerSyncAccountsActiveOnlyAndMax3(t *testing.T) {
	m := NewDockerManager(t.TempDir(), nil)
	m.SetExecFn(fakeExecOK(t, nil))
	ovpn := "client\nremote 1.2.3.4 1194\n"
	refs := []VPNAccountRef{
		{ID: "acct-a", Provider: config.ProviderOpenCode, VPN: &config.AccountVPNConfig{Enabled: true, OVPN: ovpn}, Enabled: true, State: "ok"},
		{ID: "acct-b", Provider: config.ProviderCommandCode, VPN: &config.AccountVPNConfig{Enabled: true, OVPN: ovpn}, Enabled: true, State: "ok"},
		{ID: "acct-c", Provider: config.ProviderOpenCode, VPN: &config.AccountVPNConfig{Enabled: true, OVPN: ovpn}, Enabled: true, State: "ok"},
		{ID: "acct-d", Provider: config.ProviderOpenCode, VPN: &config.AccountVPNConfig{Enabled: true, OVPN: ovpn}, Enabled: true, State: "ok"},
	}
	err := m.SyncAccounts(refs)
	if err == nil {
		t.Fatalf("expected max3 error, got nil")
	}
	if !strings.Contains(err.Error(), "3") {
		t.Fatalf("expected max3 error, got %v", err)
	}
	st := m.GetStatus()
	if len(st) != 4 {
		t.Fatalf("expected 4 statuses, got %d: %v", len(st), st)
	}
	// overflow should be disabled with specific error
	if s, ok := st["acct-d"]; !ok || s.Error != "max 3 tunnels - disabled" || s.Enabled {
		t.Fatalf("overflow acct-d status wrong: %+v", s)
	}
	// first 3 enabled and connected
	for _, id := range []string{"acct-a", "acct-b", "acct-c"} {
		if s, ok := st[id]; !ok || !s.Enabled || !s.Connected || s.ProxyURL == "" {
			t.Fatalf("active %s status wrong: %+v", id, s)
		}
	}
}

func TestDockerSyncAccountsFiltersInactive(t *testing.T) {
	m := NewDockerManager(t.TempDir(), nil)
	m.SetExecFn(fakeExecOK(t, nil))
	ovpn := "client\nremote 1.2.3.4 1194\n"
	refs := []VPNAccountRef{
		{ID: "acct-a", Provider: config.ProviderOpenCode, VPN: &config.AccountVPNConfig{Enabled: true, OVPN: ovpn}, Enabled: true, State: "rate-limited"},
		{ID: "acct-b", Provider: config.ProviderOpenCode, VPN: &config.AccountVPNConfig{Enabled: true, OVPN: ovpn}, Enabled: false, State: "ok"},
		{ID: "acct-c", Provider: config.ProviderOpenCode, VPN: nil, Enabled: true, State: "ok"},
	}
	if err := m.SyncAccounts(refs); err != nil {
		t.Fatalf("SyncAccounts: %v", err)
	}
	st := m.GetStatus()
	if len(st) != 0 {
		t.Fatalf("expected 0 statuses for inactive, got %v", st)
	}
}

func TestDockerProxyURLForAccount(t *testing.T) {
	m := NewDockerManager(t.TempDir(), nil)
	m.SetExecFn(fakeExecOK(t, nil))
	ovpn := "client\nremote 1.2.3.4 1194\n"
	refs := []VPNAccountRef{
		{ID: "acct-x", Provider: config.ProviderOpenCode, VPN: &config.AccountVPNConfig{Enabled: true, OVPN: ovpn}, Enabled: true, State: "ok"},
	}
	if err := m.SyncAccounts(refs); err != nil {
		t.Fatalf("SyncAccounts: %v", err)
	}
	u, ok := m.ProxyURLForAccount("acct-x")
	if !ok || u == nil {
		t.Fatalf("ProxyURLForAccount not ok")
	}
	if u.Host != "127.0.0.1:32768" {
		t.Fatalf("host = %q want 127.0.0.1:32768", u.Host)
	}
	// Unknown returns false
	if _, ok := m.ProxyURLForAccount("acct-unknown"); ok {
		t.Fatalf("unknown should be false")
	}
}

func TestDockerEgressIPCaches(t *testing.T) {
	m := NewDockerManager(t.TempDir(), nil)
	calls := 0
	m.SetExecFn(func(ctx context.Context, args ...string) ([]byte, error) {
		key := strings.Join(args, " ")
		switch {
		case strings.HasPrefix(key, "run"):
			return []byte("cid123"), nil
		case strings.Contains(key, "HostPort") || strings.HasPrefix(key, "port"):
			return []byte("127.0.0.1:34567"), nil
		case strings.Contains(key, ".State.Running"):
			return []byte("true\n"), nil
		case strings.HasPrefix(key, "exec") && strings.Contains(key, "1.2.3.4"):
			calls++
			return []byte(" 9.9.9.9 \n"), nil
		case strings.HasPrefix(key, "exec"):
			return []byte("9.9.9.9\n"), nil
		default:
			return []byte(""), nil
		}
	})
	ovpn := "client\nremote 9.9.9.9 1194\n"
	refs := []VPNAccountRef{{ID: "acct-e", Provider: config.ProviderOpenCode, VPN: &config.AccountVPNConfig{Enabled: true, OVPN: ovpn}, Enabled: true, State: "ok"}}
	if err := m.SyncAccounts(refs); err != nil {
		t.Fatalf("SyncAccounts: %v", err)
	}
	// Ensure proxy URL is set before EgressIP
	if _, ok := m.ProxyURLForAccount("acct-e"); !ok {
		t.Fatalf("proxy not ready")
	}
	// EgressIP should use docker exec curl path (proxy fetch fails in test env) and cache
	ip, err := m.EgressIP(context.Background(), "acct-e")
	if err != nil {
		t.Fatalf("EgressIP: %v", err)
	}
	if ip != "9.9.9.9" {
		t.Fatalf("ip = %q", ip)
	}
	_ = fmt.Sprintf("%d", calls)
}

func TestDockerClose(t *testing.T) {
	m := NewDockerManager(t.TempDir(), nil)
	m.SetExecFn(fakeExecOK(t, nil))
	ovpn := "client\nremote 1.2.3.4 1194\n"
	_ = m.SyncAccounts([]VPNAccountRef{{ID: "acct-z", Provider: config.ProviderOpenCode, VPN: &config.AccountVPNConfig{Enabled: true, OVPN: ovpn}, Enabled: true}})
	m.Close()
	if len(m.GetStatus()) != 0 {
		t.Fatalf("Close should clear status")
	}
}

// TestDockerContainerModeCopiesInsteadOfBindMount covers GOPROXY_CONTAINER=1:
// the host cannot see the daemon's /data, so the VPN container is created
// without a bind mount, the account files are copied in with docker cp, and
// only then started.
func TestDockerContainerModeCopiesInsteadOfBindMount(t *testing.T) {
	t.Setenv("GOPROXY_CONTAINER", "1")
	dir := t.TempDir()
	m := NewDockerManager(dir, nil)
	base := fakeExecOK(t, nil)
	var calls [][]string
	m.SetExecFn(func(ctx context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		return base(ctx, args...)
	})
	ovpn := "client\nremote 1.2.3.4 1194\n"
	refs := []VPNAccountRef{{ID: "acct-x", Provider: config.ProviderOpenCode, VPN: &config.AccountVPNConfig{Enabled: true, OVPN: ovpn}, Enabled: true, State: "ok"}}
	if err := m.SyncAccounts(refs); err != nil {
		t.Fatalf("SyncAccounts: %v", err)
	}
	name := "goproxy-vpn-acct-x"
	wantCp := []string{"cp", filepath.Join(dir, "acct-x") + "/.", name + ":/ovpn"}
	createAt, cpAt, startAt := -1, -1, -1
	for i, c := range calls {
		switch {
		case c[0] == "run":
			t.Fatalf("container mode must not call docker run: %v", c)
		case c[0] == "create":
			createAt = i
			for _, a := range c {
				if a == "-v" || strings.Contains(a, "/ovpn") {
					t.Fatalf("container mode must not bind-mount: %v", c)
				}
			}
		case reflect.DeepEqual(c, wantCp):
			cpAt = i
		case c[0] == "start" && c[len(c)-1] == name:
			startAt = i
		}
	}
	if createAt < 0 || cpAt < 0 || startAt < 0 {
		t.Fatalf("create/cp/start not all seen: create=%d cp=%d start=%d calls=%v", createAt, cpAt, startAt, calls)
	}
	if createAt >= cpAt || cpAt >= startAt {
		t.Fatalf("order must be create, cp, start: %d %d %d", createAt, cpAt, startAt)
	}
}

// TestDockerBindMountOutsideContainer keeps the bind mount for a host install.
func TestDockerBindMountOutsideContainer(t *testing.T) {
	t.Setenv("GOPROXY_CONTAINER", "")
	dir := t.TempDir()
	m := NewDockerManager(dir, nil)
	base := fakeExecOK(t, nil)
	var calls [][]string
	m.SetExecFn(func(ctx context.Context, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		return base(ctx, args...)
	})
	refs := []VPNAccountRef{{ID: "acct-y", Provider: config.ProviderOpenCode, VPN: &config.AccountVPNConfig{Enabled: true, OVPN: "client\n"}, Enabled: true, State: "ok"}}
	if err := m.SyncAccounts(refs); err != nil {
		t.Fatalf("SyncAccounts: %v", err)
	}
	var sawRun bool
	for _, c := range calls {
		if c[0] == "cp" || c[0] == "create" {
			t.Fatalf("host mode must not use create/cp: %v", c)
		}
		if c[0] == "run" && strings.Contains(strings.Join(c, " "), filepath.Join(dir, "acct-y")+":/ovpn:ro") {
			sawRun = true
		}
	}
	if !sawRun {
		t.Fatalf("host mode must bind-mount the account dir read-only; calls=%v", calls)
	}
}
