// Package machines is the registry of remote PCs managed over SSH. Machines
// are persisted in config.json; host-key state, status and the activity log
// live in memory.
package machines

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx"
	"golang.org/x/crypto/ssh"
)

const (
	connectTimeout = 10 * time.Second
	statusTimeout  = 15 * time.Second
	installTimeout = 30 * time.Second
	maxActivity    = 200
	maxNameLen     = 64
)

// ErrNotFound is returned for an unknown machine id.
var ErrNotFound = errors.New("machine not found")

// Status is the last known state of a PC, from Check.
type Status struct {
	Online    bool
	Checked   time.Time
	Error     string
	OS, Arch  string
	OSVersion string
	// DiskUsedPercent is the disk usage of the PC's home filesystem (0 when
	// unknown); DiskFreeBytes is what is left.
	DiskUsedPercent  int
	DiskFreeBytes    int64
	OpencodePath     string
	OpencodeVersion  string
	OpencodeUntested bool // installed and version not 2.5.x
	OpencodeTooOld   bool // OpenCode 1: cannot work with GoProxy

	// Connected is true while the PC's GoProxy user holds a sign-in; LastUsed
	// is when that user last made a request. Both come from the users registry.
	Connected bool
	LastUsed  time.Time
	// WebUIHost is the web UI hostname from service.json ("0.0.0.0" = LAN).
	// WebUIOn is set when that port accepts a TCP connection from GoProxy.
	WebUIHost string
	WebUIPort int
	WebUIOn   bool

	// DeepSeek Harness: GoProxy's dsh copy and its Node ("" = none), the web
	// UI service state ("active", "inactive", "failed", "" = no service) and
	// address, whether its port answers GoProxy, and whether the PC's key is
	// this PC's dsh user's (DSHConnected; the status script prints only the
	// key's hash, dshKeySHA).
	DSHVersion   string
	DSHPrevious  string // the other complete dsh copy on the PC, to go back to ("" = none)
	DSHNode      string
	DSHService   string
	DSHListen    string
	DSHWebOn     bool
	DSHConnected bool
	// DSHOverridden: DSH's own web-profile patch defines a provider named
	// goproxy, which replaces GoProxy's (dshOverrideSh).
	DSHOverridden bool
	// DSHStopsAtLogout: the PC does not keep the web UI running when its user
	// logs out (systemd lingering is off).
	DSHStopsAtLogout bool
	// DSHLastUsed is when dsh's GoProxy user last made a request.
	DSHLastUsed time.Time
	dshKeySHA   string
	dshRev      string // the state of GoProxy's part on the PC (dshpart.go)
}

// Activity is one line of a PC's log. Detail never includes secrets.
type Activity struct {
	Time   time.Time
	Action string
	Result string
	Detail string
}

// View is a machine as shown to the UI.
type View struct {
	config.Machine
	Fingerprint string
	Confirmed   bool
	Status      Status
	PendingKey  *sshx.HostKeyError
	// OpencodeWork and DSHWork say what a restart would interrupt now (nil:
	// nothing). Job is the action that runs on the PC, WaitingJob the one that
	// waits for it to be idle (nil: none).
	OpencodeWork, DSHWork *Work
	Job, WaitingJob       *Job
	// OpencodeUpdate and DSHUpdate are the newer versions there are ("" = none).
	OpencodeUpdate, DSHUpdate string
}

// Options configures a Service.
type Options struct {
	Live    *config.LiveConfig
	Save    func() error
	Resolve sshx.Resolver // nil = default
	Now     func() time.Time
	Comment string     // key comment, "goproxy@<hostname>"
	Newest  NewestURLs // where to ask for the newest versions (zero: nowhere)
}

