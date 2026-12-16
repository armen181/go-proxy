//go:build !windows

package sshtest

import (
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
)

// Proxy forwards TCP to a test SSH server and can Freeze: after that, bytes
// no longer pass in either direction while both sockets stay open, like a PC
// that went to sleep or lost its Wi-Fi.
type Proxy struct {
	Addr   string
	ln     net.Listener
	frozen atomic.Bool
	gate   chan struct{}
	once   sync.Once
}

// NewProxy starts a proxy to target. It is closed with the test.
func NewProxy(t *testing.T, target string) *Proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{Addr: ln.Addr().String(), ln: ln, gate: make(chan struct{})}
	t.Cleanup(func() { _ = ln.Close(); p.Thaw() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", target)
			if err != nil {
				_ = c.Close()
				continue
			}
			t.Cleanup(func() { _ = c.Close(); _ = s.Close() })
			go p.pipe(s, c)
			go p.pipe(c, s)
		}
	}()
	return p
}

// Freeze stops all forwarding until Thaw.
func (p *Proxy) Freeze() { p.frozen.Store(true) }

// Thaw lets blocked copies end (used by the test cleanup).
func (p *Proxy) Thaw() { p.once.Do(func() { close(p.gate) }) }

func (p *Proxy) pipe(dst, src net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if p.frozen.Load() {
			<-p.gate // swallow everything from here on
			return
		}
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			if err == io.EOF {
				if tc, ok := dst.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
			}
			return
		}
	}
}
