package machines

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx"
)

// Actor is the MCP key an action is done for: ID owns grants, Name is shown in
// the activity log (a key can be renamed).
type Actor struct {
	ID   string
	Name string
}

// mcpGrant is a temporary login GoProxy still tracks (memory only).
type mcpGrant struct {
	ID        string
	Owner     string // Actor.ID (also persisted in the authorized_keys tag)
	MachineID string
	Expires   time.Time
}

// maxGrantsPerPC bounds how many temporary logins a PC can have at once.
const maxGrantsPerPC = 10

// errAccessEnded is returned when a grant was revoked while it was being made.
var errAccessEnded = errors.New("access ended")

// grantStore is the temporary SSH access given to MCP keys: grants by id, one
// lock per PC for changes to its authorized_keys, and the PCs whose expired
// lines are known to be gone. expiry-time in the PC's authorized_keys ends a
// grant that outlives a restart.
type grantStore struct {
	mu      sync.Mutex
	byID    map[string]mcpGrant
	locks   map[string]*sync.Mutex
	cleaned map[string]bool
	// retry is the pause between tries to reach a PC that is off.
	retry time.Duration
}

func newGrantStore() *grantStore {
	return &grantStore{
		byID: map[string]mcpGrant{}, locks: map[string]*sync.Mutex{}, cleaned: map[string]bool{},
		retry: time.Minute,
	}
}

// GrantAccess adds one line to the PC's authorized_keys that lets publicKey
// log in as the PC's user until d from now. The line is restricted, and sshd
// refuses it after its expiry-time even when GoProxy is off. Only the key type
// and base64 of the parsed key are written; the client's own text never is.
//
// The grant is tracked from before the PC is touched: a revocation that comes
// in while it is being made is seen, and a line that may have been written
// when something failed is removed again.
func (s *Service) GrantAccess(ctx context.Context, id string, by Actor, publicKey string, d time.Duration) (AccessGrant, error) {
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
	g := mcpGrant{ID: grantID, Owner: by.ID, MachineID: id, Expires: expires}
	if !s.addGrant(g) {
		return AccessGrant{}, fmt.Errorf("this PC already has %d temporary logins; wait until one ends", maxGrantsPerPC)
	}
	this := func(g mcpGrant) bool { return g.ID == grantID }
	fail := func(err error) (AccessGrant, error) {
		s.record(id, "SSH access by "+by.Name, resultOf(err), "")
		return AccessGrant{}, err
	}
	gctx, cancel := context.WithTimeout(ctx, installTimeout)
	defer cancel()

	c, err := s.connect(gctx, m)
	if err != nil {
		s.takeGrants(this)
		return fail(s.stopped(ctx, gctx, err, "could not add access"))
	}
	defer func() { _ = c.Close() }()
	unlock := s.lockKeys(id)
	res, err := c.Run(gctx, grantScriptForOwner(typ, b64, grantID, by.ID, int64(d/time.Second)))
	unlock()
	if err == nil && res.Exit != 0 {
		// The script changes the file in its last step only.
		s.takeGrants(this)
		msg := "could not add access; nothing was changed"
		if strings.Contains(string(res.Stderr), "authorized_keys changed") {
			msg = "authorized_keys changed outside GoProxy; nothing was changed"
		}
		return fail(errors.New(msg))
	}
	if err != nil {
		// The connection broke: the line may be there. Take it back, also when
		// the PC was removed from GoProxy meanwhile.
		s.takeGrants(this)
		go s.removeGrantLines(m, []mcpGrant{g})
		return fail(s.stopped(ctx, gctx, err, "could not add access"))
	}
	if _, still := s.find(id); !still {
		s.takeGrants(this)
		go s.removeGrantLines(m, []mcpGrant{g})
		return fail(errAccessEnded)
	}
	if !s.hasGrant(grantID) {
		// Revoked while the script ran. The revocation waits for the lock and
		// removes the line; the client must not be told that it has access.
		return fail(errAccessEnded)
	}
	s.record(id, "SSH access by "+by.Name, "ok", "grant "+grantID+", until "+expires.UTC().Format(time.RFC3339))

	port := m.Port
	if port == 0 {
		port = 22
	}
	return AccessGrant{
		ID: grantID, MachineID: id, Host: m.Host, Port: port, User: m.User,
		KnownHosts: knownHostsLine(m.Host, port, m.HostKey), Expires: expires,
	}, nil
}

