package machines

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/console"
	"github.com/goproxy/goproxy-core/internal/guard"
	"github.com/goproxy/goproxy-core/internal/sshx"
	"github.com/goproxy/goproxy-core/internal/users"
)

// Action is a long-running change made on a PC. Each runs as a job.
type Action string

// The actions a PC page can start.
const (
	ActionInstall    Action = "install"
	ActionUpdate     Action = "update"
	ActionConnect    Action = "connect"
	ActionDisconnect Action = "disconnect"
	ActionWebUI      Action = "webui"
	ActionSetup      Action = "setup"  // all of it in one go (setup.go)
	ActionModels     Action = "models" // writes the default model (models.go)
	// ActionHeaderTimeout restarts opencode with the saved wait for the first
	// answer (header_timeout.go).
	ActionHeaderTimeout Action = "headertimeout"
	// ActionUpdateAll updates opencode and dsh (newest.go).
	ActionUpdateAll Action = "update-all"
)

const (
	defaultWebUIPort    = 49374
	webUIPasswordLen    = 20
	webUIPasswordChars  = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	jobLineKeep         = 100
	maxJobs             = 200
	longActionTimeout   = 5 * time.Minute
	signInTimeout       = 2 * time.Minute
	shortActionTimeout  = 30 * time.Second
	modelsActionTimeout = 2 * time.Minute // a restart, then up to liveWait for the new list
	signInServerPattern = `^https?://[A-Za-z0-9.:\[\]-]+(:[0-9]+)?/console$`
	exitNotInstalled    = 3
	notInstalledText    = "opencode is not installed; use Install first"
	invalidServerText   = "this PC cannot reach GoProxy: make the proxy listen on the local network, or set the address in Settings → opencode"
)

// opencodeConfigNames are the opencode config files GoProxy reads, in order.
var opencodeConfigNames = []string{"opencode.json", "opencode.jsonc", "config.json"}

var (
	// ErrBusy is returned when a PC already has an action running.
	ErrBusy = errors.New("another action is running on this PC")

	serverRe       = regexp.MustCompile(signInServerPattern)
	enterCodeRe    = regexp.MustCompile(`Enter code: (\S+)`)
	secretLineRe   = regexp.MustCompile(`(?i)(password|token|secret|bearer)`)
	credentialIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	errNotInstall  = errors.New(notInstalledText)
)

// findOpencodeSh sets GP_OC to the opencode binary, or exits with
// exitNotInstalled when there is none.
const findOpencodeSh = `GP_OC=
if [ -x "$HOME/.opencode/bin/opencode" ]; then GP_OC="$HOME/.opencode/bin/opencode"; fi
if [ -z "$GP_OC" ]; then GP_OC=$(command -v opencode 2>/dev/null); fi
if [ -z "$GP_OC" ]; then echo "opencode is not installed" >&2; exit 3; fi
`

// ActionParams are the settings of the webui and setup actions.
type ActionParams struct {
	LAN            bool
	Port           int // 0 keeps the current port
	RotatePassword bool
	Password       string // the owner's own choice; "" keeps or creates one
	DefaultModel   string // setup only; "" keeps the PC's choice
	LocalOnly      *bool  // dsh-setup, dsh-restart: web UI on 127.0.0.1 only (nil keeps the PC's setting)
	// MCPKey (setup only) is the MCP key opencode on the PC uses to reach
	// the Remote PCs (AI access). It goes into a mode-600 file and is never
	// logged. "" leaves opencode's MCP settings alone.
	MCPKey string
	// MCPRemove (setup only) takes that access away again.
	MCPRemove bool
	// WhenIdle waits until the program that the action restarts has nothing to
	// do (idle.go).
	WhenIdle bool
	// Quiet marks a job GoProxy starts by itself: its end is no notification.
	Quiet bool
}

// Job is one action run on a PC. Lines holds the last 100 output lines with
// anything that looks like a secret removed.
type Job struct {
	ID, MachineID string
	Action        Action
	Started       time.Time
	Finished      time.Time
	Done, OK      bool
	Error         string
	Lines         []string
	Waiting       bool // for an idle PC; it has not started yet

	endWait chan bool // the owner ends the wait: true runs the job now
	quiet   bool
}

