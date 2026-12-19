package admin

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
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
	DSHUserID    string     `json:"dshUserID,omitempty"`
	DSHPort      int        `json:"dshPort"`
	DSHLocalOnly bool       `json:"dshLocalOnly"`
	Status       statusJSON `json:"status"`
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
}

type activityJSON struct {
	Time   time.Time `json:"time"`
	Action string    `json:"action"`
	Result string    `json:"result"`
	Detail string    `json:"detail,omitempty"`
}

func machineView(v machines.View) machineJSON {
	m := machineJSON{
		ID: v.ID, Name: v.Name, Host: v.Host, Port: v.Port, User: v.User,
		AddedAt: v.AddedAt, Confirmed: v.Confirmed, Fingerprint: v.Fingerprint,
		ConsoleUserID: v.ConsoleUserID, WebUILAN: v.WebUILAN, WebUIPort: v.WebUIPort,
		HeaderTimeoutSec: v.HeaderTimeoutSec, Status: statusOf(v.Status),
		DSHUserID: v.DSHUserID, DSHPort: v.DSHPort, DSHLocalOnly: v.DSHLocalOnly,
	}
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
		OSVersion: st.OSVersion, OpencodePath: st.OpencodePath,
		OpencodeVersion: st.OpencodeVersion, OpencodeUntested: st.OpencodeUntested,
		OpencodeTooOld: st.OpencodeTooOld,
		Connected:      st.Connected, WebUIHost: st.WebUIHost, WebUIPort: st.WebUIPort, WebUIOn: st.WebUIOn,
		DSHVersion: st.DSHVersion, DSHNode: st.DSHNode, DSHService: st.DSHService, DSHListen: st.DSHListen,
		DSHWebOn: st.DSHWebOn, DSHConnected: st.DSHConnected,
	}
	if !st.LastUsed.IsZero() {
		u := st.LastUsed
		out.LastUsed = &u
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
		out = append(out, machineView(v))
	}
	writeJSON(w, http.StatusOK, map[string]any{"machines": out, "publicKey": key})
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
	writeJSON(w, http.StatusCreated, map[string]any{"machine": machineView(v)})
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
	acts := s.opts.Machines.Activity(id)
	device := callerOf(r) == callerDevice
	log := make([]activityJSON, 0, len(acts))
	for _, a := range acts {
		detail := a.Detail
		// Commands and SSH grants by MCP keys: device tokens see the entry
		// without the command text.
		if device && (strings.HasPrefix(a.Action, "Command by ") || strings.HasPrefix(a.Action, "SSH access by ")) {
			detail = ""
		}
		log = append(log, activityJSON{Time: a.Time, Action: a.Action, Result: a.Result, Detail: detail})
	}
	detail := machineView(v)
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
	writeJSON(w, http.StatusOK, map[string]any{"machine": machineView(v)})
}

// handleMachineRemove implements DELETE ?removeKey=1. With removeKey GoProxy's
// line is taken out of the PC's authorized_keys first.
func (s *Server) handleMachineRemove(w http.ResponseWriter, r *http.Request) {
	if s.machinesDisabled(w) {
		return
	}
	id := r.PathValue("id")
	removeKey := r.URL.Query().Get("removeKey") == "1"
	err := s.opts.Machines.Remove(r.Context(), id, removeKey)
	s.publishMachine(id)
	if err != nil {
		machineErr(w, err)
		return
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
	writeJSON(w, http.StatusOK, map[string]any{"machine": machineView(v)})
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
	writeJSON(w, http.StatusOK, map[string]any{"machine": machineView(v)})
}

// statusFacts is a status without its times, which change all the time.
func statusFacts(st machines.Status) machines.Status {
	st.Checked, st.LastUsed = time.Time{}, time.Time{}
	return st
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
		if statusFacts(before.Status) != statusFacts(after.Status) {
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
// for install, update, connect and disconnect. It answers 202 with the job id.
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
	case machines.ActionInstall, machines.ActionUpdate, machines.ActionConnect, machines.ActionDisconnect:
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown action"})
		return
	}
	s.startMachineJob(w, r.PathValue("id"), a, machines.ActionParams{})
}

// handleMachineDSHAction implements POST /actions/dsh-setup|dsh-update|
// dsh-restart|dsh-disconnect. Setup and restart take {port, localOnly};
// setup also {defaultModel}.
func (s *Server) handleMachineDSHAction(w http.ResponseWriter, r *http.Request, a machines.Action) {
	var body struct {
		Port         int    `json:"port"`
		LocalOnly    bool   `json:"localOnly"`
		DefaultModel string `json:"defaultModel"`
	}
	if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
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
	p := machines.ActionParams{Port: body.Port, LocalOnly: body.LocalOnly, DefaultModel: body.DefaultModel}
	if a != machines.ActionDSHSetup && a != machines.ActionDSHRestart {
		p = machines.ActionParams{}
	}
	s.startMachineJob(w, r.PathValue("id"), a, p)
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

// handleMachineSetup implements POST /actions/setup {password, port, defaultModel}: the one
// button that installs or updates opencode, connects it and opens its web UI
// on the local network with the owner's password. An empty password keeps the
// current one.
func (s *Server) handleMachineSetup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password     string `json:"password"`
		Port         int    `json:"port"`
		DefaultModel string `json:"defaultModel"`
	}
	if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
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
	s.startMachineJob(w, r.PathValue("id"), machines.ActionSetup, machines.ActionParams{
		LAN: true, Port: body.Port, Password: body.Password, DefaultModel: body.DefaultModel,
	})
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
	}
	if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	s.startMachineJob(w, r.PathValue("id"), machines.ActionWebUI, machines.ActionParams{
		LAN: body.LAN, Port: body.Port, RotatePassword: body.RotatePassword, Password: body.Password,
	})
}

// startMachineJob starts an action and writes its 202 answer or the failure.
func (s *Server) startMachineJob(w http.ResponseWriter, id string, a machines.Action, p machines.ActionParams) {
	jobID, err := s.opts.Machines.Start(id, a, p)
	switch {
	case errors.Is(err, machines.ErrBusy):
		writeJSON(w, http.StatusConflict, map[string]any{"error": machines.ErrBusy.Error()})
		return
	case err != nil:
		machineErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"jobId": jobID})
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
		ID: j.ID, MachineID: j.MachineID, Action: string(j.Action), Started: j.Started,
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
