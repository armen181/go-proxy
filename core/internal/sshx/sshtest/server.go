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
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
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
	// RealHangup makes a lost connection behave as with a real sshd: the
	// command's stdin closes and nothing else happens to it. Without it the
	// server kills the command, which hides commands that keep running.
	RealHangup bool
	// Version is the server's greeting ("" = the ssh package's own).
	Version string
}

// WindowSize is a "window-change" request received on a session.
type WindowSize struct{ Cols, Rows uint32 }

// Server is a loopback SSH server. Exec and shell requests run /bin/sh on the
// test host with HOME=Home and PATH=Bin:/usr/bin:/bin.
type Server struct {
	Addr    string
	HostKey ssh.PublicKey
	Home    string
	Bin     string
	// NoForwarding is AllowTcpForwarding no.
	NoForwarding atomic.Bool
	// Refused counts the tries of keys that are not in authorized_keys.
	Refused atomic.Int32
	// Forwarding, when set, runs before a forwarded connection is opened.
	Forwarding atomic.Pointer[func(addr string)]

	mu       sync.Mutex
	signer   ssh.Signer
	extra    []ssh.Signer // further host keys, as real servers have (AddHostKey)
	password string
	commands []string
	ln       net.Listener
	conns    map[net.Conn]struct{}
	closed   bool
	running  sync.WaitGroup // commands that end with their connection

	windows chan WindowSize
	ended   chan struct{}

	realHangup bool
	version    string
}

// Start listens on 127.0.0.1 and stops the server when the test ends.
func Start(t *testing.T, o Options) *Server {
	t.Helper()
	home := t.TempDir()
	bin := t.TempDir()
	// Plenty of free space: the disk of the machine running the tests must not
	// decide their result. A test that needs a full disk overwrites this.
	df := "#!/bin/sh\necho 'Filesystem 1024-blocks Used Available Capacity Mounted on'\necho '/dev/test 100000000 1 99999999 1% /'\n"
	if err := os.WriteFile(filepath.Join(bin, "df"), []byte(df), 0o755); err != nil { //nolint:gosec // a test script must be executable
		t.Fatal(err)
	}
	// Service managers stay on the fake PC: scripts run as the user running
	// the tests, so a real systemctl --user (with the XDG_RUNTIME_DIR the
	// scripts default to) would start, stop or disable that user's real
	// services. A test that needs more installs its own fake over these.
	stub := "#!/bin/sh\necho \"$(basename \"$0\") $*\" >> \"$HOME/.service-manager-calls\"\ncase \"$*\" in *is-active*) echo inactive; exit 3 ;; esac\nexit 0\n"
	for _, name := range []string{"systemctl", "launchctl", "loginctl"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(stub), 0o755); err != nil { //nolint:gosec // a test script must be executable
			t.Fatal(err)
		}
	}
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

	s := &Server{
		Home:       home,
		Bin:        bin,
		password:   o.Password,
		realHangup: o.RealHangup,
		version:    o.Version,
		conns:      map[net.Conn]struct{}{},
		windows:    make(chan WindowSize, 64),
		ended:      make(chan struct{}, 64),
	}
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

