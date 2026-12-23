package machines

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"gopkg.in/yaml.v3"
)

// The names GoProxy uses in DeepSeek Harness's home patch
// (~/.dsh/cordis.patch.yml), the file dsh's own Settings pages write.
const (
	dshProviderID   = "goproxy"         // llm-pi-ai.config.providers.<this>
	dshKeyEnv       = "GOPROXY_API_KEY" // the key's name in ~/.dsh/.env
	dshLLMEntry     = "llm-pi-ai"
	dshDefaultEntry = "agent-default-model"
	// dshMCPEntry is the web profile's MCP manager, the list dsh's MCP
	// settings edit; GoProxy's Remote PCs server is servers.<dshMCPServerID>.
	dshMCPEntry    = "mcp-manager"
	dshMCPServerID = "goproxy-pcs"
	dshMCPKeyEnv   = "GOPROXY_MCP_KEY"
	// dshPluginID is the insert row of GoProxy's quota plugin (dshplugin/).
	dshPluginID = "goproxy-dsh-quota"
	// dshCompactionEntry is the automatic-compaction plugin's row in dsh's base
	// profile (its id; the package name matches no row). GoProxy writes its
	// per-model earlier thresholds into modelPolicies. dshCompactionMark is the
	// comment that tells them from the owner's, which stay as they are.
	dshCompactionEntry = "compaction-basic"
	dshCompactionMark  = "# set by GoProxy"
)

// pluginRows returns the list entry's insert rows when it is an insert entry.
func pluginRows(e *yaml.Node) *yaml.Node {
	if e.Kind != yaml.MappingNode {
		return nil
	}
	rows := mapValue(e, "insert")
	if rows == nil || rows.Kind != yaml.SequenceNode {
		return nil
	}
	return rows
}

// dropPluginRow removes GoProxy's plugin row from the list (and an insert
// entry it leaves empty); it reports whether there was one.
func dropPluginRow(list *yaml.Node) bool {
	found := false
	kept := list.Content[:0]
	for _, e := range list.Content {
		if rows := pluginRows(e); rows != nil {
			others := rows.Content[:0]
			for _, r := range rows.Content {
				if r.Kind == yaml.MappingNode {
					if id := mapValue(r, "id"); id != nil && id.Value == dshPluginID {
						found = true
						continue
					}
				}
				others = append(others, r)
			}
			rows.Content = others
			if len(rows.Content) == 0 && len(e.Content) == 2 {
				continue // the insert entry held only GoProxy's row
			}
		}
		kept = append(kept, e)
	}
	list.Content = kept
	return found
}

// editDSHPlugin turns GoProxy's quota plugin on (index is the absolute path
// of its index.js on the PC) or, with index "", off. Other insert rows, the
// owner's plugins, stay.
func editDSHPlugin(src []byte, index string) (out []byte, changed bool, err error) {
	patch, err := parseDSHPatch(src)
	if err != nil {
		return nil, false, err
	}
	had := dropPluginRow(patch.list)
	if index == "" {
		if !had {
			return src, false, nil
		}
		out, err = patch.encode()
		return out, err == nil, err
	}
	str := func(s string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s} }
	row := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	setMapValue(row, "id", str(dshPluginID))
	setMapValue(row, "name", str(index))
	e := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	setMapValue(e, "insert", &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: []*yaml.Node{row}})
	patch.list.Content = append(patch.list.Content, e)
	out, err = patch.encode()
	return out, err == nil, err
}

// dshMCPServer is GoProxy's Remote PCs MCP server in dsh's MCP manager. The
// manager's entries are flat: every field is written. The key comes from
// ~/.dsh/.env through dsh's credential template.
type dshMCPServer struct {
	Transport         string            `yaml:"transport"`
	Command           string            `yaml:"command"`
	Args              []string          `yaml:"args"`
	Env               map[string]string `yaml:"env"`
	Cwd               string            `yaml:"cwd"`
	URL               string            `yaml:"url"`
	Headers           map[string]string `yaml:"headers"`
	Enabled           bool              `yaml:"enabled"`
	ToolCallTimeoutMs int               `yaml:"toolCallTimeoutMs"`
	StartupTimeoutMs  int               `yaml:"startupTimeoutMs"`
	ToolLoading       string            `yaml:"toolLoading"`
}

func newDSHMCPServer(url string) dshMCPServer {
	return dshMCPServer{
		Transport: "streamable-http", Args: []string{}, Env: map[string]string{}, URL: url,
		Headers:           map[string]string{"Authorization": "Bearer ${credential:" + dshMCPKeyEnv + "}"},
		Enabled:           true,
		ToolCallTimeoutMs: mcpExecTimeoutMS, StartupTimeoutMs: 30000, ToolLoading: "eager",
	}
}