// Service manages the remote PCs. It is safe for concurrent use.
type Service struct {
	live    *config.LiveConfig
	save    func() error
	resolve sshx.Resolver
	now     func() time.Time
	comment string
	started time.Time

	// idMu serialises identity generation so the key is created once.
	idMu sync.Mutex
	// mu guards the in-memory maps below.
	mu       sync.Mutex
	status   map[string]Status
	activity map[string][]Activity

	// act holds the running and recent actions (actions.go).
	act *actions
	// webUIWait is how long setup waits for the web UI to answer.
	webUIWait time.Duration
	// liveWait is how long a restarted opencode gets to show the new models.
	liveWait time.Duration

	// grants is the temporary SSH access given to MCP keys.
	grants *grantStore
	// jobLocks lets one job start, or the jobs of a key end, at a time per PC.
	jobLocks pcLocks

	newestFrom NewestURLs
	// newest and newestNext (the next time to ask) are guarded by mu, as is
	// partTries, by PC id.
	newest     Newest
	newestNext time.Time
	partTries  map[string]dshPartTry

	// tunnels are the SSH connections used for dsh web UIs (dshtunnel.go),
	// guarded by mu.
	tunnels map[string]*dshTunnel
}

// New returns a Service over the live config.
func New(o Options) *Service {
	s := &Service{
		live:       o.Live,
		save:       o.Save,
		resolve:    o.Resolve,
		now:        o.Now,
		comment:    o.Comment,
		status:     map[string]Status{},
		activity:   map[string][]Activity{},
		partTries:  map[string]dshPartTry{},
		newestFrom: o.Newest,
		act:        newActions(),
		webUIWait:  30 * time.Second,
		liveWait:   30 * time.Second,
		grants:     newGrantStore(),
	}
	if s.now == nil {
		s.now = time.Now
	}
	s.started = s.now()
	if s.save == nil {
		s.save = func() error { return nil }
	}
	return s
}

// PublicKey returns GoProxy's authorized_keys line. It generates and persists
// the identity on first use.
func (s *Service) PublicKey() (string, error) {
	s.idMu.Lock()
	defer s.idMu.Unlock()
	if id := s.live.Get().SSHIdentity; id != nil && id.PublicKey != "" && id.PrivateKeyPEM != "" {
		return id.PublicKey, nil
	}
	priv, pub, err := sshx.GenerateIdentity(s.comment)
	if err != nil {
		return "", err
	}
	if _, err := s.live.Update(func(c *config.Config) error {
		c.SSHIdentity = &config.SSHIdentity{PrivateKeyPEM: priv, PublicKey: pub}
		return nil
	}); err != nil {
		return "", err
	}
	if err := s.save(); err != nil {
		return "", err
	}
	return pub, nil
}

func (s *Service) signer() (ssh.Signer, error) {
	if _, err := s.PublicKey(); err != nil {
		return nil, err
	}
	id := s.live.Get().SSHIdentity
	return sshx.Signer(id.PrivateKeyPEM)
}

// List returns every machine in config order.
func (s *Service) List() []View {
	ms := s.live.Get().Machines
	out := make([]View, 0, len(ms))
	for _, m := range ms {
		out = append(out, s.viewOf(m))
	}
	return out
}

// Get returns one machine.
func (s *Service) Get(id string) (View, bool) {
	m, ok := s.find(id)
	if !ok {
		return View{}, false
	}
	return s.viewOf(m), true
}

func (s *Service) find(id string) (config.Machine, bool) {
	for _, m := range s.live.Get().Machines {
		if m.ID == id {
			return m, true
		}
	}
	return config.Machine{}, false
}

func (s *Service) viewOf(m config.Machine) View {
	s.mu.Lock()
	st := s.status[m.ID]
	s.mu.Unlock()
	pk := pendingKeyOf(m)

	st = s.signInStatus(m, st)
	v := View{Machine: m, Confirmed: m.HostKey != "", Status: st, PendingKey: pk,
		OpencodeWork: s.work(m.ConsoleUserID), DSHWork: s.work(m.DSHUserID)}
	v.Job, v.WaitingJob = s.openJobs(m.ID)
	v.OpencodeUpdate, v.DSHUpdate = s.updatesOf(st)
	switch {
	case m.HostKey != "":
		v.Fingerprint = fingerprintOf(m.HostKey)
	case pk != nil:
		v.Fingerprint = pk.Fingerprint
	}
	return v
}

