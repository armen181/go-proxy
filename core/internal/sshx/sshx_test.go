//go:build !windows

package sshx

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
	"golang.org/x/crypto/ssh"
)

func serverAddr(t *testing.T, s *sshtest.Server) (net.IP, int) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(s.Addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return net.ParseIP(host), port
}

func TestGenerateIdentityRoundTrip(t *testing.T) {
	priv, line, err := GenerateIdentity("goproxy@test")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, "ssh-ed25519 ") || !strings.HasSuffix(line, " goproxy@test") {
		t.Fatalf("authorized line = %q", line)
	}
	signer, err := Signer(priv)
	if err != nil {
		t.Fatal(err)
	}
	pub, comment, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(signer.PublicKey().Marshal(), pub.Marshal()) {
		t.Error("signer public key differs from the authorized line")
	}
	if comment != "goproxy@test" {
		t.Errorf("comment = %q", comment)
	}
}

func TestProbeAndPinnedDial(t *testing.T) {
	ctx := context.Background()
	s := sshtest.Start(t, sshtest.Options{Password: "pw"})
	ip, port := serverAddr(t, s)

	fp, line, err := ProbeHostKey(ctx, ip, port)
	if err != nil {
		t.Fatal(err)
	}
	if fp != ssh.FingerprintSHA256(s.HostKey) {
		t.Fatalf("probe fingerprint = %s, want %s", fp, ssh.FingerprintSHA256(s.HostKey))
	}

	c, err := Dial(ctx, Target{IP: ip, Port: port, User: "alice", HostKey: line}, ssh.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	res, err := c.Run(ctx, "echo hi\n")
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Stdout) != "hi\n" || res.Exit != 0 {
		t.Errorf("Run = %q exit %d", res.Stdout, res.Exit)
	}
}

func TestDialUnknownHostKey(t *testing.T) {
	s := sshtest.Start(t, sshtest.Options{Password: "pw"})
	ip, port := serverAddr(t, s)
	_, err := Dial(context.Background(), Target{IP: ip, Port: port, User: "alice"}, ssh.Password("pw"))
	var hk *HostKeyError
	if !errors.As(err, &hk) || hk.Changed {
		t.Fatalf("Dial without pinned key = %v, want HostKeyError{Changed:false}", err)
	}
}

func TestDialChangedHostKey(t *testing.T) {
	ctx := context.Background()
	s := sshtest.Start(t, sshtest.Options{Password: "pw"})
	ip, port := serverAddr(t, s)
	_, line, err := ProbeHostKey(ctx, ip, port)
	if err != nil {
		t.Fatal(err)
	}

	s.RotateHostKey()
	_, err = Dial(ctx, Target{IP: ip, Port: port, User: "alice", HostKey: line}, ssh.Password("pw"))
	var hk *HostKeyError
	if !errors.As(err, &hk) || !hk.Changed {
		t.Fatalf("Dial after rotation = %v, want HostKeyError{Changed:true}", err)
	}
	if hk.Fingerprint != ssh.FingerprintSHA256(s.HostKey) {
		t.Errorf("changed-key fingerprint = %s, want the new key", hk.Fingerprint)
	}
}

func TestProbeAndDialRefusePublicAddress(t *testing.T) {
	ctx := context.Background()
	_, line, err := GenerateIdentity("x")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ProbeHostKey(ctx, net.ParseIP("8.8.8.8"), 22); !errors.Is(err, ErrAddressNotAllowed) {
		t.Errorf("ProbeHostKey(public) = %v", err)
	}
	_, err = Dial(ctx, Target{IP: net.ParseIP("8.8.8.8"), Port: 22, User: "a", HostKey: line}, ssh.Password("x"))
	if !errors.Is(err, ErrAddressNotAllowed) {
		t.Errorf("Dial(public) = %v", err)
	}
}

