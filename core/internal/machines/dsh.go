package machines

// DeepSeek Harness (dsh) on a PC: install (a private Node 24 and dsh under
// ~/.local/share/goproxy/dsh), connect to GoProxy (its own API user, the key
// in ~/.dsh/.env, GoProxy's provider and default model in the home patch),
// and the web UI as a user service. See
// docs/superpowers/specs/2026-12-19-dsh-remote-pcs-design.md.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/console"
	"github.com/goproxy/goproxy-core/internal/sshx"
)

// The dsh actions a PC page can start.
const (
	ActionDSHSetup      Action = "dsh-setup"
	ActionDSHUpdate     Action = "dsh-update"
	ActionDSHRestart    Action = "dsh-restart"
	ActionDSHDisconnect Action = "dsh-disconnect"
	// ActionDSHRollback changes to the other dsh copy on the PC (dshversions.go).
	ActionDSHRollback Action = "dsh-rollback"
)

// IsDSHAction reports the dsh actions.
func IsDSHAction(a Action) bool {
	switch a {
	case ActionDSHSetup, ActionDSHUpdate, ActionDSHRestart, ActionDSHDisconnect, ActionDSHRollback:
		return true
	}
	return false
}

const (
	// DSHDefaultPort is dsh's own default web UI port.
	DSHDefaultPort = 3080
	// dshMinFreeMB: Node is about 200 MB and dsh with its packages about
	// 900 MB (1.1 GB measured), plus room for an update next to the old copy.
	dshMinFreeMB = 1536
	// dshInstallTimeout covers the Node download and the npm install.
	dshInstallTimeout = 15 * time.Minute
	// dshStreamIdleMs is how long dsh waits for the next bytes of a reply.
	// GoProxy's peak-hour and quota holds send counted SSE data events every
	// 15 s (comments did not count), and its upstream watchdog aborts a
	// silent provider stream after 5 minutes; 10 minutes is comfortably
	// longer than both and still catches a stalled connection in minutes.
	dshStreamIdleMs = 10 * 60 * 1000
	exitDSHMissing  = 3
	dshMissingText  = "DeepSeek Harness is not installed on this PC; use Set up DSH first"
	dshNotRunning   = "the DSH web UI is not running on this PC; use Restart"
)

// dshLoginWait is how long setup waits for dsh to print its login link (it
// took 4 s on the test PC).
var dshLoginWait = 90 * time.Second

// findDSHSh exits exitDSHMissing when GoProxy's dsh copy is not there.
const findDSHSh = `GP_D="$HOME/.local/share/goproxy/dsh"
if [ ! -x "$GP_D/npm/bin/dsh" ]; then echo "DeepSeek Harness is not installed" >&2; exit 3; fi
`

// dshOverrideSh prints dsh_override=1 when DSH's own web-profile patch
// (~/.dsh/profiles/web/cordis.patch.yml) defines a provider named goproxy: it
// is applied after GoProxy's home patch and replaces GoProxy's provider, so
// DSH never reaches GoProxy. It looks for a goproxy: key directly under a
// providers: key; awk with POSIX features only.
const dshOverrideSh = `GP_W="$HOME/.dsh/profiles/web/cordis.patch.yml"
if [ -f "$GP_W" ] && awk '
BEGIN { p = -1; c = -1 }
/^[ \t]*(#|$)/ { next }
{ match($0, /^ */); i = RLENGTH }
p >= 0 && i <= p { p = -1; c = -1 }
p >= 0 && c < 0 { c = i }
p >= 0 && i == c && $0 ~ /^ *goproxy:[ \t]*(#.*)?$/ { found = 1 }
$0 ~ /^ *providers:[ \t]*(#.*)?$/ { p = i; c = -1 }
END { exit !found }
' "$GP_W"; then echo "dsh_override=1"; fi
GP_W=
`

// dshOverrideWarning is Set up DSH's line when dshOverrideSh finds one.
const dshOverrideWarning = "Warning: DSH's own web settings (~/.dsh/profiles/web/cordis.patch.yml) define a provider named goproxy, which replaces GoProxy's, so DSH cannot use GoProxy. Rename or remove that provider there; GoProxy does not change that file."

// dshStatusSh is the dsh part of StatusScript. It prints the hash of the
// key in ~/.dsh/.env, never the key.
const dshStatusSh = dshOverrideSh + `GP_D="$HOME/.local/share/goproxy/dsh"
if [ -f "$GP_D/npm/lib/node_modules/@deepseek-ai/dsh/package.json" ]; then
  echo "dsh_version=$(sed -n 's/^[[:space:]]*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$GP_D/npm/lib/node_modules/@deepseek-ai/dsh/package.json" | head -n 1)"
  echo "dsh_node=$("$GP_D/node/bin/node" -v 2>/dev/null | sed 's/^v//')"
  for GP_V in "$GP_D"/versions/*/.goproxy-ok; do
    [ -f "$GP_V" ] || continue
    GP_V=${GP_V%/.goproxy-ok}; GP_V=${GP_V##*/}
    [ "$(readlink "$GP_D/npm" 2>/dev/null)" = "versions/$GP_V" ] || echo "dsh_previous=$GP_V"
  done
fi
GP_K=$(sed -n 's/^GOPROXY_API_KEY=//p' "$HOME/.dsh/.env" 2>/dev/null | tail -n 1)
if [ -n "$GP_K" ]; then
  echo "dsh_key_sha=$(printf '%s' "$GP_K" | { sha256sum 2>/dev/null || shasum -a 256; } | cut -d' ' -f1)"
fi
GP_K=
GP_U="$HOME/.config/systemd/user/goproxy-dsh.service"
[ "$os_name" = Darwin ] && GP_U="$HOME/Library/LaunchAgents/ai.goproxy.dsh.plist"
if [ -f "$GP_U" ]; then
  echo "dsh_listen=$(sed -n 's/.*goproxy-dsh-listen: \([^ ]*\).*/\1/p' "$GP_U" | head -n 1)"
  if [ "$os_name" = Darwin ]; then
    if launchctl print "gui/$(id -u)/ai.goproxy.dsh" >/dev/null 2>&1; then echo "dsh_service=active"; else echo "dsh_service=inactive"; fi
  else
    echo "dsh_service=$(XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" systemctl --user is-active goproxy-dsh.service 2>/dev/null)"
  fi
fi
`