// Add checks the address, probes the host key and stores the PC unconfirmed.
// Nothing else runs on the PC until ConfirmHostKey.
func (s *Service) Add(ctx context.Context, name, host string, port int, user string) (View, error) {
	name = strings.TrimSpace(name)
	host = strings.TrimSpace(host)
	user = strings.TrimSpace(user)
	if err := validName(name); err != nil {
		return View{}, err
	}
	if user == "" {
		return View{}, errors.New("user is required")
	}
	if port == 0 {
		port = 22
	}
	if port < 1 || port > 65535 {
		return View{}, errors.New("port must be between 1 and 65535")
	}
	ip, err := s.checkAddress(ctx, host)
	if err != nil {
		return View{}, err
	}
	pctx, cancel := context.WithTimeout(ctx, connectTimeout)
	_, line, err := sshx.ProbeHostKeyOpts(pctx, ip, port, s.allowTailscale())
	cancel()
	if err != nil {
		return View{}, errors.New(failureText(ctx, err, "could not connect"))
	}

	id, err := newID()
	if err != nil {
		return View{}, err
	}
	m := config.Machine{
		ID:             id,
		Name:           name,
		Host:           host,
		Port:           port,
		User:           user,
		PendingHostKey: line,
		AddedAt:        s.now().UTC().Format(time.RFC3339),
		DSHLocalOnly:   true,
	}
	if _, err := s.live.Update(func(c *config.Config) error {
		c.Machines = append(c.Machines, m)
		return nil
	}); err != nil {
		return View{}, err
	}
	if err := s.save(); err != nil {
		return View{}, err
	}
	s.record(id, "Added", "ok", fmt.Sprintf("%s:%d", host, port))
	return s.viewOf(m), nil
}

// ConfirmHostKey pins the key waiting for confirmation when fingerprint
// matches it. A changed key is pinned the same way, after the user has
// compared the new fingerprint.
func (s *Service) ConfirmHostKey(id, fingerprint string) error {
	m, ok := s.find(id)
	if !ok {
		return ErrNotFound
	}
	pk := pendingKeyOf(m)
	if pk == nil {
		return errors.New("no host key is waiting for confirmation")
	}
	if strings.TrimSpace(fingerprint) != pk.Fingerprint {
		return errors.New("fingerprint does not match the key the PC presented")
	}
	if _, err := s.live.Update(func(c *config.Config) error {
		for i := range c.Machines {
			if c.Machines[i].ID == id {
				c.Machines[i].HostKey = pk.AuthorizedKey
				c.Machines[i].PendingHostKey = ""
				c.Machines[i].PendingHostKeyChanged = false
				return nil
			}
		}
		return ErrNotFound
	}); err != nil {
		return err
	}
	if err := s.save(); err != nil {
		return err
	}
	s.record(id, "Host key confirmed", "ok", pk.Fingerprint)
	return nil
}

// pendingKeyOf is the host key waiting for confirmation, from config so it
// survives a restart (the key itself, not only its fingerprint, is needed to
// pin it when the user confirms).
func pendingKeyOf(m config.Machine) *sshx.HostKeyError {
	if m.PendingHostKey == "" {
		return nil
	}
	return &sshx.HostKeyError{
		Fingerprint:   fingerprintOf(m.PendingHostKey),
		AuthorizedKey: m.PendingHostKey,
		Changed:       m.PendingHostKeyChanged,
	}
}

// EnsurePending probes and stores the host key of an unconfirmed PC whose
// pending key predates the config field (or was lost), so it is not stuck.
func (s *Service) EnsurePending(ctx context.Context, id string) (View, bool) {
	m, ok := s.find(id)
	if !ok {
		return View{}, false
	}
	if m.HostKey == "" && m.PendingHostKey == "" {
		if ip, err := s.checkAddress(ctx, m.Host); err == nil {
			pctx, cancel := context.WithTimeout(ctx, connectTimeout)
			_, line, err := sshx.ProbeHostKeyOpts(pctx, ip, m.Port, s.allowTailscale())
			cancel()
			if err == nil {
				if _, err := s.live.Update(func(c *config.Config) error {
					for i := range c.Machines {
						if c.Machines[i].ID == id && c.Machines[i].HostKey == "" {
							c.Machines[i].PendingHostKey = line
							c.Machines[i].PendingHostKeyChanged = false
							return nil
						}
					}
					return nil
				}); err == nil {
					_ = s.save()
				}
			}
		}
	}
	v, ok := s.Get(id)
	return v, ok
}

