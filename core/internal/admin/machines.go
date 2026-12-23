package admin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/proxy"
)

// machineJSON is a remote PC as the API shows it. The pinned host key line is
// left out; the fingerprint is what the user compares.
type machineJSON struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Host        string          `json:"host"`
	Port        int             `json:"port"`
	User        string          `json:"user"`
	AddedAt     string          `json:"addedAt"`
	Confirmed   bool            `json:"confirmed"`
	Fingerprint string          `json:"fingerprint,omitempty"`
	PendingKey  *pendingKeyJSON `json:"pendingKey,omitempty"`
	// ConsoleUserID is the GoProxy user this PC's opencode signs in as;
	// WebUILAN/WebUIPort are the web UI settings GoProxy last applied. The
	// web UI password is never part of this view.
	ConsoleUserID string `json:"consoleUserID,omitempty"`
	WebUILAN      bool   `json:"webUILAN"`
	WebUIPort     int    `json:"webUIPort,omitempty"`
	// HeaderTimeoutSec is the PC's own wait for the first answer (0 = the
	// general value). HeaderTimeoutEffectiveSec, set in the detail only, is
	// the wait that applies.
	HeaderTimeoutSec          int `json:"headerTimeoutSec"`
	HeaderTimeoutEffectiveSec int `json:"headerTimeoutEffectiveSec,omitempty"`
	// DeepSeek Harness: the GoProxy user dsh uses, and its web UI settings
	// (dshPort 0 = 3080; dshLocalOnly = 127.0.0.1 only).
	DSHUserID    string `json:"dshUserID,omitempty"`
	DSHPort      int    `json:"dshPort"`
	DSHLocalOnly bool   `json:"dshLocalOnly"`
	// DSHGatewayPort is the port of this GoProxy that Open DSH uses for this
	// PC (0 = not opened yet).
	DSHGatewayPort int        `json:"dshGatewayPort,omitempty"`
	Status         statusJSON `json:"status"`
	// OpencodeUpdate and DSHUpdate are newer versions than the PC has;
	// DSHSkipVersion is the one it went back from. Work says what a restart
	// would interrupt now, Job which action runs on the PC and WaitingJob which
	// one waits for it to be idle.
	OpencodeUpdate string           `json:"opencodeUpdate,omitempty"`
	DSHUpdate      string           `json:"dshUpdate,omitempty"`
	DSHSkipVersion string           `json:"dshSkipVersion,omitempty"`
	Work           *machineWorkJSON `json:"work,omitempty"`
	Job            *machineJobJSON  `json:"job,omitempty"`
	WaitingJob     *machineJobJSON  `json:"waitingJob,omitempty"`
	// Apps are the web apps on the PC's localhost that GoProxy can open.
	Apps []appJSON `json:"apps,omitempty"`
	// Terminals are the shells GoProxy keeps open on the PC.
	Terminals []terminalJSON `json:"terminals,omitempty"`
	// MCPMachines are the Remote PCs this PC's opencode may use through its
	// own MCP key (Setup OpenCode); ids only, never the key.
	MCPMachines []string `json:"mcpMachines,omitempty"`
	// DSHMCPMachines are the Remote PCs dsh on this PC may use through its
	// own MCP key (Set up DSH); ids only.
	DSHMCPMachines []string `json:"dshMCPMachines,omitempty"`
	// MCPAllMachines / DSHMCPAllMachines: that key is for all PCs, PCs added
	// later included (its list is then empty).
	MCPAllMachines    bool `json:"mcpAllMachines,omitempty"`
	DSHMCPAllMachines bool `json:"dshMCPAllMachines,omitempty"`
}

type pendingKeyJSON struct {
	Fingerprint string `json:"fingerprint"`
	Changed     bool   `json:"changed"`
}

