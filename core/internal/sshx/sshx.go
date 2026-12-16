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
	var got ssh.PublicKey
	cfg := &ssh.ClientConfig{
		User:    "goproxy-probe",
		Timeout: connectTimeout,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			got = key
			return errProbeDone
		},
	}
	_, err = connect(ctx, ip, port, cfg)
	if got == nil {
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
	IP      net.IP
	Port    int
	User    string
	HostKey string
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
		User:    t.User,
		Auth:    auth,
		Timeout: connectTimeout,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if bytes.Equal(key.Marshal(), pinned.Marshal()) {
				return nil
			}
			mismatch = newHostKeyError(key, true)
			return mismatch
		},
	}
	sc, err := connect(ctx, t.IP, t.Port, cfg)
	if err != nil {
		if mismatch != nil {
			return nil, mismatch
		}
		return nil, err
	}
	return &Client{c: sc}, nil
}

// connect dials the already-checked IP and runs the SSH handshake. Cancelling
// ctx closes the socket.
func connect(ctx context.Context, ip net.IP, port int, cfg *ssh.ClientConfig) (*ssh.Client, error) {
	if !allowedIP(ip) {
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
	conn, chans, reqs, err := ssh.NewClientConn(raw, raw.RemoteAddr().String(), cfg)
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
func (c *Client) Run(ctx context.Context, script string) (Result, error) {
	var stdout, stderr bytes.Buffer
	exit, err := c.run(ctx, script, &stdout, &stderr)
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
	exit, err := c.run(ctx, script, outW, errW)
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
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.all.Write(p)
	w.part = append(w.part, p...)
	for {
		i := bytes.IndexByte(w.part, '\n')
		if i < 0 {
			break
		}
		line := string(w.part[:i])
		w.part = w.part[i+1:]
		w.emit(line)
	}
	return len(p), nil
}

func (w *lineWriter) flush() {
	if len(w.part) > 0 {
		w.emit(string(w.part))
		w.part = nil
	}
}

func (w *lineWriter) emit(line string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.onLine(w.stderr, strings.TrimSuffix(line, "\r"))
}

// run is the shared "sh -s" session. It returns the exit status, or the
// context error when ctx ended the session.
func (c *Client) run(ctx context.Context, script string, stdout, stderr io.Writer) (int, error) {
	sess, err := c.c.NewSession()
	if err != nil {
		return 0, err
	}
	defer func() { _ = sess.Close() }()
	stdin, err := sess.StdinPipe()
	if err != nil {
		return 0, err
	}
	sess.Stdout = stdout
	sess.Stderr = stderr
	if err := sess.Start("sh -s"); err != nil {
		return 0, err
	}
	stop := context.AfterFunc(ctx, func() { _ = sess.Close() })
	defer stop()
	go func() {
		_, _ = io.WriteString(stdin, script)
		_ = stdin.Close()
	}()

	err = sess.Wait()
	if err == nil {
		return 0, nil
	}
	var ee *ssh.ExitError
	if errors.As(err, &ee) {
		return ee.ExitStatus(), nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, ctxErr
	}
	return 0, err
}

// Close closes the connection.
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
