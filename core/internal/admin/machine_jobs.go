package admin

import (
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/goproxy/goproxy-core/internal/machines"
)

// machineWorkJSON is what a restart of the PC's programs would interrupt now;
// a program with nothing to do is left out.
type machineWorkJSON struct {
	Opencode *workJSON `json:"opencode,omitempty"`
	DSH      *workJSON `json:"dsh,omitempty"`
}

type workJSON struct {
	Open  int        `json:"open"` // open requests
	Since *time.Time `json:"since,omitempty"`
	Ended *time.Time `json:"ended,omitempty"` // when the last request ended
}

// machineJobJSON is an action that runs or waits on the PC.
type machineJobJSON struct {
	ID      string    `json:"id"`
	Action  string    `json:"action"`
	Started time.Time `json:"started"`
}

func openJobOf(j *machines.Job) *machineJobJSON {
	if j == nil {
		return nil
	}
	return &machineJobJSON{ID: j.ID, Action: string(j.Action), Started: j.Started}
}

func workOf(w *machines.Work) *workJSON {
	if w == nil {
		return nil
	}
	return &workJSON{Open: w.Open, Since: timePtr(w.Since), Ended: timePtr(w.Ended)}
}

// handleMachineJobs serves GET and POST /api/machines/{id}/jobs/{jobId}.
func (s *Server) handleMachineJobs(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		s.handleMachineJobWait(w, r)
		return
	}
	s.handleMachineJob(w, r)
}

// handleMachineJobWait implements POST {do: "now"|"cancel"} for a job that
// waits for an idle PC.
func (s *Server) handleMachineJobWait(w http.ResponseWriter, r *http.Request) {
	if s.machinesDisabled(w) {
		return
	}
	var body struct {
		Do string `json:"do"`
	}
	if err := decodeJSON(r, &body); err != nil || (body.Do != "now" && body.Do != "cancel") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": `do must be "now" or "cancel"`})
		return
	}
	if err := s.opts.Machines.EndWait(r.PathValue("id"), r.PathValue("jobId"), body.Do == "now"); err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleMachinesUpdateAll implements POST /api/machines/update-all
// {whenIdle?}: one update-all job for each PC that can be reached. It answers
// with every PC's job id, or why there is none.
func (s *Server) handleMachinesUpdateAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	idle, ok := whenIdle(w, r)
	if !ok {
		return
	}
	type result struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		JobID   string `json:"jobId,omitempty"`
		Skipped string `json:"skipped,omitempty"`
	}
	out := []result{}
	for _, v := range s.opts.Machines.List() {
		res := result{ID: v.ID, Name: v.Name}
		switch {
		case !v.Confirmed:
			res.Skipped = "not confirmed"
		case !v.Status.Online:
			res.Skipped = "offline"
		case v.Status.OpencodeVersion == "" && v.Status.DSHVersion == "":
			res.Skipped = "nothing installed"
		default:
			jobID, err := s.opts.Machines.Start(v.ID, machines.ActionUpdateAll, machines.ActionParams{WhenIdle: idle})
			if err != nil {
				res.Skipped = err.Error()
			}
			res.JobID = jobID
		}
		out = append(out, res)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"machines": out})
}

// whenIdle reads the optional body {whenIdle}.
func whenIdle(w http.ResponseWriter, r *http.Request) (idle, ok bool) {
	var body struct {
		WhenIdle bool `json:"whenIdle"`
	}
	if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return false, false
	}
	return body.WhenIdle, true
}
