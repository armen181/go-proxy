package config

import (
	"crypto/rand"
	"encoding/hex"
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

// ContainerBindWarning returns one log line when a container config listens on
// loopback: the ports then exist only inside the container and cannot be
// reached from the LAN. It returns "" when neither bind is loopback. The
// config is not changed; the owner edits the binds.
func ContainerBindWarning(proxyBind, adminBind string) string {
	var names []string
	if isLoopbackBind(strings.TrimSpace(proxyBind)) {
		names = append(names, "settings.proxyBind")
	}
	if isLoopbackBind(strings.TrimSpace(adminBind)) {
		names = append(names, "settings.adminBind")
	}
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("WARN container: %s is 127.0.0.1 or localhost, so the ports are not reachable from outside the container; set it to 0.0.0.0 in Settings (or in config.json) and restart", strings.Join(names, " and "))
}

// ApplyContainerDefaults prepares a config that is created inside the GoProxy
// image: both listeners on all interfaces, and a random proxyToken when none
// is set. The token is never logged; the owner reads it in Settings.
func (c *Config) ApplyContainerDefaults() error {
	c.Settings.ProxyBind = "0.0.0.0"
	c.Settings.AdminBind = "0.0.0.0"
	if c.Settings.ProxyToken != "" {
		return nil
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return fmt.Errorf("proxy token: %w", err)
	}
	c.Settings.ProxyToken = hex.EncodeToString(raw)
	return nil
}