// InstallKey logs in once with password (pinned host key), appends GoProxy's
// key to authorized_keys and checks that key login works. The password is
// used for this call only.
func (s *Service) InstallKey(ctx context.Context, id, password string) error {
	m, ok := s.find(id)
	if !ok {
		return ErrNotFound
	}
	err := s.installKey(ctx, m, password)
	s.record(id, "Key installed", resultOf(err), "")
	return err
}

func (s *Service) installKey(ctx context.Context, m config.Machine, password string) error {
	if m.HostKey == "" {
		return errors.New("host key not confirmed")
	}
	ip, err := s.checkAddress(ctx, m.Host)
	if err != nil {
		return err
	}
	line, err := s.PublicKey()
	if err != nil {
		return errors.New("could not install key")
	}
	signer, err := s.signer()
	if err != nil {
		return errors.New("could not install key")
	}

	ictx, cancel := context.WithTimeout(ctx, installTimeout)
	defer cancel()
	c, err := s.dial(ictx, m, ip, ssh.Password(password))
	if err != nil {
		return errors.New(failureText(ictx, err, "login failed"))
	}
	unlock := s.lockKeys(m.ID)
	res, err := c.Run(ictx, sshx.InstallKeyScriptFor(line))
	unlock()
	_ = c.Close()
	if err != nil {
		return errors.New(failureText(ictx, err, "could not install key"))
	}
	if res.Exit != 0 {
		return errors.New("could not install key")
	}

	vc, err := s.dial(ictx, m, ip, ssh.PublicKeys(signer))
	if err != nil {
		return errors.New("could not install key")
	}
	_ = vc.Close()
	return nil
}

// dial connects with the pinned host key. After a changed key it probes the
// new key so that the user can confirm it.
func (s *Service) dial(ctx context.Context, m config.Machine, ip net.IP, auth ...ssh.AuthMethod) (*sshx.Client, error) {
	c, err := sshx.Dial(ctx, sshx.Target{IP: ip, Port: m.Port, User: m.User, HostKey: m.HostKey, AllowTailscale: s.allowTailscale()}, auth...)
	var hk *sshx.HostKeyError
	if err != nil && errors.As(err, &hk) && hk.Changed {
		s.refreshPending(ctx, m, ip)
	}
	return c, err
}

func (s *Service) refreshPending(ctx context.Context, m config.Machine, ip net.IP) {
	pctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	_, line, err := sshx.ProbeHostKeyOpts(pctx, ip, m.Port, s.allowTailscale())
	if err != nil {
		return
	}
	// The status check comes here every minute while the PC waits for the
	// user: save only a key that is new.
	changed := false
	if _, err := s.live.Update(func(c *config.Config) error {
		for i := range c.Machines {
			if x := &c.Machines[i]; x.ID == m.ID && (x.PendingHostKey != line || !x.PendingHostKeyChanged) {
				x.PendingHostKey, x.PendingHostKeyChanged = line, true
				changed = true
			}
		}
		return nil
	}); err != nil || !changed {
		return
	}
	_ = s.save()
}

// connect opens a key-authenticated session to a confirmed PC.
func (s *Service) connect(ctx context.Context, m config.Machine) (*sshx.Client, error) {
	if m.HostKey == "" {
		// The typed error maps to the same text as before ("host key not confirmed").
		return nil, &sshx.HostKeyError{}
	}
	ip, err := s.checkAddress(ctx, m.Host)
	if err != nil {
		return nil, err
	}
	signer, err := s.signer()
	if err != nil {
		return nil, errors.New("could not load GoProxy key")
	}
	cctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	c, err := s.dial(cctx, m, ip, ssh.PublicKeys(signer))
	if err != nil {
		// Keep the typed host key error so callers can tell it apart; its
		// text is the same as failureText's.
		var hk *sshx.HostKeyError
		if errors.As(err, &hk) {
			return nil, hk
		}
		return nil, errors.New(failureText(cctx, err, "login failed"))
	}
	return c, nil
}

