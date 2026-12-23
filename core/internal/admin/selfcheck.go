package admin

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/backup"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/vpn"
)

// The self-check says in plain words what is wrong with this GoProxy and where
// to put it right. It only reads what GoProxy knows already: it asks no
// provider and no PC.

// CheckRow is one result.
type CheckRow struct {
	Level  string `json:"level"` // error | warn | ok
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
	// Page is the web UI page to go to ("settings", "machines/<id>"); Action is
	// the /api/actions/ name of a button that solves it.
	Page   string `json:"page,omitempty"`
	Action string `json:"action,omitempty"`
}

const (
	levelError = "error"
	levelWarn  = "warn"
	levelOK    = "ok"

	diskLowBytes  = 1 << 30
	diskFullBytes = 200 << 20
	clockWarn     = 30 * time.Second
	clockError    = 10 * time.Minute
	tokenIdle     = 30 * 24 * time.Hour
)

// checkFacts is what the self-check looks at.
type checkFacts struct {
	now       time.Time
	encrypted bool
	warnings  []string // those of /api/state
	openFiles []string // names of files others can read
	saveErr   error    // of the last save of the config
	unwatched bool     // runs as a service whose file is from before the watchdog
	// freeBytes and totalBytes are the data folder's disk (0: unknown).
	freeBytes, totalBytes int64
	clockOffset           time.Duration
	clockKnown            bool
	accounts              []accounts.Account
	vpn                   map[string]vpn.Status
	tokens                []config.APIToken
	pcs                   []machines.View
	nightly               bool // the nightly backup is on
	backup                backup.NightlyStatus
}

// selfCheck turns the facts into rows, the worst first.
func selfCheck(f checkFacts) []CheckRow {
	var rows []CheckRow
	add := func(level, page, title, detail string) {
		rows = append(rows, CheckRow{Level: level, Title: title, Detail: detail, Page: page})
	}
	// group adds what check finds, or one row that all is well.
	group := func(fine string, check func()) {
		before := len(rows)
		if check(); len(rows) == before {
			add(levelOK, "", fine, "")
		}
	}

	for _, w := range f.warnings {
		title, detail, ok := strings.Cut(w, "; ")
		if !ok {
			detail = "see the settings"
		}
		add(levelWarn, "settings", upperFirst(title), upperFirst(strings.TrimSuffix(detail, "."))+".")
	}
	if f.encrypted {
		add(levelOK, "", "The config file is encrypted", "")
	}
	group("Changes are saved", func() {
		if f.saveErr != nil {
			add(levelError, "settings", "The last change could not be saved", "It is lost at the next restart: "+f.saveErr.Error())
		}
	})
	group("GoProxy is started again when it stops working", func() {
		if f.unwatched {
			add(levelWarn, "", "systemd does not notice when GoProxy hangs",
				"The service file is from an older GoProxy. Run ./goproxy.sh autostart on in its folder, then restart GoProxy.")
		}
	})
	group("Only you can read GoProxy's files", func() {
		if n := len(f.openFiles); n > 0 {
			add(levelError, "", "Other users of this computer can read "+count(n, "file")+" of GoProxy",
				strings.Join(f.openFiles, ", ")+". Press Fix to make them private.")
			rows[len(rows)-1].Action = "fix-permissions"
		}
	})
	if f.totalBytes > 0 {
		group(fmt.Sprintf("%s are free on the disk", byteText(f.freeBytes)), func() {
			if f.freeBytes < diskLowBytes {
				level := levelWarn
				if f.freeBytes < diskFullBytes {
					level = levelError
				}
				add(level, "", fmt.Sprintf("Only %s are free on the disk", byteText(f.freeBytes)),
					"Without space GoProxy cannot save changes or statistics.")
			}
		})
	}
	if f.clockKnown {
		group("The clock is right", func() {
			off, way := f.clockOffset, "fast"
			if off < 0 {
				off, way = -off, "slow"
			}
			if off < clockWarn {
				return
			}
			level := levelWarn
			if off >= clockError {
				level = levelError
			}
			add(level, "", fmt.Sprintf("The clock of this computer is %s %s", spanText(off), way),
				"Compared with the providers. Peak hours and quota resets happen at the wrong time. Turn on automatic time in the system settings.")
		})
	}
	switch {
	case !f.nightly:
	case f.backup.Error != "":
		add(levelError, "settings", "The nightly backup did not work", upperFirst(f.backup.Error)+". GoProxy tries again every hour.")
	case !f.backup.Last.IsZero():
		add(levelOK, "", "The last nightly backup is "+spanText(f.now.Sub(f.backup.Last))+" old", "")
	}
	f.accountRows(add, group)
	f.pcRows(add, group)
	group("No forgotten phone tokens", func() {
		for _, t := range f.tokens {
			last := t.LastUsedAt
			if last.IsZero() {
				last = t.CreatedAt
			}
			if idle := f.now.Sub(last); idle >= tokenIdle && !t.Expired(f.now) {
				add(levelWarn, "settings", fmt.Sprintf("Phone token %s was not used for %d days", t.Name, int(idle.Hours()/24)),
					fmt.Sprintf("Revoke it if you do not need it. It ends by itself after %d days.", int(config.APITokenMaxIdle.Hours()/24)))
			}
		}
	})

	rank := map[string]int{levelError: 0, levelWarn: 1, levelOK: 2}
	slices.SortStableFunc(rows, func(a, b CheckRow) int { return rank[a.Level] - rank[b.Level] })
	return rows
}