// OpencodeDeps connects the action code to GoProxy's sign-in and settings.
type OpencodeDeps struct {
	Users     *users.Registry
	Devices   *console.DeviceStore
	Server    func(pc net.IP) string // the ".../console" URL opencode on the PC at pc uses ("" when that PC cannot reach GoProxy)
	Workspace func() string          // settings.opencode workspace name
	// SeedModels sets settings.opencode.models while modelsSet is false.
	SeedModels func(ids []string)
	// ProviderID is the provider name GoProxy has in opencode.
	ProviderID func() string
	// Offered lists the model ids GoProxy sends to opencode for a user, to
	// check that a PC really has them (nil: no check).
	Offered func(ctx context.Context, userID string) []string
	// HeaderTimeout is the seconds the sign-in config gives opencode for a
	// user, to check the live wait (nil: no check).
	HeaderTimeout func(userID string) int
	// DSHModels lists the models GoProxy offers dsh on a PC, signed in as
	// userID (nil: dsh cannot be connected).
	DSHModels func(ctx context.Context, userID string) []console.Model
	// Work says what the program signed in as userID is doing (nil: unknown).
	Work func(userID string) Work
}

// actions holds the job table and the per-PC busy marks.
type actions struct {
	mu   sync.Mutex
	busy map[string]string // machine id -> running job id
	jobs map[string]*Job   // job id -> job
	deps OpencodeDeps
	hook func(machineID, jobID string, done, ok bool)
}

func newActions() *actions {
	return &actions{busy: map[string]string{}, jobs: map[string]*Job{}}
}

// SetOpencodeDeps wires the sign-in and settings the connect and disconnect
// actions use.
func (s *Service) SetOpencodeDeps(d OpencodeDeps) {
	s.act.mu.Lock()
	defer s.act.mu.Unlock()
	s.act.deps = d
}

func (s *Service) opencodeDeps() OpencodeDeps {
	s.act.mu.Lock()
	defer s.act.mu.Unlock()
	return s.act.deps
}

// Start runs an action on a PC in the background and returns the job id. A
// PC runs one action at a time; a second start returns ErrBusy.
func (s *Service) Start(id string, a Action, p ActionParams) (string, error) {
	m, ok := s.find(id)
	if !ok {
		return "", ErrNotFound
	}
	switch a {
	case ActionInstall, ActionUpdate, ActionConnect, ActionDisconnect, ActionWebUI, ActionSetup, ActionModels, ActionHeaderTimeout,
		ActionDSHSetup, ActionDSHUpdate, ActionDSHRestart, ActionDSHDisconnect, ActionDSHRollback, ActionDSHLinger, ActionDSHRefresh, ActionUpdateAll:
	default:
		return "", errors.New("unknown action")
	}
	if p.Port < 0 || p.Port > 65535 {
		return "", errors.New("port must be between 1 and 65535")
	}
	if p.Password != "" {
		if err := checkWebUIPassword(p.Password); err != nil {
			return "", err
		}
	} else if a == ActionSetup && m.WebUIPassword == "" {
		return "", errors.New("choose a web UI password")
	}
	if p.DefaultModel != "" && !modelIDRe.MatchString(p.DefaultModel) {
		return "", errors.New("invalid model id")
	}
	jobID, err := newID()
	if err != nil {
		return "", err
	}

	wait := p.WhenIdle && s.interrupts(m, a)
	job := &Job{ID: jobID, MachineID: id, Action: a, Started: s.now(), Waiting: wait, endWait: make(chan bool, 1), quiet: p.Quiet}
	s.act.mu.Lock()
	if wait {
		for _, j := range s.act.jobs {
			if j.MachineID == id && j.Waiting {
				s.act.mu.Unlock()
				return "", ErrWaiting
			}
		}
		job.Lines = []string{"Waiting until this PC's program has nothing to do for 5 minutes"}
	} else {
		if _, busy := s.act.busy[id]; busy {
			s.act.mu.Unlock()
			return "", ErrBusy
		}
		s.act.busy[id] = jobID
	}
	s.act.jobs[jobID] = job
	s.act.pruneLocked()
	s.act.mu.Unlock()

	go s.runJob(m, job, p)
	return jobID, nil
}