// editDSHMCP sets GoProxy's MCP server in the home patch, or (srv nil) takes
// it out. changed is false when there was nothing to take out.
func editDSHMCP(src []byte, srv *dshMCPServer) (out []byte, changed bool, err error) {
	patch, err := parseDSHPatch(src)
	if err != nil {
		return nil, false, err
	}
	if srv == nil {
		e := lastEntry(patch.list, dshMCPEntry)
		if e == nil {
			return src, false, nil
		}
		cfg := mapValue(e, "config")
		servers := (*yaml.Node)(nil)
		if cfg != nil && cfg.Kind == yaml.MappingNode {
			servers = mapValue(cfg, "servers")
		}
		if servers == nil || servers.Kind != yaml.MappingNode || !deleteMapKey(servers, dshMCPServerID) {
			return src, false, nil
		}
		out, err = patch.encode()
		return out, err == nil, err
	}
	cfg, err := childMap(entry(patch.list, dshMCPEntry), "config", dshMCPEntry)
	if err != nil {
		return nil, false, err
	}
	servers, err := childMap(cfg, "servers", dshMCPEntry+".config")
	if err != nil {
		return nil, false, err
	}
	n, err := toNode(*srv)
	if err != nil {
		return nil, false, err
	}
	setMapValue(servers, dshMCPServerID, n)
	out, err = patch.encode()
	return out, err == nil, err
}

// dshProvider is GoProxy's provider route in the llm-pi-ai entry. Field order
// is the order written.
type dshProvider struct {
	DisplayName         string     `yaml:"displayName"`
	API                 string     `yaml:"api"`
	BaseURL             string     `yaml:"baseURL"`
	APIKeyEnv           string     `yaml:"apiKeyEnv"`
	Compat              *dshCompat `yaml:"compat,omitempty"`
	TimeoutMs           int        `yaml:"timeoutMs,omitempty"`
	StreamIdleTimeoutMs int        `yaml:"streamIdleTimeoutMs,omitempty"`
	Models              []dshModel `yaml:"models"`
}

// dshCompat are the wire switches dsh cannot detect for a private gateway.
type dshCompat struct {
	SupportsStore           *bool `yaml:"supportsStore,omitempty"`
	SupportsDeveloperRole   *bool `yaml:"supportsDeveloperRole,omitempty"`
	SupportsReasoningEffort *bool `yaml:"supportsReasoningEffort,omitempty"`
}

// dshModel is one model of GoProxy's route. maxTokens is the model's real
// output limit from GoProxy's model facts: dsh sends it with every request,
// and without it sends 128000 for every model (measured).
type dshModel struct {
	ID               string            `yaml:"id"`
	Name             string            `yaml:"name,omitempty"`
	ContextWindow    int               `yaml:"contextWindow,omitempty"`
	MaxTokens        int               `yaml:"maxTokens,omitempty"`
	Input            []string          `yaml:"input,omitempty"`
	ReasoningEfforts map[string]string `yaml:"reasoningEfforts,omitempty"`
}

// dshDefault is the default model fresh dsh agents start on.
type dshDefault struct {
	Model           string
	ReasoningEffort string // "" leaves it to dsh
}

var errDSHPatchShape = errors.New("~/.dsh/cordis.patch.yml is not a YAML list; fix or move it, then try again")

// dshPatch is a parsed home patch. keep is text kept in front of the
// written list: a file of comments only parses to nothing, and its comments
// would be lost otherwise.
type dshPatch struct {
	doc, list *yaml.Node
	keep      []byte
}

// parseDSHPatch returns the document and its top-level list. An empty file is
// an empty list. More than one YAML document is refused: writing the file back
// would keep only the first.
func parseDSHPatch(src []byte) (*dshPatch, error) {
	p := &dshPatch{doc: &yaml.Node{Kind: yaml.DocumentNode}}
	if len(bytes.TrimSpace(src)) > 0 {
		dec := yaml.NewDecoder(bytes.NewReader(src))
		if err := dec.Decode(p.doc); err != nil && !errors.Is(err, io.EOF) {
			return nil, errDSHPatchShape
		}
		var next yaml.Node
		if err := dec.Decode(&next); !errors.Is(err, io.EOF) {
			return nil, errors.New("~/.dsh/cordis.patch.yml holds more than one YAML document; GoProxy does not edit it")
		}
	}
	if p.doc.Kind != yaml.DocumentNode || len(p.doc.Content) == 0 {
		if len(bytes.TrimSpace(src)) > 0 {
			p.keep = append(append([]byte(nil), bytes.TrimRight(src, "\n")...), '\n')
		}
		p.doc = &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.SequenceNode, Tag: "!!seq"}}}
	}
	list := p.doc.Content[0]
	if list.Kind != yaml.SequenceNode {
		return nil, errDSHPatchShape
	}
	// "[]" parses as a flow list; written back in block style.
	list.Style = 0
	p.list = list
	return p, nil
}

// encode writes the patch back, after the kept comments.
func (p *dshPatch) encode() ([]byte, error) {
	out, err := encodePatch(p.doc)
	if err != nil {
		return nil, err
	}
	return append(append([]byte(nil), p.keep...), out...), nil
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
	patch, err := parseDSHPatch(src)
	if err != nil {
		return nil, err
	}
	list := patch.list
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
	return patch.encode()
}