type statusJSON struct {
	Online           bool       `json:"online"`
	Checked          *time.Time `json:"checked,omitempty"`
	Error            string     `json:"error,omitempty"`
	OS               string     `json:"os,omitempty"`
	Arch             string     `json:"arch,omitempty"`
	OSVersion        string     `json:"osVersion,omitempty"`
	DiskUsedPercent  int        `json:"diskUsedPercent,omitempty"`
	DiskFreeBytes    int64      `json:"diskFreeBytes,omitempty"`
	OpencodePath     string     `json:"opencodePath,omitempty"`
	OpencodeVersion  string     `json:"opencodeVersion,omitempty"`
	OpencodeUntested bool       `json:"opencodeUntested"`
	OpencodeTooOld   bool       `json:"opencodeTooOld"`
	Connected        bool       `json:"connected"`
	LastUsed         *time.Time `json:"lastUsed,omitempty"`
	WebUIHost        string     `json:"webUIHost,omitempty"`
	WebUIPort        int        `json:"webUIPort,omitempty"`
	WebUIOn          bool       `json:"webUIOn"`
	// DeepSeek Harness (dsh): GoProxy's copy and its Node ("" = not
	// installed), the web UI service ("active", "inactive", "failed", "" = none)
	// and address, whether it answers GoProxy, and whether the PC's key is
	// its dsh user's.
	DSHVersion   string `json:"dshVersion,omitempty"`
	DSHNode      string `json:"dshNode,omitempty"`
	DSHService   string `json:"dshService,omitempty"`
	DSHListen    string `json:"dshListen,omitempty"`
	DSHWebOn     bool   `json:"dshWebOn"`
	DSHConnected bool   `json:"dshConnected"`
	// DSHOverridden: DSH's own web settings define a provider named goproxy
	// that replaces GoProxy's, so DSH cannot use GoProxy.
	DSHOverridden bool `json:"dshOverridden,omitempty"`
	// DSHPrevious is the other DSH version kept on the PC. DSHStopsAtLogout:
	// the web UI ends when the PC's user logs out.
	DSHPrevious      string     `json:"dshPrevious,omitempty"`
	DSHStopsAtLogout bool       `json:"dshStopsAtLogout,omitempty"`
	DSHLastUsed      *time.Time `json:"dshLastUsed,omitempty"`
}

type activityJSON struct {
	Time   time.Time `json:"time"`
	Action string    `json:"action"`
	Result string    `json:"result"`
	Detail string    `json:"detail,omitempty"`
}

// machineJSONOf is machineView plus what lives elsewhere in the config: the
// PCs of the PC's own MCP key.
func (s *Server) machineJSONOf(v machines.View) machineJSON {
	m := machineView(v)
	m.Apps = appsJSON(v.Apps)
	m.Terminals = s.terminalsOf(v.ID)
	for _, k := range s.opts.Live.Get().MCPKeys {
		if v.MCPKeyID != "" && k.ID == v.MCPKeyID {
			m.MCPMachines = slices.Clone(k.Machines)
			m.MCPAllMachines = k.AllMachines
		}
		if v.DSHMCPKeyID != "" && k.ID == v.DSHMCPKeyID {
			m.DSHMCPMachines = slices.Clone(k.Machines)
			m.DSHMCPAllMachines = k.AllMachines
		}
	}
	return m
}

// terminalJSON is a shell GoProxy keeps open. Left is when the last browser
// went away; Open: one is looking at it.
type terminalJSON struct {
	ID      string    `json:"id"`
	Started time.Time `json:"started"`
	Left    time.Time `json:"left,omitzero"`
	Open    bool      `json:"open"`
}

func (s *Server) terminalsOf(id string) []terminalJSON {
	if s.opts.Terminals == nil {
		return nil
	}
	var list []terminalJSON
	for _, i := range s.opts.Terminals.List(id) {
		t := terminalJSON{ID: i.ID, Started: i.Started.UTC().Truncate(time.Second), Open: i.Open}
		if !i.Left.IsZero() {
			t.Left = i.Left.UTC().Truncate(time.Second)
		}
		list = append(list, t)
	}
	return list
}

func machineView(v machines.View) machineJSON {
	m := machineJSON{
		ID: v.ID, Name: v.Name, Host: v.Host, Port: v.Port, User: v.User,
		AddedAt: v.AddedAt, Confirmed: v.Confirmed, Fingerprint: v.Fingerprint,
		ConsoleUserID: v.ConsoleUserID, WebUILAN: v.WebUILAN, WebUIPort: v.WebUIPort,
		HeaderTimeoutSec: v.HeaderTimeoutSec, Status: statusOf(v.Status),
		DSHUserID: v.DSHUserID, DSHPort: v.DSHPort, DSHLocalOnly: v.DSHLocalOnly,
		DSHGatewayPort: v.DSHGatewayPort,
		OpencodeUpdate: v.OpencodeUpdate, DSHUpdate: v.DSHUpdate, DSHSkipVersion: v.DSHSkipVersion,
	}
	if v.OpencodeWork != nil || v.DSHWork != nil {
		m.Work = &machineWorkJSON{Opencode: workOf(v.OpencodeWork), DSH: workOf(v.DSHWork)}
	}
	m.Job, m.WaitingJob = openJobOf(v.Job), openJobOf(v.WaitingJob)
	if m.DSHPort == 0 {
		m.DSHPort = machines.DSHDefaultPort
	}
	if v.PendingKey != nil {
		m.PendingKey = &pendingKeyJSON{Fingerprint: v.PendingKey.Fingerprint, Changed: v.PendingKey.Changed}
	}
	return m
}

