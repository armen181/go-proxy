//go:build !windows

// Package sshtest runs an in-process SSH server for tests. It is test-only.
package sshtest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// Options configures a test server.
type Options struct {
	// Password enables password auth when non-empty.
	Password string
	// AuthorizedKeys are written to Home/.ssh/authorized_keys at start.
	AuthorizedKeys []ssh.PublicKey
}

// Server is a loopback SSH server. Exec and shell requests run /bin/sh on the
// test host with HOME=Home and PATH=Bin:/usr/bin:/bin.
type Server struct {
	Addr    string
	HostKey ssh.PublicKey
	Home    string
	Bin     string

	mu       sync.Mutex
	signer   ssh.Signer
	password string
	commands []string
	ln       net.Listener
	conns    map[net.Conn]struct{}
}

// Start listens on 127.0.0.1 and stops the server when the test ends.
func Start(t *testing.T, o Options) *Server {
	t.Helper()
	home := t.TempDir()
	bin := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	var ak bytes.Buffer
	for _, k := range o.AuthorizedKeys {
		ak.Write(ssh.MarshalAuthorizedKey(k))
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "authorized_keys"), ak.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	s := &Server{Home: home, Bin: bin, password: o.Password, conns: map[net.Conn]struct{}{}}
	if err := s.rotate(); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.ln = ln
	s.Addr = ln.Addr().String()
	go s.acceptLoop()
	t.Cleanup(s.close)
	return s
}

func (s *Server) rotate() error {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.signer = signer
	s.HostKey = signer.PublicKey()
	return nil
}

// RotateHostKey replaces the host key, simulating a reinstalled PC.
func (s *Server) RotateHostKey() {
	if err := s.rotate(); err != nil {
		panic(err)
	}
}

// SetPassword changes the accepted password; "" disables password auth.
func (s *Server) SetPassword(p string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.password = p
}

// Commands returns every exec command string received, in order.
func (s *Server) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

func (s *Server) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.ln.Close()
	for c := range s.conns {
		_ = c.Close()
	}
}

func (s *Server) acceptLoop() {
	for {
		nc, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[nc] = struct{}{}
		s.mu.Unlock()
		go s.handle(nc)
	}
}

func (s *Server) keyAuthorized(key ssh.PublicKey) bool {
	data, err := os.ReadFile(filepath.Join(s.Home, ".ssh", "authorized_keys"))
	if err != nil {
		return false
	}
	for len(data) > 0 {
		pub, _, _, rest, err := ssh.ParseAuthorizedKey(data)
		if err != nil {
			// Skip one line of garbage.
			idx := bytes.IndexByte(data, '\n')
			if idx < 0 {
				return false
			}
			data = data[idx+1:]
			continue
		}
		if bytes.Equal(pub.Marshal(), key.Marshal()) {
			return true
		}
		data = rest
	}
	return false
}

func (s *Server) handle(nc net.Conn) {
	defer func() {
		s.mu.Lock()
		delete(s.conns, nc)
		s.mu.Unlock()
		_ = nc.Close()
	}()
	s.mu.Lock()
	signer := s.signer
	password := s.password
	s.mu.Unlock()

	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if s.keyAuthorized(key) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("key rejected")
		},
	}
	if password != "" {
		cfg.PasswordCallback = func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if subtle.ConstantTimeCompare(pw, []byte(password)) == 1 {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("password rejected")
		}
	}
	cfg.AddHostKey(signer)

	sc, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		return
	}
	defer func() { _ = sc.Close() }()
	// Commands still running when the client disconnects are killed.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ssh.DiscardRequests(reqs)
	for nch := range chans {
		if nch.ChannelType() != "session" {
			_ = nch.Reject(ssh.UnknownChannelType, "unsupported")
			continue
		}
		ch, chReqs, err := nch.Accept()
		if err != nil {
			continue
		}
		go s.session(ctx, ch, chReqs)
	}
}

func (s *Server) session(ctx context.Context, ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer func() { _ = ch.Close() }()
	for req := range reqs {
		switch req.Type {
		case "pty-req", "env", "window-change":
			reply(req, true)
		case "exec":
			var p struct{ Command string }
			if err := ssh.Unmarshal(req.Payload, &p); err != nil {
				reply(req, false)
				return
			}
			s.mu.Lock()
			s.commands = append(s.commands, p.Command)
			s.mu.Unlock()
			reply(req, true)
			code := s.run(ctx, ch, []string{"/bin/sh", "-c", p.Command})
			sendExit(ch, code)
			return
		case "shell":
			reply(req, true)
			code := s.run(ctx, ch, []string{"/bin/sh", "-i"})
			sendExit(ch, code)
			return
		default:
			reply(req, false)
		}
	}
}

func reply(req *ssh.Request, ok bool) {
	if req.WantReply {
		_ = req.Reply(ok, nil)
	}
}

func sendExit(ch ssh.Channel, code int) {
	_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
}

func (s *Server) run(ctx context.Context, ch ssh.Channel, argv []string) int {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = s.Home
	cmd.Env = []string{"HOME=" + s.Home, "PATH=" + s.Bin + ":/usr/bin:/bin"}
	cmd.Stdin = ch
	cmd.Stdout = ch
	cmd.Stderr = ch.Stderr()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return 255
}
