//go:build !windows

package sshx

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
)

func dialThrough(t *testing.T, addr string, hostKeyLine string) *Client {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portStr)
	c, err := Dial(context.Background(), Target{IP: net.ParseIP(host), Port: port, User: "alice", HostKey: hostKeyLine}, ssh.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// A PC that sleeps or drops off the Wi-Fi never answers: the time limit must
// still end the run, or the PC stays "busy" until TCP gives up.
func TestRunTimeoutWhenPCVanishes(t *testing.T) {
	s := sshtest.Start(t, sshtest.Options{Password: "pw"})
	ip, port := serverAddr(t, s)
	_, line, err := ProbeHostKey(context.Background(), ip, port)
	if err != nil {
		t.Fatal(err)
	}
	p := sshtest.NewProxy(t, s.Addr)
	c := dialThrough(t, p.Addr, line)
	if _, err := c.Run(context.Background(), "true\n"); err != nil {
		t.Fatal(err)
	}
	p.Freeze()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := c.Run(ctx, "echo hi\n"); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want deadline exceeded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run still blocked 5 s after its 500 ms limit")
	}
}

// A PC must not be able to fill GoProxy's memory.
func TestRunStopsHugeOutput(t *testing.T) {
	s := sshtest.Start(t, sshtest.Options{Password: "pw"})
	ip, port := serverAddr(t, s)
	_, line, _ := ProbeHostKey(context.Background(), ip, port)
	c := dialThrough(t, net.JoinHostPort(ip.String(), strconv.Itoa(port)), line)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := c.Run(ctx, "yes goproxy | head -c 20000000\n")
	if !errors.Is(err, ErrOutputTooLarge) {
		t.Fatalf("err = %v, want ErrOutputTooLarge", err)
	}
	if n := len(res.Stdout) + len(res.Stderr); n > maxOutput {
		t.Fatalf("kept %d bytes, limit is %d", n, maxOutput)
	}
}

func TestRunStreamCutsLongLines(t *testing.T) {
	s := sshtest.Start(t, sshtest.Options{Password: "pw"})
	ip, port := serverAddr(t, s)
	_, line, _ := ProbeHostKey(context.Background(), ip, port)
	c := dialThrough(t, net.JoinHostPort(ip.String(), strconv.Itoa(port)), line)
	var lines []string
	_, err := c.RunStream(context.Background(), "head -c 200000 /dev/zero | tr '\\0' 'x'; echo; echo next\n", func(_ bool, l string) { lines = append(lines, l) })
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 || lines[1] != "next" || len(lines[0]) > maxLine+8 || !strings.HasPrefix(lines[0], "xxx") {
		t.Fatalf("lines = %d, first len %d, second %q", len(lines), len(lines[0]), lines[len(lines)-1])
	}
}