func statusOf(st machines.Status) statusJSON {
	out := statusJSON{
		Online: st.Online, Error: st.Error, OS: st.OS, Arch: st.Arch,
		OSVersion: st.OSVersion, DiskUsedPercent: st.DiskUsedPercent, DiskFreeBytes: st.DiskFreeBytes,
		OpencodePath:    st.OpencodePath,
		OpencodeVersion: st.OpencodeVersion, OpencodeUntested: st.OpencodeUntested,
		OpencodeTooOld: st.OpencodeTooOld,
		Connected:      st.Connected, WebUIHost: st.WebUIHost, WebUIPort: st.WebUIPort, WebUIOn: st.WebUIOn,
		DSHVersion: st.DSHVersion, DSHNode: st.DSHNode, DSHService: st.DSHService, DSHListen: st.DSHListen,
		DSHWebOn: st.DSHWebOn, DSHConnected: st.DSHConnected, DSHOverridden: st.DSHOverridden,
		DSHPrevious: st.DSHPrevious, DSHStopsAtLogout: st.DSHStopsAtLogout,
	}
	if !st.LastUsed.IsZero() {
		u := st.LastUsed
		out.LastUsed = &u
	}
	if !st.DSHLastUsed.IsZero() {
		u := st.DSHLastUsed
		out.DSHLastUsed = &u
	}
	if !st.Checked.IsZero() {
		c := st.Checked
		out.Checked = &c
	}
	return out
}

// machinesDisabled answers the Remote PCs routes when no service is wired.
func (s *Server) machinesDisabled(w http.ResponseWriter) bool {
	if s.opts.Machines == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "remote PCs disabled"})
		return true
	}
	return false
}

// machinesRoute sends reads through auth (device tokens allowed) and every
// other method through authWeb (operator token or web session only).
func (s *Server) machinesRoute(read, write http.HandlerFunc) http.HandlerFunc {
	readAuth, writeAuth := s.auth(read), s.authWeb(write)
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			readAuth(w, r)
			return
		}
		writeAuth(w, r)
	}
}

// machineErr answers a failed service call. The service texts are fixed and
// safe to show; they never contain secrets.
func machineErr(w http.ResponseWriter, err error) {
	if errors.Is(err, machines.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "machine not found"})
		return
	}
	if errors.Is(err, machines.ErrNoApp) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
}

// publishMachine tells SSE clients that this PC changed.
func (s *Server) publishMachine(id string) {
	if s.opts.Bus == nil {
		return
	}
	s.opts.Bus.Publish(proxy.Event{Type: proxy.EventMachineUpdated, MachineID: id})
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
}

// handleMachinesList implements GET: every PC and GoProxy's public key.
func (s *Server) handleMachinesList(w http.ResponseWriter, r *http.Request) {
	if s.machinesDisabled(w) {
		return
	}
	key, err := s.opts.Machines.PublicKey()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not read GoProxy key"})
		return
	}
	list := s.opts.Machines.List()
	out := make([]machineJSON, 0, len(list))
	for _, v := range list {
		out = append(out, s.machineJSONOf(v))
	}
	var checkedAt, nextCheckAt any
	if m := s.opts.MachineMonitor; m != nil {
		if t := m.LastCheckedAt(); !t.IsZero() {
			checkedAt = t.UTC().Format(time.RFC3339)
		}
		if t := m.NextCheckAt(); !t.IsZero() {
			nextCheckAt = t.UTC().Format(time.RFC3339)
		}
	}
	newest := s.opts.Machines.Newest()
	writeJSON(w, http.StatusOK, map[string]any{"machines": out, "publicKey": key,
		"newest":    map[string]string{"opencode": newest.Opencode, "dsh": newest.DSH},
		"checkedAt": checkedAt, "nextCheckAt": nextCheckAt})
}

