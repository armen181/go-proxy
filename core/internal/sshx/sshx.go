// Package sshx holds GoProxy's SSH identity, the local-network address check,
// host-key probing and pinning, and POSIX "sh -s" runs for remote PCs.
package sshx

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

const connectTimeout = 10 * time.Second

// HostKeyError reports a host key that is not pinned, or differs from the
// pinned key (Changed). Nothing runs on a PC until its key is confirmed.
type HostKeyError struct {
	Fingerprint   string
	AuthorizedKey string
	Changed       bool
}

func (e *HostKeyError) Error() string {
	if e.Changed {
		return "host key changed"
	}
	return "host key not confirmed"
}

func newHostKeyError(key ssh.PublicKey, changed bool) *HostKeyError {
	return &HostKeyError{
		Fingerprint:   ssh.FingerprintSHA256(key),
		AuthorizedKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))),
		Changed:       changed,
	}
}

// GenerateIdentity creates an ed25519 key. It returns the private key as an
// OpenSSH PEM and the public key as an authorized_keys line with comment.
func GenerateIdentity(comment string) (privatePEM, authorizedLine string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	block, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return "", "", err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", "", err
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	if c := strings.NewReplacer("\r", " ", "\n", " ").Replace(comment); c != "" {
		line += " " + c
	}
	return string(pem.EncodeToMemory(block)), line, nil
}

// Signer parses a PEM private key produced by GenerateIdentity.
func Signer(privatePEM string) (ssh.Signer, error) {
	return ssh.ParsePrivateKey([]byte(privatePEM))
}

// ProbeHostKey connects, captures the server's host key and aborts before any
// authentication. It returns the SHA256 fingerprint and the authorized_keys
// form of the key.
func ProbeHostKey(ctx context.Context, ip net.IP, port int) (fingerprint, authorizedKey string, err error) {
	return ProbeHostKeyOpts(ctx, ip, port, false)
}

// ProbeHostKeyOpts is ProbeHostKey with the Tailscale peer range allowed.
func ProbeHostKeyOpts(ctx context.Context, ip net.IP, port int, allowTailscale bool) (fingerprint, authorizedKey string, err error) {
	var got ssh.PublicKey
	cfg := &ssh.ClientConfig{
		User:              "goproxy-probe",
		Timeout:           connectTimeout,
		HostKeyAlgorithms: hostKeyAlgorithms(""),
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			got = key
			return errProbeDone
		},
	}
	_, err = connect(ctx, ip, port, cfg, allowTailscale)
	if got == nil || errors.Is(err, ErrWindows) {
		if err == nil {
			err = errors.New("no host key presented")
		}
		return "", "", err
	}
	hk := newHostKeyError(got, false)
	return hk.Fingerprint, hk.AuthorizedKey, nil
}

var errProbeDone = errors.New("probe complete")

// Target is a PC to dial. HostKey is the pinned key in authorized_keys form.
type Target struct {
	IP             net.IP
	Port           int
	User           string
	HostKey        string
	AllowTailscale bool
}

// Result is the outcome of a remote script run.
type Result struct {
	Stdout, Stderr []byte
	Exit           int
}

// Client is an authenticated SSH connection to a PC.
type Client struct {
	c *ssh.Client
}

// hostKeyAlgorithms is the order in which host key types are asked for. A
// server has several keys; ed25519 first gives the fingerprint ssh itself
// shows, which is what the owner compares with. A pinned type comes before
// that, so a PC is recognised by the key that was confirmed; the others stay
// in the list so that a replaced key is reported as changed.
func hostKeyAlgorithms(pinned string) []string {
	all := []string{
		ssh.KeyAlgoED25519,
		ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521,
		ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256,
	}
	var first, rest []string
	for _, a := range all {
		if a == pinned || (pinned == ssh.KeyAlgoRSA && (a == ssh.KeyAlgoRSASHA512 || a == ssh.KeyAlgoRSASHA256)) {
			first = append(first, a)
		} else {
			rest = append(rest, a)
		}
	}
	return append(first, rest...)
}

// Dial connects to a pinned PC. An empty HostKey or a different key returns a
// *HostKeyError without running anything on the PC.
func Dial(ctx context.Context, t Target, auth ...ssh.AuthMethod) (*Client, error) {
	if t.HostKey == "" {
		return nil, &HostKeyError{}
	}
	pinned, _, _, _, err := ssh.ParseAuthorizedKey([]byte(t.HostKey))
	if err != nil {
		return nil, fmt.Errorf("pinned host key: %w", err)
	}
	var mismatch *HostKeyError
	cfg := &ssh.ClientConfig{
		User:              t.User,
		Auth:              auth,
		Timeout:           connectTimeout,
		HostKeyAlgorithms: hostKeyAlgorithms(pinned.Type()),
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if bytes.Equal(key.Marshal(), pinned.Marshal()) {
				return nil
			}
			mismatch = newHostKeyError(key, true)
			return mismatch
		},
	}
	sc, err := connect(ctx, t.IP, t.Port, cfg, t.AllowTailscale)
	if err != nil {
		if mismatch != nil {
			return nil, mismatch
		}
		return nil, err
	}
	return &Client{c: sc}, nil
}

