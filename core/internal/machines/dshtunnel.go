package machines

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx"
)

// dshTunnel is the SSH connection GoProxy keeps to a PC while its dsh web UI
// is used through GoProxy (Open DSH). Connections to the web UI are forwarded
// over it, so the web UI can stay on the PC's loopback.
type dshTunnel struct {
	mu      sync.Mutex
	c       *sshx.Client
	active  int       // open forwarded connections
	last    time.Time // last dial or close
	sweeper bool      // a sweep goroutine runs for c
}

// The tunnel closes after dshTunnelIdle without use and without open
// connections, checked every dshTunnelSweep.
var (
	dshTunnelIdle  = 10 * time.Minute
	dshTunnelSweep = time.Minute
)

// tunnelConn counts an open forwarded connection until it is closed.
type tunnelConn struct {
	net.Conn
	once sync.Once
	t    *dshTunnel
}

func (c *tunnelConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() {
		c.t.mu.Lock()
		c.t.active--
		c.t.last = time.Now()
		c.t.mu.Unlock()
	})
	return err
}

func (s *Service) tunnel(id string) *dshTunnel {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tunnels == nil {
		s.tunnels = map[string]*dshTunnel{}
	}
	t := s.tunnels[id]
	if t == nil {
		t = &dshTunnel{}
		s.tunnels[id] = t
	}
	return t
}

// CloseDSHTunnel drops the PC's tunnel (the PC was removed, or its web UI
// stopped or moved). The next use opens a new one.
func (s *Service) CloseDSHTunnel(id string) {
	s.mu.Lock()
	t := s.tunnels[id]
	delete(s.tunnels, id)
	s.mu.Unlock()
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.c != nil {
		_ = t.c.Close()
		t.c = nil
	}
	t.mu.Unlock()
}

// DSHTarget is the host:port of the PC's dsh web UI as GoProxy set it up:
// what the last status check read from the PC, else what GoProxy would set.
func (s *Service) DSHTarget(ctx context.Context, id string) (string, error) {
	m, err := s.findOrErr(id)
	if err != nil {
		return "", err
	}
	if st, ok := s.lastStatus(id); ok && st.DSHListen != "" {
		return st.DSHListen, nil
	}
	pcIP, err := sshx.CheckAddress(ctx, m.Host, s.resolve)
	if err != nil {
		return "", err
	}
	return dshListenFor(m, pcIP).String(), nil
}

// DSHDial opens a connection to listen (the web UI's host:port) from the PC
// itself, over GoProxy's SSH connection to it. A broken connection is
// replaced once.
func (s *Service) DSHDial(ctx context.Context, id, listen string) (net.Conn, error) {
	m, err := s.findOrErr(id)
	if err != nil {
		return nil, err
	}
	t := s.tunnel(id)
	for attempt := 0; attempt < 2; attempt++ {
		c, err := t.client(ctx, s, m)
		if err != nil {
			return nil, err
		}
		conn, err := c.Raw().DialContext(ctx, "tcp", listen)
		if err == nil {
			t.mu.Lock()
			t.active++
			t.last = time.Now()
			t.mu.Unlock()
			return &tunnelConn{Conn: conn, t: t}, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		t.drop(c)
	}
	return nil, errors.New("could not reach the DSH web UI on the PC")
}

func (t *dshTunnel) client(ctx context.Context, s *Service, m config.Machine) (*sshx.Client, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.c != nil {
		return t.c, nil
	}
	c, err := s.connect(ctx, m)
	if err != nil {
		return nil, err
	}
	t.c = c
	t.last = time.Now()
	if !t.sweeper {
		t.sweeper = true
		go t.sweep(c)
	}
	return c, nil
}

// sweep closes c once it is idle (or gone).
func (t *dshTunnel) sweep(c *sshx.Client) {
	tick := time.NewTicker(dshTunnelSweep)
	defer tick.Stop()
	for range tick.C {
		t.mu.Lock()
		if t.c != c {
			t.sweeper = false
			t.mu.Unlock()
			return
		}
		if t.active <= 0 && time.Since(t.last) > dshTunnelIdle {
			_ = c.Close()
			t.c = nil
			t.sweeper = false
			t.mu.Unlock()
			return
		}
		t.mu.Unlock()
	}
}

// drop closes c when it is still the tunnel's connection.
func (t *dshTunnel) drop(c *sshx.Client) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.c == c {
		_ = c.Close()
		t.c = nil
	}
}
