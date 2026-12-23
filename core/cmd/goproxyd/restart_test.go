package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestMain lets the test program play goproxyd: a restart replaces the whole
// process, so it cannot happen in the one that runs the tests.
func TestMain(m *testing.M) {
	switch os.Getenv("GOPROXYD_TEST") {
	case "restart":
		token := os.Getenv("GOPROXY_ADMIN_TOKEN")
		again := token != ""
		if !again {
			token, _ = readTokenFromStdin()
		}
		fmt.Println(os.Getpid(), os.Args[1:], token)
		if again {
			os.Exit(0)
		}
		fmt.Println("not restarted:", errors.Join(keepStdinToken(token), restartSelf()))
		os.Exit(3)
	case "daemon":
		// When the tests are cut off (their time limit), nothing else stops it.
		go func() {
			for parent := os.Getenv("GOPROXYD_TEST_PARENT"); parent == strconv.Itoa(os.Getppid()); time.Sleep(time.Second) {
			}
			os.Exit(4)
		}()
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// The new program is the same process with the same command line, and gets the
// admin token that came through stdin again.
func TestRestartSelf(t *testing.T) {
	cmd := exec.Command(os.Args[0], "--data-dir", "/x y")
	cmd.Env = append(os.Environ(), "GOPROXYD_TEST=restart")
	cmd.Stdin = strings.NewReader("sk-test-token\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want := fmt.Sprintf("%d [--data-dir /x y] sk-test-token\n", cmd.Process.Pid)
	if string(out) != want+want {
		t.Errorf("got\n%swant twice\n%s", out, want)
	}
}

// Without a program to start it must say so: goproxyd then ends with an error
// and systemd starts it.
func TestRestartSelfFails(t *testing.T) {
	dir := t.TempDir()
	bin := dir + "/goproxyd"
	raw, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, raw, 0o700); err != nil {
		t.Fatal(err)
	}
	// It waits for its token, and meanwhile the program is deleted.
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "GOPROXYD_TEST=restart")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(in, "sk-test-token")
	err = cmd.Wait()
	if cmd.ProcessState.ExitCode() != 3 || !strings.Contains(out.String(), "not restarted: ") {
		t.Errorf("%v, output %s", err, out.String())
	}
}
