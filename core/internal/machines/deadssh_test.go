//go:build !windows

package machines

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
)

func setFor(t *testing.T, p *time.Duration, v time.Duration) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// echoServer answers with what it gets.
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	return ln.Addr().String()
}

func usePort(t *testing.T, af *actFixture, addr string) {
	t.Helper()
	port := int(netip.MustParseAddrPort(addr).Port())
	if err := af.svc.updateMachine(af.machineID, func(m *config.Machine) { m.Port = port }); err != nil {
		t.Fatal(err)
	}
}

// The PC slept or changed its network: the old SSH connection is dead without
// a word. Open DSH and the PC's apps get a new one instead of waiting forever,
// and what still hangs on the old one ends.
func TestTunnelAfterThePCSlept(t *testing.T) {
	setFor(t, &dshOpenWait, 200*time.Millisecond)
	setFor(t, &dshAliveWait, 200*time.Millisecond)
	af := newDSHFixture(t)
	web := echoServer(t)
	px := sshtest.NewProxy(t, af.srv.Addr)
	usePort(t, af, px.Addr)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hanging, err := af.svc.DSHDial(ctx, af.machineID, web)
	if err != nil {
		t.Fatal(err)
	}
	defer hanging.Close()
	px.Freeze()
	usePort(t, af, af.srv.Addr) // for new connections the PC is back

	c, err := af.svc.DSHDial(ctx, af.machineID, web)
	if err != nil {
		t.Fatalf("with the PC back: %v", err)
	}
	defer c.Close()
	_, _ = io.WriteString(c, "x")
	if _, err := io.ReadFull(c, make([]byte, 1)); err != nil {
		t.Errorf("the new connection: %v", err)
	}
	ended := make(chan error, 1)
	go func() { _, err := hanging.Read(make([]byte, 1)); ended <- err }()
	select {
	case <-ended:
	case <-time.After(3 * time.Second):
		t.Error("the old connection still hangs")
	}
}

// Nobody opens a new page: the check in the background finds the dead
// connection, and an open page notices it and connects again.
func TestDeadTunnelIsFoundInTheBackground(t *testing.T) {
	setFor(t, &dshTunnelSweep, 50*time.Millisecond)
	setFor(t, &dshAliveWait, 200*time.Millisecond)
	af := newDSHFixture(t)
	px := sshtest.NewProxy(t, af.srv.Addr)
	usePort(t, af, px.Addr)
	c, err := af.svc.DSHDial(context.Background(), af.machineID, echoServer(t))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	time.Sleep(300 * time.Millisecond) // some checks of a connection that is fine
	_, _ = io.WriteString(c, "x")
	if _, err := io.ReadFull(c, make([]byte, 1)); err != nil {
		t.Fatalf("a good connection was closed: %v", err)
	}
	px.Freeze()
	ended := make(chan error, 1)
	go func() { _, err := c.Read(make([]byte, 1)); ended <- err }()
	select {
	case <-ended:
	case <-time.After(3 * time.Second):
		t.Error("the connection still hangs")
	}
}

// An app that does not answer is not the PC's fault: the connection, which
// others use, stays.
func TestSilentAppKeepsTheTunnel(t *testing.T) {
	setFor(t, &dshOpenWait, 200*time.Millisecond)
	af := newDSHFixture(t)
	web := echoServer(t)
	good, err := af.svc.DSHDial(context.Background(), af.machineID, web)
	if err != nil {
		t.Fatal(err)
	}
	defer good.Close()
	hold := make(chan struct{})
	defer close(hold)
	wait := func(addr string) {
		if addr != web {
			<-hold
		}
	}
	af.srv.Forwarding.Store(&wait)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := af.svc.dialFrom(ctx, af.machineID, af.machineID, "127.0.0.1:9"); !errors.Is(err, ErrAppDown) {
		t.Errorf("err = %v", err)
	}
	_, _ = io.WriteString(good, "x")
	if _, err := io.ReadFull(good, make([]byte, 1)); err != nil {
		t.Errorf("the other connection: %v", err)
	}
}

// A connection that was replaced once is still closed when nobody uses it.
func TestReplacedTunnelClosesWhenIdle(t *testing.T) {
	setFor(t, &dshTunnelIdle, 50*time.Millisecond)
	setFor(t, &dshTunnelSweep, 150*time.Millisecond)
	af := newDSHFixture(t)
	web := echoServer(t)
	tun := af.svc.tunnel(af.machineID)
	for i := range 2 {
		c, err := af.svc.DSHDial(context.Background(), af.machineID, web)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.Close()
		if i == 0 {
			tun.mu.Lock()
			_ = tun.c.Close()
			tun.mu.Unlock()
		}
	}
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		tun.mu.Lock()
		closed := tun.c == nil
		tun.mu.Unlock()
		if closed {
			return
		}
		if time.Now().After(end) {
			t.Fatal("the unused connection stays open")
		}
	}
}

// A job start that waits behind a PC that hangs ends with its caller.
func TestJobStartWaitsNoLongerThanItsCaller(t *testing.T) {
	af := newDSHFixture(t)
	defer af.svc.jobLocks.lock(af.machineID)()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := af.svc.StartRemoteJob(ctx, af.machineID, Actor{ID: "k", Name: "key"}, JobSpec{Command: "true"})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("still waiting")
	}
}
