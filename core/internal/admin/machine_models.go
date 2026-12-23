package admin

import (
	"errors"
	"net/http"
	"slices"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/console"
	"github.com/goproxy/goproxy-core/internal/machines"
)

// machineModelJSON is one row of a PC's Models section.
type machineModelJSON struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Providers []string `json:"providers,omitempty"`
	Context   int      `json:"context,omitempty"`
	Efforts   []string `json:"efforts,omitempty"`
	Vision    bool     `json:"vision,omitempty"`
	On        bool     `json:"on"`
}

func (s *Server) opencodeModels(r *http.Request) []console.Model {
	if s.opts.OpencodeModels == nil {
		return nil
	}
	return s.opts.OpencodeModels(r.Context())
}

// knownModel returns the listed id for a model id or one merged into it.
func knownModel(all []console.Model, id string) (string, bool) {
	for _, m := range all {
		if m.ID == id || slices.Contains(m.Aliases, id) {
			return m.ID, true
		}
	}
	return "", false
}

// handleMachineModels implements GET: every model GoProxy offers, which ones
// opencode on this PC lists, and its default. set is false while the PC
// follows the general "Show in opencode" list.
func (s *Server) handleMachineModels(w http.ResponseWriter, r *http.Request) {
	if s.machinesDisabled(w) {
		return
	}
	v, ok := s.opts.Machines.Get(r.PathValue("id"))
	if !ok {
		machineErr(w, machines.ErrNotFound)
		return
	}
	all := s.opencodeModels(r)
	pick := s.opts.Live.Get().Settings.Opencode
	if v.ModelsSet {
		pick = config.OpencodeSettings{Models: v.Models, ModelsSet: true}
	}
	on := map[string]bool{}
	for _, m := range console.FilterModels(pick, all) {
		on[m.ID] = true
	}
	rows := make([]machineModelJSON, 0, len(all))
	for _, m := range all {
		rows = append(rows, machineModelJSON{
			ID: m.ID, Name: m.Name, Providers: m.Providers, Context: m.Context,
			Efforts: m.Efforts, Vision: m.Vision, On: on[m.ID],
		})
	}
	def := v.DefaultModel
	if id, ok := knownModel(all, def); ok {
		def = id
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"models": rows, "default": def, "set": v.ModelsSet, "suggested": machines.DefaultOpencodeModel,
	})
}

// handleMachineModelsSave implements PUT {models, default}. The list is stored
// at once; a job (202 with its id) applies it on the PC: default model,
// opencode restart, and a check that the running opencode has both.
func (s *Server) handleMachineModelsSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		methodNotAllowed(w, "GET, PUT")
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	var body struct {
		Models   []string `json:"models"`
		Default  string   `json:"default"`
		WhenIdle bool     `json:"whenIdle"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return
	}
	all := s.opencodeModels(r)
	ids := make([]string, 0, len(body.Models))
	for _, id := range append(body.Models, body.Default) {
		known, ok := knownModel(all, id)
		if !ok {
			if id == body.Default && body.Default == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "choose a default model"})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "GoProxy does not offer the model " + id})
			return
		}
		ids = append(ids, known)
	}
	ids, def := ids[:len(ids)-1], ids[len(ids)-1]
	id := r.PathValue("id")
	if err := s.opts.Machines.SetModels(id, ids, def); err != nil {
		machineErr(w, err)
		return
	}
	s.publishMachine(id)
	jobID, err := s.opts.Machines.Start(id, machines.ActionModels, machines.ActionParams{WhenIdle: body.WhenIdle})
	if errors.Is(err, machines.ErrBusy) || errors.Is(err, machines.ErrWaiting) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "the list is saved, but another action is running on this PC; save again to set the default model"})
		return
	}
	if err != nil {
		machineErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"jobId": jobID})
}