// SetJobHook registers fn to run after each output line a job keeps and once
// when the job ends (done is set, ok says how it ended). The end of a quiet or
// cancelled job is no news: done stays false. It runs without the service lock
// held. Pass nil to remove it.
func (s *Service) SetJobHook(fn func(machineID, jobID string, done, ok bool)) {
	s.act.mu.Lock()
	defer s.act.mu.Unlock()
	s.act.hook = fn
}

// Job returns a copy of a job of the PC.
func (s *Service) Job(id, jobID string) (Job, bool) {
	s.act.mu.Lock()
	defer s.act.mu.Unlock()
	j, ok := s.act.jobs[jobID]
	if !ok || j.MachineID != id {
		return Job{}, false
	}
	cp := *j
	cp.Lines = append([]string(nil), j.Lines...)
	return cp, true
}

// WebUIPassword returns the web UI password GoProxy last set on the PC.
func (s *Service) WebUIPassword(id string) (string, bool) {
	m, ok := s.find(id)
	if !ok || m.WebUIPassword == "" {
		return "", false
	}
	return m.WebUIPassword, true
}

// MarshalJSON writes the View without the web UI password.
func (v View) MarshalJSON() ([]byte, error) {
	type plain View
	p := plain(v)
	p.WebUIPassword = ""
	return json.Marshal(p)
}

// pruneLocked drops the oldest finished jobs beyond maxJobs. The caller holds
// a.mu.
func (a *actions) pruneLocked() {
	if len(a.jobs) <= maxJobs {
		return
	}
	for id, j := range a.jobs {
		if j.Done {
			delete(a.jobs, id)
			if len(a.jobs) <= maxJobs {
				return
			}
		}
	}
}