// handleMachineAdd implements POST {name, host, port, user}.
func (s *Server) handleMachineAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	var body struct {
		Name string `json:"name"`
		Host string `json:"host"`
		Port int    `json:"port"`
		User string `json:"user"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	v, err := s.opts.Machines.Add(r.Context(), body.Name, body.Host, body.Port, body.User)
	if err != nil {
		machineErr(w, err)
		return
	}
	s.publishMachine(v.ID)
	writeJSON(w, http.StatusCreated, map[string]any{"machine": s.machineJSONOf(v)})
}

// handleMachinesSSHKey implements GET: the authorized_keys line and a shell
// command that installs it on a PC by hand.
func (s *Server) handleMachinesSSHKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	key, err := s.opts.Machines.PublicKey()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not read GoProxy key"})
		return
	}
	quoted := "'" + strings.ReplaceAll(key, "'", `'\''`) + "'"
	command := "mkdir -p ~/.ssh && chmod 700 ~/.ssh && echo " + quoted +
		" >> ~/.ssh/authorized_keys && chmod 600 ~/.ssh/authorized_keys"
	writeJSON(w, http.StatusOK, map[string]any{"publicKey": key, "command": command})
}

// handleMachineGet implements GET: one PC and its activity log, newest first.
func (s *Server) handleMachineGet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	id := r.PathValue("id")
	v, ok := s.opts.Machines.Get(id)
	if !ok {
		machineErr(w, machines.ErrNotFound)
		return
	}
	if !v.Confirmed && v.PendingKey == nil {
		v, _ = s.opts.Machines.EnsurePending(r.Context(), id)
	}
	acts := s.opts.Machines.Activity(id)
	device := callerOf(r) == callerDevice
	log := make([]activityJSON, 0, len(acts))
	for _, a := range acts {
		detail := a.Detail
		// What MCP keys did: device tokens see the entry without the command
		// text or the path.
		if device && a.ByMCPKey() {
			detail = ""
		}
		log = append(log, activityJSON{Time: a.Time, Action: a.Action, Result: a.Result, Detail: detail})
	}
	detail := s.machineJSONOf(v)
	detail.HeaderTimeoutEffectiveSec = config.PCHeaderTimeoutSec(s.opts.Live.Get().Settings.Opencode, v.Machine)
	writeJSON(w, http.StatusOK, map[string]any{"machine": detail, "activity": log})
}

// handleMachineWrite dispatches PATCH (rename) and DELETE (forget) for one PC.
func (s *Server) handleMachineWrite(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPatch:
		s.handleMachineRename(w, r)
	case http.MethodDelete:
		s.handleMachineRemove(w, r)
	default:
		methodNotAllowed(w, "GET, PATCH, DELETE")
	}
}

// handleMachineRename implements PATCH {name}.
func (s *Server) handleMachineRename(w http.ResponseWriter, r *http.Request) {
	if s.machinesDisabled(w) {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	id := r.PathValue("id")
	if err := s.opts.Machines.Rename(id, body.Name); err != nil {
		machineErr(w, err)
		return
	}
	s.publishMachine(id)
	v, _ := s.opts.Machines.Get(id)
	writeJSON(w, http.StatusOK, map[string]any{"machine": s.machineJSONOf(v)})
}

// handleMachineRemove implements DELETE ?removeKey=1. With removeKey GoProxy's
// line is taken out of the PC's authorized_keys first.
func (s *Server) handleMachineRemove(w http.ResponseWriter, r *http.Request) {
	if s.machinesDisabled(w) {
		return
	}
	id := r.PathValue("id")
	removeKey := r.URL.Query().Get("removeKey") == "1"
	pc, _ := s.machineByID(id)
	err := s.opts.Machines.Remove(r.Context(), id, removeKey)
	s.publishMachine(id)
	if err != nil {
		machineErr(w, err)
		return
	}
	s.closeStaleGateways()
	if s.opts.Terminals != nil {
		s.opts.Terminals.EndAll(id)
	}
	// The PC's own MCP keys (opencode's and dsh's) go with it.
	for _, k := range []string{pc.MCPKeyID, pc.DSHMCPKeyID} {
		if k != "" {
			s.dropMCPKey(k)
			if s.opts.MCP != nil {
				s.opts.MCP.EndCalls(k)
			}
			s.opts.Machines.EndAccess(k)
		}
	}
	if s.opts.MCP != nil {
		// The PC is gone: MCP calls on it end; its key list was cleaned in Remove.
		s.opts.MCP.EndCalls("", id)
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleMachineHostKey implements POST {fingerprint}: pins the host key the PC
// presented, after the user compared its fingerprint.
func (s *Server) handleMachineHostKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	var body struct {
		Fingerprint string `json:"fingerprint"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	id := r.PathValue("id")
	err := s.opts.Machines.ConfirmHostKey(id, body.Fingerprint)
	s.publishMachine(id)
	if err != nil {
		machineErr(w, err)
		return
	}
	v, _ := s.opts.Machines.Get(id)
	writeJSON(w, http.StatusOK, map[string]any{"machine": s.machineJSONOf(v)})
}

// handleMachineInstallKey implements POST {password}. The password is read
// from this body once, used for one login and never stored, logged or echoed.
// A malformed body gets a fixed message, so the decoder never echoes it.
func (s *Server) handleMachineInstallKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	id := r.PathValue("id")
	err := s.opts.Machines.InstallKey(r.Context(), id, body.Password)
	body.Password = ""
	s.publishMachine(id)
	if err != nil {
		machineErr(w, err)
		return
	}
	v, _ := s.opts.Machines.Get(id)
	writeJSON(w, http.StatusOK, map[string]any{"machine": s.machineJSONOf(v)})
}