// Dial opens a key-authenticated session for other packages.
func (s *Service) Dial(ctx context.Context, id string) (*sshx.Client, error) {
	m, ok := s.find(id)
	if !ok {
		return nil, ErrNotFound
	}
	return s.connect(ctx, m)
}

// Check connects with the key, runs StatusScript and stores the result.
func (s *Service) Check(ctx context.Context, id string) Status {
	return s.check(ctx, id, true)
}

// CheckAuto runs the same status check as Check, for the periodic re-check
// (settings.machineCheckSec). It updates the stored status but adds no
// "Checked" entry to the PC's activity list: only a Check now by hand does.
func (s *Service) CheckAuto(ctx context.Context, id string) Status {
	return s.check(ctx, id, false)
}

func (s *Service) check(ctx context.Context, id string, log bool) Status {
	m, ok := s.find(id)
	if !ok {
		return Status{Error: ErrNotFound.Error()}
	}
	st := s.statusOf(ctx, m)
	st.Checked = s.now()
	if st.Error != "" && errors.Is(context.Cause(ctx), context.Canceled) {
		// Whoever asked is gone (a closed page, a stop). That says nothing about
		// the PC, which would be shown as offline.
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.status[id]
	}
	s.mu.Lock()
	s.status[id] = st
	s.mu.Unlock()
	if !log {
		return st
	}
	result := "ok"
	if st.Error != "" {
		result = st.Error
	}
	s.record(id, "Checked", result, "")
	return st
}

func (s *Service) statusOf(ctx context.Context, m config.Machine) Status {
	c, err := s.connect(ctx, m)
	if err != nil {
		return Status{Error: err.Error()}
	}
	defer func() { _ = c.Close() }()
	sctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	res, err := c.Run(sctx, StatusScript)
	if err != nil {
		return Status{Error: failureText(sctx, err, "check failed")}
	}
	if res.Exit != 0 {
		return Status{Error: "check failed"}
	}
	st := ParseStatus(res.Stdout)
	st.Online = true
	if st.WebUIHost == "0.0.0.0" {
		st.WebUIOn = s.webUIOn(ctx, m, st.WebUIPort)
	}
	return s.dshStatus(ctx, m, st)
}

// dshStatus fills the dsh fields the status script cannot know: whether the
// PC's key belongs to its dsh user, and whether a LAN web UI answers.
func (s *Service) dshStatus(ctx context.Context, m config.Machine, st Status) Status {
	if reg := s.opencodeDeps().Users; reg != nil && m.DSHUserID != "" && st.dshKeySHA != "" {
		if u, ok := reg.Get(m.DSHUserID); ok && u.TokenHash == st.dshKeySHA {
			st.DSHConnected = true
			st.DSHLastUsed = u.LastSeen
		}
	}
	st.dshKeySHA = ""
	if st.DSHService == "active" && st.DSHListen != "" {
		if host, port, err := net.SplitHostPort(st.DSHListen); err == nil && host != "127.0.0.1" {
			if n, err := strconv.Atoi(port); err == nil {
				st.DSHWebOn = s.webUIOn(ctx, m, n)
			}
		}
	}
	return st
}

// lastStatus is the stored status of a PC (from its last check).
func (s *Service) lastStatus(id string) (Status, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.status[id]
	return st, ok
}

// Rename changes the display name.
func (s *Service) Rename(id, name string) error {
	name = strings.TrimSpace(name)
	if err := validName(name); err != nil {
		return err
	}
	if _, err := s.live.Update(func(c *config.Config) error {
		for i := range c.Machines {
			if c.Machines[i].ID == id {
				c.Machines[i].Name = name
				return nil
			}
		}
		return ErrNotFound
	}); err != nil {
		return err
	}
	return s.save()
}

