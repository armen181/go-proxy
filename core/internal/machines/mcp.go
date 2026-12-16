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

	"github.com/goproxy/goproxy-core/internal/config"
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

// mcpGrant is a grant GoProxy still tracks in memory.
type mcpGrant struct {
	ID        string
	MachineID string
	Expires   time.Time
}

// RunCommand runs command on the PC as its user through "sh -c" with no input
// and no terminal. by is the MCP key name for the activity log. It returns
// ErrCommandTimeout, ErrOutputLimit, or ctx's error when ctx ends first.
func (s *Service) RunCommand(ctx context.Context, id, by, command string, timeout time.Duration) (CommandResult, error) {
	m, ok := s.find(id)
	if !ok {
		return CommandResult{}, ErrNotFound
	}
	if strings.ContainsRune(command, 0) {
		return CommandResult{}, errors.New("the command contains a NUL byte")
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := s.now()
	detail := firstRunes(command, activityDetailLen)

	c, err := s.connect(cctx, m)
	if err != nil {
		err = s.stopped(ctx, cctx, err, "could not run the command")
		s.record(id, "Command by "+by, resultOf(err), detail)
		return CommandResult{}, err
	}
	defer func() { _ = c.Close() }()
	s.dropExpired(cctx, c)

	res, err := c.Run(cctx, commandScript(command))
	if err != nil {
		err = s.stopped(ctx, cctx, err, "could not run the command")
		s.record(id, "Command by "+by, resultOf(err), detail)
		return CommandResult{}, err
	}
	s.record(id, "Command by "+by,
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

// commandScript runs command as one single-quoted "sh -c" argument with stdin
// from /dev/null. Single quotes keep quotes, newlines, heredocs, $() and
// backslashes exactly as sent.
func commandScript(command string) string {
	return "sh -c " + shellQuote(command) + " </dev/null\n"
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// GrantAccess adds one line to the PC's authorized_keys that lets publicKey
// log in as the PC's user until d from now. The line is restricted and is
// removed by expiry-time (sshd refuses it after that, even when GoProxy is
// off). by is the MCP key name. Only the key type and base64 of the parsed key
// are written; the client's own text never is.
func (s *Service) GrantAccess(ctx context.Context, id, by, publicKey string, d time.Duration) (AccessGrant, error) {
	m, ok := s.find(id)
	if !ok {
		return AccessGrant{}, ErrNotFound
	}
	if d < MinAccessDuration || d > MaxAccessDuration {
		return AccessGrant{}, errors.New("minutes must be between 1 and 480")
	}
	typ, b64, err := parsePublicKey(publicKey)
	if err != nil {
		return AccessGrant{}, err
	}
	grantID, err := newID()
	if err != nil {
		return AccessGrant{}, err
	}
	expires := s.now().Add(d).Truncate(time.Second)
	gctx, cancel := context.WithTimeout(ctx, installTimeout)
	defer cancel()

	c, err := s.connect(gctx, m)
	if err != nil {
		err = s.stopped(ctx, gctx, err, "could not add access; nothing was changed")
		s.record(id, "SSH access by "+by, resultOf(err), "")
		return AccessGrant{}, err
	}
	defer func() { _ = c.Close() }()
	s.dropExpired(gctx, c)
	res, err := c.Run(gctx, grantScriptFor(typ, b64, grantID, expires.Unix()))
	if err == nil && res.Exit != 0 {
		err = errors.New("could not add access; nothing was changed")
	}
	if err != nil {
		err = s.stopped(ctx, gctx, err, "could not add access; nothing was changed")
		s.record(id, "SSH access by "+by, resultOf(err), "")
		return AccessGrant{}, err
	}
	s.record(id, "SSH access by "+by, "ok", "grant "+grantID+", until "+expires.UTC().Format(time.RFC3339))
	s.grantMu.Lock()
	s.grants[by] = append(s.grants[by], mcpGrant{ID: grantID, MachineID: id, Expires: expires})
	s.grantMu.Unlock()

	port := m.Port
	if port == 0 {
		port = 22
	}
	return AccessGrant{
		ID: grantID, MachineID: id, Host: m.Host, Port: port, User: m.User,
		KnownHosts: knownHostsLine(m.Host, port, m.HostKey), Expires: expires,
	}, nil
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

// dropExpired removes expired goproxy-mcp lines from the PC's authorized_keys.
// It is best effort: a failure here does not stop the caller.
func (s *Service) dropExpired(ctx context.Context, c *sshx.Client) {
	cctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	script := "GP_NOW=" + fmt.Sprint(s.now().Unix()) + "\n" + rewriteScript(
		`awk -v now="$GP_NOW" '{ n = split($NF, p, ":") } $NF ~ /^goproxy-mcp:/ && n == 3 && p[3] ~ /^[0-9]+$/ && p[3] + 0 <= now + 0 { next } { print }' "$AK" > "$T"`)
	_, _ = c.Run(cctx, script)
}

// revokeGrants takes the grants of owner (all owners when by is "") on m and
// removes their lines in the background. A grant whose removal fails is kept
// for the next try; its line ends at expiry-time anyway.
func (s *Service) revokeGrants(by string, m config.Machine) {
	s.grantMu.Lock()
	var taken []mcpGrant
	var owners []string
	for owner, list := range s.grants {
		if by != "" && owner != by {
			continue
		}
		var keep []mcpGrant
		for _, g := range list {
			if g.MachineID == m.ID {
				taken = append(taken, g)
				owners = append(owners, owner)
			} else {
				keep = append(keep, g)
			}
		}
		if len(keep) == 0 {
			delete(s.grants, owner)
		} else {
			s.grants[owner] = keep
		}
	}
	s.grantMu.Unlock()
	if len(taken) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), installTimeout)
		defer cancel()
		c, err := s.connect(ctx, m)
		failed := err != nil
		for i, g := range taken {
			ok := false
			if err == nil {
				res, rerr := c.Run(ctx, revokeScriptFor(g.ID))
				ok = rerr == nil && res.Exit == 0
			}
			if !ok {
				failed = true
				s.restoreGrant(owners[i], g)
			}
		}
		if c != nil {
			_ = c.Close()
		}
		result := "ok"
		if failed {
			result = "could not remove every line; they end at expiry"
		}
		s.record(m.ID, "SSH access removed", result, "")
	}()
}

func (s *Service) restoreGrant(owner string, g mcpGrant) {
	s.grantMu.Lock()
	defer s.grantMu.Unlock()
	s.grants[owner] = append(s.grants[owner], g)
}

// RevokeAccess removes the temporary SSH lines of the key by (its name; "" means
// every key) on the given PCs (all PCs when none is given). It returns at once;
// the removal runs in the background.
func (s *Service) RevokeAccess(by string, machineIDs ...string) {
	want := map[string]bool{}
	for _, id := range machineIDs {
		want[id] = true
	}
	for _, m := range s.live.Get().Machines {
		if len(machineIDs) == 0 || want[m.ID] {
			s.revokeGrants(by, m)
		}
	}
}

// RenameGrantOwner moves the tracked grants of a key that was renamed.
func (s *Service) RenameGrantOwner(oldName, newName string) {
	s.grantMu.Lock()
	defer s.grantMu.Unlock()
	if list, ok := s.grants[oldName]; ok {
		s.grants[newName] = append(s.grants[newName], list...)
		delete(s.grants, oldName)
	}
}

// ActiveGrants reports how many temporary SSH lines the key by holds (GoProxy's
// memory only).
func (s *Service) ActiveGrants(by string) int {
	s.grantMu.Lock()
	defer s.grantMu.Unlock()
	return len(s.grants[by])
}

// grantScriptFor sets the grant variables and returns grantScript.
func grantScriptFor(typ, b64, id string, exp int64) string {
	return "GP_TYPE=" + shellQuote(typ) + "\nGP_B64=" + shellQuote(b64) +
		"\nGP_ID=" + shellQuote(id) + "\nGP_EXP=" + shellQuote(fmt.Sprint(exp)) + "\n" + grantScript
}

// revokeScriptFor removes the lines of one grant.
func revokeScriptFor(id string) string {
	return "GP_TAG=" + shellQuote("goproxy-mcp:"+id+":") + "\n" + rewriteScript(
		`awk -v tag="$GP_TAG" 'index($NF, tag) == 1 { next } { print }' "$AK" > "$T"`)
}

// rewriteScript runs filter (which writes the kept lines to $T from $AK) and
// replaces authorized_keys only when the content changed. Nothing is written
// when there is nothing to remove.
func rewriteScript(filter string) string {
	return `umask 077
AK="$HOME/.ssh/authorized_keys"
[ -f "$AK" ] || exit 0
T="$AK.goproxy-tmp"
` + filter + ` || { rm -f "$T"; exit 1; }
if cmp -s "$AK" "$T"; then rm -f "$T"; exit 0; fi
chmod 600 "$T" && mv "$T" "$AK" || { rm -f "$T"; exit 1; }
`
}

// grantScript adds the line for GP_TYPE, GP_B64, GP_ID and GP_EXP (unix
// seconds). The expiry-time option is in the PC's local time: GNU date first,
// then BSD date (macOS). When neither works it fails before changing anything.
// Every other byte of authorized_keys is kept; a missing final newline is added
// before the line is appended; the file is written through a temp file.
const grantScript = `umask 077
case "$GP_EXP" in ''|*[!0-9]*) exit 1 ;; esac
GP_LOCAL=$(date -d "@$GP_EXP" +%Y%m%d%H%M%S 2>/dev/null)
case "$GP_LOCAL" in ''|*[!0-9]*) GP_LOCAL=$(date -r "$GP_EXP" +%Y%m%d%H%M%S 2>/dev/null) ;; esac
case "$GP_LOCAL" in ''|*[!0-9]*) exit 1 ;; esac
if [ ! -d "$HOME/.ssh" ]; then mkdir -m 700 "$HOME/.ssh" || exit 1; fi
AK="$HOME/.ssh/authorized_keys"
touch "$AK" || exit 1
[ -w "$AK" ] || exit 1
chmod 600 "$AK" || exit 1
T="$AK.goproxy-tmp"
GP_NOW=$(date +%s)
awk -v now="$GP_NOW" '{ n = split($NF, p, ":") } $NF ~ /^goproxy-mcp:/ && n == 3 && p[3] ~ /^[0-9]+$/ && p[3] + 0 <= now + 0 { next } { print }' "$AK" > "$T" || { rm -f "$T"; exit 1; }
printf 'restrict,pty,expiry-time="%s" %s %s goproxy-mcp:%s:%s\n' "$GP_LOCAL" "$GP_TYPE" "$GP_B64" "$GP_ID" "$GP_EXP" >> "$T" || { rm -f "$T"; exit 1; }
chmod 600 "$T" && mv "$T" "$AK" || { rm -f "$T"; exit 1; }
`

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