// ErrWindows is the answer for a PC whose SSH server is Windows' own. Every
// script GoProxy runs on a PC needs a Unix shell.
var ErrWindows = errors.New("this PC runs Windows; GoProxy can only manage Linux and macOS PCs")

// helloConn keeps the start of what the server sends: its name and version.
type helloConn struct {
	net.Conn
	start []byte
}

func (c *helloConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if room := 255 - len(c.start); room > 0 {
		c.start = append(c.start, p[:min(n, room)]...)
	}
	return n, err
}

func (c *helloConn) windows() bool {
	line, _, _ := bytes.Cut(c.start, []byte("\n"))
	return bytes.Contains(line, []byte("OpenSSH_for_Windows"))
}

// connect dials the already-checked IP and runs the SSH handshake. Cancelling
// ctx closes the socket.
func connect(ctx context.Context, ip net.IP, port int, cfg *ssh.ClientConfig, allowTailscale bool) (*ssh.Client, error) {
	if !allowedIP(ip, allowTailscale) {
		return nil, ErrAddressNotAllowed
	}
	if port <= 0 {
		port = 22
	}
	dctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	var d net.Dialer
	raw, err := d.DialContext(dctx, "tcp", net.JoinHostPort(ip.String(), strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	_ = raw.SetDeadline(time.Now().Add(connectTimeout))
	hello := &helloConn{Conn: raw}
	conn, chans, reqs, err := ssh.NewClientConn(hello, raw.RemoteAddr().String(), cfg)
	if hello.windows() {
		err = ErrWindows
	}
	if err != nil {
		stop()
		_ = raw.Close()
		return nil, err
	}
	if !stop() {
		_ = conn.Close()
		return nil, ctx.Err()
	}
	_ = raw.SetDeadline(time.Time{})
	return ssh.NewClient(conn, chans, reqs), nil
}

// Run executes script on the PC with "sh -s", so the remote login shell does
// not matter. Cancelling ctx closes the session.
// Run ends (and closes the whole connection, so c cannot be used again) when
// ctx ends or the PC prints more than maxOutput.
func (c *Client) Run(ctx context.Context, script string) (Result, error) {
	var stdout, stderr bytes.Buffer
	exit, err := c.run(ctx, script, false, &stdout, &stderr)
	return Result{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), Exit: exit}, err
}

// RunAttached is Run, but the script's stdin stays open until the command ends
// or the connection does. A script can watch it to notice that GoProxy is gone:
// sshd itself does not stop a command when the connection closes.
func (c *Client) RunAttached(ctx context.Context, script string) (Result, error) {
	var stdout, stderr bytes.Buffer
	exit, err := c.run(ctx, script, true, &stdout, &stderr)
	return Result{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), Exit: exit}, err
}

// RunStream is Run, but it also calls onLine for every complete output line as
// it arrives (without the trailing newline). Calls are serialized, so onLine
// needs no locking of its own. A final partial line is delivered when the
// command ends. The full output is still returned in the Result.
func (c *Client) RunStream(ctx context.Context, script string, onLine func(stderr bool, line string)) (Result, error) {
	var mu sync.Mutex
	var stdout, stderr bytes.Buffer
	outW := &lineWriter{all: &stdout, stderr: false, onLine: onLine, mu: &mu}
	errW := &lineWriter{all: &stderr, stderr: true, onLine: onLine, mu: &mu}
	exit, err := c.run(ctx, script, false, outW, errW)
	// run waits for the output copies to finish, so no writes race with flush.
	outW.flush()
	errW.flush()
	return Result{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), Exit: exit}, err
}

// lineWriter keeps everything written to it and reports complete lines.
type lineWriter struct {
	all    *bytes.Buffer
	stderr bool
	onLine func(stderr bool, line string)
	mu     *sync.Mutex
	part   []byte
	cut    bool // the pending line reached maxLine; the rest of it is dropped
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.all.Write(p)
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		chunk := p
		if i >= 0 {
			chunk = p[:i]
		}
		if room := maxLine - len(w.part); room > 0 {
			w.part = append(w.part, chunk[:min(len(chunk), room)]...)
		}
		if len(chunk) > 0 && len(w.part) == maxLine {
			w.cut = true
		}
		if i < 0 {
			break
		}
		w.flush()
		p = p[i+1:]
	}
	return n, nil
}

