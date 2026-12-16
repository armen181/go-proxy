package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/goproxy/goproxy-core/internal/config"
)

// The discovery documents let a coding agent set itself up against this proxy
// with no human help. They are public (no key), so they hold nothing private:
// no account, PC or user names, no LAN address list, no key or key path.
//
//	GET /skills, /skills.json          index of the skills (JSON)
//	GET /skill.md                      the main skill (markdown)
//	GET /llms.txt                      llmstxt.org index
//	GET /.well-known/skills/index.json skill discovery index
//	GET /.well-known/skills/<name>/SKILL.md
//
// Every document is built per request from live state: the base URL (the
// public URL the owner set, else the host the caller used), the auth rule that
// really applies, the providers with enabled accounts, and the current model
// list. See skills_doc.go for the text.

// skillBaseFallbackHost is used when the request's Host header is not a valid
// host[:port] and no public URL is set.
const skillBaseFallbackHost = "127.0.0.1"

// skillModelLimit is how many models a document lists. The rest are in
// GET /v1/models.
const skillModelLimit = 8

// skillDefaultModel is listed first when the catalog has it.
const skillDefaultModel = "deepseek-v4.1-flash"

// hostPortRe matches a DNS name, IPv4 or a bracketed IPv6 literal, with an
// optional port. Anything else is ignored.
var hostPortRe = regexp.MustCompile(`^(\[[0-9A-Fa-f:.]{2,45}\]|[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*)(?::([0-9]{1,5}))?$`)

// validHostPort reports whether h is a plain host[:port] that is safe to put
// into a document.
func validHostPort(h string) bool {
	if len(h) > 255 {
		return false
	}
	m := hostPortRe.FindStringSubmatch(h)
	if m == nil {
		return false
	}
	if m[2] != "" {
		if p, err := strconv.Atoi(m[2]); err != nil || p < 1 || p > 65535 {
			return false
		}
	}
	return true
}

// proxyPort is the configured proxy listener port.
func (s *Server) proxyPort() int {
	port := config.DefaultProxyPort
	if snap := s.liveCfg(); snap != nil && snap.Settings.ProxyPort > 0 {
		port = snap.Settings.ProxyPort
	}
	return port
}

// publicURLSetting is settings.opencode.publicURL without a trailing slash, or
// "" when it is not set.
func (s *Server) publicURLSetting() string {
	if snap := s.liveCfg(); snap != nil {
		return snap.Settings.Opencode.Resolved().PublicURL
	}
	return ""
}

// skillBase is the origin every document uses: the public URL when the owner
// set one, else the host the caller used (when it is a valid host[:port]),
// else the loopback address of the proxy.
func (s *Server) skillBase(r *http.Request) string {
	if pu := s.publicURLSetting(); pu != "" {
		return pu
	}
	if r != nil {
		if h := strings.TrimSpace(r.Host); validHostPort(h) {
			return "http://" + h
		}
	}
	return fmt.Sprintf("http://%s:%d", skillBaseFallbackHost, s.proxyPort())
}

// lanEnabled reports whether the proxy listener accepts non-loopback
// connections.
func (s *Server) lanEnabled() bool {
	return !isLoopbackListen(s.opts.ProxyBind)
}

// mcpOn reports whether the MCP server (Remote PCs) is switched on.
func (s *Server) mcpOn() bool {
	return s.opts.MCPEnabled != nil && s.opts.MCPEnabled()
}

// skillFacts is everything the documents say about this instance.
type skillFacts struct {
	Base          string
	AuthNeeded    bool
	ProviderID    string
	WorkspaceName string
	SignIn        string
	Providers     []skillProvider
	// Models are the listed models (default first, at most skillModelLimit).
	Models []skillModel
	// ModelTotal is the size of the whole merged list.
	ModelTotal int
	MCP        bool
}

// skillProvider is one of the three providers and whether it has an enabled
// account on this instance.
type skillProvider struct {
	Kind    config.ProviderKind
	Title   string
	Enabled bool
	// Pinned is the base URL that serves only this provider.
	Pinned string
}

