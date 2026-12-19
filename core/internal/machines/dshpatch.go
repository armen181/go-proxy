package machines

import (
	"bytes"
	"errors"
	"fmt"

	"gopkg.in/yaml.v3"
)

// The names GoProxy uses in DeepSeek Harness's home patch
// (~/.dsh/cordis.patch.yml), the file dsh's own Settings pages write.
const (
	dshProviderID   = "goproxy"         // llm-pi-ai.config.providers.<this>
	dshKeyEnv       = "GOPROXY_API_KEY" // the key's name in ~/.dsh/.env
	dshLLMEntry     = "llm-pi-ai"
	dshDefaultEntry = "agent-default-model"
)

// dshProvider is GoProxy's provider route in the llm-pi-ai entry. Field order
// is the order written.
type dshProvider struct {
	DisplayName         string     `yaml:"displayName"`
	API                 string     `yaml:"api"`
	BaseURL             string     `yaml:"baseURL"`
	APIKeyEnv           string     `yaml:"apiKeyEnv"`
	Compat              *dshCompat `yaml:"compat,omitempty"`
	StreamIdleTimeoutMs int        `yaml:"streamIdleTimeoutMs,omitempty"`
	Models              []dshModel `yaml:"models"`
}

// dshCompat are the wire switches dsh cannot detect for a private gateway.
type dshCompat struct {
	SupportsDeveloperRole   *bool `yaml:"supportsDeveloperRole,omitempty"`
	SupportsReasoningEffort *bool `yaml:"supportsReasoningEffort,omitempty"`
}

// dshModel is one model of GoProxy's route. maxTokens is never written: dsh
// would send it as the cap of every request.
type dshModel struct {
	ID               string            `yaml:"id"`
	Name             string            `yaml:"name,omitempty"`
	ContextWindow    int               `yaml:"contextWindow,omitempty"`
	Input            []string          `yaml:"input,omitempty"`
	ReasoningEfforts map[string]string `yaml:"reasoningEfforts,omitempty"`
}

// dshDefault is the default model fresh dsh agents start on.
type dshDefault struct {
	Model           string
	ReasoningEffort string // "" leaves it to dsh
}

var errDSHPatchShape = errors.New("~/.dsh/cordis.patch.yml is not a YAML list; fix or move it, then try again")

// parseDSHPatch returns the document and its top-level list. An empty file is
// an empty list.
func parseDSHPatch(src []byte) (*yaml.Node, *yaml.Node, error) {
	doc := &yaml.Node{Kind: yaml.DocumentNode}
	if len(bytes.TrimSpace(src)) > 0 {
		if err := yaml.Unmarshal(src, doc); err != nil {
			return nil, nil, errDSHPatchShape
		}
	}
	if len(doc.Content) == 0 {
		doc.Content = []*yaml.Node{{Kind: yaml.SequenceNode, Tag: "!!seq"}}
	}
	list := doc.Content[0]
	if list.Kind != yaml.SequenceNode {
		return nil, nil, errDSHPatchShape
	}
	// "[]" parses as a flow list; written back in block style.
	list.Style = 0
	return doc, list, nil
}

// lastEntry returns the last list entry whose id is id (the one that wins).
func lastEntry(list *yaml.Node, id string) *yaml.Node {
	var found *yaml.Node
	for _, e := range list.Content {
		if e.Kind == yaml.MappingNode {
			if v := mapValue(e, "id"); v != nil && v.Kind == yaml.ScalarNode && v.Value == id {
				found = e
			}
		}
	}
	return found
}

// mapValue returns the value node of key in a mapping (nil when absent).
func mapValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// setMapValue sets key in a mapping, replacing an existing value in place.
func setMapValue(m *yaml.Node, key string, v *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1] = v
			return
		}
	}
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, v)
}

// deleteMapKey removes key from a mapping and reports whether it was there.
func deleteMapKey(m *yaml.Node, key string) bool {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return true
		}
	}
	return false
}