// flush reports the pending line, marking one that was longer than maxLine.
func (w *lineWriter) flush() {
	if len(w.part) == 0 && !w.cut {
		return
	}
	line := string(w.part)
	if w.cut && len(line) == maxLine {
		line += "…"
	}
	w.part, w.cut = w.part[:0], false
	w.emit(line)
}

func (w *lineWriter) emit(line string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.onLine(w.stderr, strings.TrimSuffix(line, "\r"))
}

// run is the shared "sh -s" session. It returns the exit status, or the
// context error when ctx ended the session.
func (c *Client) run(ctx context.Context, script string, attached bool, stdout, stderr io.Writer) (int, error) {
	// When the time is up, or the PC floods us, close the whole connection:
	// closing only the session waits for the PC to answer, and a PC that went
	// to sleep never does. The client cannot be used after either.
	stop := context.AfterFunc(ctx, func() { _ = c.c.Close() })
	defer stop()
	var tripped atomic.Bool
	b := &outputBudget{over: func() { tripped.Store(true); _ = c.c.Close() }}
	b.left.Store(maxOutput)
	fail := func(err error) (int, error) {
		if tripped.Load() {
			return 0, ErrOutputTooLarge
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}
		return 0, err
	}

	sess, err := c.c.NewSession()
	if err != nil {
		return fail(err)
	}
	defer func() { _ = sess.Close() }()
	stdin, err := sess.StdinPipe()
	if err != nil {
		return fail(err)
	}
	sess.Stdout = &cappedWriter{w: stdout, b: b}
	sess.Stderr = &cappedWriter{w: stderr, b: b}
	if err := sess.Start("sh -s"); err != nil {
		return fail(err)
	}
	go func() {
		_, _ = io.WriteString(stdin, script)
		if !attached {
			_ = stdin.Close()
		}
	}()

	err = sess.Wait()
	if err == nil && !tripped.Load() {
		return 0, nil
	}
	var ee *ssh.ExitError
	if errors.As(err, &ee) && !tripped.Load() {
		return ee.ExitStatus(), nil
	}
	return fail(err)
}

// Output limits for one Run or RunStream: a compromised or broken PC must not
// be able to fill GoProxy's memory.
const (
	maxOutput = 4 << 20 // stdout and stderr together
	maxLine   = 8 << 10 // longer lines are cut
)

// ErrOutputTooLarge is returned when a command printed more than maxOutput.
var ErrOutputTooLarge = errors.New("the PC sent too much output")

// outputBudget counts output of one command and calls over once when the
// total passes the limit.
type outputBudget struct {
	left atomic.Int64
	over func()
	once sync.Once
}

// cappedWriter passes output to w while the shared budget lasts.
type cappedWriter struct {
	w io.Writer
	b *outputBudget
}

func (cw *cappedWriter) Write(p []byte) (int, error) {
	if cw.b.left.Add(-int64(len(p))) < 0 {
		cw.b.once.Do(cw.b.over)
		return 0, ErrOutputTooLarge
	}
	return cw.w.Write(p)
}

func (c *Client) Close() error {
	return c.c.Close()
}

// Raw returns the underlying ssh client, for the terminal.
func (c *Client) Raw() *ssh.Client {
	return c.c
}

// InstallKeyScript is the POSIX script that appends the key in $GP_KEY to
// ~/.ssh/authorized_keys once. Use InstallKeyScriptFor to get a complete script.
const InstallKeyScript = `umask 077
mkdir -p "$HOME/.ssh" && chmod 700 "$HOME/.ssh" || exit 1
AK="$HOME/.ssh/authorized_keys"
touch "$AK" && chmod 600 "$AK" || exit 1
if ! grep -qxF -- "$GP_KEY" "$AK"; then
  if [ -s "$AK" ] && [ -n "$(tail -c 1 "$AK")" ]; then printf '\n' >> "$AK"; fi
  printf '%s\n' "$GP_KEY" >> "$AK"
fi
`

// InstallKeyScriptFor returns InstallKeyScript with the authorized_keys line
// assigned to GP_KEY as a single-quoted shell word.
func InstallKeyScriptFor(authorizedLine string) string {
	quoted := "'" + strings.ReplaceAll(authorizedLine, "'", `'\''`) + "'"
	return "GP_KEY=" + quoted + "\n" + InstallKeyScript
}