func (f checkFacts) accountRows(add func(level, page, title, detail string), group func(string, func())) {
	var on []accounts.Account
	for _, a := range f.accounts {
		if a.Enabled {
			on = append(on, a)
		}
	}
	if len(on) == 0 {
		return
	}
	group("All account keys work and their usage is up to date", func() {
		for _, a := range on {
			switch {
			case a.Invalid:
				add(levelError, "accounts", a.Name+": the provider does not accept the key", "Enter a new key in Accounts.")
			case a.Stale:
				add(levelWarn, "accounts", a.Name+": no new usage reading for "+spanText(f.now.Sub(a.LastChecked)),
					"The last readings failed. GoProxy goes on with the old one.")
			}
		}
	})
	tunnels := 0
	for _, a := range on {
		if f.vpn[a.ID].Enabled {
			tunnels++
		}
	}
	if tunnels == 0 {
		return
	}
	group("All VPN tunnels are connected", func() {
		for _, a := range on {
			if st := f.vpn[a.ID]; st.Enabled && !st.Connected {
				if st.Error == "" {
					add(levelWarn, "accounts", a.Name+": the VPN is still starting", "The account gets no requests until it is connected.")
					continue
				}
				add(levelError, "accounts", a.Name+": the VPN is not connected", "The account gets no requests until it is: "+st.Error)
			}
		}
	})
}

func (f checkFacts) pcRows(add func(level, page, title, detail string), group func(string, func())) {
	if len(f.pcs) == 0 {
		return
	}
	group("No problem on the Remote PCs", func() {
		for _, pc := range f.pcs {
			page := "machines/" + pc.ID
			if pc.PendingKey != nil && pc.PendingKey.Changed {
				add(levelError, page, pc.Name+": the host key has changed", "GoProxy does not log in until you confirm the new key on the PC's page.")
				continue
			}
			if pc.Status.DSHService == "failed" {
				add(levelError, page, pc.Name+": DeepSeek Harness has stopped", "Press Restart web UI on the PC's page.")
			}
			if pc.Status.DSHOverridden {
				add(levelWarn, page, pc.Name+": DSH does not use GoProxy's settings", "Its own settings have a provider named goproxy. The PC's page says which file.")
			}
			if pc.Status.OpencodeTooOld {
				add(levelWarn, page, pc.Name+": opencode is too old for GoProxy", "Press Update on the PC's page.")
			}
			if pc.Status.DiskUsedPercent >= 90 {
				add(levelWarn, page, fmt.Sprintf("%s: the disk is %d %% full", pc.Name, pc.Status.DiskUsedPercent), "Free some space on that PC.")
			}
		}
	})
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func count(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

func byteText(n int64) string {
	if n < 1<<30 {
		return fmt.Sprintf("%d MB", n>>20)
	}
	return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
}

// spanText is a time span in its largest unit.
func spanText(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d s", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d.Hours()))
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24))
}

// openDataFiles names the files in the data folder that other users can read.
func openDataFiles(dir string) []string {
	var names []string
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o077 != 0 {
			names = append(names, e.Name())
		}
	}
	return names
}

func (s *Server) checkFacts() checkFacts {
	cgroup, _ := os.ReadFile("/proc/self/cgroup")
	f := checkFacts{now: time.Now(), unwatched: unwatchedService(string(cgroup), os.Getenv), encrypted: s.opts.ConfigEncrypted != nil && s.opts.ConfigEncrypted(), warnings: s.warnings()}
	if e := s.saveErr.Load(); e != nil {
		f.saveErr = *e
	}
	if s.opts.DataDir != "" {
		f.openFiles = openDataFiles(s.opts.DataDir)
		f.freeBytes, f.totalBytes = diskSpace(s.opts.DataDir)
	}
	f.clockOffset, f.clockKnown = s.opts.Proxy.ClockOffset()
	if s.opts.Registry != nil {
		f.accounts = s.opts.Registry.List()
	}
	if s.opts.DockerVPN != nil {
		f.vpn = s.opts.DockerVPN.GetStatus()
	}
	if s.opts.Live != nil {
		f.tokens = s.opts.Live.Get().APITokens
	}
	if s.opts.Machines != nil {
		f.pcs = s.opts.Machines.List()
	}
	if s.opts.Nightly != nil {
		f.nightly, f.backup = s.opts.Live.Get().Settings.Nightly().Enabled, s.opts.Nightly.Status()
	}
	return f
}

func (s *Server) writeSelfCheck(w http.ResponseWriter) {
	rows := selfCheck(s.checkFacts())
	problems := 0
	for _, r := range rows {
		if r.Level != levelOK {
			problems++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"problems": problems, "checks": rows, "checkedAt": time.Now().UTC()})
}

// handleSelfCheck implements GET /api/selfcheck.
func (s *Server) handleSelfCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.writeSelfCheck(w)
}

// handleFixPermissions implements POST /api/actions/fix-permissions: the files
// in the data folder become readable for their owner only. It answers with the
// new self-check.
func (s *Server) handleFixPermissions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.opts.DataDir != "" {
		for _, name := range openDataFiles(s.opts.DataDir) {
			if err := os.Chmod(filepath.Join(s.opts.DataDir, name), 0o600); err != nil {
				s.log.Printf("WARN admin: private file mode: %v", err)
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not change " + name})
				return
			}
		}
	}
	s.writeSelfCheck(w)
}

// unwatchedService tells whether this process is the systemd service of GoProxy
// (cgroup is its /proc/self/cgroup) and systemd was not told to watch it.
func unwatchedService(cgroup string, getenv func(string) string) bool {
	return strings.HasSuffix(strings.TrimSpace(cgroup), "/goproxy.service") && getenv("WATCHDOG_USEC") == ""
}
