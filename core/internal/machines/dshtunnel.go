package machines

import (
	"context"
	"errors"
	"net"
	"sync"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx"
)

// dshTunnel is the SSH connection GoProxy keeps to a PC while its dsh web UI
// is used through GoProxy (Open DSH). Connections to the web UI are forwarded
// over it, so the web UI can stay on the PC's loopback.
type dshTunnel struct {
	mu sync.Mutex
	c  *sshx.Client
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
			return conn, nil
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
	return c, nil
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