// handleMachineCheck implements POST: connects with the key, runs the status
// script and returns the result.
func (s *Server) handleMachineCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	id := r.PathValue("id")
	if _, ok := s.opts.Machines.Get(id); !ok {
		machineErr(w, machines.ErrNotFound)
		return
	}
	// The web UI sends {"auto": true} for its periodic re-check; that check
	// is not written to the PC's activity list. An empty body is a manual
	// "Check now".
	var body struct {
		Auto bool `json:"auto"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&body); err != nil && err != io.EOF {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "body must be JSON"})
			return
		}
	}
	var st machines.Status
	if body.Auto {
		before, _ := s.opts.Machines.Get(id)
		st = s.opts.Machines.CheckAuto(r.Context(), id)
		// The event makes every open PC page draw itself again, and what is
		// being typed there is lost: send it only when something changed.
		after, _ := s.opts.Machines.Get(id)
		if machines.FactsChanged(before.Status, after.Status) {
			s.publishMachine(id)
		}
	} else {
		st = s.opts.Machines.Check(r.Context(), id)
		s.publishMachine(id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": statusOf(st)})
}

// jobJSON is a PC job as the API shows it: its output lines, never a secret.
type jobJSON struct {
	Waiting   bool       `json:"waiting,omitempty"` // for an idle PC
	ID        string     `json:"id"`
	MachineID string     `json:"machineId"`
	Action    string     `json:"action"`
	Started   time.Time  `json:"started"`
	Finished  *time.Time `json:"finished,omitempty"`
	Done      bool       `json:"done"`
	OK        bool       `json:"ok"`
	Error     string     `json:"error,omitempty"`
	Lines     []string   `json:"lines"`
}

// publishMachineJob tells SSE clients about one output line of a job, or the
// end of the job (done, ok). The line text stays out of the event.
func (s *Server) publishMachineJob(machineID, jobID string, done, ok bool) {
	if s.opts.Bus == nil {
		return
	}
	s.opts.Bus.Publish(proxy.Event{
		Type: proxy.EventMachineJob, MachineID: machineID, JobID: jobID, Done: done, OK: ok,
	})
}

// handleMachineAction implements POST /api/machines/{id}/actions/{action}
// {whenIdle?} for install, update, connect, disconnect and update-all. It
// answers 202 with the job id. whenIdle waits while the action would interrupt
// work on the PC.
func (s *Server) handleMachineAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	a := machines.Action(r.PathValue("action"))
	if a == machines.ActionSetup {
		s.handleMachineSetup(w, r)
		return
	}
	if machines.IsDSHAction(a) {
		s.handleMachineDSHAction(w, r, a)
		return
	}
	switch a {
	case machines.ActionInstall, machines.ActionUpdate, machines.ActionConnect, machines.ActionDisconnect, machines.ActionUpdateAll:
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown action"})
		return
	}
	idle, ok := whenIdle(w, r)
	if !ok {
		return
	}
	s.startMachineJob(w, r.PathValue("id"), a, machines.ActionParams{WhenIdle: idle})
}

// handleMachineDSHAction implements POST /actions/dsh-*: setup, update,
// restart, rollback, linger, refresh, disconnect. Setup and restart take
// {port, localOnly}; setup also {defaultModel}; all but setup and disconnect
// {whenIdle}.
func (s *Server) handleMachineDSHAction(w http.ResponseWriter, r *http.Request, a machines.Action) {
	var body struct {
		Port           int       `json:"port"`
		LocalOnly      *bool     `json:"localOnly"`
		DefaultModel   string    `json:"defaultModel"`
		MCPMachines    *[]string `json:"mcpMachines"`
		MCPAllMachines bool      `json:"mcpAllMachines"`
		AdminPassword  string    `json:"adminPassword"`
		WhenIdle       bool      `json:"whenIdle"`
	}
	if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	adminPassword := body.AdminPassword
	body.AdminPassword = ""
	if a == machines.ActionDSHSetup && body.MCPAllMachines && body.MCPMachines != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": errAllAndListSetup})
		return
	}
	if body.DefaultModel != "" {
		id, ok := knownModel(s.opencodeModels(r), body.DefaultModel)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "GoProxy does not offer the model " + body.DefaultModel})
			return
		}
		body.DefaultModel = id
	}
	id := r.PathValue("id")
	p := machines.ActionParams{Port: body.Port, LocalOnly: body.LocalOnly, DefaultModel: body.DefaultModel}
	switch a {
	case machines.ActionDSHSetup:
	case machines.ActionDSHRestart:
		p.DefaultModel = ""
	default:
		p = machines.ActionParams{}
	}
	if a != machines.ActionDSHSetup && a != machines.ActionDSHDisconnect {
		p.WhenIdle = body.WhenIdle
	}
	switch {
	case a == machines.ActionDSHDisconnect:
		// The job takes the key off the PC; GoProxy's side goes now.
		jobID, err := s.opts.Machines.Start(id, a, p)
		if err != nil {
			writeJobStartErr(w, err)
			return
		}
		s.swapDSHKey(id, "")
		writeJSON(w, http.StatusAccepted, map[string]any{"jobId": jobID})
		return
	case a != machines.ActionDSHSetup || (body.MCPMachines == nil && !body.MCPAllMachines):
		s.startMachineJob(w, id, a, p)
		return
	}
	// Set up DSH with mcpMachines or mcpAllMachines: dsh on the PC gets its own
	// MCP key for those PCs or for all (an empty list takes that access away),
	// as Setup OpenCode.
	pc, ok := s.machineByID(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "machine not found"})
		return
	}
	if !body.MCPAllMachines && len(*body.MCPMachines) == 0 {
		p.MCPRemove = true
		jobID, err := s.opts.Machines.Start(id, a, p)
		if err != nil {
			writeJobStartErr(w, err)
			return
		}
		s.swapDSHKey(id, "")
		writeJSON(w, http.StatusAccepted, map[string]any{"jobId": jobID})
		return
	}
	keyID, key, ok := s.newPCKey(w, r, pc, listOf(body.MCPMachines), body.MCPAllMachines, adminPassword, dshKeyName)
	if !ok {
		return
	}
	p.MCPKey = key
	jobID, err := s.opts.Machines.Start(id, a, p)
	if err != nil {
		s.dropMCPKey(keyID)
		writeJobStartErr(w, err)
		return
	}
	s.swapDSHKey(id, keyID)
	writeJSON(w, http.StatusAccepted, map[string]any{"jobId": jobID})
}

// handleMachineDSH implements GET /api/machines/{id}/dsh: the PC's dsh status
// as last checked.
func (s *Server) handleMachineDSH(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	v, ok := s.opts.Machines.Get(r.PathValue("id"))
	if !ok {
		machineErr(w, machines.ErrNotFound)
		return
	}
	mv := machineView(v)
	writeJSON(w, http.StatusOK, map[string]any{
		"installed": mv.Status.DSHVersion != "", "version": mv.Status.DSHVersion, "node": mv.Status.DSHNode,
		"connected": mv.Status.DSHConnected, "service": mv.Status.DSHService, "listen": mv.Status.DSHListen,
		"webOn": mv.Status.DSHWebOn, "port": mv.DSHPort, "localOnly": mv.DSHLocalOnly,
		"overridden": mv.Status.DSHOverridden,
	})
}

// handleMachineDSHLogin implements POST /api/machines/{id}/dsh/login
// {password}: the login link of the PC's running dsh web UI, read from the PC
// now. It holds dsh's token and gives the power to run commands on the PC, so
// it needs the admin password again after 10 minutes, as the opencode web UI
// password does.
func (s *Server) handleMachineDSHLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	id := r.PathValue("id")
	if _, ok := s.opts.Machines.Get(id); !ok {
		machineErr(w, machines.ErrNotFound)
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	password := body.Password
	body.Password = ""
	if !s.requireRecentPassword(w, r, password) {
		return
	}
	link, err := s.opts.Machines.DSHLoginLink(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"url": link})
}

// handleMachineSetup implements POST /actions/setup {password, port, defaultModel,
// mcpMachines?, adminPassword?}: the one button that installs or updates
// opencode, connects it and opens its web UI on the local network with the
// owner's password. An empty password keeps the current one.
//
// mcpMachines also gives opencode on the PC the Remote PCs (AI access, MCP):
// the PC gets its own MCP key for those PCs, replacing an older one, under
// the rules of "New key" (MCP on, password re-check with adminPassword). An
// empty list takes that access away; a missing one leaves it as it is.
// mcpAllMachines instead of a list makes that key one for all PCs, PCs added
// later included.
func (s *Server) handleMachineSetup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password       string    `json:"password"`
		Port           int       `json:"port"`
		DefaultModel   string    `json:"defaultModel"`
		MCPMachines    *[]string `json:"mcpMachines"`
		MCPAllMachines bool      `json:"mcpAllMachines"`
		AdminPassword  string    `json:"adminPassword"`
	}
	if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	adminPassword := body.AdminPassword
	body.AdminPassword = ""
	if body.MCPAllMachines && body.MCPMachines != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": errAllAndListSetup})
		return
	}
	if body.DefaultModel != "" {
		id, ok := knownModel(s.opencodeModels(r), body.DefaultModel)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "GoProxy does not offer the model " + body.DefaultModel})
			return
		}
		body.DefaultModel = id
	}
	id := r.PathValue("id")
	params := machines.ActionParams{
		LAN: true, Port: body.Port, Password: body.Password, DefaultModel: body.DefaultModel,
	}
	if body.MCPMachines == nil && !body.MCPAllMachines {
		s.startMachineJob(w, id, machines.ActionSetup, params)
		return
	}
	pc, ok := s.machineByID(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "machine not found"})
		return
	}
	if !body.MCPAllMachines && len(*body.MCPMachines) == 0 {
		params.MCPRemove = true
		jobID, err := s.opts.Machines.Start(id, machines.ActionSetup, params)
		if err != nil {
			writeJobStartErr(w, err)
			return
		}
		s.swapPCKey(id, "")
		writeJSON(w, http.StatusAccepted, map[string]any{"jobId": jobID})
		return
	}
	keyID, key, ok := s.newPCKey(w, r, pc, listOf(body.MCPMachines), body.MCPAllMachines, adminPassword, pcKeyName)
	if !ok {
		return
	}
	params.MCPKey = key
	jobID, err := s.opts.Machines.Start(id, machines.ActionSetup, params)
	if err != nil {
		s.dropMCPKey(keyID)
		writeJobStartErr(w, err)
		return
	}
	s.swapPCKey(id, keyID)
	writeJSON(w, http.StatusAccepted, map[string]any{"jobId": jobID})
}

// newPCKey makes a PC's own MCP key for the PCs in list (or for all PCs),
// under the rules of "New key": MCP on, admin password re-check. The new key
// exists before the job starts; the old one is retired only once the job
// runs, so a busy PC keeps working with its old key. ok false means w has the
// answer.
func (s *Server) newPCKey(w http.ResponseWriter, r *http.Request, pc config.Machine, list []string, all bool, adminPassword string, name func(config.Machine) string) (keyID, key string, ok bool) {
	if s.mcpDisabled(w) {
		return "", "", false
	}
	if m := s.opts.Live.Get().Settings.MCP; m == nil || !m.Enabled {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "turn on AI access to Remote PCs (MCP) in Settings first"})
		return "", "", false
	}
	if !s.requireRecentPassword(w, r, adminPassword) {
		return "", "", false
	}
	if !s.machinesExist(list) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "machine not found"})
		return "", "", false
	}
	keyID, err := newAPITokenID()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not create key"})
		return "", "", false
	}
	key, err = newMCPKey()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not create key"})
		return "", "", false
	}
	if _, err := s.opts.Live.Update(func(c *config.Config) error {
		c.MCPKeys = append(c.MCPKeys, config.MCPKey{
			ID: keyID, Name: freeKeyName(c.MCPKeys, name(pc)), Hash: config.HashMCPKey(key),
			CreatedAt: time.Now().UTC().Format(time.RFC3339), Machines: uniqueList(list),
			AllMachines: all,
		})
		return nil
	}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not create key"})
		return "", "", false
	}
	if err := s.persistConfig(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not save config"})
		return "", "", false
	}
	return keyID, key, true
}

// errAllAndListSetup refuses a setup that asks for both kinds of PC access.
const errAllAndListSetup = "give either mcpAllMachines or mcpMachines, not both"

// listOf is the list a setup request gave, or none.
func listOf(l *[]string) []string {
	if l == nil {
		return nil
	}
	return *l
}

// dshKeyName is the name of dsh's MCP key on a PC: "dsh on <PC>".
func dshKeyName(pc config.Machine) string {
	return clipKeyName("dsh on "+pc.Name, "")
}

// machineByID returns the stored PC.
func (s *Server) machineByID(id string) (config.Machine, bool) {
	for _, m := range s.opts.Live.Get().Machines {
		if m.ID == id {
			return m, true
		}
	}
	return config.Machine{}, false
}

// pcKeyName is the name of a PC's own MCP key: "opencode on <PC>".
func pcKeyName(pc config.Machine) string {
	return clipKeyName("opencode on "+pc.Name, "")
}

// clipKeyName cuts name so that name+suffix fits an MCP key name.
func clipKeyName(name, suffix string) string {
	r := []rune(name)
	if limit := config.MaxMCPKeyNameLen - len([]rune(suffix)); len(r) > limit {
		r = r[:limit]
	}
	return string(r) + suffix
}

// freeKeyName returns name, or name with " (2)", " (3)" … when a key has it
// (key names are unique).
func freeKeyName(keys []config.MCPKey, name string) string {
	taken := func(n string) bool {
		return slices.ContainsFunc(keys, func(k config.MCPKey) bool { return k.Name == n })
	}
	if !taken(name) {
		return name
	}
	for i := 2; ; i++ {
		if n := clipKeyName(name, fmt.Sprintf(" (%d)", i)); !taken(n) {
			return n
		}
	}
}

// swapPCKey makes keyID ("" = none) the PC's MCP key and deletes the one it
// had: its running calls end and its temporary SSH logins are taken back,
// as when the key is deleted in Settings.
func (s *Server) swapPCKey(machineID, keyID string) {
	s.swapKeyOf(machineID, keyID, false)
}

// swapDSHKey is swapPCKey for dsh's MCP key on the PC.
func (s *Server) swapDSHKey(machineID, keyID string) {
	s.swapKeyOf(machineID, keyID, true)
}

func (s *Server) swapKeyOf(machineID, keyID string, dsh bool) {
	old := ""
	keyName := pcKeyName
	if dsh {
		keyName = dshKeyName
	}
	if _, err := s.opts.Live.Update(func(c *config.Config) error {
		var pc config.Machine
		for i := range c.Machines {
			if c.Machines[i].ID == machineID {
				field := &c.Machines[i].MCPKeyID
				if dsh {
					field = &c.Machines[i].DSHMCPKeyID
				}
				old = *field
				*field = keyID
				pc = c.Machines[i]
			}
		}
		if old != "" && old != keyID {
			c.MCPKeys = slices.DeleteFunc(c.MCPKeys, func(k config.MCPKey) bool { return k.ID == old })
		}
		// The new key had to wait for the old one's name ("… (2)").
		if i := slices.IndexFunc(c.MCPKeys, func(k config.MCPKey) bool { return k.ID == keyID }); i >= 0 {
			others := slices.Delete(slices.Clone(c.MCPKeys), i, i+1)
			c.MCPKeys[i].Name = freeKeyName(others, keyName(pc))
		}
		return nil
	}); err != nil {
		return
	}
	_ = s.persistConfig()
	if old != "" && old != keyID {
		if s.opts.MCP != nil {
			s.opts.MCP.EndCalls(old)
		}
		s.opts.Machines.EndAccess(old)
	}
}

// dropMCPKey deletes a key that was never handed out.
func (s *Server) dropMCPKey(keyID string) {
	if _, err := s.opts.Live.Update(func(c *config.Config) error {
		c.MCPKeys = slices.DeleteFunc(c.MCPKeys, func(k config.MCPKey) bool { return k.ID == keyID })
		return nil
	}); err == nil {
		_ = s.persistConfig()
	}
}

// handleMachineWebUI implements POST {lan, port, rotatePassword, password}: it changes
// the PC's opencode web UI settings as a job and answers 202 with the job id.
func (s *Server) handleMachineWebUI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	var body struct {
		LAN            bool   `json:"lan"`
		Port           int    `json:"port"`
		RotatePassword bool   `json:"rotatePassword"`
		Password       string `json:"password"`
		WhenIdle       bool   `json:"whenIdle"`
	}
	if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	s.startMachineJob(w, r.PathValue("id"), machines.ActionWebUI, machines.ActionParams{
		LAN: body.LAN, Port: body.Port, RotatePassword: body.RotatePassword, Password: body.Password, WhenIdle: body.WhenIdle,
	})
}

// startMachineJob starts an action and writes its 202 answer or the failure.
func (s *Server) startMachineJob(w http.ResponseWriter, id string, a machines.Action, p machines.ActionParams) {
	jobID, err := s.opts.Machines.Start(id, a, p)
	if err != nil {
		writeJobStartErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"jobId": jobID})
}

// writeJobStartErr answers a job that could not start: 409 when the PC is
// busy.
func writeJobStartErr(w http.ResponseWriter, err error) {
	if errors.Is(err, machines.ErrBusy) || errors.Is(err, machines.ErrWaiting) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	machineErr(w, err)
}

// handleMachineJob implements GET /api/machines/{id}/jobs/{jobId}.
func (s *Server) handleMachineJob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	j, ok := s.opts.Machines.Job(r.PathValue("id"), r.PathValue("jobId"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "job not found"})
		return
	}
	out := jobJSON{
		Waiting: j.Waiting, ID: j.ID, MachineID: j.MachineID, Action: string(j.Action), Started: j.Started,
		Done: j.Done, OK: j.OK, Error: j.Error, Lines: j.Lines,
	}
	if out.Lines == nil {
		out.Lines = []string{}
	}
	if !j.Finished.IsZero() {
		f := j.Finished
		out.Finished = &f
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": out})
}

// handleMachineWebUIPassword implements POST {password?}: the web UI password
// GoProxy set on the PC. It needs the same recent-password re-check as the
// terminal; the operator token needs none.
func (s *Server) handleMachineWebUIPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	id := r.PathValue("id")
	if _, ok := s.opts.Machines.Get(id); !ok {
		machineErr(w, machines.ErrNotFound)
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	password := body.Password
	body.Password = ""
	if !s.requireRecentPassword(w, r, password) {
		return
	}
	pw, ok := s.opts.Machines.WebUIPassword(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no web UI password is set on this PC"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"password": pw})
}
