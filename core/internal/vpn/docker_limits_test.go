package vpn

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// At a stop all tunnels go with one command that has a time limit: a Docker
// that hangs must not hold up what is saved afterwards.
func TestCloseRemovesAllTunnelsAtOnce(t *testing.T) {
	m := NewDockerManager(t.TempDir(), nil)
	var calls [][]string
	limited := false
	m.SetExecFn(func(ctx context.Context, args ...string) ([]byte, error) {
		calls = append(calls, args)
		_, limited = ctx.Deadline()
		return nil, nil
	})
	m.Close()
	if len(calls) != 0 {
		t.Errorf("without tunnels docker ran: %v", calls)
	}
	m.status = map[string]*Status{"a": {}}
	m.Close()
	if want := [][]string{{"rm", "-f", containerNameFor("a")}}; !reflect.DeepEqual(calls, want) || !limited {
		t.Errorf("docker ran %v (limited: %v), want %v", calls, limited, want)
	}
}

// A docker command without a limit of its own gets one, and what it leaves
// behind does not hold the caller.
func TestHangingDockerIsGivenUp(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nsleep 6 &\nwait\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	oldMax, oldWait := dockerExecMax, dockerWaitDelay
	dockerExecMax, dockerWaitDelay = 100*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { dockerExecMax, dockerWaitDelay = oldMax, oldWait })
	start := time.Now()
	if _, err := NewDockerManager(t.TempDir(), nil).dockerExec(context.Background(), "ps"); err == nil {
		t.Error("no error")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("took %s", d)
	}
}