// skillModel is one listed model with the facts a client needs.
type skillModel struct {
	ID      string
	Context int
	Efforts []string
}

// skillFactsFor gathers the live facts for a document served at base.
func (s *Server) skillFactsFor(r *http.Request, base string) skillFacts {
	f := skillFacts{
		Base:       base,
		AuthNeeded: s.authRequired(),
		ProviderID: "goproxy",
		MCP:        s.mcpOn(),
	}
	if snap := s.liveCfg(); snap != nil {
		oc := snap.Settings.Opencode.Resolved()
		f.ProviderID = oc.ProviderID
		f.WorkspaceName = oc.WorkspaceName
	}
	f.SignIn = "opencode auth login opencode --method device --answer server=" + base + "/console"

	enabled := map[config.ProviderKind]bool{}
	if s.opts.Accounts != nil {
		for _, a := range s.opts.Accounts.List() {
			if !a.Enabled {
				continue
			}
			k := a.Provider
			if k == "" {
				k = config.ProviderOpenCode
			}
			enabled[k] = true
		}
	}
	for _, k := range []config.ProviderKind{config.ProviderOpenCode, config.ProviderCommandCode, config.ProviderOpenDesign} {
		f.Providers = append(f.Providers, skillProvider{
			Kind:    k,
			Title:   providerTitles[k],
			Enabled: enabled[k],
			Pinned:  base + providerPathPrefix(k) + "/v1",
		})
	}
	f.Models, f.ModelTotal = s.skillModelList(r, f.Providers)
	return f
}

// skillModelList is what opencode is offered: each model once, under the id
// that GoProxy routes. Models that only providers without an enabled account
// serve are left out. The default model comes first; the returned total is the
// size of the whole list.
func (s *Server) skillModelList(r *http.Request, providers []skillProvider) ([]skillModel, int) {
	enabled := map[string]bool{}
	for _, p := range providers {
		enabled[p.Title] = p.Enabled
	}
	var out []skillModel
	for _, m := range s.OpencodeModels(r.Context()) {
		if !slices.ContainsFunc(m.Providers, func(title string) bool { return enabled[title] }) {
			continue
		}
		sm := skillModel{ID: m.ID, Context: m.Context, Efforts: m.Efforts}
		if m.ID == skillDefaultModel {
			out = slices.Insert(out, 0, sm)
		} else {
			out = append(out, sm)
		}
	}
	total := len(out)
	return out[:min(total, skillModelLimit)], total
}

// skillDoc is one published skill: its directory name, description and body.
type skillDoc struct {
	Name        string
	Description string
	Body        string
}

// skillDocs returns the skills this instance serves. The remote PC skill is
// listed only while the MCP server is on.
func (s *Server) skillDocs(r *http.Request) []skillDoc {
	base := s.skillBase(r)
	f := s.skillFactsFor(r, base)
	docs := []skillDoc{{Name: skillNameMain, Description: skillDescMain, Body: renderSkillMain(f)}}
	if f.MCP {
		docs = append(docs, skillDoc{Name: skillNameRemotePCs, Description: skillDescRemotePCs, Body: renderSkillRemotePCs(f)})
	}
	return docs
}

// findSkill returns the skill with the given name, if this instance serves it.
func (s *Server) findSkill(r *http.Request, name string) (skillDoc, bool) {
	for _, d := range s.skillDocs(r) {
		if d.Name == name {
			return d, true
		}
	}
	return skillDoc{}, false
}

// allowGetHead answers 405 for methods other than GET and HEAD.
func allowGetHead(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	return false
}

// writeSkillText writes a markdown document. A browser (Accept contains
// text/html) gets text/plain so the page shows instead of downloading.
func writeSkillText(w http.ResponseWriter, r *http.Request, body string) {
	ct := "text/markdown; charset=utf-8"
	if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html") {
		ct = "text/plain; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = fmt.Fprint(w, body)
}

