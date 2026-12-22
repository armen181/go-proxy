package sshx

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
)

// ErrAddressNotAllowed is returned for any address outside loopback, private
// and link-local unicast space.
var ErrAddressNotAllowed = errors.New("address not allowed: only local-network or loopback addresses")

// Resolver looks up the addresses of a host name.
type Resolver func(ctx context.Context, host string) ([]net.IP, error)

func defaultResolver(ctx context.Context, host string) ([]net.IP, error) {
	return net.DefaultResolver.LookupIP(ctx, "ip", host)
}

// CheckAddress accepts a literal IP or a host name. Every address the name
// resolves to must be allowed; otherwise the whole check fails. It returns the
// first address, which is the one the caller must dial.
func CheckAddress(ctx context.Context, host string, resolve Resolver) (net.IP, error) {
	return CheckAddressOpts(ctx, host, resolve, false)
}

// CheckAddressOpts is CheckAddress with the optional Tailscale (100.64.0.0/10)
// peer range allowed.
func CheckAddressOpts(ctx context.Context, host string, resolve Resolver, allowTailscale bool) (net.IP, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, errors.New("host is required")
	}
	if ip := net.ParseIP(host); ip != nil {
		if !allowedIP(ip, allowTailscale) {
			return nil, ErrAddressNotAllowed
		}
		return ip, nil
	}
	if resolve == nil {
		resolve = defaultResolver
	}
	ips, err := resolve(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve host: %w", err)
	}
	if len(ips) == 0 {
		return nil, errors.New("host has no addresses")
	}
	for _, ip := range ips {
		if !allowedIP(ip, allowTailscale) {
			return nil, ErrAddressNotAllowed
		}
	}
	return ips[0], nil
}

func allowedIP(ip net.IP, allowTailscale bool) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || (allowTailscale && isTailscale(ip))
}

// isTailscale reports whether ip is in Tailscale's CGNAT range 100.64.0.0/10.
func isTailscale(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	return ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127
}
