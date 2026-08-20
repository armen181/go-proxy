// Package vpn implements per-account isolated Network Namespace (NetNS) VPN
// egress. Each enabled account gets its own NetNS + veth pair + isolated
// openvpn tun — the host default route is never touched.
//
// Design: when Account.VPN.Enabled is true, upstream HTTP dials for that
// account are executed inside the account's NetNS via setns(2). Docker is the
// primary transport; NetNS remains as fallback.
//
// Privilege: NetNS/veth/iptables/openvpn require CAP_NET_ADMIN + CAP_SYS_ADMIN.
// Without them Manager reports degraded status and dials fall back to direct
// (host) egress — never crashes.
package vpn

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

func hostIP(cidr string) string {
	ip, _, _ := net.ParseCIDR(cidr)
	if ip == nil {
		parts := strings.Split(cidr, "/")
		if len(parts) > 0 {
			return parts[0]
		}
		return cidr
	}
	// hostCIDR is like 10.200.1.1/30 — gateway is that IP itself.
	return strings.Split(cidr, "/")[0]
}

func ensureNAT(cidr string) error {
	// Check if rule already exists.
	chk := exec.Command("iptables", "-t", "nat", "-C", "POSTROUTING", "-s", cidrHostNet(cidr), "-j", "MASQUERADE")
	if chk.Run() == nil {
		// NAT exists but FORWARD rules may be missing (host firewall DROP).
		// Ensure forwarding is allowed for this veth.
		_ = ensureForward(cidr)
		return nil
	}
	if out, err := privileged("iptables", "-t", "nat", "-A", "POSTROUTING", "-s", cidrHostNet(cidr), "-j", "MASQUERADE"); err != nil {
		return fmt.Errorf("iptables MASQUERADE %s: %s: %w", cidr, strings.TrimSpace(out), err)
	}
	// Ensure forwarding.
	_, _ = privileged("sh", "-c", "echo 1 > /proc/sys/net/ipv4/ip_forward")
	_ = ensureForward(cidr)
	return nil
}

func ensureForward(cidr string) error {
	// Host interface for egress (default route). Used to scope FORWARD rules.
	// We add bidirectional ACCEPT for the veth host side ↔ default dev.
	// Idempotent: check before insert.
	vethHost := ""
	// Resolve veth name from CIDR is not direct; try to guess from already
	// created veth interfaces that have this host IP. Fallback: add generic
	// FORWARD for the /30 (works for all veth-a*).
	src := cidrHostNet(cidr)
	// Check if a rule for this src already exists in FORWARD chain.
	chk := exec.Command("iptables", "-C", "FORWARD", "-s", src, "-j", "ACCEPT")
	if chk.Run() == nil {
		return nil
	}
	_ = vethHost
	// Add ACCEPT for forwarded traffic from and to this subnet.
	_, _ = privileged("iptables", "-I", "FORWARD", "-s", src, "-j", "ACCEPT")
	_, _ = privileged("iptables", "-I", "FORWARD", "-d", src, "-j", "ACCEPT")
	return nil
}

func cidrHostNet(cidr string) string {
	_, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return cidr
	}
	return ipnet.String()
}

// ---------------------------------------------------------------------------
// Per-account NetNS helpers (T2)
// ---------------------------------------------------------------------------

