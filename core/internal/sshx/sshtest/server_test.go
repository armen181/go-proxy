//go:build !windows

package sshtest

import (
	"bufio"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/crypto/ssh"
)

// A command that outlives the server writes into the home folder while the
// test's clean-up removes it ("directory not empty"; a shell saves its history
// when it ends).
func TestCloseWaitsForRunningCommands(t *testing.T) {
	s := Start(t, Options{Password: "test-pass"})
	c, err := ssh.Dial("tcp", s.Addr, &ssh.ClientConfig{
		User: "pcuser", Auth: []ssh.AuthMethod{ssh.Password("test-pass")},
		HostKeyCallback: ssh.FixedHostKey(s.HostKey),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	var pids []int
	for range 4 {
		sess, err := c.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		out, err := sess.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := sess.Start("echo $$; exec sleep 60"); err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(out).ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	s.close()
	for _, pid := range pids {
		if err := syscall.Kill(pid, 0); err == nil {
			t.Errorf("process %d still runs after close", pid)
		}
	}
}