// dshInstallSh downloads Node 24 (checked against nodejs.org's SHASUMS256),
// installs the newest dsh with that Node's npm beside the copy in use, changes
// to it, and writes ~/.local/bin/dsh unless the owner has a dsh of their own
// there.
const dshInstallSh = dshVersionsSh + `GP_D="$HOME/.local/share/goproxy/dsh"
command -v curl >/dev/null 2>&1 || { echo "curl is missing on this PC" >&2; exit 4; }
case "$(uname -s)" in Linux) GP_OS=linux;; Darwin) GP_OS=darwin;; *) echo "this system is not supported" >&2; exit 4;; esac
case "$(uname -m)" in x86_64|amd64) GP_A=x64;; aarch64|arm64) GP_A=arm64;; *) echo "this processor ($(uname -m)) is not supported" >&2; exit 4;; esac
mkdir -p "$GP_D" && cd "$GP_D" || exit 1
GP_SUMS=$(curl -fsSL https://nodejs.org/dist/latest-v24.x/SHASUMS256.txt) || { echo "could not reach nodejs.org" >&2; exit 1; }
GP_F=$(printf '%s\n' "$GP_SUMS" | awk -v f="-$GP_OS-$GP_A.tar.gz" 'length($2) > length(f) && substr($2, length($2) - length(f) + 1) == f { print $2; exit }')
[ -n "$GP_F" ] || { echo "nodejs.org has no Node 24 for this PC" >&2; exit 1; }
GP_V=$(printf '%s' "$GP_F" | sed 's/^node-v\([0-9.]*\)-.*/\1/')
if [ "$("$GP_D/node/bin/node" -v 2>/dev/null)" = "v$GP_V" ]; then
  echo "Node $GP_V is already installed"
else
  echo "Downloading Node $GP_V"
  curl -fsSL "https://nodejs.org/dist/latest-v24.x/$GP_F" -o node.tar.gz.part || { rm -f node.tar.gz.part; echo "the Node download failed" >&2; exit 1; }
  GP_WANT=$(printf '%s\n' "$GP_SUMS" | awk -v f="$GP_F" '$2 == f { print $1 }')
  GP_GOT=$({ sha256sum node.tar.gz.part 2>/dev/null || shasum -a 256 node.tar.gz.part; } | cut -d' ' -f1)
  if [ -z "$GP_WANT" ] || [ "$GP_WANT" != "$GP_GOT" ]; then rm -f node.tar.gz.part; echo "the Node download does not match the checksum on nodejs.org" >&2; exit 1; fi
  rm -rf node.new && mkdir node.new && tar -xzf node.tar.gz.part -C node.new --strip-components=1 || { rm -rf node.new node.tar.gz.part; echo "could not unpack Node" >&2; exit 1; }
  rm -f node.tar.gz.part
  rm -rf node.old
  if [ -d node ]; then mv node node.old || exit 1; fi
  mv node.new node || exit 1
  rm -rf node.old
fi
PATH="$GP_D/node/bin:$PATH"; export PATH
GP_NEW=$("$GP_D/node/bin/npm" view "@deepseek-ai/dsh@latest" version --loglevel=error </dev/null | tail -n 1)
case "$GP_NEW" in [0-9]*) ;; *) echo "npm did not say which DeepSeek Harness version is the newest" >&2; exit 1;; esac
case "$GP_NEW" in *[!0-9A-Za-z.+-]*) echo "npm answered with an unusable version" >&2; exit 1;; esac
gp_keep_old_layout || exit 1
GP_NOW=$(gp_version npm)
if [ "$GP_NOW" = "$GP_NEW" ]; then
  echo "DeepSeek Harness $GP_NEW is the newest version"
else
  if [ ! -f "versions/$GP_NEW/.goproxy-ok" ]; then
    echo "Installing DeepSeek Harness $GP_NEW with npm (this takes a few minutes)"
    rm -rf "versions/$GP_NEW" && mkdir -p "versions/$GP_NEW" || exit 1
    "$GP_D/node/bin/npm" install -g --prefix "$GP_D/versions/$GP_NEW" "@deepseek-ai/dsh@$GP_NEW" --no-fund --no-audit --loglevel=error </dev/null || { rm -rf "versions/$GP_NEW"; echo "npm could not install DeepSeek Harness" >&2; exit 1; }
    "versions/$GP_NEW/bin/dsh" --version </dev/null >/dev/null 2>&1 || { rm -rf "versions/$GP_NEW"; echo "DeepSeek Harness $GP_NEW does not run on this PC" >&2; exit 1; }
    : > "versions/$GP_NEW/.goproxy-ok" || exit 1
  fi
  gp_use "$GP_NEW" || exit 1
  for GP_V in versions/*; do
    case "$GP_V" in "versions/$GP_NEW"|"versions/$GP_NOW") ;; *) rm -rf "$GP_V";; esac
  done
fi
` + dshWrapperSh + `echo "DeepSeek Harness $(gp_version npm) is installed"
`

// dshWrapperSh writes ~/.local/bin/dsh, which runs GoProxy's dsh copy with
// its own Node, unless the owner has a dsh of their own there.
const dshWrapperSh = `GP_W="$HOME/.local/bin/dsh"
if [ ! -e "$GP_W" ] || grep -q 'Written by GoProxy (Remote PCs)' "$GP_W" 2>/dev/null; then
  mkdir -p "$HOME/.local/bin" || exit 1
  cat > "$GP_W.goproxy-tmp" <<'GP_WRAPPER'
#!/bin/sh
# Written by GoProxy (Remote PCs): DeepSeek Harness with its own Node.
GP_D="$HOME/.local/share/goproxy/dsh"
PATH="$GP_D/npm/bin:$GP_D/node/bin:$PATH" exec "$GP_D/npm/bin/dsh" "$@"
GP_WRAPPER
  chmod 755 "$GP_W.goproxy-tmp" && mv -f "$GP_W.goproxy-tmp" "$GP_W" || exit 1
else
  echo "~/.local/bin/dsh is your own program; GoProxy left it as it is"
fi
`

