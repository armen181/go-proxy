package machines

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/goproxy/goproxy-core/internal/config"
)

// Apps are web apps on a PC's localhost, a dev server for example, that the
// owner opens through GoProxy from any device. GoProxy saves a name and a port,
// and reaches the app over its SSH connection to the PC.

const maxApps = 20

// ErrNoApp: the PC has no such app.
var ErrNoApp = errors.New("this app is not in the PC's list")

// ErrAppDown: the PC answers, but nothing listens on the app's port.
var ErrAppDown = errors.New("the app is not running on the PC")

var errNoForwarding = errors.New("the PC's SSH server does not allow connections to its programs (AllowTcpForwarding in sshd_config)")

// AddApp saves an app of the PC. Without a name it is called "Port 5173".
func (s *Service) AddApp(id, name string, port int) (config.PCApp, error) {
	if name = strings.TrimSpace(name); name == "" {
		name = fmt.Sprintf("Port %d", port)
	}
	if err := validName(name); err != nil {
		return config.PCApp{}, err
	}
	if port < 1 || port > 65535 {
		return config.PCApp{}, errors.New("the port must be 1 to 65535")
	}
	appID, err := newID()
	if err != nil {
		return config.PCApp{}, err
	}
	app := config.PCApp{ID: appID, Name: name, Port: port}
	if _, err := s.live.Update(func(c *config.Config) error {
		m := machineIn(c, id)
		switch {
		case m == nil:
			return ErrNotFound
		case port == m.Port:
			return errors.New("this is the port of the PC's SSH server")
		case slices.ContainsFunc(m.Apps, func(a config.PCApp) bool { return a.Port == port }):
			return errors.New("this port is in the list already")
		case len(m.Apps) >= maxApps:
			return fmt.Errorf("a PC can have at most %d apps", maxApps)
		}
		m.Apps = append(m.Apps, app)
		return nil
	}); err != nil {
		return config.PCApp{}, err
	}
	return app, s.save()
}

// RemoveApp takes an app off the PC's list. The app itself goes on.
func (s *Service) RemoveApp(id, appID string) error {
	if _, err := s.live.Update(func(c *config.Config) error {
		m := machineIn(c, id)
		if m == nil {
			return ErrNotFound
		}
		n := len(m.Apps)
		if m.Apps = slices.DeleteFunc(m.Apps, func(a config.PCApp) bool { return a.ID == appID }); len(m.Apps) == n {
			return ErrNoApp
		}
		return nil
	}); err != nil {
		return err
	}
	return s.save()
}

// App returns an app of the PC.
func (s *Service) App(id, appID string) (config.PCApp, bool) {
	m, _ := s.find(id)
	if i := slices.IndexFunc(m.Apps, func(a config.PCApp) bool { return a.ID == appID }); i >= 0 {
		return m.Apps[i], true
	}
	return config.PCApp{}, false
}

func machineIn(c *config.Config, id string) *config.Machine {
	if i := slices.IndexFunc(c.Machines, func(m config.Machine) bool { return m.ID == id }); i >= 0 {
		return &c.Machines[i]
	}
	return nil
}

// AppDial opens a connection to a port on the PC's localhost. "localhost" is
// looked up on the PC: some dev servers listen on ::1 only.
func (s *Service) AppDial(ctx context.Context, id string, port int) (net.Conn, error) {
	return s.dialFrom(ctx, id, appsTunnel(id), net.JoinHostPort("localhost", strconv.Itoa(port)))
}

// FoundApp is a program that listens on the PC's localhost. Process is empty
// when it is another user's.
type FoundApp struct {
	Port    int
	Process string
}

const findAppsScript = `gp_main() {
if command -v ss >/dev/null 2>&1; then echo @@SS; ss -ltnp 2>/dev/null
elif [ -r /proc/net/tcp ]; then echo @@PROC; cat /proc/net/tcp /proc/net/tcp6 2>/dev/null
else echo @@LSOF; lsof -nP -iTCP -sTCP:LISTEN -Fcn 2>/dev/null
fi
exit 0
}
gp_main
`

// FindApps looks which programs on the PC could be apps: those with a name
// first.
func (s *Service) FindApps(ctx context.Context, id string) ([]FoundApp, error) {
	m, ok := s.find(id)
	if !ok {
		return nil, ErrNotFound
	}
	out, err := s.runScript(ctx, m, findAppsScript)
	if err != nil {
		return nil, err
	}
	web := m.WebUIPort
	if web == 0 {
		web = 4096
	}
	dsh := m.DSHPort
	if dsh == 0 {
		dsh = DSHDefaultPort
	}
	return parseListening(out, m.Port, web, dsh), nil
}

var ssProcessRe = regexp.MustCompile(`users:\(\("([^"]+)"`)

// parseListening reads what findAppsScript printed. The ports in skip have
// buttons of their own or are no web page.
func parseListening(out []byte, skip ...int) []FoundApp {
	byPort := map[int]string{}
	add := func(addr, port, process string) {
		n, err := strconv.Atoi(port)
		system := n < 1024 && n != 80 && n != 443
		if err != nil || n < 1 || n > 65535 || system || slices.Contains(skip, n) || !onLocalhost(addr) || process == "ControlCenter" { // AirPlay
			return
		}
		if byPort[n] == "" {
			byPort[n] = process
		}
	}
	kind, rest, _ := strings.Cut(string(out), "\n")
	process := ""
	for line := range strings.Lines(rest) {
		line = strings.TrimSpace(line)
		f := strings.Fields(line)
		switch {
		case kind == "@@SS" && len(f) >= 5 && f[0] == "LISTEN":
			name := ""
			if p := ssProcessRe.FindStringSubmatch(line); p != nil {
				name = p[1]
			}
			if i := strings.LastIndexByte(f[3], ':'); i > 0 {
				add(strings.Trim(f[3][:i], "[]"), f[3][i+1:], name)
			}
		case kind == "@@PROC" && len(f) >= 4 && f[3] == "0A":
			addr, port, _ := strings.Cut(f[1], ":")
			if n, err := strconv.ParseUint(port, 16, 16); err == nil {
				add(procAddr(addr), strconv.FormatUint(n, 10), "")
			}
		case kind == "@@LSOF" && strings.HasPrefix(line, "c"):
			process = line[1:]
		case kind == "@@LSOF" && strings.HasPrefix(line, "n"):
			if i := strings.LastIndexByte(line, ':'); i > 0 {
				add(strings.Trim(line[1:i], "[]"), line[i+1:], process)
			}
		}
	}
	var found []FoundApp
	for port, name := range byPort {
		found = append(found, FoundApp{port, name})
	}
	slices.SortFunc(found, func(a, b FoundApp) int {
		if (a.Process == "") != (b.Process == "") {
			return cmp.Compare(b.Process, a.Process)
		}
		return cmp.Compare(a.Port, b.Port)
	})
	return found
}

// onLocalhost reports whether a program that listens on addr can be reached at
// the PC's localhost.
func onLocalhost(addr string) bool {
	if addr == "*" {
		return true
	}
	ip, err := netip.ParseAddr(addr)
	return err == nil && (ip.IsLoopback() || ip.IsUnspecified())
}

// procAddr turns an address of /proc/net/tcp into the usual form: hex, in
// words of the computer's byte order (little-endian on every PC there is).
func procAddr(hexAddr string) string {
	b, err := hex.DecodeString(hexAddr)
	if err != nil {
		return ""
	}
	for i := 0; i+4 <= len(b); i += 4 {
		slices.Reverse(b[i : i+4])
	}
	ip, _ := netip.AddrFromSlice(b)
	return ip.String()
}
