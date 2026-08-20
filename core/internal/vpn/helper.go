// helper.go — privileged NetNS operations via pkexec/askpass.
// The daemon itself runs unprivileged; NetNS + veth + NAT + openvpn require
// CAP_NET_ADMIN/CAP_SYS_ADMIN. Instead of demanding `sudo goproxyd`, we
// request elevation only for the few `ip`/`iptables`/`openvpn` invocations via
// a polkit-aware helper (pkexec). Non-interactive contexts (tests, CI) fall
// back to direct exec and report "need CAP_NET_ADMIN" as degraded.
package vpn

import (
	"context"
	"os"
	"os/exec"
	"strings"
)

// hasDisplay reports whether a graphical polkit agent is likely available.
func hasDisplay() bool {
	return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
}

// privileged runs args[0] with elevation when needed. On failure it falls
// back to a direct exec so the caller can report a clean "need caps" error.
func privileged(args ...string) (string, error) {
	// Try direct first (already has caps via setcap, or running as root).
	cmd := exec.Command(args[0], args[1:]...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), nil
	}
	if hasDisplay() {
		// Retry via pkexec (shows GUI password prompt, caches auth).
		pkArgs := append([]string{args[0]}, args[1:]...)
		cmd2 := exec.Command("pkexec", pkArgs...)
		if out2, err2 := cmd2.CombinedOutput(); err2 == nil {
			return string(out2), nil
		}
		// Return the direct error (more informative about missing caps).
		return string(out), err
	}
	return string(out), err
}

// privilegedRun is like privileged but returns only error (for Run cases).
func privilegedRun(args ...string) error {
	_, err := privileged(args...)
	if err != nil {
		// Try to give a helpful message.
		if strings.Contains(err.Error(), "Permission denied") || strings.Contains(err.Error(), "Operation not permitted") {
			return err
		}
	}
	return err
}

// privilegedCommand returns a *exec.Cmd that will run via pkexec when a
// graphical polkit agent is available (hasDisplay), otherwise directly.
// Used for long-running processes (openvpn) that need Start/Wait handling —
// privileged() above is for one-shot CombinedOutput only.
// The full arg list is passed through pkexec so `ip netns exec <ns> openvpn`
// works as `pkexec ip netns exec <ns> openvpn ...` when elevation is needed.
func privilegedCommand(args ...string) *exec.Cmd {
	if hasDisplay() {
		pkArgs := append([]string{args[0]}, args[1:]...)
		return exec.Command("pkexec", pkArgs...)
	}
	if len(args) == 0 {
		return exec.Command("")
	}
	return exec.Command(args[0], args[1:]...)
}

// privilegedCommandContext is privilegedCommand with a Context.
func privilegedCommandContext(ctx context.Context, args ...string) *exec.Cmd {
	if hasDisplay() {
		pkArgs := append([]string{args[0]}, args[1:]...)
		return exec.CommandContext(ctx, "pkexec", pkArgs...)
	}
	if len(args) == 0 {
		return exec.CommandContext(ctx, "")
	}
	return exec.CommandContext(ctx, args[0], args[1:]...)
}