// handleSkillsIndex implements GET /skills (and /skills.json): the
// machine-readable directory of skills served by this proxy.
func (s *Server) handleSkillsIndex(w http.ResponseWriter, r *http.Request) {
	if !allowGetHead(w, r) {
		return
	}
	base := s.skillBase(r)
	type entry struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		URL         string `json:"url"`
		ContentType string `json:"contentType"`
	}
	var list []entry
	for _, d := range s.skillDocs(r) {
		u := base + "/skill.md"
		if d.Name != skillNameMain {
			u = base + skillPath(d.Name)
		}
		list = append(list, entry{Name: d.Name, Description: d.Description, URL: u, ContentType: "text/markdown"})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"skills":  list,
		"llmsTxt": base + "/llms.txt",
		"addresses": map[string]any{
			"requestedVia": base,
			"local":        fmt.Sprintf("http://127.0.0.1:%d", s.proxyPort()),
			"lanEnabled":   s.lanEnabled(),
		},
	})
}

// handleWellKnownIndex implements GET /.well-known/skills/index.json.
func (s *Server) handleWellKnownIndex(w http.ResponseWriter, r *http.Request) {
	if !allowGetHead(w, r) {
		return
	}
	type entry struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Files       []string `json:"files"`
	}
	list := []entry{}
	for _, d := range s.skillDocs(r) {
		list = append(list, entry{Name: d.Name, Description: d.Description, Files: []string{"SKILL.md"}})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	_ = json.NewEncoder(w).Encode(map[string]any{"skills": list})
}

// handleWellKnownSkill implements GET /.well-known/skills/<name>/SKILL.md.
func (s *Server) handleWellKnownSkill(w http.ResponseWriter, r *http.Request) {
	if !allowGetHead(w, r) {
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/.well-known/skills/")
	name, file, found := strings.Cut(rest, "/")
	if !ok || !found || file != "SKILL.md" {
		http.NotFound(w, r)
		return
	}
	d, ok := s.findSkill(r, name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	writeSkillText(w, r, skillFrontmatter(d)+d.Body)
}

// handleLLMsTxt implements GET /llms.txt (llmstxt.org format).
func (s *Server) handleLLMsTxt(w http.ResponseWriter, r *http.Request) {
	if !allowGetHead(w, r) {
		return
	}
	base := s.skillBase(r)
	var b strings.Builder
	b.WriteString("# GoProxy\n\n")
	b.WriteString("> GoProxy is a local proxy in front of OpenCode Go, Command Code and Open-Design. ")
	b.WriteString("It picks an account, moves to another one when a quota runs out, and speaks ")
	b.WriteString("the OpenAI and Anthropic APIs.\n\n")
	b.WriteString("## Skills\n\n")
	b.WriteString("- [GoProxy skill](" + base + "/skill.md): set up a coding agent and read errors\n")
	b.WriteString("- [Skill index](" + base + "/skills): all skills of this instance (JSON)\n")
	b.WriteString("- [Well-known index](" + base + "/.well-known/skills/index.json): skill discovery\n")
	if s.mcpOn() {
		b.WriteString("- [Remote PCs skill](" + base + skillPath(skillNameRemotePCs) + "): run commands on Remote PCs through MCP\n")
	}
	b.WriteString("\n## Models\n\n")
	b.WriteString("- [Model list](" + base + "/v1/models): live merged catalog with the exact ids\n")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = fmt.Fprint(w, b.String())
}

// handleSkillMD implements GET /skill.md: the main skill document.
func (s *Server) handleSkillMD(w http.ResponseWriter, r *http.Request) {
	if !allowGetHead(w, r) {
		return
	}
	d, _ := s.findSkill(r, skillNameMain)
	writeSkillText(w, r, skillFrontmatter(d)+d.Body)
}

// skillPath is the well-known path of a skill's SKILL.md.
func skillPath(name string) string {
	return "/.well-known/skills/" + name + "/SKILL.md"
}

// quoteYAML returns s as a YAML double-quoted scalar. The description is
// always quoted so no character in it can break the frontmatter.
func quoteYAML(s string) string {
	return strconv.Quote(s)
}

// skillFrontmatter renders the YAML frontmatter block of a skill.
func skillFrontmatter(d skillDoc) string {
	return "---\nname: " + d.Name + "\ndescription: " + quoteYAML(d.Description) + "\n---\n\n"
}
