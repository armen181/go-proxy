package admin

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
)

// addPC adds a second confirmed PC with GoProxy's key installed.
func (f *mcpFixture) addPC(name string) string {
	f.t.Helper()
	srv := sshtest.Start(f.t, sshtest.Options{Password: testMachinePassword})
	host, portStr, _ := net.SplitHostPort(srv.Addr)
	port, _ := strconv.Atoi(portStr)
	v, err := f.svc.Add(context.Background(), name, host, port, "alice")
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.svc.ConfirmHostKey(v.ID, v.PendingKey.Fingerprint); err != nil {
		f.t.Fatal(err)
	}
	if err := f.svc.InstallKey(context.Background(), v.ID, testMachinePassword); err != nil {
		f.t.Fatal(err)
	}
	return v.ID
}

// grant gives the key a temporary SSH login on the PC, as get_ssh_access does.
func (f *mcpFixture) grant(keyID, pc string) {
	f.t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		f.t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		f.t.Fatal(err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))
	if _, err := f.svc.GrantAccess(context.Background(), pc, machines.Actor{ID: keyID, Name: "k"}, line, time.Hour); err != nil {
		f.t.Fatalf("grant on %s: %v", pc, err)
	}
}

func (f *mcpFixture) keyByID(id string) (all bool, pcs []string) {
	for _, k := range f.keys() {
		if k.ID == id {
			return k.AllMachines, k.Machines
		}
	}
	f.t.Fatalf("key %s not found", id)
	return false, nil
}

// A key for all PCs: made with the password, shown in GET /api/mcp, never
// together with a PC list.
func TestMCPAllMachinesCreate(t *testing.T) {
	f := newMCPFixture(t)
	if code, _, raw := f.do(http.MethodPost, "/api/mcp/keys", testToken,
		map[string]any{"name": "both", "allMachines": true, "machines": []string{f.pc}}); code != http.StatusBadRequest {
		t.Fatalf("allMachines with a list = %d %s, want 400", code, raw)
	}
	sess := f.session()
	f.clock.Advance(11 * time.Minute)
	if code, _, _ := f.do(http.MethodPost, "/api/mcp/keys", sess, map[string]any{"name": "everywhere", "allMachines": true}); code != http.StatusUnauthorized {
		t.Fatalf("stale session = %d, want 401", code)
	}
	code, out, raw := f.do(http.MethodPost, "/api/mcp/keys", sess,
		map[string]any{"name": "everywhere", "allMachines": true, "password": testAdminPassword})
	if code != http.StatusCreated || out["allMachines"] != true {
		t.Fatalf("create = %d %s", code, raw)
	}
	id := out["id"].(string)
	if all, pcs := f.keyByID(id); !all || len(pcs) != 0 {
		t.Fatalf("stored all=%v pcs=%v", all, pcs)
	}
	_, state, _ := f.do(http.MethodGet, "/api/mcp", testToken, nil)
	keys, _ := state["keys"].([]any)
	if len(keys) != 1 || keys[0].(map[string]any)["allMachines"] != true {
		t.Fatalf("GET /api/mcp keys = %v", keys)
	}
}

// Turning allMachines on needs the password; turning it off needs none, and it
// ends the key's SSH access on every PC the new list leaves out.
func TestMCPAllMachinesPatch(t *testing.T) {
	f := newMCPFixture(t)
	second := f.addPC("Second")
	_, out, _ := f.do(http.MethodPost, "/api/mcp/keys", testToken, map[string]any{"name": "laptop", "machines": []string{f.pc}})
	id := out["id"].(string)
	path := "/api/mcp/keys/" + id

	sess := f.session()
	f.clock.Advance(11 * time.Minute)
	if code, _, _ := f.do(http.MethodPatch, path, sess, map[string]any{"allMachines": true}); code != http.StatusUnauthorized {
		t.Fatalf("turn on, stale session = %d, want 401", code)
	}
	if all, _ := f.keyByID(id); all {
		t.Fatal("turned on without the password")
	}
	if code, _, raw := f.do(http.MethodPatch, path, sess, map[string]any{"allMachines": true, "machines": []string{f.pc}, "password": testAdminPassword}); code != http.StatusBadRequest {
		t.Fatalf("allMachines with a list = %d %s, want 400", code, raw)
	}
	code, out, raw := f.do(http.MethodPatch, path, sess, map[string]any{"allMachines": true, "password": testAdminPassword})
	if code != http.StatusOK || out["allMachines"] != true {
		t.Fatalf("turn on = %d %s", code, raw)
	}
	if all, pcs := f.keyByID(id); !all || len(pcs) != 0 {
		t.Fatalf("after turn on all=%v pcs=%v", all, pcs)
	}
	// A PC list on an all-PCs key without turning it off is refused.
	if code, _, _ := f.do(http.MethodPatch, path, testToken, map[string]any{"machines": []string{f.pc}}); code != http.StatusBadRequest {
		t.Fatalf("list on an all-PCs key = %d, want 400", code)
	}

	// SSH access on both PCs, then back to a list with only the second PC.
	f.grant(id, f.pc)
	f.grant(id, second)
	if n := f.svc.ActiveGrants(id); n != 2 {
		t.Fatalf("grants = %d, want 2", n)
	}
	f.clock.Advance(time.Hour)
	code, out, raw = f.do(http.MethodPatch, path, sess, map[string]any{"allMachines": false, "machines": []string{second}})
	if code != http.StatusOK || out["allMachines"] == true {
		t.Fatalf("turn off, stale session = %d %s, want 200", code, raw)
	}
	if all, pcs := f.keyByID(id); all || len(pcs) != 1 || pcs[0] != second {
		t.Fatalf("after turn off all=%v pcs=%v", all, pcs)
	}
	if n := f.svc.ActiveGrants(id); n != 1 {
		t.Fatalf("grants after narrowing = %d, want 1 (the second PC's)", n)
	}
	// Off without a list leaves no PC; the last access goes too.
	f.do(http.MethodPatch, path, testToken, map[string]any{"allMachines": true, "password": testAdminPassword})
	if code, _, _ := f.do(http.MethodPatch, path, testToken, map[string]any{"allMachines": false}); code != http.StatusOK {
		t.Fatalf("turn off without a list = %d", code)
	}
	if all, pcs := f.keyByID(id); all || len(pcs) != 0 || f.svc.ActiveGrants(id) != 0 {
		t.Fatalf("after off: all=%v pcs=%v grants=%d", all, pcs, f.svc.ActiveGrants(id))
	}
}
