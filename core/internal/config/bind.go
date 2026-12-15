package config

import (
	"fmt"
	"net"
	"strings"
)

// EffectiveBind returns the address the proxy listener may bind to. A
// non-loopback request without configured auth falls back to 127.0.0.1 with a
// warning (no crash-loop under systemd; still secure).
func EffectiveBind(requested string, authConfigured bool) (bind string, warning string) {
	return effectiveBind("proxyBind", requested, authConfigured,
		"LAN access requires proxyToken or at least one enabled API user")
}

// EffectiveAdminBind is EffectiveBind for the admin listener. Its auth is the
// admin credentials (not must-change), the admin token or a device token.
func EffectiveAdminBind(requested string, authConfigured bool) (bind string, warning string) {
	return effectiveBind("adminBind", requested, authConfigured,
		"LAN access requires admin credentials that are not must-change, an admin token or a device token")
}

func effectiveBind(name, requested string, authConfigured bool, requirement string) (string, string) {
	req := strings.TrimSpace(requested)
	if req == "" || isLoopbackBind(req) {
		if req == "" {
			return DefaultProxyBind, ""
		}
		return req, ""
	}
	if authConfigured {
		return req, ""
	}
	return DefaultProxyBind, fmt.Sprintf("%s %s ignored: %s; listening on %s", name, req, requirement, DefaultProxyBind)
}

func isLoopbackBind(s string) bool {
	if s == "localhost" {
		return true
	}
	ip := net.ParseIP(s)
	return ip != nil && ip.IsLoopback()
}