// dshEnvSh replaces the $GP_VAR line of ~/.dsh/.env, keeping the other
// lines, which GoProxy never reads. GP_KEY empty removes the line.
const dshEnvSh = `umask 077
mkdir -p "$HOME/.dsh" || exit 1
GP_F="$HOME/.dsh/.env"
GP_T="$GP_F.goproxy-tmp"
if [ -f "$GP_F" ]; then
  grep -v "^$GP_VAR=" "$GP_F" > "$GP_T"
  [ $? -le 1 ] || { rm -f "$GP_T"; exit 1; }
else
  : > "$GP_T" || exit 1
fi
if [ -n "$GP_KEY" ]; then printf '%s=%s\n' "$GP_VAR" "$GP_KEY" >> "$GP_T" || { rm -f "$GP_T"; exit 1; }; fi
GP_KEY=
chmod 600 "$GP_T" && mv -f "$GP_T" "$GP_F" || { rm -f "$GP_T"; exit 1; }
`

// dshLoginSh prints the login link of the running web UI (it holds the
// process token: never logged, never stored).
const dshLoginSh = `GP_L="$HOME/.local/share/goproxy/dsh/web.log"
[ -f "$GP_L" ] && grep -o 'https*://[^ ]*token=[^ ]*' "$GP_L" | tail -n 1
exit 0
`

// dshStopSh stops and removes the web UI service.
const dshStopSh = `if [ "$(uname -s)" = Darwin ]; then
  launchctl bootout "gui/$(id -u)/ai.goproxy.dsh" >/dev/null 2>&1
  rm -f "$HOME/Library/LaunchAgents/ai.goproxy.dsh.plist"
else
  export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"
  systemctl --user disable --now goproxy-dsh.service >/dev/null 2>&1
  rm -f "$HOME/.config/systemd/user/goproxy-dsh.service"
  systemctl --user daemon-reload >/dev/null 2>&1
fi
rm -f "$HOME/.local/share/goproxy/dsh/web.log"
exit 0
`

var (
	dshLoginRe   = regexp.MustCompile(`^https?://[A-Za-z0-9.:\[\]-]+/\?token=[A-Za-z0-9._~%-]+$`)
	dshVersionRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]{0,63}$`)
	dshHostRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)
)

// dshListen is where the web UI listens.
type dshListen struct {
	Host string // an IP literal
	Port int
}

func (l dshListen) String() string { return net.JoinHostPort(l.Host, strconv.Itoa(l.Port)) }

// dshServiceScript writes the user service for the web UI (systemd on Linux,
// launchd on macOS), restarts it and, on Linux, turns on lingering so it also
// runs while nobody is logged in. trusted is an extra Host name dsh accepts
// ("" for none). The old web.log goes first, so the next login link read is
// this start's.
func dshServiceScript(l dshListen, trusted string) (string, error) {
	if net.ParseIP(l.Host) == nil || l.Port < 1 || l.Port > 65535 {
		return "", errors.New("invalid web UI address")
	}
	if trusted != "" && !dshHostRe.MatchString(trusted) {
		return "", errors.New("invalid host name")
	}
	args := "--profile web --no-open --host " + l.Host + " --port " + strconv.Itoa(l.Port)
	if trusted != "" {
		args += " --trusted-host " + trusted
	}
	// Both service managers run this through /bin/sh. Only IP literals,
	// digits and checked host names go in it.
	cmd := func(home string) string {
		d := home + "/.local/share/goproxy/dsh"
		return `umask 077; cd "` + home + `" || exit 1; PATH="` + d + `/npm/bin:` + d + `/node/bin:/usr/local/bin:/usr/bin:/bin"; export PATH; exec dsh ` + args + ` > "` + d + `/web.log" 2>&1`
	}
	listen := "goproxy-dsh-listen: " + l.String()
	var b strings.Builder
	b.WriteString(findDSHSh)
	b.WriteString("rm -f \"$GP_D/web.log\"\n")
	b.WriteString("if [ \"$(uname -s)\" = Darwin ]; then\n")
	b.WriteString("  GP_P=\"$HOME/Library/LaunchAgents/ai.goproxy.dsh.plist\"\n")
	b.WriteString("  mkdir -p \"$HOME/Library/LaunchAgents\" || exit 1\n")
	b.WriteString("  cat > \"$GP_P.goproxy-tmp\" <<'GP_PLIST_EOF'\n")
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- Written by GoProxy (Remote PCs): DeepSeek Harness web UI. ` + listen + ` -->
<plist version="1.0"><dict>
<key>Label</key><string>ai.goproxy.dsh</string>
<key>ProgramArguments</key><array><string>/bin/sh</string><string>-c</string><string>` + xmlText(cmd("$HOME")) + `</string></array>
<key>RunAtLoad</key><true/>
<key>KeepAlive</key><true/>
</dict></plist>
GP_PLIST_EOF
`)
	b.WriteString("  mv -f \"$GP_P.goproxy-tmp\" \"$GP_P\" || exit 1\n")
	b.WriteString("  launchctl bootout \"gui/$(id -u)/ai.goproxy.dsh\" >/dev/null 2>&1\n")
	// bootout returns before the agent is gone; bootstrap fails until it is.
	b.WriteString("  GP_I=0; while launchctl print \"gui/$(id -u)/ai.goproxy.dsh\" >/dev/null 2>&1 && [ \"$GP_I\" -lt 20 ]; do sleep 0.5; GP_I=$((GP_I+1)); done\n")
	b.WriteString("  launchctl bootstrap \"gui/$(id -u)\" \"$GP_P\" || { echo \"could not start the web UI service; on macOS someone must be logged in on the PC\" >&2; exit 1; }\n")
	b.WriteString("else\n")
	b.WriteString("  export XDG_RUNTIME_DIR=\"${XDG_RUNTIME_DIR:-/run/user/$(id -u)}\"\n")
	b.WriteString("  GP_U=\"$HOME/.config/systemd/user/goproxy-dsh.service\"\n")
	b.WriteString("  mkdir -p \"$HOME/.config/systemd/user\" || exit 1\n")
	b.WriteString("  cat > \"$GP_U.goproxy-tmp\" <<'GP_UNIT_EOF'\n")
	b.WriteString(`# Written by GoProxy (Remote PCs): DeepSeek Harness web UI. GoProxy rewrites this file.
# ` + listen + `
[Unit]
Description=DeepSeek Harness web UI (set up by GoProxy)

[Service]
Type=simple
ExecStart=/bin/sh -c '` + cmd("%h") + `'
Restart=on-failure
RestartSec=10

[Install]
WantedBy=default.target
GP_UNIT_EOF
`)
	b.WriteString("  mv -f \"$GP_U.goproxy-tmp\" \"$GP_U\" || exit 1\n")
	b.WriteString("  systemctl --user daemon-reload && systemctl --user enable goproxy-dsh.service >/dev/null 2>&1 && systemctl --user restart goproxy-dsh.service || { echo \"could not start the web UI service (systemctl --user)\" >&2; exit 1; }\n")
	b.WriteString("  if [ \"$(loginctl show-user \"$(id -un)\" -p Linger --value 2>/dev/null)\" != yes ]; then\n")
	b.WriteString("    if loginctl enable-linger \"$(id -un)\" >/dev/null 2>&1; then echo \"The web UI now also starts at boot\"; else echo \"The web UI runs while you are logged in on the PC. To start it at boot, run once on the PC: sudo loginctl enable-linger $(id -un)\"; fi\n")
	b.WriteString("  fi\n")
	b.WriteString("fi\n")
	return b.String(), nil
}