func (s *Service) runJob(m config.Machine, job *Job, p ActionParams) {
	if job.Waiting {
		err := s.waitIdle(context.Background(), job)
		if err == nil {
			m, err = s.findOrErr(job.MachineID) // it may have changed
		}
		if err != nil {
			s.finishJob(job, err)
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeoutOf(job.Action))
	defer cancel()
	err := errors.New("internal error, see the log of GoProxy")
	guard.Do("PC action "+string(job.Action), func() { err = s.execute(ctx, m, job, p) })
	s.finishJob(job, err)
}

func timeoutOf(a Action) time.Duration {
	switch a {
	case ActionInstall, ActionUpdate:
		return longActionTimeout
	case ActionConnect:
		return signInTimeout
	case ActionSetup:
		return longActionTimeout + signInTimeout + modelsActionTimeout + 3*shortActionTimeout
	case ActionModels, ActionHeaderTimeout:
		return modelsActionTimeout
	case ActionDSHSetup, ActionDSHUpdate:
		return dshInstallTimeout + 2*dshLoginWait + 3*shortActionTimeout
	case ActionUpdateAll:
		return timeoutOf(ActionUpdate) + timeoutOf(ActionDSHUpdate)
	case ActionDSHRestart, ActionDSHRollback:
		return dshLoginWait + 2*shortActionTimeout
	default:
		return shortActionTimeout
	}
}

func actionTitle(a Action) string {
	switch a {
	case ActionInstall:
		return "Installed opencode"
	case ActionUpdate:
		return "Updated opencode"
	case ActionConnect:
		return "Connected to GoProxy"
	case ActionDisconnect:
		return "Disconnected from GoProxy"
	case ActionSetup:
		return "Set up OpenCode"
	case ActionModels:
		return "Models changed"
	case ActionDSHSetup:
		return "Set up DSH"
	case ActionDSHUpdate:
		return "Updated DSH"
	case ActionDSHRestart:
		return "Restarted the DSH web UI"
	case ActionDSHRollback:
		return "Changed the DSH version"
	case ActionDSHLinger:
		return "Kept DSH running after logout"
	case ActionDSHRefresh:
		return "Brought DSH up to date with GoProxy"
	case ActionUpdateAll:
		return "Updated everything"
	case ActionDSHDisconnect:
		return "Disconnected DSH"
	default:
		return "Web UI changed"
	}
}

func (s *Service) finishJob(job *Job, err error) {
	s.record(job.MachineID, actionTitle(job.Action), resultOf(err), "")
	s.act.mu.Lock()
	job.Done, job.Waiting = true, false
	job.OK = err == nil
	job.Finished = s.now()
	if err != nil {
		job.Error = err.Error()
	}
	if s.act.busy[job.MachineID] == job.ID {
		delete(s.act.busy, job.MachineID)
	}
	hook := s.act.hook
	s.act.mu.Unlock()
	if hook != nil {
		news := !job.quiet && !errors.Is(err, errWaitCancelled)
		hook(job.MachineID, job.ID, news, news && job.OK)
	}
}

// addLine appends an output line to the job, dropping lines that look like
// they carry a secret and keeping the last jobLineKeep lines.
func (s *Service) addLine(job *Job, line string) {
	if secretLineRe.MatchString(line) {
		return
	}
	s.act.mu.Lock()
	job.Lines = append(job.Lines, line)
	if n := len(job.Lines); n > jobLineKeep {
		job.Lines = append([]string(nil), job.Lines[n-jobLineKeep:]...)
	}
	hook := s.act.hook
	s.act.mu.Unlock()
	if hook != nil {
		hook(job.MachineID, job.ID, false, false)
	}
}

func (s *Service) execute(ctx context.Context, m config.Machine, job *Job, p ActionParams) error {
	emit := func(line string) { s.addLine(job, line) }
	if IsDSHAction(job.Action) {
		return s.executeDSH(ctx, m, job.Action, p, emit)
	}
	switch job.Action {
	case ActionInstall, ActionUpdate:
		return s.installOrUpdate(ctx, m, job.Action, emit)
	case ActionUpdateAll:
		return s.updateAll(ctx, m, emit)
	case ActionConnect:
		return s.connectPC(ctx, m, emit)
	case ActionDisconnect:
		return s.disconnectPC(ctx, m, emit)
	case ActionWebUI:
		return s.setWebUI(ctx, m, p, emit)
	case ActionSetup:
		return s.setupPC(ctx, m, p, emit)
	case ActionModels:
		return s.applyModels(ctx, m, emit)
	case ActionHeaderTimeout:
		return s.applyHeaderTimeout(ctx, m, emit)
	}
	return errors.New("unknown action")
}

// streamTo adapts emit to RunStream's callback.
func streamTo(emit func(string)) func(bool, string) {
	return func(_ bool, line string) { emit(line) }
}

// installOpencode2Sh downloads and runs the OpenCode 2 installer. The plain
// opencode.ai/install only installs OpenCode 1. The script is downloaded
// first: in "curl | bash" a failed download looks like a success.
const installOpencode2Sh = `GP_INST=$(mktemp) || exit 1
curl -fsSL https://opencode.ai/v2/install -o "$GP_INST" || { rm -f "$GP_INST"; exit 1; }
bash "$GP_INST" </dev/null; GP_RC=$?
rm -f "$GP_INST"
exit $GP_RC
`

// keepOldOpencodeSh copies the installed OpenCode 1 program aside, so it can
// be put back. GP_OLD is its version.
const keepOldOpencodeSh = `GP_BIN="$HOME/.opencode/bin/opencode"
if [ -x "$GP_BIN" ]; then cp -p "$GP_BIN" "$GP_BIN-$GP_OLD.bak" || exit 1; fi
`

// minInstallFreeMB leaves room for the download, the unpacked program (about
// 300 MB) and the copy of the old one.
const minInstallFreeMB = 1024

// requireFreeSpace fails when the PC's home disk is too full to install
// opencode: running out half way would leave a broken program.
func requireFreeSpace(ctx context.Context, c *sshx.Client) error {
	return requireFreeSpaceMB(ctx, c, minInstallFreeMB, "opencode")
}

// requireFreeSpaceMB fails when the PC's home disk has less than need MB free.
func requireFreeSpaceMB(ctx context.Context, c *sshx.Client, need int64, what string) error {
	res, err := c.Run(ctx, "df -Pk \"$HOME\" | awk 'NR==2 {print $4}'\n")
	if err != nil {
		return errors.New(failureText(ctx, err, "check failed"))
	}
	kb, err := strconv.ParseInt(strings.TrimSpace(string(res.Stdout)), 10, 64)
	if err != nil {
		return nil // unknown: let the installer decide
	}
	if mb := kb / 1024; mb < need {
		return fmt.Errorf("only %d MB free on this PC's disk; %s needs about %d MB to install", mb, what, need)
	}
	return nil
}

var opencodeVersionRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]{0,63}$`)

// installedOpencode returns the version of the PC's opencode ("" when it does
// not say).
func installedOpencode(ctx context.Context, c *sshx.Client) (string, error) {
	res, err := c.Run(ctx, findOpencodeSh+"\"$GP_OC\" --version </dev/null 2>/dev/null\nexit 0\n")
	if err != nil {
		return "", errors.New(failureText(ctx, err, "check failed"))
	}
	switch res.Exit {
	case 0:
	case exitNotInstalled:
		return "", errNotInstall
	default:
		return "", errors.New("check failed")
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(res.Stdout)), "\n")
	v := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(line), "opencode "), "v")
	if !opencodeVersionRe.MatchString(v) {
		return "", nil
	}
	return v, nil
}

// opencodeTooOld reports OpenCode 1 and older: they cannot sign in to
// GoProxy. OpenCode 2 betas are numbered 0.0.0-beta-N.
func opencodeTooOld(version string) bool {
	if strings.HasPrefix(version, "0.0.0-") {
		return false
	}
	major, _, _ := strings.Cut(version, ".")
	n, err := strconv.Atoi(major)
	return err == nil && n < 2
}

// requireOpencode2 fails unless the PC has an opencode that can work with
// GoProxy.
func requireOpencode2(ctx context.Context, c *sshx.Client) error {
	v, err := installedOpencode(ctx, c)
	if err != nil {
		return err
	}
	if opencodeTooOld(v) {
		return fmt.Errorf("opencode %s on this PC is too old: GoProxy needs OpenCode 2. Use Update first", v)
	}
	return nil
}

// readOpencodeFiles returns the named files of the PC's opencode config dir.
func readOpencodeFiles(ctx context.Context, c *sshx.Client, names ...string) (map[string][]byte, error) {
	res, err := c.Run(ctx, sshx.ReadConfigFilesScript(names...))
	if err != nil {
		return nil, errors.New(failureText(ctx, err, "could not read the opencode config"))
	}
	if res.Exit != 0 {
		return nil, errors.New("could not read the opencode config")
	}
	return sshx.ParseConfigFiles(res.Stdout), nil
}

// writeFile atomically replaces a file of the PC's config dir.
func writeFile(ctx context.Context, c *sshx.Client, rel string, data []byte, mode string) error {
	script, err := sshx.WriteFileScript(rel, data, mode)
	if err != nil {
		return fmt.Errorf("could not write %s", rel)
	}
	res, err := c.Run(ctx, script)
	if err != nil {
		return errors.New(failureText(ctx, err, "could not write "+rel))
	}
	if res.Exit != 0 {
		return errors.New("could not write " + rel)
	}
	return nil
}

func (s *Service) installOrUpdate(ctx context.Context, m config.Machine, a Action, emit func(string)) error {
	c, err := s.connect(ctx, m)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()

	if err := requireFreeSpace(ctx, c); err != nil {
		return err
	}
	script := installOpencode2Sh
	failText := "opencode install failed"
	if a == ActionUpdate {
		failText = "opencode update failed"
		version, err := installedOpencode(ctx, c)
		if err != nil {
			return err
		}
		if opencodeTooOld(version) {
			// "opencode upgrade" on OpenCode 1 stays on OpenCode 1.
			emit("Replacing opencode " + version + " with OpenCode 2; the old program is kept as opencode-" + version + ".bak in ~/.opencode/bin")
			script = "GP_OLD='" + version + "'\n" + keepOldOpencodeSh + installOpencode2Sh
		} else {
			script = findOpencodeSh + "\"$GP_OC\" upgrade </dev/null\n"
		}
	}
	res, err := c.RunStream(ctx, script, streamTo(emit))
	if err != nil {
		return errors.New(failureText(ctx, err, failText))
	}
	if res.Exit != 0 {
		return errors.New(failText)
	}

	st := s.Check(ctx, m.ID)
	if st.Error != "" {
		emit("Status check: " + st.Error)
	} else if st.OpencodeVersion != "" {
		emit("opencode " + st.OpencodeVersion)
	}
	return nil
}

// connectPC signs opencode on the PC in to GoProxy. It approves only the
// code that its own sign-in prints, then removes the old goproxy block.
func (s *Service) connectPC(ctx context.Context, m config.Machine, emit func(string)) error {
	d := s.opencodeDeps()
	if d.Users == nil || d.Devices == nil || d.Server == nil || d.Workspace == nil || d.SeedModels == nil {
		return errors.New("OpenCode sign-in is not set up")
	}
	pcIP, err := s.checkAddress(ctx, m.Host)
	if err != nil {
		return err
	}
	server := d.Server(pcIP)
	if !serverRe.MatchString(server) {
		return errors.New(invalidServerText)
	}

	c, err := s.connect(ctx, m)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if err := requireOpencode2(ctx, c); err != nil {
		return err
	}
	files, err := readOpencodeFiles(ctx, c, opencodeConfigNames...)
	if err != nil {
		return err
	}
	var ids []string
	for _, name := range opencodeConfigNames {
		ids = append(ids, GoproxyModelIDs(files[name], strings.HasSuffix(name, ".jsonc"))...)
	}
	if len(ids) > 0 {
		d.SeedModels(uniqueSorted(ids))
	}

	uid, err := s.consoleUser(m, d.Users)
	if err != nil {
		return err
	}
	if err := s.signIn(ctx, c, m, server, uid, d, emit); err != nil {
		return err
	}
	return s.removeGoproxyBlocks(ctx, c, emit)
}

// consoleUser returns the GoProxy user for the PC, creating it when needed.
func (s *Service) consoleUser(m config.Machine, reg *users.Registry) (string, error) {
	if m.ConsoleUserID != "" {
		if _, ok := reg.Get(m.ConsoleUserID); ok {
			return m.ConsoleUserID, nil
		}
	}
	name := "opencode on " + m.Name
	id := ""
	if u, ok := reg.FindByName(name); ok {
		id = u.ID
	} else {
		u, _, err := reg.Create(name, true, 0, 0, 0, nil, nil)
		if err != nil {
			return "", errors.New("could not create the GoProxy user")
		}
		id = u.ID
	}
	if err := s.updateMachine(m.ID, func(x *config.Machine) { x.ConsoleUserID = id }); err != nil {
		return "", err
	}
	return id, nil
}

// signIn runs opencode's device sign-in on the PC. The code it prints is
// approved for the PC's GoProxy user, once. If the sign-in fails after the
// approval, the user's sign-in credentials are revoked.
func (s *Service) signIn(ctx context.Context, c *sshx.Client, m config.Machine, server, uid string, d OpencodeDeps, emit func(string)) error {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		approved bool
		cause    error
	)
	script := findOpencodeSh + "unset DISPLAY WAYLAND_DISPLAY\n" +
		"BROWSER=true\nexport BROWSER\n" +
		"\"$GP_OC\" auth login opencode --method device --answer 'server=" + server + "' </dev/null\n"
	res, err := c.RunStream(sctx, script, func(_ bool, line string) {
		emit(line)
		if approved || cause != nil {
			return
		}
		match := enterCodeRe.FindStringSubmatch(line)
		if match == nil {
			return
		}
		code := match[1]
		if !isPending(d.Devices, code) {
			cause = errors.New("the sign-in code is not pending")
			cancel()
			return
		}
		if err := d.Devices.Approve(code, uid, m.Name); err != nil {
			cause = errors.New("could not approve the sign-in")
			cancel()
			return
		}
		approved = true
	})
	if cause == nil && err == nil && res.Exit == 0 && approved {
		return nil
	}
	if approved {
		// Do not leave the GoProxy sign-in usable when opencode did not finish.
		_ = d.Users.ClearConsoleTokens(uid)
	}
	switch {
	case cause != nil:
		return cause
	case err != nil:
		return errors.New(failureText(sctx, err, "sign-in failed"))
	case res.Exit != 0:
		return errors.New("sign-in did not finish")
	}
	return errors.New("sign-in did not print a code")
}

// isPending reports whether a sign-in with this user code is waiting.
func isPending(d *console.DeviceStore, code string) bool {
	for _, p := range d.List() {
		if strings.EqualFold(p.UserCode, code) {
			return true
		}
	}
	return false
}

// removeGoproxyBlocks removes provider.goproxy from the JSON config files. A
// backup is written before the first change. A .jsonc file with comments is
// never edited; one without them is plain JSON.
func (s *Service) removeGoproxyBlocks(ctx context.Context, c *sshx.Client, emit func(string)) error {
	files, err := readOpencodeFiles(ctx, c, opencodeConfigNames...)
	if err != nil {
		return err
	}
	stamp := s.now().Format("20060102-150405")
	for _, name := range opencodeConfigNames {
		raw, ok := files[name]
		if !ok {
			continue
		}
		if strings.HasSuffix(name, ".jsonc") && !json.Valid(raw) {
			if bytes.Contains(raw, []byte(`"goproxy"`)) {
				emit(fmt.Sprintf(`Remove the "goproxy" provider block from opencode/%s by hand (the file has comments).`, name))
			}
			continue
		}
		out, removed, err := RemoveJSONMember(raw, "provider", "goproxy")
		if err != nil {
			emit("Could not read opencode/" + name + "; its goproxy block was left as it is.")
			continue
		}
		if !removed {
			continue
		}
		backup := "opencode/" + name + ".bak-goproxy-" + stamp
		if err := writeFile(ctx, c, backup, raw, "600"); err != nil {
			return err
		}
		// A file can hold duplicate keys; remove every copy.
		for {
			next, more, err := RemoveJSONMember(out, "provider", "goproxy")
			if err != nil || !more {
				break
			}
			out = next
		}
		if err := writeFile(ctx, c, "opencode/"+name, out, "600"); err != nil {
			return err
		}
		emit("Removed the goproxy block from opencode/" + name + "; backup at " + backup)
	}
	return nil
}

// disconnectPC signs out of the workspace on the PC and revokes GoProxy's
// sign-in credentials for it.
func (s *Service) disconnectPC(ctx context.Context, m config.Machine, emit func(string)) error {
	d := s.opencodeDeps()
	if d.Users == nil || d.Workspace == nil {
		return errors.New("OpenCode sign-in is not set up")
	}
	c, err := s.connect(ctx, m)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if err := requireOpencode2(ctx, c); err != nil {
		return err
	}
	ws := d.Workspace()
	res, err := c.Run(ctx, findOpencodeSh+"\"$GP_OC\" auth list --format json </dev/null\n")
	if err != nil {
		return errors.New(failureText(ctx, err, "could not list OpenCode sign-ins"))
	}
	if res.Exit != 0 {
		return errors.New("could not list OpenCode sign-ins")
	}
	ids, err := credentialIDs(res.Stdout, ws)
	if err != nil {
		return errors.New("could not read OpenCode sign-ins")
	}
	for _, id := range ids {
		if !credentialIDRe.MatchString(id) {
			return errors.New("could not read OpenCode sign-ins")
		}
		script := findOpencodeSh + "\"$GP_OC\" auth logout opencode '" + id + "' </dev/null\n"
		res, err := c.RunStream(ctx, script, streamTo(emit))
		if err != nil {
			return errors.New(failureText(ctx, err, "could not sign out of "+ws))
		}
		if res.Exit != 0 {
			return errors.New("could not sign out of " + ws)
		}
		emit("Signed out of " + ws)
	}
	if len(ids) == 0 {
		emit("No OpenCode sign-in labelled " + ws + " was found on this PC.")
	}
	if m.ConsoleUserID != "" {
		_ = d.Users.ClearConsoleTokens(m.ConsoleUserID)
	}
	return nil
}

// credentialIDs returns the credential ids of the opencode connections whose
// label is ws. The JSON may follow other output.
func credentialIDs(stdout []byte, ws string) ([]string, error) {
	i := bytes.IndexByte(stdout, '[')
	if i < 0 {
		return nil, errors.New("no JSON in output")
	}
	var providers []struct {
		ID          string `json:"id"`
		Connections []struct {
			ID    string `json:"id"`
			Label string `json:"label"`
		} `json:"connections"`
	}
	if err := json.NewDecoder(bytes.NewReader(stdout[i:])).Decode(&providers); err != nil {
		return nil, err
	}
	var ids []string
	for _, p := range providers {
		if p.ID != "opencode" {
			continue
		}
		for _, c := range p.Connections {
			if c.Label == ws {
				ids = append(ids, c.ID)
			}
		}
	}
	return ids, nil
}

// setWebUI changes opencode's web UI settings in service.json and restarts
// the service. The password only travels as file content.
func (s *Service) setWebUI(ctx context.Context, m config.Machine, p ActionParams, emit func(string)) error {
	c, err := s.connect(ctx, m)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if err := requireOpencode2(ctx, c); err != nil {
		return err
	}
	files, err := readOpencodeFiles(ctx, c, "service.json")
	if err != nil {
		return err
	}
	doc := map[string]json.RawMessage{}
	if raw := bytes.TrimSpace(files["service.json"]); len(raw) > 0 {
		if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
			return errors.New("service.json is not a JSON object")
		}
	}

	existingPort := 0
	if raw, ok := doc["port"]; ok {
		_ = json.Unmarshal(raw, &existingPort)
	}
	existingPW := ""
	if raw, ok := doc["password"]; ok {
		_ = json.Unmarshal(raw, &existingPW)
	}

	host := "127.0.0.1"
	if p.LAN {
		host = "0.0.0.0"
	}
	doc["hostname"] = rawOf(host)
	port := existingPort
	if p.Port > 0 {
		port = p.Port
		doc["port"] = rawOf(p.Port)
	}
	password := existingPW
	if p.Password != "" {
		password = p.Password
	} else if p.RotatePassword || password == "" {
		password, err = newWebUIPassword()
		if err != nil {
			return errors.New("could not create a password")
		}
	}
	doc["password"] = rawOf(password)

	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return errors.New("could not write service.json")
	}
	if err := writeFile(ctx, c, "opencode/service.json", append(data, '\n'), "600"); err != nil {
		return err
	}
	if err := s.updateMachine(m.ID, func(x *config.Machine) {
		x.WebUIPassword = password
		x.WebUILAN = p.LAN
		x.WebUIPort = port
	}); err != nil {
		return err
	}
	if p.LAN {
		emit(fmt.Sprintf("Web UI listens on the local network, port %d.", portOrDefault(port)))
	} else {
		emit("Web UI listens on this PC only.")
	}

	return restartOpencode(ctx, c, emit)
}

func portOrDefault(port int) int {
	if port > 0 {
		return port
	}
	return defaultWebUIPort
}

func rawOf(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// newWebUIPassword returns a random password from webUIPasswordChars. Bytes
// that would bias the choice are rejected.
func newWebUIPassword() (string, error) {
	const limit = 256 - 256%len(webUIPasswordChars)
	out := make([]byte, 0, webUIPasswordLen)
	buf := make([]byte, 1)
	for len(out) < webUIPasswordLen {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		if int(buf[0]) >= limit {
			continue
		}
		out = append(out, webUIPasswordChars[int(buf[0])%len(webUIPasswordChars)])
	}
	return string(out), nil
}

// updateMachine changes one stored machine and saves the config.
func (s *Service) updateMachine(id string, fn func(*config.Machine)) error {
	if _, err := s.live.Update(func(c *config.Config) error {
		for i := range c.Machines {
			if c.Machines[i].ID == id {
				fn(&c.Machines[i])
				return nil
			}
		}
		return ErrNotFound
	}); err != nil {
		return err
	}
	return s.save()
}

func uniqueSorted(ids []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}