// childMap returns the mapping under key, creating it when it is missing. A
// value of another kind is an error: it is the owner's, not GoProxy's.
func childMap(m *yaml.Node, key, where string) (*yaml.Node, error) {
	v := mapValue(m, key)
	if v == nil || (v.Kind == yaml.ScalarNode && v.Tag == "!!null") {
		v = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		setMapValue(m, key, v)
	}
	if v.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("~/.dsh/cordis.patch.yml: %s.%s is not a map", where, key)
	}
	return v, nil
}

// entry returns the last entry with id, appending {id: id} when none exists.
func entry(list *yaml.Node, id string) *yaml.Node {
	if e := lastEntry(list, id); e != nil {
		return e
	}
	e := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	setMapValue(e, "id", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: id})
	list.Content = append(list.Content, e)
	return e
}

func toNode(v any) (*yaml.Node, error) {
	n := &yaml.Node{}
	if err := n.Encode(v); err != nil {
		return nil, err
	}
	return n, nil
}

func encodePatch(doc *yaml.Node) ([]byte, error) {
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// editDSHPatch sets GoProxy's provider route in the home patch and, when def
// is not nil, the default model. Everything else in the file is kept.
func editDSHPatch(src []byte, p dshProvider, def *dshDefault) ([]byte, error) {
	doc, list, err := parseDSHPatch(src)
	if err != nil {
		return nil, err
	}
	cfg, err := childMap(entry(list, dshLLMEntry), "config", dshLLMEntry)
	if err != nil {
		return nil, err
	}
	providers, err := childMap(cfg, "providers", dshLLMEntry+".config")
	if err != nil {
		return nil, err
	}
	pn, err := toNode(p)
	if err != nil {
		return nil, err
	}
	setMapValue(providers, dshProviderID, pn)

	if def != nil {
		dcfg, err := childMap(entry(list, dshDefaultEntry), "config", dshDefaultEntry)
		if err != nil {
			return nil, err
		}
		str := func(s string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s} }
		setMapValue(dcfg, "provider", str(dshProviderID))
		setMapValue(dcfg, "model", str(def.Model))
		if def.ReasoningEffort != "" {
			setMapValue(dcfg, "reasoningEffort", str(def.ReasoningEffort))
		} else {
			deleteMapKey(dcfg, "reasoningEffort")
		}
	}
	return encodePatch(doc)
}

// removeDSHPatch takes GoProxy's provider out of the home patch, and the
// default-model entry when it still points at GoProxy. changed is false when
// there was nothing of GoProxy's; src is then returned unchanged.
func removeDSHPatch(src []byte) (out []byte, changed bool, err error) {
	doc, list, err := parseDSHPatch(src)
	if err != nil {
		return nil, false, err
	}
	for _, e := range list.Content {
		if e.Kind != yaml.MappingNode {
			continue
		}
		id := mapValue(e, "id")
		if id == nil {
			continue
		}
		cfg := mapValue(e, "config")
		if cfg == nil || cfg.Kind != yaml.MappingNode {
			continue
		}
		switch id.Value {
		case dshLLMEntry:
			if prov := mapValue(cfg, "providers"); prov != nil && prov.Kind == yaml.MappingNode && deleteMapKey(prov, dshProviderID) {
				changed = true
			}
		case dshDefaultEntry:
			if v := mapValue(cfg, "provider"); v != nil && v.Value == dshProviderID {
				e.Content = nil // emptied, dropped below
				changed = true
			}
		}
	}
	if !changed {
		return src, false, nil
	}
	kept := list.Content[:0]
	for _, e := range list.Content {
		if e.Kind == yaml.MappingNode && len(e.Content) == 0 {
			continue
		}
		kept = append(kept, e)
	}
	list.Content = kept
	out, err = encodePatch(doc)
	return out, err == nil, err
}
