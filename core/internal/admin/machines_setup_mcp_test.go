package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

func (f *termFixture) setMCP(t *testing.T, on bool) {
	t.Helper()
	if _, err := f.live.Update(func(c *config.Config) error {
		c.Settings.MCP = &config.MCPSettings{Enabled: on}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *termFixture) mcpKeys() []config.MCPKey { return f.live.Get().MCPKeys }

func (f *termFixture) machine(t *testing.T, id string) config.Machine {
	t.Helper()
	for _, m := range f.live.Get().Machines {
		if m.ID == id {
			return m
		}
	}
	t.Fatalf("machine %s not found", id)
	return config.Machine{}
}

// Setup can also give the PC's opencode the Remote PCs (MCP): it makes the
// PC's own key (replacing an older one), under the same rules as "New key".
func TestSetupGivesTheRemotePCs(t *testing.T) {
	f, id, _ := newActionsFixture(t)
	path := "/api/machines/" + id + "/actions/setup"
	body := func(extra map[string]any) map[string]any {
		b := map[string]any{"password": "long enough 1", "port": 49374}
		for k, v := range extra {
			b[k] = v
		}
		return b
	}
	pcs := map[string]any{"mcpMachines": []string{id}}

	// The MCP server must be on.
	code, out := f.call(t, http.MethodPost, path, testToken, body(pcs))
	if code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "MCP") {
		t.Fatalf("MCP off = %d %v, want 400 about MCP", code, out)
	}
	f.setMCP(t, true)

	// A web session older than 10 minutes needs the admin password again.
	sess := f.passwordLogin(t)
	f.clock.Advance(11 * time.Minute)
	code, out = f.call(t, http.MethodPost, path, sess, body(pcs))
	if code != http.StatusUnauthorized || out["error"] != "password required" {
		t.Fatalf("stale session = %d %v, want 401 password required", code, out)
	}
	if len(f.mcpKeys()) != 0 {
		t.Fatal("a key was made before the password check")
	}
	// Unknown PCs are refused.
	code, _ = f.call(t, http.MethodPost, path, testToken, body(map[string]any{"mcpMachines": []string{"nope"}}))
	if code != http.StatusBadRequest {
		t.Fatalf("unknown PC = %d, want 400", code)
	}

	extra := map[string]any{"mcpMachines": []string{id}, "adminPassword": testAdminPassword}
	code, out = f.call(t, http.MethodPost, path, sess, body(extra))
	if code != http.StatusAccepted {
		t.Fatalf("setup with MCP = %d %v, want 202", code, out)
	}
	f.waitJob(t, id, fmt.Sprint(out["jobId"]))
	keys := f.mcpKeys()
	pc := f.machine(t, id)
	if len(keys) != 1 || keys[0].ID != pc.MCPKeyID || keys[0].Name != "opencode on "+pc.Name ||
		len(keys[0].Machines) != 1 || keys[0].Machines[0] != id {
		t.Fatalf("keys = %+v, machine key id %q", keys, pc.MCPKeyID)
	}
	first := keys[0].ID
	// The PC detail says which PCs its opencode may use (ids, never the key).
	_, detail := f.call(t, http.MethodGet, "/api/machines/"+id, testToken, nil)
	if got := fmt.Sprint(detail["machine"].(map[string]any)["mcpMachines"]); got != "["+id+"]" {
		t.Fatalf("detail mcpMachines = %s, want [%s]", got, id)
	}

	// Setup again replaces the PC's key; it never piles up keys.
	code, out = f.call(t, http.MethodPost, path, testToken, body(pcs))
	if code != http.StatusAccepted {
		t.Fatalf("second setup = %d %v", code, out)
	}
	f.waitJob(t, id, fmt.Sprint(out["jobId"]))
	keys = f.mcpKeys()
	if len(keys) != 1 || keys[0].ID == first || f.machine(t, id).MCPKeyID != keys[0].ID ||
		keys[0].Name != "opencode on "+pc.Name {
		t.Fatalf("after the second setup keys = %+v", keys)
	}

	// An empty list takes the access away (no password needed, MCP may be off).
	f.setMCP(t, false)
	code, out = f.call(t, http.MethodPost, path, testToken, body(map[string]any{"mcpMachines": []string{}}))
	if code != http.StatusAccepted {
		t.Fatalf("remove = %d %v", code, out)
	}
	f.waitJob(t, id, fmt.Sprint(out["jobId"]))
	if len(f.mcpKeys()) != 0 || f.machine(t, id).MCPKeyID != "" {
		t.Fatalf("after remove keys = %+v, machine key id %q", f.mcpKeys(), f.machine(t, id).MCPKeyID)
	}

	// No answer ever carries a key.
	_, pcOut := f.call(t, http.MethodGet, "/api/machines/"+id, testToken, nil)
	if raw, _ := json.Marshal(pcOut); strings.Contains(string(raw), "gpm_") {
		t.Fatalf("PC detail carries a key: %s", raw)
	}
}

// A busy PC (409) keeps its old key and gets no new one.
func TestSetupMCPBusyKeepsTheOldKey(t *testing.T) {
	f, id, ctl := newActionsFixture(t)
	f.setMCP(t, true)
	path := "/api/machines/" + id + "/actions/setup"
	b := map[string]any{"password": "long enough 1", "mcpMachines": []string{id}}
	code, out := f.call(t, http.MethodPost, path, testToken, b)
	if code != http.StatusAccepted {
		t.Fatalf("first = %d %v", code, out)
	}
	f.waitJob(t, id, fmt.Sprint(out["jobId"]))
	old := f.machine(t, id).MCPKeyID
	if old == "" {
		t.Fatal("first setup stored no key id")
	}

	if err := os.WriteFile(filepath.Join(ctl, "slow"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	running := f.startJob(t, "/api/machines/"+id+"/webui", map[string]any{"lan": false})
	code, out = f.call(t, http.MethodPost, path, testToken, b)
	if code != http.StatusConflict {
		t.Fatalf("setup on a busy PC = %d %v, want 409", code, out)
	}
	if keys := f.mcpKeys(); len(keys) != 1 || keys[0].ID != old || f.machine(t, id).MCPKeyID != old {
		t.Fatalf("after 409 keys = %+v, machine key %q, want only %s", keys, f.machine(t, id).MCPKeyID, old)
	}
	f.waitJob(t, id, running)
}

// Set up DSH gives dsh on the PC its own MCP key ("dsh on <PC>") under the
// same rules, next to opencode's; Disconnect and removing the PC delete it.
func TestDSHSetupGivesTheRemotePCs(t *testing.T) {
	f, id, _ := newActionsFixture(t)
	// No network in tests: the fake PC has no dsh, and its curl fails, so the
	// install step ends at once. This test is about GoProxy's keys.
	if err := os.WriteFile(filepath.Join(f.ssh.Bin, "curl"), []byte("#!/bin/sh\nexit 7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := "/api/machines/" + id + "/actions/dsh-setup"
	pcs := map[string]any{"mcpMachines": []string{id}}
	if code, out := f.call(t, http.MethodPost, path, testToken, pcs); code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "MCP") {
		t.Fatalf("MCP off = %d %v, want 400 about MCP", code, out)
	}
	f.setMCP(t, true)
	sess := f.passwordLogin(t)
	f.clock.Advance(11 * time.Minute)
	if code, out := f.call(t, http.MethodPost, path, sess, pcs); code != http.StatusUnauthorized || out["error"] != "password required" {
		t.Fatalf("stale session = %d %v", code, out)
	}
	code, out := f.call(t, http.MethodPost, path, sess, map[string]any{"mcpMachines": []string{id}, "adminPassword": testAdminPassword})
	if code != http.StatusAccepted {
		t.Fatalf("dsh-setup with MCP = %d %v", code, out)
	}
	f.waitJob(t, id, fmt.Sprint(out["jobId"]))
	pc := f.machine(t, id)
	keys := f.mcpKeys()
	if len(keys) != 1 || keys[0].ID != pc.DSHMCPKeyID || keys[0].Name != "dsh on "+pc.Name || pc.MCPKeyID != "" {
		t.Fatalf("keys %+v, dsh key %q, opencode key %q", keys, pc.DSHMCPKeyID, pc.MCPKeyID)
	}
	_, detail := f.call(t, http.MethodGet, "/api/machines/"+id, testToken, nil)
	if got := fmt.Sprint(detail["machine"].(map[string]any)["dshMCPMachines"]); got != "["+id+"]" {
		t.Fatalf("detail dshMCPMachines = %s", got)
	}
	code, out = f.call(t, http.MethodPost, "/api/machines/"+id+"/actions/dsh-disconnect", testToken, nil)
	if code != http.StatusAccepted {
		t.Fatalf("dsh-disconnect = %d %v", code, out)
	}
	f.waitJob(t, id, fmt.Sprint(out["jobId"]))
	if len(f.mcpKeys()) != 0 || f.machine(t, id).DSHMCPKeyID != "" {
		t.Fatalf("after disconnect keys %+v", f.mcpKeys())
	}

	// Removing the PC deletes its own keys.
	code, out = f.call(t, http.MethodPost, path, testToken, pcs)
	if code != http.StatusAccepted {
		t.Fatalf("dsh-setup again = %d %v", code, out)
	}
	f.waitJob(t, id, fmt.Sprint(out["jobId"]))
	if len(f.mcpKeys()) != 1 {
		t.Fatalf("keys %+v", f.mcpKeys())
	}
	if code, _ := f.call(t, http.MethodDelete, "/api/machines/"+id, testToken, nil); code != http.StatusNoContent {
		t.Fatalf("remove = %d", code)
	}
	if len(f.mcpKeys()) != 0 {
		t.Fatalf("the removed PC's key stayed: %+v", f.mcpKeys())
	}
}

// Setup OpenCode and Set up DSH can give the PC a key for all PCs
// (mcpAllMachines), shown in the PC JSON; never together with mcpMachines.
func TestSetupAllMachines(t *testing.T) {
	f, id, _ := newActionsFixture(t)
	if err := os.WriteFile(filepath.Join(f.ssh.Bin, "curl"), []byte("#!/bin/sh\nexit 7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.setMCP(t, true)
	setup := "/api/machines/" + id + "/actions/setup"
	dsh := "/api/machines/" + id + "/actions/dsh-setup"
	for _, p := range []string{setup, dsh} {
		code, out := f.call(t, http.MethodPost, p, testToken, map[string]any{"password": "long enough 1", "mcpAllMachines": true, "mcpMachines": []string{id}})
		if code != http.StatusBadRequest {
			t.Fatalf("%s with both = %d %v, want 400", p, code, out)
		}
	}
	if len(f.mcpKeys()) != 0 {
		t.Fatal("a key was made for a refused request")
	}
	sess := f.passwordLogin(t)
	f.clock.Advance(11 * time.Minute)
	if code, out := f.call(t, http.MethodPost, setup, sess, map[string]any{"password": "long enough 1", "mcpAllMachines": true}); code != http.StatusUnauthorized {
		t.Fatalf("stale session = %d %v, want 401", code, out)
	}

	code, out := f.call(t, http.MethodPost, setup, testToken, map[string]any{"password": "long enough 1", "port": 49374, "mcpAllMachines": true})
	if code != http.StatusAccepted {
		t.Fatalf("setup = %d %v", code, out)
	}
	f.waitJob(t, id, fmt.Sprint(out["jobId"]))
	code, out = f.call(t, http.MethodPost, dsh, testToken, map[string]any{"mcpAllMachines": true})
	if code != http.StatusAccepted {
		t.Fatalf("dsh-setup = %d %v", code, out)
	}
	f.waitJob(t, id, fmt.Sprint(out["jobId"]))
	pc := f.machine(t, id)
	for _, k := range f.mcpKeys() {
		if (k.ID == pc.MCPKeyID || k.ID == pc.DSHMCPKeyID) && (!k.AllMachines || len(k.Machines) != 0) {
			t.Fatalf("key %+v is not an all-PCs key", k)
		}
	}
	if len(f.mcpKeys()) != 2 || pc.MCPKeyID == "" || pc.DSHMCPKeyID == "" {
		t.Fatalf("keys %+v, machine %q %q", f.mcpKeys(), pc.MCPKeyID, pc.DSHMCPKeyID)
	}
	_, detail := f.call(t, http.MethodGet, "/api/machines/"+id, testToken, nil)
	m := detail["machine"].(map[string]any)
	if m["mcpAllMachines"] != true || m["dshMCPAllMachines"] != true || m["mcpMachines"] != nil || m["dshMCPMachines"] != nil {
		t.Fatalf("PC JSON: mcpAllMachines=%v dshMCPAllMachines=%v mcpMachines=%v dshMCPMachines=%v",
			m["mcpAllMachines"], m["dshMCPAllMachines"], m["mcpMachines"], m["dshMCPMachines"])
	}
	_, list := f.call(t, http.MethodGet, "/api/machines", testToken, nil)
	if ms, _ := list["machines"].([]any); len(ms) != 1 || ms[0].(map[string]any)["mcpAllMachines"] != true {
		t.Fatalf("GET /api/machines = %v", list["machines"])
	}

	// mcpMachines: [] still takes the access away.
	code, out = f.call(t, http.MethodPost, setup, testToken, map[string]any{"password": "long enough 1", "mcpMachines": []string{}})
	if code != http.StatusAccepted {
		t.Fatalf("remove = %d %v", code, out)
	}
	f.waitJob(t, id, fmt.Sprint(out["jobId"]))
	if f.machine(t, id).MCPKeyID != "" || len(f.mcpKeys()) != 1 {
		t.Fatalf("after remove keys %+v", f.mcpKeys())
	}
}

// A PC whose DSH web settings replace GoProxy's provider says so in the PC
// JSON and in GET /dsh after a check.
func TestDSHOverriddenInAPI(t *testing.T) {
	f, id, _ := newActionsFixture(t)
	dir := filepath.Join(f.ssh.Home, ".dsh", "profiles", "web")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	patch := "- id: llm-pi-ai\n  config:\n    providers:\n      goproxy:\n        api: anthropic-messages\n"
	if err := os.WriteFile(filepath.Join(dir, "cordis.patch.yml"), []byte(patch), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := f.call(t, http.MethodPost, "/api/machines/"+id+"/check", testToken, nil); code != http.StatusOK {
		t.Fatalf("check = %d %v", code, out)
	}
	_, detail := f.call(t, http.MethodGet, "/api/machines/"+id, testToken, nil)
	st := detail["machine"].(map[string]any)["status"].(map[string]any)
	if st["dshOverridden"] != true {
		t.Fatalf("status = %v", st)
	}
	if _, d := f.call(t, http.MethodGet, "/api/machines/"+id+"/dsh", testToken, nil); d["overridden"] != true {
		t.Fatalf("GET /dsh = %v", d)
	}
}