// AddHostKey makes the server offer another host key next to the ed25519 one.
// Call it before the first connection.
func (s *Server) AddHostKey(k ssh.Signer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.extra = append(s.extra, k)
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

// WindowChanges delivers each window-change request, in order. Events are
// dropped when the buffer (64) is full.
func (s *Server) WindowChanges() <-chan WindowSize {
	return s.windows
}

// SessionEnded receives one value each time a session channel closes. Events
// are dropped when the buffer (64) is full.
func (s *Server) SessionEnded() <-chan struct{} {
	return s.ended
}

// Commands returns every exec command string received, in order.
func (s *Server) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

// close ends every connection and waits for its commands: one that still runs
// writes into Home (a shell saves its history at its end) while the test's
// clean-up removes that folder.
func (s *Server) close() {
	s.mu.Lock()
	s.closed = true
	_ = s.ln.Close()
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	s.running.Wait()
}

func (s *Server) acceptLoop() {
	for {
		nc, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed { // accepted while close was running
			s.mu.Unlock()
			_ = nc.Close()
			return
		}
		s.conns[nc] = struct{}{}
		s.mu.Unlock()
		go s.handle(nc)
	}
}

func (s *Server) keyAuthorized(key ssh.PublicKey) bool {
	data, _ := os.ReadFile(filepath.Join(s.Home, ".ssh", "authorized_keys")) // no file, no keys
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
	s.Refused.Add(1)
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
	extra := s.extra
	password := s.password
	s.mu.Unlock()

	cfg := &ssh.ServerConfig{
		ServerVersion: s.version,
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
	for _, k := range extra {
		cfg.AddHostKey(k)
	}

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
		if nch.ChannelType() == "direct-tcpip" {
			if s.NoForwarding.Load() {
				_ = nch.Reject(ssh.Prohibited, "open failed")
				continue
			}
			go s.forwardTCP(nch)
			continue
		}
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
	defer func() {
		_ = ch.Close()
		select {
		case s.ended <- struct{}{}:
		default:
		}
	}()
	for req := range reqs {
		switch req.Type {
		case "pty-req", "env":
			reply(req, true)
		case "window-change":
			var p struct{ Cols, Rows, Width, Height uint32 }
			if err := ssh.Unmarshal(req.Payload, &p); err == nil {
				select {
				case s.windows <- WindowSize{Cols: p.Cols, Rows: p.Rows}:
				default:
				}
			}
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
			pr, pw, err := os.Pipe()
			if err != nil {
				sendExit(ch, 255)
				return
			}
			go func() {
				_, _ = io.Copy(pw, ch)
				_ = pw.Close()
			}()
			if s.realHangup {
				ctx = context.WithoutCancel(ctx)
			}
			code := s.run(ctx, pr, ch, []string{"/bin/sh", "-c", p.Command})
			_ = pr.Close()
			sendExit(ch, code)
			return
		case "shell":
			// Run in the background so later requests (window-change) are read.
			reply(req, true)
			go s.shell(ctx, ch)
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

// shell runs an interactive /bin/sh. Its stdin is an OS pipe fed from the
// channel, so the shell's exit ends the session even if the client keeps
// the channel open.
func (s *Server) shell(ctx context.Context, ch ssh.Channel) {
	pr, pw, err := os.Pipe()
	if err != nil {
		sendExit(ch, 255)
		_ = ch.Close()
		return
	}
	go func() {
		_, _ = io.Copy(pw, ch)
		_ = pw.Close()
	}()
	code := s.run(ctx, pr, ch, []string{"/bin/sh", "-i"})
	_ = pr.Close()
	sendExit(ch, code)
	_ = ch.Close()
}

func (s *Server) run(ctx context.Context, stdin io.Reader, ch ssh.Channel, argv []string) int {
	if ctx.Done() != nil { // not with RealHangup: those go on without the connection
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return 255
		}
		s.running.Add(1)
		s.mu.Unlock()
		defer s.running.Done()
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = s.Home
	cmd.Env = []string{"HOME=" + s.Home, "PATH=" + s.Bin + ":/usr/bin:/bin"}
	cmd.Stdin = stdin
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

// forwardTCP serves a "direct-tcpip" channel (ssh -L) by dialling the target
// on the test host, as sshd does.
func (s *Server) forwardTCP(nch ssh.NewChannel) {
	var req struct {
		Host       string
		Port       uint32
		OriginHost string
		OriginPort uint32
	}
	if err := ssh.Unmarshal(nch.ExtraData(), &req); err != nil {
		_ = nch.Reject(ssh.ConnectionFailed, "bad request")
		return
	}
	addr := net.JoinHostPort(req.Host, strconv.Itoa(int(req.Port)))
	if f := s.Forwarding.Load(); f != nil {
		(*f)(addr)
	}
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		_ = nch.Reject(ssh.ConnectionFailed, err.Error())
		return
	}
	ch, reqs, err := nch.Accept()
	if err != nil {
		_ = conn.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	go func() { _, _ = io.Copy(ch, conn); _ = ch.CloseWrite() }()
	_, _ = io.Copy(conn, ch)
	_ = conn.Close()
	_ = ch.Close()
}