// removeDSHPatch takes GoProxy's provider and compaction policies out of the
// home patch, and the default model's provider, model and reasoning level when they still point
// at GoProxy (an entry left empty goes). changed is false when there was
// nothing of GoProxy's; src is then returned unchanged.
func removeDSHPatch(src []byte) (out []byte, changed bool, err error) {
	patch, err := parseDSHPatch(src)
	if err != nil {
		return nil, false, err
	}
	list := patch.list
	if dropPluginRow(list) {
		changed = true
	}
	if dropDSHCompaction(list) {
		changed = true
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
		case dshMCPEntry:
			if srv := mapValue(cfg, "servers"); srv != nil && srv.Kind == yaml.MappingNode && deleteMapKey(srv, dshMCPServerID) {
				changed = true
			}
		case dshDefaultEntry:
			if v := mapValue(cfg, "provider"); v != nil && v.Value == dshProviderID {
				for _, k := range []string{"provider", "model", "reasoningEffort"} {
					deleteMapKey(cfg, k)
				}
				if len(cfg.Content) == 0 {
					e.Content = nil // emptied, dropped below
				}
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
	out, err = patch.encode()
	return out, err == nil, err
}

// dshCompactionPolicy is one provider/model override in the compaction
// plugin: compaction starts at thresholdRatio of the model's window and keeps
// the newest retainRatio of it as it is.
type dshCompactionPolicy struct {
	Provider       string  `yaml:"provider"`
	Model          string  `yaml:"model"`
	ThresholdRatio float64 `yaml:"thresholdRatio"`
	RetainRatio    float64 `yaml:"retainRatio"`
}

// dropDSHCompaction removes GoProxy's compaction policies from the list, and
// what they leave empty; it reports whether there were any.
func dropDSHCompaction(list *yaml.Node) bool {
	found := false
	entries := list.Content[:0]
	for _, e := range list.Content {
		if dropMarkedPolicies(e) {
			found = true
			if len(e.Content) == 2 {
				continue // only the id is left
			}
		}
		entries = append(entries, e)
	}
	list.Content = entries
	return found
}

// dropMarkedPolicies does the work of dropDSHCompaction for one list entry.
func dropMarkedPolicies(e *yaml.Node) bool {
	if e.Kind != yaml.MappingNode {
		return false
	}
	id, cfg := mapValue(e, "id"), mapValue(e, "config")
	if id == nil || id.Value != dshCompactionEntry || cfg == nil || cfg.Kind != yaml.MappingNode {
		return false
	}
	mp := mapValue(cfg, "modelPolicies")
	if mp == nil || mp.Kind != yaml.SequenceNode {
		return false
	}
	kept := make([]*yaml.Node, 0, len(mp.Content))
	for _, it := range mp.Content {
		if prov := mapValue(it, "provider"); prov == nil || prov.LineComment != dshCompactionMark {
			kept = append(kept, it)
		}
	}
	if len(kept) == len(mp.Content) {
		return false
	}
	mp.Content = kept
	if len(kept) == 0 {
		deleteMapKey(cfg, "modelPolicies")
	}
	if len(cfg.Content) == 0 {
		deleteMapKey(e, "config")
	}
	return true
}

// editDSHCompaction replaces GoProxy's per-model compaction policies in the
// home patch (none removes them). The owner's policies stay, and win: dsh
// refuses two policies for one model.
func editDSHCompaction(src []byte, policies []dshCompactionPolicy) ([]byte, error) {
	patch, err := parseDSHPatch(src)
	if err != nil {
		return nil, err
	}
	changed := dropDSHCompaction(patch.list)
	var mp *yaml.Node
	if e := lastEntry(patch.list, dshCompactionEntry); e != nil {
		if cfg := mapValue(e, "config"); cfg != nil {
			mp = mapValue(cfg, "modelPolicies")
		}
	}
	if mp != nil && mp.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("~/.dsh/cordis.patch.yml: %s.config.modelPolicies is not a list", dshCompactionEntry)
	}
	own := map[string]bool{}
	if mp != nil {
		for _, it := range mp.Content {
			prov, model := mapValue(it, "provider"), mapValue(it, "model")
			if prov != nil && model != nil && prov.Value == dshProviderID {
				own[model.Value] = true
			}
		}
	}
	var add []*yaml.Node
	for _, p := range policies {
		if own[p.Model] {
			continue
		}
		n, err := toNode(p)
		if err != nil {
			return nil, err
		}
		mapValue(n, "provider").LineComment = dshCompactionMark
		add = append(add, n)
	}
	if len(add) == 0 && !changed {
		return src, nil
	}
	if len(add) > 0 {
		cfg, err := childMap(entry(patch.list, dshCompactionEntry), "config", dshCompactionEntry)
		if err != nil {
			return nil, err
		}
		if mp == nil {
			mp = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
			setMapValue(cfg, "modelPolicies", mp)
		}
		mp.Style = 0 // "[]" is a flow list
		mp.Content = append(mp.Content, add...)
	}
	return patch.encode()
}
