package machines

import (
	"bytes"
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/goproxy/goproxy-core/internal/sshx"
	"golang.org/x/crypto/ssh"
)

// Limits for the MCP tools (spec: MCP server for Remote PCs).
const (
	MinAccessDuration = time.Minute
	MaxAccessDuration = 8 * time.Hour
	activityDetailLen = 300 // characters of a command kept in the log
	cleanupTimeout    = 10 * time.Second
)

// ErrCommandTimeout is returned by RunCommand when the time is up. The command
// is stopped and the PC's connection closed.
var ErrCommandTimeout = errors.New("the command timed out and was stopped")

// ErrOutputLimit is returned by RunCommand when the command printed more than
// sshx allows. The command is stopped.
var ErrOutputLimit = errors.New("the command printed too much output and was stopped")

// CommandResult is the outcome of a command that ran to the end. Stdout and
// Stderr are the raw bytes; the caller shapes them for the client.
type CommandResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

// AccessGrant is a temporary SSH login the PC now accepts for one public key.
type AccessGrant struct {
	ID         string
	MachineID  string
	Host       string
	Port       int
	User       string
	KnownHosts string // a known_hosts line for the PC, not GoProxy's key
	Expires    time.Time
}

// RunCommand runs command on the PC as its user through "sh -c" with no input
// and no terminal. A command that is stopped (time, output limit, ctx) is ended
// on the PC together with the processes it started. It returns
// ErrCommandTimeout, ErrOutputLimit, or ctx's error when ctx ends first.
func (s *Service) RunCommand(ctx context.Context, id string, by Actor, command string, timeout time.Duration) (CommandResult, error) {
	m, ok := s.find(id)
	if !ok {
		return CommandResult{}, ErrNotFound
	}
	if strings.ContainsRune(command, 0) {
		return CommandResult{}, errors.New("the command contains a NUL byte")
	}
	if len(command) > maxCommandLen {
		return CommandResult{}, fmt.Errorf("the command is too long (%d bytes, at most %d); write a script file in parts and run it", len(command), maxCommandLen)
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := s.now()
	detail := firstRunes(s.redactDetail(command), activityDetailLen)

	c, err := s.connect(cctx, m)
	if err != nil {
		err = s.stopped(ctx, cctx, err, "could not run the command")
		s.record(id, "Command by "+by.Name, resultOf(err), detail)
		return CommandResult{}, err
	}
	defer func() { _ = c.Close() }()
	s.dropExpired(cctx, c, m.ID)

	res, err := c.RunAttached(cctx, commandScript(command))
	if err != nil {
		err = s.stopped(ctx, cctx, err, "could not run the command")
		s.record(id, "Command by "+by.Name, resultOf(err), detail)
		return CommandResult{}, err
	}
	s.record(id, "Command by "+by.Name,
		fmt.Sprintf("exit %d in %s", res.Exit, s.now().Sub(start).Round(time.Millisecond)), detail)
	return CommandResult{ExitCode: res.Exit, Stdout: string(res.Stdout), Stderr: string(res.Stderr)}, nil
}

// stopped maps an error of one command to the error the caller gets. A ctx
// that ended is returned as is; the command timeout and the output limit have
// their own errors; anything else gets failureText.
func (s *Service) stopped(ctx, cctx context.Context, err error, fallback string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, sshx.ErrOutputTooLarge) {
		return ErrOutputLimit
	}
	if errors.Is(cctx.Err(), context.DeadlineExceeded) {
		return ErrCommandTimeout
	}
	return errors.New(failureText(cctx, err, fallback))
}

// parsePublicKey accepts one plain ed25519, ecdsa or RSA (3072 bits or more)
// public key and returns its type and base64. Options, certificates, several
// lines and trailing data are refused. The texts never include the input.
func parsePublicKey(in string) (typ, b64 string, err error) {
	s := strings.TrimSpace(in)
	if s == "" {
		return "", "", errors.New("public_key is required")
	}
	if strings.ContainsAny(s, "\r\n") {
		return "", "", errors.New("send one public key on one line")
	}
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(s))
	if err != nil {
		return "", "", errors.New("public_key is not a valid public key")
	}
	if len(options) > 0 {
		return "", "", errors.New("public key options are not allowed; send the plain public key")
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return "", "", errors.New("unexpected data after the public key")
	}
	if _, isCert := key.(*ssh.Certificate); isCert {
		return "", "", errors.New("certificates are not accepted")
	}
	switch key.Type() {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521:
	case ssh.KeyAlgoRSA:
		ck, ok := key.(ssh.CryptoPublicKey)
		if !ok {
			return "", "", errors.New("public key is not valid")
		}
		rk, ok := ck.CryptoPublicKey().(*rsa.PublicKey)
		if !ok || rk.N.BitLen() < 3072 {
			return "", "", errors.New("RSA keys must be 3072 bits or more")
		}
	default:
		return "", "", errors.New("key type not accepted: use ed25519, ecdsa, or RSA of 3072 bits or more")
	}
	fields := strings.Fields(string(ssh.MarshalAuthorizedKey(key)))
	if len(fields) < 2 {
		return "", "", errors.New("public key is not valid")
	}
	return fields[0], fields[1], nil
}

// knownHostsLine is the known_hosts entry for a pinned PC. A port other than
// 22 is written as [host]:port.
func knownHostsLine(host string, port int, hostKey string) string {
	f := strings.Fields(hostKey)
	if len(f) < 2 {
		return ""
	}
	name := host
	if port != 22 {
		name = fmt.Sprintf("[%s]:%d", host, port)
	}
	return name + " " + f[0] + " " + f[1]
}

// withoutString returns list with every x removed.
func withoutString(list []string, x string) []string {
	out := make([]string, 0, len(list))
	for _, v := range list {
		if v != x {
			out = append(out, v)
		}
	}
	return out
}

// firstRunes returns at most n characters of s.
func firstRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	i := 0
	for k := range s {
		if i == n {
			return s[:k]
		}
		i++
	}
	return s
}
