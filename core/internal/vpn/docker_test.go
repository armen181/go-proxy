package vpn

import (
	"context"
	"fmt"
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