// xmlText escapes s for an XML text node.
func xmlText(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// dshKeyScript sets the API key line of ~/.dsh/.env ("" removes it).
func dshKeyScript(key string) (string, error) { return dshEnvScript(dshKeyEnv, key) }

var dshEnvValueRe = regexp.MustCompile(`^[A-Za-z0-9_-]*$`)

// dshEnvScript sets the name= line of ~/.dsh/.env ("" removes it). Keys are
// hex (users.GenerateToken) or base64url (MCP keys), so they cannot break the
// quoting; anything else is refused.
func dshEnvScript(name, value string) (string, error) {
	if name != dshKeyEnv && name != dshMCPKeyEnv {
		return "", errors.New("invalid name")
	}
	if !dshEnvValueRe.MatchString(value) {
		return "", errors.New("invalid key")
	}
	return "GP_VAR='" + name + "'\nGP_KEY='" + value + "'\n" + dshEnvSh, nil
}

// dshWriteMCP gives dsh on the PC GoProxy's Remote PCs MCP server with its
// own key (p.MCPKey), or takes it away (p.MCPRemove). The key goes only into
// ~/.dsh/.env, never into a settings file, command line or job line.
func (s *Service) dshWriteMCP(ctx context.Context, c *sshx.Client, pcIP net.IP, p ActionParams, emit func(string)) error {
	if p.MCPKey == "" && !p.MCPRemove {
		return nil
	}
	var srv *dshMCPServer
	if p.MCPKey != "" {
		d := s.opencodeDeps()
		server := ""
		if d.Server != nil {
			server = d.Server(pcIP)
		}
		if !serverRe.MatchString(server) {
			return errors.New(invalidServerText)
		}
		v := newDSHMCPServer(strings.TrimSuffix(server, "/console") + "/mcp")
		srv = &v
	}
	script, err := dshEnvScript(dshMCPKeyEnv, p.MCPKey)
	if err != nil {
		return err
	}
	if err := runOK(ctx, c, script, "could not write the MCP key to ~/.dsh/.env"); err != nil {
		return err
	}
	files, err := readHomeFiles(ctx, c, ".dsh", "cordis.patch.yml")
	if err != nil {
		return err
	}
	out, changed, err := editDSHMCP(files["cordis.patch.yml"], srv)
	if err != nil {
		return err
	}
	if changed {
		w, err := sshx.WriteHomeFileScript(".dsh/cordis.patch.yml", out, "600")
		if err != nil {
			return errors.New("could not write ~/.dsh/cordis.patch.yml")
		}
		if err := runOK(ctx, c, w, "could not write ~/.dsh/cordis.patch.yml"); err != nil {
			return err
		}
	}
	if srv != nil {
		emit("DSH can use the Remote PCs (MCP server " + dshMCPServerID + ", its own key)")
	} else {
		emit("Took DSH's access to the Remote PCs away")
	}
	return nil
}

// dshProviderFor builds GoProxy's provider route for dsh from the models
// GoProxy offers the PC. headerTimeoutSec is the PC's wait for the first
// answer (the opencode setting; 0 leaves dsh's own).
func dshProviderFor(baseURL string, models []console.Model, headerTimeoutSec int) dshProvider {
	no, yes := false, true
	p := dshProvider{
		DisplayName: "GoProxy",
		API:         "openai-completions",
		BaseURL:     baseURL,
		APIKeyEnv:   dshKeyEnv,
		// GoProxy's providers do not keep OpenAI "store" requests, and the
		// system prompt goes as "system".
		Compat:              &dshCompat{SupportsStore: &no, SupportsDeveloperRole: &no},
		TimeoutMs:           headerTimeoutSec * 1000,
		StreamIdleTimeoutMs: dshStreamIdleMs,
	}
	for _, m := range models {
		dm := dshModel{ID: m.ID, ContextWindow: m.Context, MaxTokens: m.Output, Input: []string{"text"}}
		if m.Name != "" && m.Name != m.ID {
			dm.Name = m.Name
		}
		if m.Vision {
			dm.Input = append(dm.Input, "image")
		}
		if len(m.Efforts) > 0 {
			dm.ReasoningEfforts = map[string]string{}
			for _, e := range m.Efforts {
				dm.ReasoningEfforts[e] = e
			}
			p.Compat.SupportsReasoningEffort = &yes
		}
		p.Models = append(p.Models, dm)
	}
	return p
}

// dshDefaultFor picks the default model: the PC's default, then GoProxy's
// usual one, then the first offered. Its strongest offered reasoning level
// goes with it.
func dshDefaultFor(want string, models []console.Model) *dshDefault {
	if len(models) == 0 {
		return nil
	}
	pick := models[0]
	for _, id := range []string{want, DefaultOpencodeModel} {
		if id == "" {
			continue
		}
		if i := slices.IndexFunc(models, func(m console.Model) bool { return m.ID == id }); i >= 0 {
			pick = models[i]
			break
		}
	}
	d := &dshDefault{Model: pick.ID}
	for _, e := range []string{"max", "high"} {
		if slices.Contains(pick.Efforts, e) {
			d.ReasoningEffort = e
			break
		}
	}
	return d
}

// dshListenFor returns where the PC's web UI listens: 127.0.0.1 for "this PC
// only" (GoProxy reaches it over SSH), or the PC's local-network address.
func dshListenFor(m config.Machine, pcIP net.IP) dshListen {
	port := m.DSHPort
	if port <= 0 {
		port = DSHDefaultPort
	}
	if m.DSHLocalOnly {
		return dshListen{Host: "127.0.0.1", Port: port}
	}
	return dshListen{Host: pcIP.String(), Port: port}
}

// dshTrustedHost is the PC's host name when it was added by name, so a
// browser that opens the web UI by that name is let in too.
func dshTrustedHost(m config.Machine) string {
	if net.ParseIP(m.Host) != nil || !dshHostRe.MatchString(m.Host) {
		return ""
	}
	return m.Host
}

// dshInstalled returns the version of GoProxy's dsh copy, or errDSHMissing.
func dshInstalled(ctx context.Context, c *sshx.Client) (string, error) {
	res, err := c.Run(ctx, "os_name=$(uname -s)\n"+dshStatusSh)
	if err != nil {
		return "", errors.New(failureText(ctx, err, "check failed"))
	}
	st := ParseStatus(res.Stdout)
	if st.DSHVersion == "" {
		return "", errDSHMissing
	}
	return st.DSHVersion, nil
}

var errDSHMissing = errors.New(dshMissingText)

// executeDSH runs one dsh action.
func (s *Service) executeDSH(ctx context.Context, m config.Machine, a Action, p ActionParams, emit func(string)) error {
	switch a {
	case ActionDSHSetup:
		return s.dshSetup(ctx, m, p, emit)
	case ActionDSHUpdate:
		return s.dshUpdate(ctx, m, emit)
	case ActionDSHRestart:
		return s.dshRestart(ctx, m, p, emit)
	case ActionDSHDisconnect:
		return s.dshDisconnect(ctx, m, emit)
	case ActionDSHRollback:
		return s.dshRollback(ctx, m, emit)
	}
	return errors.New("unknown action")
}

// dshInstall runs the install script; it also updates.
func (s *Service) dshInstall(ctx context.Context, c *sshx.Client, emit func(string)) error {
	if err := requireFreeSpaceMB(ctx, c, dshMinFreeMB, "DeepSeek Harness"); err != nil {
		return err
	}
	res, err := c.RunStream(ctx, dshInstallSh, streamTo(emit))
	if err != nil {
		return errors.New(failureText(ctx, err, "the DeepSeek Harness install failed"))
	}
	if res.Exit != 0 {
		return errors.New("the DeepSeek Harness install failed")
	}
	return nil
}

// dshSetup takes a PC to a running, connected dsh web UI. Finished steps are
// skipped, so it can be run again.
func (s *Service) dshSetup(ctx context.Context, m config.Machine, p ActionParams, emit func(string)) error {
	pcIP, err := s.checkAddress(ctx, m.Host)
	if err != nil {
		return err
	}
	if p.Port > 0 || p.LocalOnly != nil {
		if err := s.updateMachine(m.ID, func(x *config.Machine) { applyDSHParams(x, p) }); err != nil {
			return err
		}
		if m, err = s.findOrErr(m.ID); err != nil {
			return err
		}
	}
	c, err := s.connect(ctx, m)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()

	version, err := dshInstalled(ctx, c)
	switch {
	case errors.Is(err, errDSHMissing):
		emit("Step 1 of 4: installing Node 24 and DeepSeek Harness (about 1.1 GB)")
		if err := s.dshInstall(ctx, c, emit); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		emit("Step 1 of 4: DeepSeek Harness " + version + " is already installed")
		res, err := c.RunStream(ctx, dshWrapperSh, streamTo(emit))
		if err != nil || res.Exit != 0 {
			return errors.New(failureText(ctx, err, "could not write ~/.local/bin/dsh"))
		}
	}

	emit("Step 2 of 4: connecting DeepSeek Harness to GoProxy")
	if m, err = s.dshConnect(ctx, c, m, pcIP, p.DefaultModel, emit); err != nil {
		return err
	}

	if err := s.dshWriteMCP(ctx, c, pcIP, p, emit); err != nil {
		return err
	}
	if err := s.dshInstallPlugin(ctx, c, emit); err != nil {
		return err
	}

	emit("Step 3 of 4: starting the web UI")
	l := dshListenFor(m, pcIP)
	if err := s.dshStartService(ctx, c, m, l, emit); err != nil {
		return err
	}

	emit("Step 4 of 4: checking that the web UI answers")
	if err := s.dshWaitReady(ctx, c, l); err != nil {
		return err
	}
	if st := s.Check(ctx, m.ID); st.DSHOverridden {
		emit(dshOverrideWarning)
	}
	if l.Host == "127.0.0.1" {
		emit("Ready. The web UI listens on this PC only, port " + strconv.Itoa(l.Port) + ". Open DSH from GoProxy for the login link.")
	} else {
		emit("Ready. Open DSH from GoProxy, or http://" + l.String() + " with the login link.")
	}
	return nil
}

// dshConnect gives dsh on the PC its own GoProxy user and key, GoProxy's
// provider and the default model. A key that is already the user's is kept.
func (s *Service) dshConnect(ctx context.Context, c *sshx.Client, m config.Machine, pcIP net.IP, wantDefault string, emit func(string)) (config.Machine, error) {
	d := s.opencodeDeps()
	if d.Users == nil || d.Server == nil || d.DSHModels == nil {
		return m, errors.New("DeepSeek Harness setup is not available")
	}
	if !serverRe.MatchString(d.Server(pcIP)) {
		return m, errors.New(invalidServerText)
	}

	uid, err := s.dshUser(m)
	if err != nil {
		return m, err
	}
	if m, err = s.findOrErr(m.ID); err != nil {
		return m, err
	}
	// The key: kept when the PC's key is this user's, else a new one.
	st, err := s.readStatus(ctx, c)
	if err != nil {
		return m, err
	}
	u, _ := d.Users.Get(uid)
	if st.dshKeySHA == "" || st.dshKeySHA != u.TokenHash {
		key, err := d.Users.RegenerateToken(uid)
		if err != nil {
			return m, errors.New("could not create a key for this PC")
		}
		script, err := dshKeyScript(key)
		if err != nil {
			return m, err
		}
		if err := runOK(ctx, c, script, "could not write the key to ~/.dsh/.env"); err != nil {
			return m, err
		}
		emit("Gave DSH its own GoProxy key (user \"dsh on " + m.Name + "\")")
	} else {
		emit("DSH already has its GoProxy key")
	}

	if wantDefault == "" {
		wantDefault = m.DefaultModel
	}
	return m, s.dshWritePatch(ctx, c, m, pcIP, uid, wantDefault, emit)
}

// dshRetainShare is the part of the threshold dsh keeps as it is after
// compacting, by default: 0.16 of the window with a threshold of 0.8.
const dshRetainShare = 0.2

// dshCompactionPolicies turns the earlier-compaction thresholds into DSH
// per-model overrides. Only thresholds earlier than DSH's default trigger
// matter; later ones are left to the default. The kept part is always written:
// dsh refuses the whole plugin when it is not below the threshold, which its
// default of 0.16 is not for early ones.
func dshCompactionPolicies(settings config.Settings, m config.Machine, models []console.Model) []dshCompactionPolicy {
	var out []dshCompactionPolicy
	for _, model := range models {
		t := config.CompactAtTokensFor(settings, &m, model.ID)
		if t <= 0 || model.Context <= 0 || t >= model.Context {
			continue
		}
		defaultStart := float64(model.Context) * 0.8
		if headroom := float64(model.Context - model.Output - 65536); headroom > 0 && headroom < defaultStart {
			defaultStart = headroom
		}
		if float64(t) >= defaultStart {
			continue
		}
		ratio := float64(t) / float64(model.Context)
		if ratio < 0.01 {
			ratio = 0.01
		}
		if ratio > 0.99 {
			ratio = 0.99
		}
		out = append(out, dshCompactionPolicy{
			Provider: dshProviderID, Model: model.ID, ThresholdRatio: ratio,
			RetainRatio: math.Round(ratio*dshRetainShare*1e6) / 1e6,
		})
	}
	return out
}

// dshWritePatch writes GoProxy's provider, with the models GoProxy offers
// the PC's dsh user, and the default model into the PC's home patch. dsh
// reads the change on its next request.
func (s *Service) dshWritePatch(ctx context.Context, c *sshx.Client, m config.Machine, pcIP net.IP, uid, wantDefault string, emit func(string)) error {
	d := s.opencodeDeps()
	server := d.Server(pcIP)
	if !serverRe.MatchString(server) {
		return errors.New(invalidServerText)
	}
	models := d.DSHModels(ctx, uid)
	if len(models) == 0 {
		return errors.New("GoProxy offers no models to this PC; choose some in its Models list")
	}
	files, err := readHomeFiles(ctx, c, ".dsh", "cordis.patch.yml")
	if err != nil {
		return err
	}
	def := dshDefaultFor(wantDefault, models)
	wait := config.PCHeaderTimeoutSec(s.live.Get().Settings.Opencode, m)
	patch, err := editDSHPatch(files["cordis.patch.yml"], dshProviderFor(strings.TrimSuffix(server, "/console")+"/v1", models, wait), def)
	if err != nil {
		return err
	}
	patch, err = editDSHCompaction(patch, dshCompactionPolicies(s.live.Get().Settings, m, models))
	if err != nil {
		return err
	}
	script, err := sshx.WriteHomeFileScript(".dsh/cordis.patch.yml", patch, "600")
	if err != nil {
		return errors.New("could not write ~/.dsh/cordis.patch.yml")
	}
	if err := runOK(ctx, c, script, "could not write ~/.dsh/cordis.patch.yml"); err != nil {
		return err
	}
	emit(fmt.Sprintf("DSH lists %s; the default is %s", countOf(len(models), "GoProxy model"), def.Model))
	return nil
}

// dshApplyModels gives a connected dsh the PC's saved model list and default
// (Models section). A PC whose dsh is not set up is left alone.
func (s *Service) dshApplyModels(ctx context.Context, m config.Machine, emit func(string)) error {
	reg := s.opencodeDeps().Users
	if m.DSHUserID == "" || reg == nil {
		return nil
	}
	u, ok := reg.Get(m.DSHUserID)
	if !ok {
		return nil
	}
	c, err := s.connect(ctx, m)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	st, err := s.readStatus(ctx, c)
	if err != nil {
		return err
	}
	if st.DSHVersion == "" || st.dshKeySHA != u.TokenHash {
		return nil
	}
	return s.dshRefresh(ctx, c, m, st, emit)
}

// applyDSHParams stores the web UI settings an action was given; what was
// not given stays.
func applyDSHParams(x *config.Machine, p ActionParams) {
	if p.Port > 0 {
		x.DSHPort = p.Port
	}
	if p.LocalOnly != nil {
		x.DSHLocalOnly = *p.LocalOnly
	}
}

// dshUser returns the PC's dsh user, creating "dsh on <PC>" when needed.
func (s *Service) dshUser(m config.Machine) (string, error) {
	reg := s.opencodeDeps().Users
	if m.DSHUserID != "" {
		if _, ok := reg.Get(m.DSHUserID); ok {
			return m.DSHUserID, nil
		}
	}
	// A user found by name is taken over only when no other PC uses it: PC
	// names need not be unique, and user names do not follow renames.
	name := "dsh on " + m.Name
	id := ""
	if u, ok := reg.FindByName(name); ok && !s.dshUserTaken(u.ID, m.ID) {
		id = u.ID
	} else {
		for n := 2; ok; n++ {
			name = fmt.Sprintf("dsh on %s (%d)", m.Name, n)
			_, ok = reg.FindByName(name)
		}
		u, _, err := reg.Create(name, true, 0, 0, 0, nil, nil)
		if err != nil {
			return "", errors.New("could not create the GoProxy user for DSH")
		}
		id = u.ID
	}
	if err := s.updateMachine(m.ID, func(x *config.Machine) { x.DSHUserID = id }); err != nil {
		return "", err
	}
	return id, nil
}

// dshUserTaken reports whether a PC other than self has uid as its dsh user.
func (s *Service) dshUserTaken(uid, self string) bool {
	for _, x := range s.live.Get().Machines {
		if x.ID != self && x.DSHUserID == uid {
			return true
		}
	}
	return false
}

// dshStartService writes and restarts the web UI service.
func (s *Service) dshStartService(ctx context.Context, c *sshx.Client, m config.Machine, l dshListen, emit func(string)) error {
	s.CloseDSHTunnel(m.ID)
	script, err := dshServiceScript(l, dshTrustedHost(m))
	if err != nil {
		return err
	}
	res, err := c.RunStream(ctx, script, streamTo(emit))
	if err != nil {
		return errors.New(failureText(ctx, err, "could not start the web UI"))
	}
	switch res.Exit {
	case 0:
		return nil
	case exitDSHMissing:
		return errDSHMissing
	}
	return errors.New("could not start the web UI")
}

// dshWaitReady waits until dsh prints its login link for l and its web UI
// answers. A web UI on the LAN is asked from GoProxy's side of the network
// (where the owner's browser is); one for this PC only is trusted on its line.
func (s *Service) dshWaitReady(ctx context.Context, c *sshx.Client, l dshListen) error {
	deadline := time.Now().Add(dshLoginWait)
	for {
		link, err := dshLoginLink(ctx, c)
		if err == nil && link != "" {
			u, perr := url.Parse(link)
			if perr == nil && u.Host != l.String() {
				return fmt.Errorf("the web UI listens on %s, not %s", u.Host, l.String())
			}
			if l.Host == "127.0.0.1" || dshAnswers(ctx, l) {
				return nil
			}
		}
		if !time.Now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("DSH did not start its web UI on %s. If the PC has a firewall, allow the port there, for example: sudo ufw allow %d/tcp", l.String(), l.Port)
}

// dshAnswers reports whether the web UI at l answers a request without the
// token with 401: it runs and accepts this Host. No login is made, so dsh
// lists no extra device.
func dshAnswers(ctx context.Context, l dshListen) bool {
	client := &http.Client{
		Timeout:       5 * time.Second,
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+l.String()+"/", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusUnauthorized
}

// dshLoginLink reads the running web UI's login link ("" when there is none).
func dshLoginLink(ctx context.Context, c *sshx.Client) (string, error) {
	res, err := c.Run(ctx, dshLoginSh)
	if err != nil {
		return "", errors.New(failureText(ctx, err, "could not read the login link"))
	}
	link := strings.TrimSpace(string(res.Stdout))
	if link == "" || !dshLoginRe.MatchString(link) {
		return "", nil
	}
	return link, nil
}

// dshRestart applies the web UI settings (port, this PC only) and restarts it.
func (s *Service) dshRestart(ctx context.Context, m config.Machine, p ActionParams, emit func(string)) error {
	if err := s.updateMachine(m.ID, func(x *config.Machine) { applyDSHParams(x, p) }); err != nil {
		return err
	}
	m, err := s.findOrErr(m.ID)
	if err != nil {
		return err
	}
	c, err := s.connect(ctx, m)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	st, err := s.readStatus(ctx, c)
	if err != nil {
		return err
	}
	if err := s.dshRefresh(ctx, c, m, st, emit); err != nil {
		return err
	}
	return s.dshRestartOn(ctx, c, m, emit)
}

// dshRefresh brings GoProxy's part of a connected dsh up to date: the
// provider settings in the home patch (models, limits, the idle wait) and
// the quota plugin. Every GoProxy action on dsh runs it, so a new GoProxy
// reaches dsh without a manual edit. A dsh connected to another GoProxy (or
// none) is left alone.
func (s *Service) dshRefresh(ctx context.Context, c *sshx.Client, m config.Machine, st Status, emit func(string)) error {
	reg := s.opencodeDeps().Users
	if reg == nil || m.DSHUserID == "" || st.dshKeySHA == "" || st.DSHVersion == "" {
		return nil
	}
	if u, ok := reg.Get(m.DSHUserID); !ok || u.TokenHash != st.dshKeySHA {
		return nil
	}
	pcIP, err := s.checkAddress(ctx, m.Host)
	if err != nil {
		return err
	}
	if err := s.dshWritePatch(ctx, c, m, pcIP, m.DSHUserID, m.DefaultModel, emit); err != nil {
		return err
	}
	return s.dshInstallPlugin(ctx, c, emit)
}

func (s *Service) dshRestartOn(ctx context.Context, c *sshx.Client, m config.Machine, emit func(string)) error {
	pcIP, err := s.checkAddress(ctx, m.Host)
	if err != nil {
		return err
	}
	l := dshListenFor(m, pcIP)
	if err := s.dshStartService(ctx, c, m, l, emit); err != nil {
		return err
	}
	if err := s.dshWaitReady(ctx, c, l); err != nil {
		return err
	}
	s.Check(ctx, m.ID)
	emit("The web UI is running on " + l.String())
	return nil
}

// dshDisconnect removes what GoProxy set up for dsh: its provider and
// default, the key line, the web UI service. The old key stops working. dsh
// itself, its sessions and the owner's own settings stay.
func (s *Service) dshDisconnect(ctx context.Context, m config.Machine, emit func(string)) error {
	// GoProxy's side first: the key stops working even when the PC cannot be
	// cleaned up (offline, or a settings file GoProxy cannot edit).
	if err := s.dshRevoke(m); err != nil {
		return err
	}
	emit("Revoked DSH's GoProxy key; it no longer works")
	c, err := s.connect(ctx, m)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if err := runOK(ctx, c, dshStopSh, "could not stop the web UI"); err != nil {
		return err
	}
	s.CloseDSHTunnel(m.ID)
	emit("Stopped the web UI service")
	if err := runOK(ctx, c, dshRemovePluginSh, "could not remove GoProxy's DSH plugin"); err != nil {
		return err
	}
	for _, name := range []string{dshKeyEnv, dshMCPKeyEnv} {
		script, _ := dshEnvScript(name, "")
		if err := runOK(ctx, c, script, "could not remove the key from ~/.dsh/.env"); err != nil {
			return err
		}
	}
	emit("Removed the keys from ~/.dsh/.env")
	files, err := readHomeFiles(ctx, c, ".dsh", "cordis.patch.yml")
	if err != nil {
		return err
	}
	if src, ok := files["cordis.patch.yml"]; ok {
		out, changed, err := removeDSHPatch(src)
		if err != nil {
			return err
		}
		if changed {
			script, err := sshx.WriteHomeFileScript(".dsh/cordis.patch.yml", out, "600")
			if err != nil {
				return errors.New("could not write ~/.dsh/cordis.patch.yml")
			}
			if err := runOK(ctx, c, script, "could not write ~/.dsh/cordis.patch.yml"); err != nil {
				return err
			}
			emit("Removed GoProxy from DSH's models")
		}
	}
	s.Check(ctx, m.ID)
	return nil
}

// dshRevoke makes the key of the PC's dsh user stop working (a new one that
// nobody has). A PC without a dsh user has nothing to revoke.
func (s *Service) dshRevoke(m config.Machine) error {
	reg := s.opencodeDeps().Users
	if reg == nil || m.DSHUserID == "" {
		return nil
	}
	if _, ok := reg.Get(m.DSHUserID); !ok {
		return nil
	}
	if _, err := reg.RegenerateToken(m.DSHUserID); err != nil {
		return errors.New("could not revoke DSH's GoProxy key")
	}
	return nil
}

// DSHLoginLink returns the login link of the PC's running dsh web UI. It
// holds a token: the caller passes it to the owner only.
func (s *Service) DSHLoginLink(ctx context.Context, id string) (string, error) {
	m, err := s.findOrErr(id)
	if err != nil {
		return "", err
	}
	c, err := s.connect(ctx, m)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	st, err := s.readStatus(ctx, c)
	if err != nil {
		return "", err
	}
	if st.DSHVersion == "" {
		return "", errDSHMissing
	}
	if st.DSHService != "active" {
		return "", errors.New(dshNotRunning)
	}
	link, err := dshLoginLink(ctx, c)
	if err != nil {
		return "", err
	}
	if link == "" {
		return "", errors.New("the DSH web UI has not printed its login link yet; try again in a few seconds")
	}
	// Only a link to the address GoProxy set up is passed on.
	if u, err := url.Parse(link); err != nil || st.DSHListen == "" || u.Host != st.DSHListen {
		return "", errors.New("the DSH web UI's login link does not match its address; use Restart web UI")
	}
	return link, nil
}

// readStatus runs the status script on an open connection.
func (s *Service) readStatus(ctx context.Context, c *sshx.Client) (Status, error) {
	res, err := c.Run(ctx, StatusScript)
	if err != nil {
		return Status{}, errors.New(failureText(ctx, err, "check failed"))
	}
	if res.Exit != 0 {
		return Status{}, errors.New("check failed")
	}
	return ParseStatus(res.Stdout), nil
}

// readHomeFiles reads files of a directory under the PC's home.
func readHomeFiles(ctx context.Context, c *sshx.Client, dir string, names ...string) (map[string][]byte, error) {
	res, err := c.Run(ctx, sshx.ReadHomeFilesScript(dir, names...))
	if err != nil {
		return nil, errors.New(failureText(ctx, err, "could not read ~/"+dir))
	}
	if res.Exit != 0 {
		return nil, errors.New("could not read ~/" + dir)
	}
	return sshx.ParseConfigFiles(res.Stdout), nil
}

// runOK runs a script and turns a failure into failText.
func runOK(ctx context.Context, c *sshx.Client, script, failText string) error {
	res, err := c.Run(ctx, script)
	if err != nil {
		return errors.New(failureText(ctx, err, failText))
	}
	if res.Exit != 0 {
		return errors.New(failText)
	}
	return nil
}

// findOrErr returns the stored machine or ErrNotFound.
func (s *Service) findOrErr(id string) (config.Machine, error) {
	m, ok := s.find(id)
	if !ok {
		return config.Machine{}, ErrNotFound
	}
	return m, nil
}

// dshVersionOK keeps only version-shaped values from the PC.
func dshVersionOK(v string) string {
	if dshVersionRe.MatchString(v) {
		return v
	}
	return ""
}