func TestRunUsesShDashS(t *testing.T) {
	ctx := context.Background()
	s := sshtest.Start(t, sshtest.Options{Password: "pw"})
	ip, port := serverAddr(t, s)
	_, line, err := ProbeHostKey(ctx, ip, port)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Dial(ctx, Target{IP: ip, Port: port, User: "alice", HostKey: line}, ssh.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	// Written for POSIX sh; the server's HOME must reach the script.
	res, err := c.Run(ctx, "if [ 1 = 1 ]; then echo yes; fi\necho \"$HOME\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if want := "yes\n" + s.Home + "\n"; string(res.Stdout) != want {
		t.Errorf("stdout = %q, want %q", res.Stdout, want)
	}
	cmds := s.Commands()
	if len(cmds) != 1 || cmds[0] != "sh -s" {
		t.Errorf("exec commands = %q, want [\"sh -s\"]", cmds)
	}
}

func TestRunExitCodeAndStderr(t *testing.T) {
	ctx := context.Background()
	s := sshtest.Start(t, sshtest.Options{Password: "pw"})
	ip, port := serverAddr(t, s)
	_, line, _ := ProbeHostKey(ctx, ip, port)
	c, err := Dial(ctx, Target{IP: ip, Port: port, User: "alice", HostKey: line}, ssh.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	res, err := c.Run(ctx, "echo err >&2\nexit 3\n")
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 3 || string(res.Stderr) != "err\n" {
		t.Errorf("exit %d stderr %q", res.Exit, res.Stderr)
	}
}

func TestRunContextCancel(t *testing.T) {
	ctx := context.Background()
	s := sshtest.Start(t, sshtest.Options{Password: "pw"})
	ip, port := serverAddr(t, s)
	_, line, _ := ProbeHostKey(ctx, ip, port)
	c, err := Dial(ctx, Target{IP: ip, Port: port, User: "alice", HostKey: line}, ssh.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Run(cctx, "sleep 30\n"); err == nil {
		t.Fatal("Run with cancelled context returned nil error")
	}
	if elapsed := time.Since(start); elapsed > time.Second*5 {
		t.Errorf("cancel took %v", elapsed)
	}
}

func TestInstallKeyScriptIdempotent(t *testing.T) {
	ctx := context.Background()
	s := sshtest.Start(t, sshtest.Options{Password: "pw"})
	ip, port := serverAddr(t, s)
	_, hostLine, _ := ProbeHostKey(ctx, ip, port)
	priv, line, err := GenerateIdentity("goproxy@test")
	if err != nil {
		t.Fatal(err)
	}
	c, err := Dial(ctx, Target{IP: ip, Port: port, User: "alice", HostKey: hostLine}, ssh.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	// Existing file without a trailing newline must not merge with the new line.
	akPath := filepath.Join(s.Home, ".ssh", "authorized_keys")
	if err := os.WriteFile(akPath, []byte("ssh-rsa AAAAexisting old"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := c.Run(ctx, InstallKeyScriptFor(line)); err != nil {
			t.Fatal(err)
		}
	}

	data, err := os.ReadFile(akPath)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, l := range strings.Split(string(data), "\n") {
		if l == line {
			count++
		}
	}
	if count != 1 || !strings.Contains(string(data), "ssh-rsa AAAAexisting old\n") {
		t.Errorf("authorized_keys = %q, want the line once and the old line intact", data)
	}
	if info, _ := os.Stat(filepath.Join(s.Home, ".ssh")); info.Mode().Perm() != 0o700 {
		t.Errorf(".ssh perm = %o", info.Mode().Perm())
	}
	if info, _ := os.Stat(akPath); info.Mode().Perm() != 0o600 {
		t.Errorf("authorized_keys perm = %o", info.Mode().Perm())
	}

	signer, err := Signer(priv)
	if err != nil {
		t.Fatal(err)
	}
	kc, err := Dial(ctx, Target{IP: ip, Port: port, User: "alice", HostKey: hostLine}, ssh.PublicKeys(signer))
	if err != nil {
		t.Fatalf("key auth after install: %v", err)
	}
	t.Cleanup(func() { _ = kc.Close() })
}

func TestServerPtyShell(t *testing.T) {
	ctx := context.Background()
	s := sshtest.Start(t, sshtest.Options{Password: "pw"})
	ip, port := serverAddr(t, s)
	_, line, _ := ProbeHostKey(ctx, ip, port)
	c, err := Dial(ctx, Target{IP: ip, Port: port, User: "alice", HostKey: line}, ssh.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	sess, err := c.Raw().NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.RequestPty("xterm", 80, 24, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}
	if _, err := stdin.Write([]byte("echo hi; exit\n")); err != nil {
		t.Fatal(err)
	}
	// EOF lets the shell and the server's stdin copy finish even without "exit".
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 0, 1024)
	buf := make([]byte, 256)
	for {
		n, err := stdout.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			break
		}
	}
	if !strings.Contains(string(out), "hi") {
		t.Errorf("shell output = %q", out)
	}
}

// Scripts on the fake PC must never reach the real service managers of the
// user running the tests: GoProxy's DSH tests once stopped and disabled the
// developer's real goproxy-dsh.service (systemctl --user disable --now).
func TestFakePCHasNoRealServiceManagers(t *testing.T) {
	ctx := context.Background()
	s := sshtest.Start(t, sshtest.Options{Password: "pw"})
	ip, port := serverAddr(t, s)
	_, line, err := ProbeHostKey(ctx, ip, port)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Dial(ctx, Target{IP: ip, Port: port, User: "alice", HostKey: line}, ssh.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	// The script stops before using systemctl unless it is the fake one, so
	// this test itself never reaches a real service manager.
	res, err := c.Run(ctx, `for p in systemctl launchctl loginctl; do command -v "$p"; done
[ "$(command -v systemctl)" = "`+s.Bin+`/systemctl" ] || exit 9
export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"
systemctl --user disable --now goproxy-test-never-real.service
systemctl --user is-active goproxy-test-never-real.service
`)
	if err != nil {
		t.Fatal(err)
	}
	want := s.Bin + "/systemctl\n" + s.Bin + "/launchctl\n" + s.Bin + "/loginctl\ninactive\n"
	if string(res.Stdout) != want {
		t.Fatalf("stdout = %q, want the fake PC's own tools %q", res.Stdout, want)
	}
	calls, _ := os.ReadFile(filepath.Join(s.Home, ".service-manager-calls"))
	if !strings.Contains(string(calls), "systemctl --user disable --now goproxy-test-never-real.service") {
		t.Fatalf("calls = %q", calls)
	}
}