// ShortAccountID extracts the hex part of an account ID (after "acct-" prefix
// if present), takes the first 8 chars, lowercases and sanitizes to [a-z0-9-].
func ShortAccountID(id string) string {
	hex := id
	if strings.HasPrefix(id, "acct-") {
		hex = strings.TrimPrefix(id, "acct-")
	}
	if len(hex) > 8 {
		hex = hex[:8]
	}
	hex = strings.ToLower(hex)
	var b strings.Builder
	for _, r := range hex {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	return b.String()
}

// nsNameForAccount returns the NetNS name for an account ID.
// Format: "goproxy-acct-" + first 8 chars of hex part, sanitized.
func nsNameForAccount(accountID string) string {
	return "goproxy-acct-" + ShortAccountID(accountID)
}

// netnsPathForAccount returns the bind-mounted NetNS file path for an account.
func netnsPathForAccount(accountID string) string {
	return "/run/netns/" + nsNameForAccount(accountID)
}

// ExistsForAccount reports whether the account's NetNS exists.
func ExistsForAccount(accountID string) bool {
	_, err := os.Stat(netnsPathForAccount(accountID))
	return err == nil
}

// EnsureForAccount creates the account NetNS if missing.
func EnsureForAccount(accountID string) error {
	if ExistsForAccount(accountID) {
		return nil
	}
	out, err := privileged("ip", "netns", "add", nsNameForAccount(accountID))
	if err != nil {
		if strings.Contains(out, "not found") || strings.Contains(err.Error(), "not found") {
			return fmt.Errorf("vpn: ip(8) not found, install iproute2: %w", err)
		}
		return fmt.Errorf("vpn: ip netns add %s: %s: %w", nsNameForAccount(accountID), strings.TrimSpace(out), err)
	}
	return nil
}

// RemoveForAccount deletes the account NetNS. Safe to call when absent.
func RemoveForAccount(accountID string) error {
	if !ExistsForAccount(accountID) {
		return nil
	}
	out, err := privileged("ip", "netns", "del", nsNameForAccount(accountID))
	if err != nil {
		return fmt.Errorf("vpn: ip netns del %s: %s: %w", nsNameForAccount(accountID), strings.TrimSpace(out), err)
	}
	return nil
}

// shortAccountID4 returns first 4 chars of ShortAccountID for veth naming.
func shortAccountID4(id string) string {
	s := ShortAccountID(id)
	if len(s) > 4 {
		return s[:4]
	}
	return s
}

// SetupVethForAccount creates a veth pair for the account NetNS, mirroring
// SetupVeth but with account-specific names. Veth names: "veth-a"+shortID+"-h"
// and "veth-a"+shortID where shortID is first 4 chars of hex part.
func SetupVethForAccount(accountID, hostCIDR, nsCIDR string) error {
	shortID := shortAccountID4(accountID)
	vethHost := "veth-a" + shortID + "-h"
	vethNS := "veth-a" + shortID

	// Skip if already exists.
	if err := exec.Command("ip", "link", "show", vethHost).Run(); err == nil {
		return nil
	}

	ns := nsNameForAccount(accountID)
	cmds := [][]string{
		{"link", "add", vethHost, "type", "veth", "peer", "name", vethNS},
		{"link", "set", vethNS, "netns", ns},
		{"addr", "add", hostCIDR, "dev", vethHost},
		{"link", "set", vethHost, "up"},
	}
	for _, args := range cmds {
		if out, err := privileged(append([]string{"ip"}, args...)...); err != nil {
			return fmt.Errorf("vpn: ip %v: %s: %w", args, strings.TrimSpace(out), err)
		}
	}
	// Inside NetNS: bring up lo + veth-ns, add default route via host end.
	nsCmds := [][]string{
		{"link", "set", "lo", "up"},
		{"addr", "add", nsCIDR, "dev", vethNS},
		{"link", "set", vethNS, "up"},
		{"route", "add", "default", "via", hostIP(hostCIDR)},
	}
	for _, args := range nsCmds {
		if out, err := privileged(append([]string{"ip", "netns", "exec", ns}, args...)...); err != nil {
			return fmt.Errorf("vpn: ip netns exec %s %v: %s: %w", ns, args, strings.TrimSpace(out), err)
		}
	}
	if err := ensureNAT(hostCIDR); err != nil {
		_ = err
	}
	return nil
}

// HostIP exports hostIP for external use (e.g. tests, manager).
func HostIP(cidr string) string {
	return hostIP(cidr)
}

// DialViaAccountNS returns a DialContext that executes the dial inside the
// account's NetNS via setns(2). If the NetNS does not exist or setns fails,
// it falls back to a direct dial.
func DialViaAccountNS(accountID string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		nsPath := netnsPathForAccount(accountID)
		if _, err := os.Stat(nsPath); err != nil {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		}

		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		origNS, err := unix.Open("/proc/self/ns/net", unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		}
		defer unix.Close(origNS)

		targetNS, err := unix.Open(nsPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		}
		defer unix.Close(targetNS)

		if err := unix.Setns(targetNS, unix.CLONE_NEWNET); err != nil {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		}
		defer func() { _ = unix.Setns(origNS, unix.CLONE_NEWNET) }()

		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
}
