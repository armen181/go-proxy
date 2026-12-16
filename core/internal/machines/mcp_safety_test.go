//go:build !windows

package machines

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
)

var testActor = Actor{ID: "tester", Name: "tester"}

// hangupFixture is mcpFixture on a server that, like a real sshd, does not
// stop a command when the connection closes.
func hangupFixture(t *testing.T) (*fixture, View) {
	t.Helper()
	f := newFixture(t, sshtest.Options{Password: testPassword, RealHangup: true}, nil)
	v := f.addAndConfirm(t)
	if err := f.svc.InstallKey(context.Background(), v.ID, testPassword); err != nil {
		t.Fatalf("InstallKey: %v", err)
	}
	return f, v
}

// "Stopped" must be true on the PC: the command and its children end after a
// timeout and after a cancel, also when they ignore a polite signal.
func TestStoppedCommandsReallyStop(t *testing.T) {
	for name, how := range map[string]struct {
		cancel bool
		prefix string
	}{"timeout": {}, "cancel": {cancel: true}, "ignores TERM": {prefix: "trap '' TERM; "}} {
		t.Run(name, func(t *testing.T) {
			f, v := hangupFixture(t)
			beat := filepath.Join(f.srv.Home, "beat")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			timeout := time.Second
			if how.cancel {
				timeout = time.Minute
				time.AfterFunc(time.Second, cancel)
			}
			cmd := how.prefix + `(i=0; while [ $i -lt 200 ]; do echo x >> "$HOME/beat"; sleep 0.1; i=$((i+1)); done)`
			if _, err := f.svc.RunCommand(ctx, v.ID, testActor, cmd, timeout); err == nil {
				t.Fatal("no error for a stopped command")
			}
			size := func() int64 {
				fi, err := os.Stat(beat)
				if err != nil {
					t.Fatal(err)
				}
				return fi.Size()
			}
			deadline := time.Now().Add(8 * time.Second)
			for {
				a := size()
				time.Sleep(700 * time.Millisecond)
				if size() == a {
					return
				}
				if time.Now().After(deadline) {
					t.Fatal("the command keeps running on the PC")
				}
			}
		})
	}
}

// authorized_keys decides who can log in. Parallel commands and grants must
// never lose or cut a line of it.
func TestParallelAccessKeepsAuthorizedKeys(t *testing.T) {
	f, v := mcpFixture(t)
	ak := filepath.Join(f.srv.Home, ".ssh", "authorized_keys")
	raw, err := os.ReadFile(ak)
	if err != nil {
		t.Fatal(err)
	}
	var owner strings.Builder
	owner.Write(raw)
	for i := range 400 {
		fmt.Fprintf(&owner, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI%037d owner-%d\n", i, i)
	}
	expired := "restrict,pty ssh-ed25519 AAAA goproxy-mcp:old:1\n"
	if err := os.WriteFile(ak, []byte(owner.String()+expired), 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				_, _ = f.svc.RunCommand(context.Background(), v.ID, testActor, "true", 20*time.Second)
			} else {
				_, _ = f.svc.GrantAccess(context.Background(), v.ID, testActor, ed25519Line(t, "x"), time.Hour)
			}
		}()
	}
	wg.Wait()
	got, err := os.ReadFile(ak)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(got), owner.String()) {
		t.Fatalf("the owner's lines changed: %d bytes, had %d", len(got), owner.Len())
	}
	if n := strings.Count(string(got), " goproxy-mcp:"); n != 4 {
		t.Errorf("%d temporary lines, want the 4 new ones (and the expired one gone)", n)
	}
	left, _ := filepath.Glob(ak + ".goproxy*")
	if len(left) > 0 {
		t.Errorf("temporary files left: %v", left)
	}
}
