package machines

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx"
)

// dshTunnel is the SSH connection GoProxy keeps to a PC while its dsh web UI
// is used through GoProxy (Open DSH). Connections to the web UI are forwarded
// over it, so the web UI can stay on the PC's loopback. The PC's apps have one
// of their own (appsTunnel).
type dshTunnel struct {
	mu     sync.Mutex
	c      *sshx.Client
	active int       // open forwarded connections
	last   time.Time // last dial or close
}

// The tunnel closes after dshTunnelIdle without use and without open
// connections, or when the PC does not answer any more, checked every
// dshTunnelSweep.
var (
	dshTunnelIdle  = 10 * time.Minute
	dshTunnelSweep = time.Minute
	// dshOpenWait is how long a connection on the PC may take to open, and
	// dshAliveWait how long the PC's SSH server may take to answer.
	dshOpenWait  = 10 * time.Second
	dshAliveWait = 5 * time.Second
)

// alive reports whether the PC still answers on c. After a sleep or a network
// change a connection can be dead without a word. An SSH server answers a
// request it does not know, too. The caller closes c when the answer is no.
func alive(c *sshx.Client, wait time.Duration) bool {
	answered := make(chan bool, 1)
	go func() {
		_, _, err := c.Raw().SendRequest("keepalive@openssh.com", true, nil)
		answered <- err == nil
	}()
	select {
	case ok := <-answered:
		return ok
	case <-time.After(wait):
		return false
	}
}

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

// appsTunnel is the name of the connection the PC's apps share.
func appsTunnel(id string) string { return id + "/apps" }

func (s *Service) tunnel(name string) *dshTunnel {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tunnels == nil {
		s.tunnels = map[string]*dshTunnel{}
	}
	t := s.tunnels[name]
	if t == nil {
		t = &dshTunnel{}
		s.tunnels[name] = t
	}
	return t
}

// CloseDSHTunnel drops the PC's tunnel (the PC was removed, or its web UI
// stopped or moved). The next use opens a new one.
func (s *Service) CloseDSHTunnel(id string) { s.closeTunnel(id) }

func (s *Service) closeTunnel(name string) {
	s.mu.Lock()
	t := s.tunnels[name]
	delete(s.tunnels, name)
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
	pcIP, err := s.checkAddress(ctx, m.Host)
	if err != nil {
		return "", err
	}
	return dshListenFor(m, pcIP).String(), nil
}

// DSHDial opens a connection to listen (the web UI's host:port) from the PC
// itself, over GoProxy's SSH connection to it.
func (s *Service) DSHDial(ctx context.Context, id, listen string) (net.Conn, error) {
	conn, err := s.dialFrom(ctx, id, id, listen)
	if errors.Is(err, ErrAppDown) {
		err = errors.New("could not reach the DSH web UI on the PC")
	}
	return conn, err
}

// dialFrom opens a connection to addr from the PC itself, over the SSH
// connection with that name. A broken one is replaced once.
func (s *Service) dialFrom(ctx context.Context, id, name, addr string) (net.Conn, error) {
	m, err := s.findOrErr(id)
	if err != nil {
		return nil, err
	}
	t := s.tunnel(name)
	for attempt := 0; attempt < 2; attempt++ {
		c, err := t.client(ctx, s, m)
		if err != nil {
			return nil, err
		}
		openCtx, cancel := context.WithTimeout(ctx, dshOpenWait)
		conn, err := c.Raw().DialContext(openCtx, "tcp", addr)
		cancel()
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
		// The PC itself says no: the SSH connection is fine, and others use it.
		var no *ssh.OpenChannelError
		if errors.As(err, &no) {
			if no.Reason == ssh.Prohibited {
				return nil, errNoForwarding
			}
			return nil, ErrAppDown
		}
		if errors.Is(err, context.DeadlineExceeded) && alive(c, dshAliveWait) {
			return nil, ErrAppDown // only the app does not answer
		}
		t.drop(c)
	}
	return nil, errors.New("the connection to the PC broke off")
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
	go t.sweep(c, dshTunnelSweep, dshTunnelIdle, dshAliveWait)
	return c, nil
}

// sweep closes c once it is idle or dead. It ends with c.
func (t *dshTunnel) sweep(c *sshx.Client, every, idleFor, wait time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for range tick.C {
		t.mu.Lock()
		replaced := t.c != c
		idle := t.active <= 0 && time.Since(t.last) > idleFor
		t.mu.Unlock()
		if replaced {
			return
		}
		if idle || !alive(c, wait) {
			t.drop(c)
			return
		}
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
