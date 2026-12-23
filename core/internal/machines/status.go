package machines

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx"
	"golang.org/x/crypto/ssh"
)

// StatusScript is the POSIX sh script run on a PC to read its state. It prints
// key=value lines and never prints secrets.
const StatusScript = `os_name=$(uname -s 2>/dev/null)
echo "os=$os_name"
echo "arch=$(uname -m 2>/dev/null)"
if [ "$os_name" = Darwin ]; then
  echo "osversion=$(sw_vers -productVersion 2>/dev/null)"
else
  echo "osversion=$(grep '^PRETTY_NAME=' /etc/os-release 2>/dev/null | head -n 1 | cut -d= -f2- | tr -d '"')"
fi
oc=
if [ -x "$HOME/.opencode/bin/opencode" ]; then oc="$HOME/.opencode/bin/opencode"; fi
if [ -z "$oc" ]; then oc=$(command -v opencode 2>/dev/null); fi
if [ -n "$oc" ]; then
  echo "opencode=$oc"
  echo "opencode_version=$("$oc" --version 2>/dev/null | head -n 1 | sed 's/^opencode //; s/^v//')"
fi
GP_SJ="${XDG_CONFIG_HOME:-$HOME/.config}/opencode/service.json"
echo "webui_hostname=$(sed -n 's/.*"hostname"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$GP_SJ" 2>/dev/null | head -n 1)"
echo "webui_port=$(sed -n 's/.*"port"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p' "$GP_SJ" 2>/dev/null | head -n 1)"
df -P "$HOME" 2>/dev/null | awk 'NR==2 { gsub("%","",$5); print "disk_used_percent=" $5; print "disk_free_kb=" $4 }'
` + dshStatusSh

// ParseStatus reads the output of StatusScript. Unknown keys are ignored.
// OpencodeUntested is set when a version is present and is not 2.5.x. The
// web UI port defaults to opencode's 49374 when the file has none.
func ParseStatus(stdout []byte) Status {
	var st Status
	for _, line := range strings.Split(string(stdout), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "os":
			st.OS = value
		case "arch":
			st.Arch = value
		case "osversion":
			st.OSVersion = value
		case "disk_used_percent":
			if n, err := strconv.Atoi(value); err == nil && n >= 0 && n <= 100 {
				st.DiskUsedPercent = n
			}
		case "disk_free_kb":
			if n, err := strconv.ParseInt(value, 10, 64); err == nil && n >= 0 {
				st.DiskFreeBytes = n * 1024
			}
		case "opencode":
			st.OpencodePath = value
		case "opencode_version":
			v := strings.TrimPrefix(value, "opencode ")
			st.OpencodeVersion = strings.TrimPrefix(v, "v")
		case "webui_hostname":
			st.WebUIHost = value
		case "webui_port":
			if n, err := strconv.Atoi(value); err == nil {
				st.WebUIPort = n
			}
		case "dsh_version":
			st.DSHVersion = dshVersionOK(value)
		case "dsh_previous":
			st.DSHPrevious = dshVersionOK(value)
		case "dsh_node":
			st.DSHNode = dshVersionOK(value)
		case "dsh_service":
			switch value {
			case "active", "inactive", "failed", "activating", "deactivating":
				st.DSHService = value
			default:
				st.DSHService = "inactive"
			}
		case "dsh_listen":
			if _, _, err := net.SplitHostPort(value); err == nil {
				st.DSHListen = value
			}
		case "dsh_linger":
			st.DSHStopsAtLogout = value == "no"
		case "dsh_override":
			st.DSHOverridden = value == "1"
		case "dsh_rev":
			if len(value) == 64 {
				st.dshRev = value
			}
		case "dsh_key_sha":
			if len(value) == 64 {
				st.dshKeySHA = value
			}
		}
	}
	st.OpencodeUntested = st.OpencodeVersion != "" && !strings.HasPrefix(st.OpencodeVersion, "2.5.")
	st.OpencodeTooOld = opencodeTooOld(st.OpencodeVersion)
	if st.WebUIPort <= 0 {
		st.WebUIPort = defaultWebUIPort
	}
	return st
}

// webUIOn reports whether the PC's web UI port accepts a TCP connection from
// GoProxy, dialled at the PC's checked IP with a 2 s timeout.
func (s *Service) webUIOn(ctx context.Context, m config.Machine, port int) bool {
	ip, err := s.checkAddress(ctx, m.Host)
	if err != nil {
		return false
	}
	dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(dctx, "tcp", net.JoinHostPort(ip.String(), strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// signInStatus fills the sign-in fields from the PC's GoProxy user. It makes
// no call to opencode.
func (s *Service) signInStatus(m config.Machine, st Status) Status {
	d := s.opencodeDeps()
	if d.Users == nil || m.ConsoleUserID == "" {
		return st
	}
	st.Connected = d.Users.ConsoleTokenCount(m.ConsoleUserID) > 0
	if u, ok := d.Users.Get(m.ConsoleUserID); ok {
		st.LastUsed = u.LastSeen
	}
	return st
}

// removeKeyScript deletes the line in $GP_KEY from authorized_keys. grep
// exits 1 when no line is kept, which is not an error here.
const removeKeyScript = `AK="$HOME/.ssh/authorized_keys"
if [ -f "$AK" ]; then
  umask 077
  T="$AK.goproxy-tmp"
  grep -vxF -- "$GP_KEY" "$AK" > "$T"
  rc=$?
  if [ "$rc" -gt 1 ]; then rm -f "$T"; exit 1; fi
  chmod 600 "$T" && mv "$T" "$AK" || { rm -f "$T"; exit 1; }
fi
`

// removeKeyScriptFor returns removeKeyScript with line assigned to GP_KEY as a
// single-quoted shell word.
func removeKeyScriptFor(line string) string {
	quoted := "'" + strings.ReplaceAll(line, "'", `'\''`) + "'"
	return "GP_KEY=" + quoted + "\n" + removeKeyScript
}

// failureText maps an error to one of the fixed texts shown to users and kept
// in the activity log. Raw error strings never reach the UI.
func failureText(ctx context.Context, err error, fallback string) string {
	var hk *sshx.HostKeyError
	switch {
	case errors.As(err, &hk) && hk.Changed:
		return "host key changed"
	case errors.As(err, &hk):
		return "host key not confirmed"
	case errors.Is(err, sshx.ErrAddressNotAllowed):
		return sshx.ErrAddressNotAllowed.Error()
	case errors.Is(err, sshx.ErrWindows):
		return sshx.ErrWindows.Error()
	case ctx.Err() != nil || isTimeout(err):
		return "timed out"
	}
	var oe *net.OpError
	if errors.As(err, &oe) {
		return "could not connect"
	}
	return fallback
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// fingerprintOf returns the SHA256 fingerprint of an authorized_keys line, or
// "" when the line does not parse.
func fingerprintOf(authorized string) string {
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(authorized))
	if err != nil {
		return ""
	}
	return ssh.FingerprintSHA256(key)
}
