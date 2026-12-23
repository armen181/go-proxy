package admin

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/goproxy/goproxy-core/internal/machines"
)

// handleMachineHeaderTimeout implements PUT {headerTimeoutSec}: the PC's own
// wait for the first answer (0 or null = the general value). The value is
// stored at once; a job (202 with its id) restarts opencode on the PC and
// checks that the running opencode has it.
func (s *Server) handleMachineHeaderTimeout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		methodNotAllowed(w, http.MethodPut)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	var body struct {
		HeaderTimeoutSec json.RawMessage `json:"headerTimeoutSec"`
		WhenIdle         bool            `json:"whenIdle"`
	}
	if err := decodeJSON(r, &body); err != nil || body.HeaderTimeoutSec == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "headerTimeoutSec is required (0 or null for the general value)"})
		return
	}
	sec := 0
	if !isJSONNull(body.HeaderTimeoutSec) {
		if err := json.Unmarshal(body.HeaderTimeoutSec, &sec); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "headerTimeoutSec must be a whole number of seconds"})
			return
		}
	}
	id := r.PathValue("id")
	if err := s.opts.Machines.SetHeaderTimeout(id, sec); err != nil {
		machineErr(w, err)
		return
	}
	s.publishMachine(id)
	jobID, err := s.opts.Machines.Start(id, machines.ActionHeaderTimeout, machines.ActionParams{WhenIdle: body.WhenIdle})
	if errors.Is(err, machines.ErrBusy) || errors.Is(err, machines.ErrWaiting) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "the wait is saved, but another action is running on this PC; save again to apply it"})
		return
	}
	if err != nil {
		machineErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"jobId": jobID})
}
