package machines

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"

	"github.com/goproxy/goproxy-core/internal/config"
)

// DefaultOpencodeModel is the model a new setup turns on and makes opencode's
// default.
const DefaultOpencodeModel = "deepseek-v4.1-flash"

const maxPCModels = 500

var modelIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,199}$`)

// SetModels chooses which models opencode on a PC lists and which one it
// starts with. The list takes effect when opencode next reads it from
// GoProxy; the default is written on the PC by the models action.
func (s *Service) SetModels(id string, models []string, def string) error {
	var ids []string
	for _, m := range models {
		if !modelIDRe.MatchString(m) {
			return errors.New("invalid model id")
		}
		if !slices.Contains(ids, m) {
			ids = append(ids, m)
		}
	}
	switch {
	case len(ids) == 0:
		return errors.New("leave at least one model on")
	case len(ids) > maxPCModels:
		return fmt.Errorf("at most %d models", maxPCModels)
	case !slices.Contains(ids, def):
		return errors.New("the default model must be one of the models that are on")
	}
	return s.updateMachine(id, func(m *config.Machine) {
		m.Models, m.ModelsSet, m.DefaultModel = ids, true, def
	})
}

// ModelsForUser returns the model list chosen for the PC whose opencode signs
// in as this GoProxy user; set is false when the PC follows the general list.
func (s *Service) ModelsForUser(userID string) (models []string, set bool) {
	if userID == "" {
		return nil, false
	}
	for _, m := range s.live.Get().Machines {
		if (m.ConsoleUserID == userID || m.DSHUserID == userID) && m.ModelsSet {
			return slices.Clone(m.Models), true
		}
	}
	return nil, false
}

// chooseSetupModels applies the setup dialog's default model: a PC without a
// list of its own starts with just that model, one with a list gets it added.
func (s *Service) chooseSetupModels(m config.Machine, def string) (config.Machine, error) {
	models := slices.Clone(m.Models)
	if def == "" {
		def = m.DefaultModel
	}
	if def == "" {
		def = DefaultOpencodeModel
	}
	if !m.ModelsSet {
		models = nil
	}
	if !slices.Contains(models, def) {
		models = append(models, def)
	}
	if err := s.SetModels(m.ID, models, def); err != nil {
		return m, err
	}
	now, ok := s.find(m.ID)
	if !ok {
		return m, ErrNotFound
	}
	return now, nil
}

// providerID is the provider name GoProxy has in opencode.
func (s *Service) providerID() string {
	if f := s.opencodeDeps().ProviderID; f != nil {
		return f()
	}
	return (config.OpencodeSettings{}).Resolved().ProviderID
}

// writeDefaultModel makes the PC's chosen default opencode's "model" setting.
// opencode merges several config files, so every file that sets a model is
// changed; with none, the first existing file gets it, or a new one. Each
// changed file is backed up first.
func (s *Service) writeDefaultModel(ctx context.Context, m config.Machine, emit func(string)) error {
	if m.DefaultModel == "" {
		return nil
	}
	value := s.providerID() + "/" + m.DefaultModel
	c, err := s.connect(ctx, m)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	files, err := readOpencodeFiles(ctx, c, opencodeConfigNames...)
	if err != nil {
		return err
	}
	var targets []string
	first := ""
	for _, name := range opencodeConfigNames {
		raw, ok := files[name]
		if !ok {
			continue
		}
		if first == "" {
			first = name
		}
		if hasJSONKey(raw, "model") {
			targets = append(targets, name)
		}
	}
	if len(targets) == 0 {
		if first == "" {
			first = "opencode.json"
			files[first] = nil
		}
		targets = []string{first}
	}
	stamp := s.now().Format("20060102-150405")
	for _, name := range targets {
		raw := files[name]
		base := raw
		if len(raw) == 0 {
			base = []byte("{\n  \"$schema\": \"https://opencode.ai/config.json\"\n}\n")
		}
		out, changed, err := SetJSONString(base, "model", value)
		if err != nil {
			return fmt.Errorf("could not set the default model: opencode/%s is not valid JSON", name)
		}
		if !changed {
			continue
		}
		if len(raw) > 0 {
			if err := writeFile(ctx, c, "opencode/"+name+".bak-goproxy-"+stamp+"-model", raw, "600"); err != nil {
				return err
			}
		}
		if err := writeFile(ctx, c, "opencode/"+name, out, "600"); err != nil {
			return err
		}
	}
	emit("Default model in opencode: " + value)
	return nil
}
