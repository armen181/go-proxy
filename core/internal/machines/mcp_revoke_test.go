//go:build !windows

package machines

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func keyLines(t *testing.T, f *fixture) (ours, all int) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.srv.Home, ".ssh", "authorized_keys"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(raw), " goproxy-mcp:"), strings.Count(string(raw), "\n")
}

func waitNoTemporaryLines(t *testing.T, f *fixture) {
	t.Helper()
	for range 100 {
		if n, _ := keyLines(t, f); n == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	n, _ := keyLines(t, f)
	t.Fatalf("%d temporary logins stay on the PC", n)
}

// Taking access away at any moment of making it leaves no login behind.
func TestRevokeWhileAccessIsBeingMade(t *testing.T) {
	for i := range 12 {
		f, v := mcpFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := f.svc.GrantAccess(ctx, v.ID, testActor, ed25519Line(t, "x"), time.Hour)
			done <- err
		}()
		time.Sleep(time.Duration(i*8) * time.Millisecond)
		cancel() // what EndCalls does
		f.svc.RevokeAccess(testActor.ID)
		<-done
		waitNoTemporaryLines(t, f)
		if n := f.svc.ActiveGrants(testActor.ID); n != 0 {
			t.Fatalf("%d grants still tracked", n)
		}
	}
}

// Removing a PC together with GoProxy's key takes the temporary logins with it:
// afterwards GoProxy has no way in to do it.
func TestRemovePCTakesTemporaryLogins(t *testing.T) {
	for _, removeKey := range []bool{true, false} {
		f, v := mcpFixture(t)
		if _, err := f.svc.GrantAccess(context.Background(), v.ID, testActor, ed25519Line(t, "x"), time.Hour); err != nil {
			t.Fatal(err)
		}
		if err := f.svc.Remove(context.Background(), v.ID, removeKey); err != nil {
			t.Fatal(err)
		}
		waitNoTemporaryLines(t, f)
		want := 1 // GoProxy's own key
		if removeKey {
			want = 0
		}
		if _, all := keyLines(t, f); all != want {
			t.Errorf("removeKey %v: %d lines left, want %d", removeKey, all, want)
		}
	}
}

// A PC that is off when access is taken away is tried again.
func TestRevokeTriesAgainWhenThePCWasOff(t *testing.T) {
	f, v := mcpFixture(t)
	f.svc.grants.retry = 100 * time.Millisecond
	if _, err := f.svc.GrantAccess(context.Background(), v.ID, testActor, ed25519Line(t, "x"), time.Hour); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.srv.Home, ".ssh")
	if err := os.Rename(dir, dir+".away"); err != nil { // nobody can log in
		t.Fatal(err)
	}
	f.svc.RevokeAccess(testActor.ID)
	time.Sleep(400 * time.Millisecond)
	if err := os.Rename(dir+".away", dir); err != nil {
		t.Fatal(err)
	}
	waitNoTemporaryLines(t, f)
}

// authorized_keys as a symlink into a dotfiles folder stays one.
func TestAccessKeepsASymlinkedKeyFile(t *testing.T) {
	f, v := mcpFixture(t)
	ak := filepath.Join(f.srv.Home, ".ssh", "authorized_keys")
	target := filepath.Join(f.srv.Home, "dotfiles-keys")
	if err := os.Rename(ak, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, ak); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.GrantAccess(context.Background(), v.ID, testActor, ed25519Line(t, "x"), time.Hour); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(ak); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the symlink was replaced (%v)", err)
	}
	if n, _ := keyLines(t, f); n != 1 {
		t.Errorf("%d temporary lines, want 1", n)
	}
}

// A PC takes at most ten temporary logins, and a command that cannot be passed
// to a shell is refused with a reason.
func TestAccessAndCommandLimits(t *testing.T) {
	f, v := mcpFixture(t)
	ctx := context.Background()
	for range maxGrantsPerPC {
		if _, err := f.svc.GrantAccess(ctx, v.ID, testActor, ed25519Line(t, "x"), time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.svc.GrantAccess(ctx, v.ID, testActor, ed25519Line(t, "x"), time.Hour); err == nil || !strings.Contains(err.Error(), "temporary logins") {
		t.Errorf("one login more than allowed: %v", err)
	}
	if _, err := f.svc.RunCommand(ctx, v.ID, testActor, "true "+strings.Repeat("a", maxCommandLen), time.Second); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("long command: %v", err)
	}
	longest := "echo ok #" + strings.Repeat("a", maxCommandLen-9)
	if res, err := f.svc.RunCommand(ctx, v.ID, testActor, longest, 10*time.Second); err != nil || res.Stdout != "ok\n" {
		t.Errorf("longest command: %v, %q, %q", err, res.Stdout, res.Stderr)
	}
}

// Revoking finds the logins from before a GoProxy restart too, also when there
// are newer ones on the same PC, and leaves the other keys' logins alone.
func TestRevokeFindsLoginsFromBeforeARestart(t *testing.T) {
	f, v := mcpFixture(t)
	grant := func(by Actor) {
		t.Helper()
		if _, err := f.svc.GrantAccess(context.Background(), v.ID, by, ed25519Line(t, "x"), time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	other := Actor{ID: "other", Name: "other"}
	grant(testActor)
	grant(other)
	f.svc = New(Options{Live: f.live}) // the restart
	grant(testActor)
	f.svc.RevokeAccess(testActor.ID)
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		keys := f.authorizedKeys(t)
		if strings.Count(keys, ":"+other.ID+"\n") != 1 {
			t.Fatalf("another key's login was removed:\n%s", keys)
		}
		n := strings.Count(keys, ":"+testActor.ID+"\n")
		if n == 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("%d logins of the revoked key stay", n)
		}
	}
}

// removals counts the removal jobs of a PC that ended or failed once.
func removals(f *fixture, id string) (n int) {
	for _, a := range f.svc.Activity(id) {
		if a.Action == "SSH access removed" {
			n++
		}
	}
	return n
}

// Without GoProxy's key nobody can log in any more: a removal job would try,
// and fail, every minute for hours.
func TestRemovingThePCWithItsKeyLeavesNoJob(t *testing.T) {
	f, v := mcpFixture(t)
	if _, err := f.svc.GrantAccess(context.Background(), v.ID, testActor, ed25519Line(t, "x"), time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Remove(context.Background(), v.ID, true); err != nil {
		t.Fatal(err)
	}
	waitNoTemporaryLines(t, f)
	time.Sleep(500 * time.Millisecond)
	if n := removals(f, v.ID); n != 0 {
		t.Fatalf("a removal job ran after the key was gone: %+v", f.svc.Activity(v.ID))
	}
}

// Only a PC that can have a login is asked: in the first 8 hours after a start
// that is every PC, later only one with a login GoProxy knows about.
func TestRevokeAsksOnlyPCsThatCanHaveALogin(t *testing.T) {
	f, v := mcpFixture(t)
	f.svc.started = time.Now().Add(-MaxAccessDuration - time.Minute)
	before := len(f.srv.Commands())
	f.svc.RevokeAccess(testActor.ID)
	f.svc.RevokeAccess("")
	time.Sleep(500 * time.Millisecond)
	if n := len(f.srv.Commands()) - before; n != 0 || removals(f, v.ID) != 0 {
		t.Fatalf("%d commands on a PC without a login", n)
	}
	if _, err := f.svc.GrantAccess(context.Background(), v.ID, testActor, ed25519Line(t, "x"), time.Hour); err != nil {
		t.Fatal(err)
	}
	f.svc.RevokeAccess("")
	waitNoTemporaryLines(t, f)
}
