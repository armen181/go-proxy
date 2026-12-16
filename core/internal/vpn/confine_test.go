package vpn

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDockerVPNDirConfinedToBase(t *testing.T) {
	base := t.TempDir()
	for _, id := range []string{"../../x", "..", "a/b", "", "a\\b", "x/../../y"} {
		if _, err := dirFor(base, id); err == nil {
			t.Errorf("dirFor(%q) accepted a traversal id", id)
		}
	}
	got, err := dirFor(base, "acct-416793")
	if err != nil {
		t.Fatalf("dirFor legacy id: %v", err)
	}
	if want := filepath.Join(base, "acct-416793"); got != want {
		t.Fatalf("dirFor = %q, want %q", got, want)
	}
}

// TestOpenVPNRunsWithoutScripts: the container's openvpn invocations must pin
// script-security 1 so no up/down/route scripts can run even if a directive
// slips past config validation.
func TestOpenVPNRunsWithoutScripts(t *testing.T) {
	src, err := os.ReadFile("entrypoint.sh")
	if err != nil {
		t.Fatalf("read entrypoint: %v", err)
	}
	n := 0
	for _, line := range strings.Split(string(src), "\n") {
		if strings.Contains(line, "openvpn --config") {
			n++
			if !strings.Contains(line, "--script-security 1") {
				t.Errorf("openvpn invocation lacks --script-security 1: %s", strings.TrimSpace(line))
			}
		}
	}
	if n == 0 {
		t.Fatal("no openvpn invocation found in entrypoint.sh")
	}
}
