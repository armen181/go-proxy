//go:build !linux

package vpn

import (
	"context"
	"errors"
	"net"
)

// errNetNSUnsupported is returned where Linux network namespaces do not exist.
// Manager treats it as a failed account setup, so VPN egress fails closed.
var errNetNSUnsupported = errors.New("vpn: per-account network namespaces are supported on linux only")

// ExistsForAccount reports false: no account NetNS can exist off Linux.
func ExistsForAccount(accountID string) bool { return false }

// EnsureForAccount always fails off Linux.
func EnsureForAccount(accountID string) error { return errNetNSUnsupported }

// RemoveForAccount is a no-op off Linux (nothing to delete).
func RemoveForAccount(accountID string) error { return nil }

// SetupVethForAccount always fails off Linux.
func SetupVethForAccount(accountID, hostCIDR, nsCIDR string) error { return errNetNSUnsupported }

// DialViaAccountNS returns a plain dialer off Linux; no NetNS can be entered.
func DialViaAccountNS(accountID string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
}