// lockKeys serializes every change this GoProxy makes to a PC's
// authorized_keys. Two changes at once could lose lines, and with them the
// owner's own way in. It returns the unlock function.
func (s *Service) lockKeys(machineID string) func() {
	s.grants.mu.Lock()
	l := s.grants.locks[machineID]
	if l == nil {
		l = &sync.Mutex{}
		s.grants.locks[machineID] = l
	}
	s.grants.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// forgetEndedLocked stops tracking grants that have ended. Their lines go at
// the next connect to the PC.
func (s *Service) forgetEndedLocked() {
	now := s.now()
	for id, g := range s.grants.byID {
		if !g.Expires.After(now) {
			delete(s.grants.byID, id)
			s.grants.cleaned[g.MachineID] = false
		}
	}
}

// addGrant tracks g, unless its PC has too many live grants.
func (s *Service) addGrant(g mcpGrant) bool {
	s.grants.mu.Lock()
	defer s.grants.mu.Unlock()
	s.forgetEndedLocked()
	n := 0
	for _, x := range s.grants.byID {
		if x.MachineID == g.MachineID {
			n++
		}
	}
	if n >= maxGrantsPerPC {
		return false
	}
	s.grants.byID[g.ID] = g
	return true
}

func (s *Service) hasGrant(id string) bool {
	s.grants.mu.Lock()
	defer s.grants.mu.Unlock()
	_, ok := s.grants.byID[id]
	return ok
}

// takeGrants stops tracking the grants that match and returns them.
func (s *Service) takeGrants(match func(mcpGrant) bool) []mcpGrant {
	s.grants.mu.Lock()
	defer s.grants.mu.Unlock()
	var taken []mcpGrant
	for id, g := range s.grants.byID {
		if match(g) {
			taken = append(taken, g)
			delete(s.grants.byID, id)
		}
	}
	return taken
}

// ActiveGrants reports how many temporary logins the key owner holds.
func (s *Service) ActiveGrants(owner string) int {
	s.grants.mu.Lock()
	defer s.grants.mu.Unlock()
	s.forgetEndedLocked()
	n := 0
	for _, g := range s.grants.byID {
		if g.Owner == owner {
			n++
		}
	}
	return n
}

// RevokeAccess ends the temporary logins of the key owner ("" means every key)
// on the given PCs (all PCs when none is given). It returns at once; the lines
// are removed in the background.
func (s *Service) RevokeAccess(owner string, machineIDs ...string) {
	match := func(g mcpGrant) bool {
		return (owner == "" || g.Owner == owner) && (len(machineIDs) == 0 || slices.Contains(machineIDs, g.MachineID))
	}
	byPC := map[string][]mcpGrant{}
	for _, g := range s.takeGrants(match) {
		byPC[g.MachineID] = append(byPC[g.MachineID], g)
	}
	// Also scan the target PCs: after a GoProxy restart the in-memory grant
	// list is empty, but the owner tag is in each authorized_keys line, so a
	// revoked key can still remove the login it was given before the restart.
	targets := map[string]bool{}
	if len(machineIDs) > 0 {
		for _, id := range machineIDs {
			targets[id] = true
		}
	} else {
		for _, m := range s.live.Get().Machines {
			targets[m.ID] = true
		}
	}
	for id := range targets {
		list := byPC[id]
		delete(byPC, id)
		if m, ok := s.find(id); ok {
			// With tracked grants remove their ids; otherwise remove only
			// this owner's lines (all temporary lines when owner == "").
			go s.removeGrantLinesFor(m, list, owner, len(list) == 0)
		}
	}
	for id, list := range byPC {
		if m, ok := s.find(id); ok {
			go s.removeGrantLinesFor(m, list, owner, false)
		}
	}
}

// removeGrantLines takes the lines of grants out of the PC's authorized_keys.
// While the PC is off it tries again until the last grant has ended by itself.
func (s *Service) removeGrantLines(m config.Machine, grants []mcpGrant) {
	s.removeGrantLinesFor(m, grants, "", false)
}

func (s *Service) removeGrantLinesFor(m config.Machine, grants []mcpGrant, owner string, scanOwner bool) {
	var last time.Time
	ids := make([]string, 0, len(grants))
	for _, g := range grants {
		ids = append(ids, g.ID)
		if g.Expires.After(last) {
			last = g.Expires
		}
	}
	if scanOwner && last.IsZero() {
		last = s.now().Add(MaxAccessDuration)
	}
	for first := true; ; first = false {
		if s.removeLinesOnceOwner(m, ids, owner, scanOwner) {
			s.record(m.ID, "SSH access removed", "ok", "")
			return
		}
		if first {
			s.record(m.ID, "SSH access removed", "the PC does not answer; trying again until "+
				last.UTC().Format(time.RFC3339)+", when the access ends by itself", "")
		}
		if !s.now().Add(s.grants.retry).Before(last) {
			return
		}
		time.Sleep(s.grants.retry)
	}
}

func (s *Service) removeLinesOnceOwner(m config.Machine, ids []string, owner string, scanOwner bool) bool {
	ctx, cancel := context.WithTimeout(context.Background(), installTimeout)
	defer cancel()
	c, err := s.connect(ctx, m)
	if err != nil {
		return false
	}
	defer func() { _ = c.Close() }()
	defer s.lockKeys(m.ID)()
	all := ""
	if owner == "" && scanOwner && len(ids) == 0 {
		all = "1"
	}
	ownerTag := ""
	if scanOwner && owner != "" {
		ownerTag = ownerTagOf(owner)
	}
	script := "GP_IDS=" + shellQuote(strings.Join(ids, " ")) + "\nGP_OWNER=" + shellQuote(ownerTag) +
		"\nGP_ALL=" + shellQuote(all) + "\n" + rewriteScript(revokeFilter)
	res, err := c.Run(ctx, script)
	return err == nil && res.Exit == 0
}

// dropExpired removes expired temporary lines from the PC's authorized_keys:
// once after GoProxy starts, and after a grant has ended. It is best effort.
func (s *Service) dropExpired(ctx context.Context, c *sshx.Client, machineID string) {
	s.grants.mu.Lock()
	s.forgetEndedLocked()
	done := s.grants.cleaned[machineID]
	s.grants.cleaned[machineID] = true
	s.grants.mu.Unlock()
	if done {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	defer s.lockKeys(machineID)()
	if res, err := c.Run(cctx, rewriteScript(expiredFilter)); err != nil || res.Exit != 0 {
		s.grants.mu.Lock()
		s.grants.cleaned[machineID] = false
		s.grants.mu.Unlock()
	}
}

// removeAllGrantLines takes every temporary line out over an open connection.
// Used before GoProxy's own key is removed: afterwards it cannot log in.
func (s *Service) removeAllGrantLines(ctx context.Context, c *sshx.Client, machineID string) error {
	if res, err := c.Run(ctx, rewriteScript(allFilter)); err != nil || res.Exit != 0 {
		return errors.New("could not remove the temporary logins")
	}
	s.takeGrants(func(g mcpGrant) bool { return g.MachineID == machineID })
	return nil
}

// grantScriptFor is grantScriptForOwner without an owner tag.
func grantScriptFor(typ, b64, id string, seconds int64) string {
	return grantScriptForOwner(typ, b64, id, "", seconds)
}

// grantScriptForOwner sets the grant variables and returns the script that
// writes the per-grant session wrapper and adds the authorized_keys line. The
// expiry is counted on the PC's own clock, which is the one sshd uses.
func grantScriptForOwner(typ, b64, id, owner string, seconds int64) string {
	ownerTag := ownerTagOf(owner)
	return "GP_TYPE=" + shellQuote(typ) + "\nGP_B64=" + shellQuote(b64) +
		"\nGP_ID=" + shellQuote(id) + "\nGP_OWNER=" + shellQuote(ownerTag) +
		"\nGP_SECS=" + shellQuote(fmt.Sprint(seconds)) + "\n" +
		grantPrologue + grantWrapperWrite(id, ownerTag) + rewriteScript(grantFilter)
}

// ownerTagOf keeps the grant owner's id in a comment without spaces or
// colons; safe ids (the usual hex ones) are unchanged.
func ownerTagOf(owner string) string {
	if owner == "" {
		return "-"
	}
	var b strings.Builder
	for i := 0; i < len(owner); i++ {
		c := owner[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	if b.Len() == 0 {
		return "-"
	}
	return b.String()
}

// grantWrapperWrite creates ~/.ssh/goproxy-mcp-<id>.sh, the forced command
// that ends the session when the grant expires: sshd's expiry-time refuses new
// logins only. GP_EXP comes from grantPrologue, so a late login ends with the
// grant too.
//
// The watcher holds none of the session's files, or sshd would keep a finished
// command open until the expiry. It looks every few seconds whether the session
// is still there: one long sleep would later signal whatever process has that
// number then. It signals the whole process group (sshd starts one per
// session), because a command can have children.
func grantWrapperWrite(id, owner string) string {
	return `GP_SH="$HOME/.ssh/goproxy-mcp-` + id + `.sh"
{ printf '#!/bin/sh\n# GoProxy temporary SSH access ` + id + ` owner %s\nGP_EXP=%s\n' ` + shellQuote(owner) + ` "$GP_EXP"
cat <<'GOPROXY_EOF'
if [ "$(date +%s)" -ge "$GP_EXP" ]; then
  echo "GoProxy temporary SSH access has expired." >&2
  exit 1
fi
(
  trap '' HUP INT QUIT TERM
  while kill -0 "$$"; do
    GP_LEFT=$((GP_EXP - $(date +%s)))
    if [ "$GP_LEFT" -le 0 ]; then
      for GP_SIG in TERM HUP; do kill -s "$GP_SIG" -- "-$$" || kill -s "$GP_SIG" "$$"; done
      exit
    fi
    [ "$GP_LEFT" -le 5 ] || GP_LEFT=5
    sleep "$GP_LEFT"
  done
) </dev/null >/dev/null 2>&1 &
if [ -n "${SSH_ORIGINAL_COMMAND:-}" ]; then
  exec "${SHELL:-/bin/sh}" -c "$SSH_ORIGINAL_COMMAND"
fi
exec "${SHELL:-/bin/sh}" -i
GOPROXY_EOF
} > "$GP_SH" && chmod 700 "$GP_SH" || exit 1
`
}

// The filters below read "$AK" and write what stays to "$T". Every temporary
// line ends in goproxy-mcp:<grant id>:<unix expiry>:<owner tag>.
const (
	expiredFilter = `GP_NOW=$(date +%s)
awk -v now="$GP_NOW" '{ n = split($NF, p, ":"); } $NF ~ /^goproxy-mcp:/ && (n == 3 || n == 4) && p[3] ~ /^[0-9]+$/ && p[3] + 0 <= now + 0 { next } { print }' "$AK" > "$T"`

	revokeFilter = `awk -v ids="$GP_IDS" -v owner="$GP_OWNER" -v all="$GP_ALL" 'BEGIN { n = split(ids, a, " "); for (i = 1; i <= n; i++) gone[a[i]] = 1 } { k = split($NF, p, ":") } $NF ~ /^goproxy-mcp:/ && ((all == "1") || (k >= 3 && (p[2] in gone)) || (owner != "-" && owner != "" && k == 4 && p[4] == owner)) { next } { print }' "$AK" > "$T"`

	allFilter = `awk '$NF ~ /^goproxy-mcp:/ { next } { print }' "$AK" > "$T"`

	grantFilter = expiredFilter + ` &&
printf 'restrict,pty,expiry-time="%s",command="$HOME/.ssh/goproxy-mcp-%s.sh" %s %s goproxy-mcp:%s:%s:%s\n' "$GP_LOCAL" "$GP_ID" "$GP_TYPE" "$GP_B64" "$GP_ID" "$GP_EXP" "$GP_OWNER" >> "$T"`

	// grantPrologue computes the expiry. expiry-time is in the PC's local time:
	// GNU date first, then BSD date (macOS). A TZ of the user is not what sshd
	// uses. When neither date works it stops before anything is changed.
	grantPrologue = `unset TZ
GP_EXP=$(( $(date +%s) + GP_SECS )) || exit 1
GP_LOCAL=$(date -d "@$GP_EXP" +%Y%m%d%H%M%S 2>/dev/null)
case "$GP_LOCAL" in ''|*[!0-9]*) GP_LOCAL=$(date -r "$GP_EXP" +%Y%m%d%H%M%S 2>/dev/null) ;; esac
case "$GP_LOCAL" in ''|*[!0-9]*) exit 1 ;; esac
umask 077
if [ ! -d "$HOME/.ssh" ]; then mkdir -m 700 "$HOME/.ssh" || exit 1; fi
[ -e "$HOME/.ssh/authorized_keys" ] || : > "$HOME/.ssh/authorized_keys" || exit 1
[ -w "$HOME/.ssh/authorized_keys" ] || exit 1
`
)

// rewriteScript runs filter and then replaces authorized_keys in one step. The
// file decides who can log in, so it is replaced only when every line that is
// not ours is still there, and nothing is written when nothing changed. A
// symlink (dotfiles) stays a symlink.
func rewriteScript(filter string) string {
	return `umask 077
AK="$HOME/.ssh/authorized_keys"
[ -f "$AK" ] || exit 0
if [ -L "$AK" ]; then AK=$(readlink -f "$AK") && [ -n "$AK" ] || exit 1; fi
T=$(mktemp "$AK.goproxy-XXXXXX") || exit 1
trap '[ ! -e "$T" ] || rm "$T"' EXIT
{ ` + filter + `
} || exit 1
gp_others() { awk '$NF !~ /^goproxy-mcp:/' "$1"; }
if [ "$(gp_others "$AK" | cksum)" != "$(gp_others "$T" | cksum)" ]; then
  echo "authorized_keys changed outside GoProxy; nothing was changed" >&2
  exit 1
fi
cmp -s "$AK" "$T" && exit 0
chmod 600 "$T" && mv "$T" "$AK"
# Remove wrapper scripts whose grant line is gone.
for f in "$HOME/.ssh"/goproxy-mcp-*.sh; do
  [ -e "$f" ] || continue
  gp_id=${f##*/goproxy-mcp-}
  gp_id=${gp_id%.sh}
  grep -q "goproxy-mcp:$gp_id:" "$AK" || rm -f "$f"
done
`
}
