//go:build !windows

package machines

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A test value, not a real key.
const setupMCPKey = "gpm_setup-test-key-0123456789"

func (af *actFixture) opencodeJSON(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(af.configDir(), "opencode.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("opencode.json: %v\n%s", err, raw)
	}
	return doc
}

func mcpServers(doc map[string]any) map[string]any {
	mcp, _ := doc["mcp"].(map[string]any)
	servers, _ := mcp["servers"].(map[string]any)
	return servers
}

func (af *actFixture) checkNoMCPKey(t *testing.T, job Job) {
	t.Helper()
	for _, s := range append(append([]string{job.Error}, job.Lines...), af.srv.Commands()...) {
		if strings.Contains(s, setupMCPKey) {
			t.Errorf("MCP key shown in %q", s)
		}
	}
	for _, a := range af.svc.Activity(af.machineID) {
		if strings.Contains(a.Detail+a.Result, setupMCPKey) {
			t.Errorf("MCP key in activity %+v", a)
		}
	}
}

// Setup with an MCP key gives the PC's opencode the Remote PCs: a
// "goproxy-pcs" server reading the key from a mode-600 file, next to the
// owner's own MCP servers.
func TestSetupGivesOpencodeTheRemotePCs(t *testing.T) {
	af := newActFixture(t)
	af.fakeCurl(t, false)
	af.arm(t)
	port := af.webUI(t)
	if err := os.MkdirAll(af.configDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	own := `{"mcp": {"servers": {"mine": {"type": "local", "command": ["x"]}}}}`
	if err := os.WriteFile(filepath.Join(af.configDir(), "opencode.json"), []byte(own), 0o600); err != nil {
		t.Fatal(err)
	}

	job := af.run(t, ActionSetup, ActionParams{LAN: true, Port: port, Password: setupPassword, MCPKey: setupMCPKey})
	if !job.OK {
		t.Fatalf("job: %s\n%s", job.Error, strings.Join(job.Lines, "\n"))
	}
	servers := mcpServers(af.opencodeJSON(t))
	if servers["mine"] == nil {
		t.Errorf("the owner's own MCP server is gone: %v", servers)
	}
	got, _ := servers["goproxy-pcs"].(map[string]any)
	keyPath := filepath.Join(af.configDir(), "goproxy-mcp.key")
	headers, _ := got["headers"].(map[string]any)
	timeout, _ := got["timeout"].(map[string]any)
	if got["type"] != "remote" || got["url"] != "http://192.168.1.10:4880/mcp" ||
		headers["Authorization"] != "Bearer {file:"+keyPath+"}" || timeout["execution"] != float64(620000) {
		t.Errorf("goproxy-pcs = %v", got)
	}
	data, err := os.ReadFile(keyPath)
	if err != nil || string(data) != setupMCPKey {
		t.Fatalf("key file = %q, %v", data, err)
	}
	if fi, _ := os.Stat(keyPath); fi.Mode().Perm() != 0o600 {
		t.Errorf("key file mode = %v, want 0600", fi.Mode().Perm())
	}
	log := strings.Join(job.Lines, "\n")
	if !strings.Contains(log, "Step 4 of 5") || !strings.Contains(log, "AI access to Remote PCs") {
		t.Errorf("log does not show the MCP step:\n%s", log)
	}
	af.checkNoMCPKey(t, job)
	af.checkNoPassword(t, job)
}

// An empty key with MCPRemove takes the access away; the owner's servers stay.
func TestSetupTakesRemotePCAccessAway(t *testing.T) {
	af := newActFixture(t)
	af.fakeCurl(t, false)
	af.arm(t)
	port := af.webUI(t)
	if job := af.run(t, ActionSetup, ActionParams{LAN: true, Port: port, Password: setupPassword, MCPKey: setupMCPKey}); !job.OK {
		t.Fatalf("first run: %s", job.Error)
	}
	job := af.run(t, ActionSetup, ActionParams{LAN: true, Port: port, MCPRemove: true})
	if !job.OK {
		t.Fatalf("remove run: %s\n%s", job.Error, strings.Join(job.Lines, "\n"))
	}
	if servers := mcpServers(af.opencodeJSON(t)); servers["goproxy-pcs"] != nil {
		t.Errorf("goproxy-pcs still there: %v", servers)
	}
	if _, err := os.Stat(filepath.Join(af.configDir(), "goproxy-mcp.key")); !os.IsNotExist(err) {
		t.Errorf("key file still there: %v", err)
	}
}

// Without MCP parameters setup leaves opencode's MCP settings alone.
func TestSetupWithoutMCPLeavesItAlone(t *testing.T) {
	af := newActFixture(t)
	af.fakeCurl(t, false)
	af.arm(t)
	port := af.webUI(t)
	job := af.run(t, ActionSetup, ActionParams{LAN: true, Port: port, Password: setupPassword})
	if !job.OK {
		t.Fatalf("job: %s", job.Error)
	}
	if mcpServers(af.opencodeJSON(t)) != nil {
		t.Error("setup without MCP wrote an MCP server")
	}
	if strings.Contains(strings.Join(job.Lines, "\n"), "of 5") {
		t.Error("setup without MCP announced 5 steps")
	}
}

// A GoProxy address the PC cannot use is refused before the key is written.
func TestSetupMCPNeedsAUsableAddress(t *testing.T) {
	af := newActFixture(t)
	af.fakeCurl(t, false)
	af.arm(t)
	port := af.webUI(t)
	if job := af.run(t, ActionSetup, ActionParams{LAN: true, Port: port, Password: setupPassword}); !job.OK {
		t.Fatalf("first run: %s", job.Error)
	}
	af.server = "http://192.168.1.10:4880/console';rm -rf ~;'"
	job := af.run(t, ActionSetup, ActionParams{LAN: true, Port: port, MCPKey: setupMCPKey})
	if job.OK {
		t.Fatal("setup with an unusable address succeeded")
	}
	if _, err := os.Stat(filepath.Join(af.configDir(), "goproxy-mcp.key")); !os.IsNotExist(err) {
		t.Errorf("key file written anyway: %v", err)
	}
	af.checkNoMCPKey(t, job)
}