// Remove forgets the PC. With removeKey it first deletes GoProxy's line from
// the PC's authorized_keys; if that fails the PC is kept.
func (s *Service) Remove(ctx context.Context, id string, removeKey bool) error {
	m, ok := s.find(id)
	if !ok {
		return ErrNotFound
	}
	if removeKey && m.HostKey != "" {
		// This takes the temporary logins too. GoProxy cannot log in afterwards.
		if err := s.removeKey(ctx, m); err != nil {
			s.record(id, "Removed", resultOf(err), "")
			return err
		}
	}
	if err := s.dshRevoke(m); err != nil {
		return err
	}
	if _, err := s.live.Update(func(c *config.Config) error {
		kept := c.Machines[:0]
		for _, x := range c.Machines {
			if x.ID != id {
				kept = append(kept, x)
			}
		}
		c.Machines = kept
		for i := range c.MCPKeys {
			c.MCPKeys[i].Machines = withoutString(c.MCPKeys[i].Machines, id)
		}
		return nil
	}); err != nil {
		return err
	}
	s.CloseDSHTunnel(id)
	s.closeTunnel(appsTunnel(id))
	if !removeKey {
		s.endAccess("", []config.Machine{m})
	}
	if err := s.save(); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.status, id)
	s.mu.Unlock()
	s.record(id, "Removed", "ok", "")
	return nil
}

func (s *Service) removeKey(ctx context.Context, m config.Machine) error {
	line, err := s.PublicKey()
	if err != nil {
		return errors.New("could not remove key")
	}
	c, err := s.connect(ctx, m)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	rctx, cancel := context.WithTimeout(ctx, installTimeout)
	defer cancel()
	defer s.lockKeys(m.ID)()
	if err := s.removeAllGrantLines(rctx, c, m.ID); err != nil {
		return err
	}
	s.endJobsBeforeRemoval(rctx, c, m.ID)
	res, err := c.Run(rctx, removeKeyScriptFor(line))
	if err != nil {
		return errors.New(failureText(rctx, err, "could not remove key"))
	}
	if res.Exit != 0 {
		return errors.New("could not remove key")
	}
	return nil
}

// Activity returns the PC's log, newest first.
func (s *Service) Activity(id string) []Activity {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.activity[id]
	out := make([]Activity, 0, len(list))
	for i := len(list) - 1; i >= 0; i-- {
		out = append(out, list[i])
	}
	return out
}

// RecordActivity appends one line to a PC's log. Detail must never hold
// terminal input or output; the terminal audit uses it for open and close.
func (s *Service) RecordActivity(id, action, result, detail string) {
	s.record(id, action, result, detail)
}

// redactDetail scrubs secrets (keys, tokens, IPs, emails and the configured
// patterns) from activity detail text before it is stored, always on: the
// activity log is shown to device tokens and kept in memory for the UI.
func (s *Service) redactDetail(detail string) string {
	st := config.DefaultSettings()
	if s.live != nil {
		if cfg := s.live.Get(); cfg != nil {
			st = cfg.Settings
		}
	}
	st.RedactEnabled = true
	return config.NewRedactor(st).Redact(detail)
}

// checkAddress runs the Remote PC address policy, including the opt-in
// Tailscale peer range from the live settings.
func (s *Service) allowTailscale() bool {
	if s.live == nil {
		return false
	}
	if cfg := s.live.Get(); cfg != nil {
		return cfg.Settings.AllowTailscale
	}
	return false
}

func (s *Service) checkAddress(ctx context.Context, host string) (net.IP, error) {
	return sshx.CheckAddressOpts(ctx, host, s.resolve, s.allowTailscale())
}

func (s *Service) record(id, action, result, detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := append(s.activity[id], Activity{Time: s.now(), Action: action, Result: result, Detail: detail})
	if len(list) > maxActivity {
		list = append([]Activity(nil), list[len(list)-maxActivity:]...)
	}
	s.activity[id] = list
}

func resultOf(err error) string {
	if err == nil {
		return "ok"
	}
	return err.Error()
}

func validName(name string) error {
	if name == "" || utf8.RuneCountInString(name) > maxNameLen {
		return errors.New("name is required (up to 64 characters)")
	}
	return nil
}

func newID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
