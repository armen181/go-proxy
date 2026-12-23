//go:build !windows

package machines

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// grantOnThisPC runs the grant script with a temporary home folder and returns
// a function that opens a session the way sshd does: a new session (process
// group), the forced command, and the client's command in SSH_ORIGINAL_COMMAND.
func grantOnThisPC(t *testing.T, seconds int64) (home string, session func(command string) *exec.Cmd) {
	t.Helper()
	home = t.TempDir()
	env := append(os.Environ(), "HOME="+home, "SHELL=/bin/sh")
	typ, b64, err := parsePublicKey(ed25519Line(t, "x"))
	if err != nil {
		t.Fatal(err)
	}
	grant := exec.Command("sh", "-s")
	grant.Env, grant.Stdin = env, strings.NewReader(grantScriptForOwner(typ, b64, "abcd1234", "laptop", seconds))
	if out, err := grant.CombinedOutput(); err != nil {
		t.Fatalf("grant script: %v\n%s", err, out)
	}
	return home, func(command string) *exec.Cmd {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		t.Cleanup(cancel)
		c := exec.CommandContext(ctx, filepath.Join(home, ".ssh", "goproxy-mcp-abcd1234.sh"))
		c.Env = append(env, "SSH_ORIGINAL_COMMAND="+command)
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		return c
	}
}

// A command returns when it is done, not when the access ends: a helper that
// keeps the output open would let `ssh pc 'command'` hang for hours.
func TestGrantCommandReturnsAtOnce(t *testing.T) {
	_, session := grantOnThisPC(t, 3600)
	start := time.Now()
	out, err := session("echo hi; exit 3").CombinedOutput() // reads to the end of the output
	if code := exitCode(err); string(out) != "hi\n" || code != 3 {
		t.Fatalf("output %q, exit %d, want hi and 3", out, code)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("the command took %s", d)
	}
}

// A session ends together with the access, however late it was opened, and
// takes the command's children along. Afterwards nobody gets in.
func TestGrantSessionEndsWithTheAccess(t *testing.T) {
	home, session := grantOnThisPC(t, 3)
	ak, err := os.ReadFile(filepath.Join(home, ".ssh", "authorized_keys"))
	if err != nil {
		t.Fatal(err)
	}
	wrapper, err := os.ReadFile(filepath.Join(home, ".ssh", "goproxy-mcp-abcd1234.sh"))
	if err != nil {
		t.Fatal(err)
	}
	tag := regexp.MustCompile(`goproxy-mcp:abcd1234:(\d+):laptop`).FindSubmatch(ak)
	if tag == nil || !strings.Contains(string(wrapper), "\nGP_EXP="+string(tag[1])+"\n") {
		t.Fatalf("the wrapper does not end when the login does:\n%s\n%s", ak, wrapper)
	}
	time.Sleep(time.Second)
	start := time.Now()
	out, err := session("echo in; sleep 15; echo late").CombinedOutput()
	if d := time.Since(start); err == nil || string(out) != "in\n" || d > 8*time.Second {
		t.Fatalf("after %s: output %q, error %v; want it ended after about 2 s", d, out, err)
	}
	out, err = session("echo in").CombinedOutput()
	if exitCode(err) != 1 || !strings.Contains(string(out), "has expired") {
		t.Fatalf("login after the end: output %q, error %v", out, err)
	}
}

func exitCode(err error) int {
	if e, ok := err.(*exec.ExitError); ok {
		return e.ExitCode()
	}
	return 0
}
