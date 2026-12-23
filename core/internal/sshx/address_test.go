package sshx

import (
	"context"
	"errors"
	"net"
	"testing"
)

func noLookup(context.Context, string) ([]net.IP, error) {
	return nil, errors.New("unexpected lookup")
}

func TestCheckAddressAllowsPrivateAndLoopback(t *testing.T) {
	for _, host := range []string{"192.168.1.20", "10.0.0.2", "172.16.1.1", "127.0.0.1", "::1", "fd00::1", "fe80::1"} {
		ip, err := CheckAddress(context.Background(), host, noLookup)
		if err != nil {
			t.Errorf("CheckAddress(%q) error: %v", host, err)
			continue
		}
		if ip == nil {
			t.Errorf("CheckAddress(%q) returned nil IP", host)
		}
	}
}

func TestCheckAddressRefusesPublic(t *testing.T) {
	ctx := context.Background()
	for _, host := range []string{"8.8.8.8", "1.1.1.1", "0.0.0.0", "2001:4860:4860::8888"} {
		if _, err := CheckAddress(ctx, host, noLookup); !errors.Is(err, ErrAddressNotAllowed) {
			t.Errorf("CheckAddress(%q) = %v, want ErrAddressNotAllowed", host, err)
		}
	}

	// A name that resolves to a private and a public address is refused as a whole.
	mixed := func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("192.168.1.2"), net.ParseIP("1.1.1.1")}, nil
	}
	if _, err := CheckAddress(ctx, "pc.example.com", mixed); !errors.Is(err, ErrAddressNotAllowed) {
		t.Errorf("mixed resolution = %v, want ErrAddressNotAllowed", err)
	}

	onlyPublic := func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("8.8.4.4")}, nil
	}
	if _, err := CheckAddress(ctx, "dns.example.com", onlyPublic); !errors.Is(err, ErrAddressNotAllowed) {
		t.Errorf("public resolution = %v, want ErrAddressNotAllowed", err)
	}

	noAddrs := func(context.Context, string) ([]net.IP, error) { return nil, nil }
	if _, err := CheckAddress(ctx, "empty.example.com", noAddrs); err == nil {
		t.Error("name with no addresses accepted")
	}

	private := func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("192.168.1.2"), net.ParseIP("10.1.1.1")}, nil
	}
	ip, err := CheckAddress(ctx, "pc.lan", private)
	if err != nil {
		t.Fatalf("all-private name refused: %v", err)
	}
	if !ip.Equal(net.ParseIP("192.168.1.2")) {
		t.Errorf("returned %v, want first address", ip)
	}
}

func TestTailscaleAddressOptIn(t *testing.T) {
	ip := net.ParseIP("100.64.1.2")
	if _, err := CheckAddress(context.Background(), "100.64.1.2", nil); err == nil {
		t.Fatal("Tailscale address accepted without opt-in")
	}
	got, err := CheckAddressOpts(context.Background(), "100.64.1.2", nil, true)
	if err != nil || !got.Equal(ip) {
		t.Fatalf("opt-in Tailscale address = %v, %v", got, err)
	}
	// Other CGNAT-adjacent public ranges stay refused.
	if _, err := CheckAddressOpts(context.Background(), "100.128.0.1", nil, true); err == nil {
		t.Fatal("100.128.0.1 (outside 100.64/10) accepted")
	}
}
