package proxy

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
)

// The skills API lets a coding agent understand this proxy and configure
// itself with no human instructions:
//
//	GET /skills       → machine-readable index (name, description, doc URL)
//	GET /skill.md     → the full Agent Skill document (markdown)
//	GET /llms.txt     → llms.txt pointer file to the skill document
//
// The documents are generated per request: the primary base URL is the address
// the caller actually used (so a client on the local network gets LAN-correct
// configuration), and every local/LAN address of this machine is listed so the
// agent can pick the right one.

// skillEntry is one agent skill as listed by /skills.
type skillEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	URL         string `json:"url"`
	ContentType string `json:"contentType"`
}

// proxyPort is the configured proxy listener port.
func (s *Server) proxyPort() int {
	port := 4880
	if s.opts.Live != nil {
		if p := s.opts.Live().Settings.ProxyPort; p > 0 {
			port = p
		}
	}
	return port
}

// publicBaseURL is the loopback address of the proxy listener.
func (s *Server) publicBaseURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d", s.proxyPort())
}

// adminBaseURL is the local management endpoint (bearer token required).
func (s *Server) adminBaseURL() string {
	port := 4881
	if s.opts.Live != nil {
		if p := s.opts.Live().Settings.AdminPort; p > 0 {
			port = p
		}
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

// requestBase is the address THIS request arrived on, so documents fetched
// over the local network advertise the LAN address instead of loopback.
func (s *Server) requestBase(r *http.Request) string {
	if r != nil {
		if host := strings.TrimSpace(r.Host); host != "" {
			return "http://" + host
		}
	}
	return s.publicBaseURL()
}

// virtualIfacePrefixes are interface-name prefixes for virtual links (docker
// bridges, VPN veths, tunnels) that are NOT reachable from other machines on
// the LAN and must not be advertised as configuration addresses.
var virtualIfacePrefixes = []string{
	"veth", "docker", "br-", "virbr", "vmnet", "tailscale", "zt", "tun", "tap", "wg", "dummy",
}

func isVirtualIface(name string) bool {
	for _, p := range virtualIfacePrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// lanIPv4s lists the machine's non-loopback, non-link-local IPv4 addresses on
// physical LAN interfaces (virtual links filtered out).
func lanIPv4s() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || isVirtualIface(iface.Name) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			ip4 := ip.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
				continue
			}
			out = append(out, ip4.String())
		}
	}
	sort.Strings(out)
	return out
}

// lanBindEnabled reports whether the proxy listener accepts LAN connections.
func (s *Server) lanBindEnabled() bool {
	if s.opts.Live == nil {
		return false
	}
	bind := strings.TrimSpace(s.opts.Live().Settings.ProxyBind)
	switch bind {
	case "", "127.0.0.1", "::1", "localhost":
		return false
	default:
		return true
	}
}

// addressInfo is the machine-readable address block shared by the index.
func (s *Server) addressInfo(r *http.Request) map[string]any {
	port := s.proxyPort()
	lan := make([]string, 0, 4)
	for _, ip := range lanIPv4s() {
		lan = append(lan, fmt.Sprintf("http://%s:%d", ip, port))
	}
	return map[string]any{
		"requestedVia": s.requestBase(r),
		"local":        fmt.Sprintf("http://127.0.0.1:%d", port),
		"lan":          lan,
		"lanEnabled":   s.lanBindEnabled(),
	}
}

func (s *Server) proxyTokenSet() bool {
	return s.opts.Live != nil && s.opts.Live().Settings.ProxyToken != ""
}

// exampleModelIDs returns a few concrete model ids to show in the document:
// Command Code scoped ids from the in-memory catalog plus a couple of OpenCode
// ids from the default price table. The live list is always GET /v1/models.
func (s *Server) exampleModelIDs() (cc, oc []string) {
	if s.opts.Command != nil {
		for _, e := range s.opts.Command.CommandCatalog() {
			cc = append(cc, "commandcode/"+e.Slug)
			if len(cc) == 3 {
				break
			}
		}
	}
	for _, id := range []string{"kimi-k2.7-code", "deepseek-v4-flash", "glm-5.3"} {
		oc = append(oc, "opencode-go/"+id)
	}
	return cc, oc
}

// handleSkillsIndex implements GET /skills (and /skills.json): the
// machine-readable directory of skills served by this proxy.
func (s *Server) handleSkillsIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	base := s.requestBase(r)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"skills": []skillEntry{{
			Name: "goproxy",
			Description: "Understand GoProxy (local dual-provider LLM proxy: OpenCode Go + Command Code) " +
				"and configure any coding agent against it: base URL, auth, model ids, discovery via " +
				"GET /v1/models, endpoint map, and retry semantics.",
			URL:         base + "/skill.md",
			ContentType: "text/markdown",
		}},
		"llmsTxt":   base + "/llms.txt",
		"addresses": s.addressInfo(r),
	})
}

// handleLLMsTxt implements GET /llms.txt (llmstxt.org convention).
func (s *Server) handleLLMsTxt(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	base := s.requestBase(r)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, "# GoProxy\n\n"+
		"> Local dual-provider LLM proxy (OpenCode Go + Command Code) exposing an OpenAI/Anthropic-compatible API on %s.\n\n"+
		"## Docs\n\n"+
		"- [Agent skill](%s/skill.md): how to configure a coding agent against this proxy\n"+
		"- [Model catalog](%s/v1/models): live merged model list with the exact routable ids\n",
		base, base, base)
}

// handleSkillMD implements GET /skill.md: a complete Agent Skill document
// generated from live settings and the caller's address.
func (s *Server) handleSkillMD(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = fmt.Fprint(w, s.skillMarkdown(r))
}

// skillMarkdown builds the Agent Skill document.
func (s *Server) skillMarkdown(r *http.Request) string {
	base := s.requestBase(r)
	v1 := base + "/v1"
	admin := s.adminBaseURL()
	auth := "Authorization: Bearer <any value>  (no proxy token is set)"
	if s.proxyTokenSet() {
		auth = "Authorization: Bearer <your proxy token>  (set in GoProxy settings)"
	}
	ccIDs, ocIDs := s.exampleModelIDs()

	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("name: goproxy\n")
	b.WriteString("description: Configure a coding agent against GoProxy, a local dual-provider LLM proxy " +
		"(OpenCode Go + Command Code) exposing OpenAI Chat Completions, OpenAI Responses and Anthropic " +
		"Messages endpoints. Use when an agent must call a model through this proxy.\n")
	b.WriteString("---\n\n")

	b.WriteString("# GoProxy\n\n")
	b.WriteString("GoProxy is a local, single-user proxy that fronts two subscription providers behind one API:\n\n")
	b.WriteString("- **OpenCode Go** (`opencode.ai/zen/go`) — OpenAI, Responses and Anthropic Messages paths.\n")
	b.WriteString("- **Command Code** (`api.commandcode.ai`, GOAT plan) — reached through its native gateway.\n\n")
	b.WriteString("Account rotation is automatic; a request is served by whichever account is healthy.\n\n")

	b.WriteString("## Server addresses\n\n")
	b.WriteString("This document was requested via `" + base + "` — use that address from this network.\n\n")
	b.WriteString("| Reachable as | Base URL |\n|---|---|\n")
	b.WriteString("| Same machine (loopback) | `" + fmt.Sprintf("http://127.0.0.1:%d", s.proxyPort()) + "/v1` |\n")
	lan := lanIPv4s()
	for _, ip := range lan {
		b.WriteString("| Local network | `http://" + ip + ":" + fmt.Sprintf("%d", s.proxyPort()) + "/v1` |\n")
	}
	if len(lan) == 0 {
		b.WriteString("| Local network | _no LAN address detected_ |\n")
	}
	b.WriteString("\n")
	if s.lanBindEnabled() {
		b.WriteString("LAN access is **enabled** (the proxy binds `" + strings.TrimSpace(s.opts.Live().Settings.ProxyBind) + "`).\n\n")
	} else {
		b.WriteString("LAN access is currently **disabled** — the proxy binds loopback only. To allow other\n")
		b.WriteString("machines, set the bind address to `0.0.0.0` in GoProxy → Settings → proxyBind.\n\n")
	}

	b.WriteString("## Provider base URLs\n\n")
	b.WriteString("Configure one base URL per provider; each is pinned to that provider (the model list uses bare ids):\n\n")
	b.WriteString("| Provider | Base URL (opencode `baseURL`) | Model list |\n|---|---|---|\n")
	b.WriteString("| OpenCode Go | `" + base + "/opencode-go/v1` | `" + base + "/opencode-go/v1/models` |\n")
	b.WriteString("| Command Code | `" + base + "/commandcode/v1` | `" + base + "/commandcode/v1/models` |\n")
	b.WriteString("| Merged (both) | `" + v1 + "` | `" + v1 + "/models` (scoped ids) |\n\n")
	b.WriteString("A provider base URL pins routing even for a bare model id; the merged surface routes by\n")
	b.WriteString("`commandcode/<slug>` / `opencode-go/<id>` or by the configured policy.\n\n")

	b.WriteString("## Step 1 — discover models\n\n")
	b.WriteString("```\nGET " + base + "/opencode-go/v1/models     (OpenCode only)\nGET " + base + "/commandcode/v1/models     (Command Code only)\nGET " + v1 + "/models                    (merged; scoped ids)\n```\n\n")
	b.WriteString("Each entry carries configuration facts so you can pick without guessing: `context_length`\n")
	b.WriteString("(input context in tokens), `max_output_tokens` where the provider declares one, `vision`\n")
	b.WriteString("when image input is accepted, and `pricing` on Command Code rows. Use the exact `id` values\n")
	b.WriteString("from the list you fetch. Do not guess ids.\n\n")

	b.WriteString("## Step 2 — configure the client\n\n")
	b.WriteString("- **Base URL:** `" + v1 + "`\n")
	b.WriteString("- **Auth:** `" + auth + "`\n\n")

	b.WriteString("### opencode\n\n")
	b.WriteString("```json\n{\n  \"provider\": {\n    \"opencode-go\": {\n      \"options\": { \"baseURL\": \"" + base + "/opencode-go/v1\" }\n    },\n    \"commandcode\": {\n      \"options\": { \"baseURL\": \"" + base + "/commandcode/v1\" }\n    }\n  }\n}\n```\n\n")
	b.WriteString("Select a model by its scoped id, e.g. `opencode-go/kimi-k2.7-code` or `commandcode/deepseek/deepseek-v4-flash`.\n\n")

	b.WriteString("### Any OpenAI-compatible client\n\n")
	keyHint := "<any value>"
	if s.proxyTokenSet() {
		keyHint = "<your proxy token>"
	}
	b.WriteString("```\nOPENAI_BASE_URL=" + v1 + "\nOPENAI_API_KEY=" + keyHint + "\n```\n\n")

	b.WriteString("### Verify with curl\n\n")
	b.WriteString("```bash\ncurl " + v1 + "/chat/completions \\\n")
	b.WriteString("  -H \"Content-Type: application/json\" \\\n")
	b.WriteString("  -H \"Authorization: Bearer $GOPROXY_TOKEN\" \\\n")
	example := "opencode-go/kimi-k2.7-code"
	if len(ccIDs) > 0 {
		example = ccIDs[0]
	}
	b.WriteString("  -d '{\"model\":\"" + example + "\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}'\n```\n\n")

	b.WriteString("## Model id rules\n\n")
	b.WriteString("| Form | Routes to |\n|---|---|\n")
	b.WriteString("| `opencode-go/<id>` | OpenCode Go (pinned) |\n")
	b.WriteString("| `commandcode/<slug>` | Command Code (pinned) |\n")
	b.WriteString("| bare `<id>` | the routing policy / account order |\n\n")
	if len(ocIDs) > 0 {
		b.WriteString("OpenCode examples: " + strings.Join(ocIDs, ", ") + "\n\n")
	}
	if len(ccIDs) > 0 {
		b.WriteString("Command Code examples: " + strings.Join(ccIDs, ", ") + "\n\n")
	}

	b.WriteString("## Endpoints\n\n")
	b.WriteString("| Method & path | Purpose |\n|---|---|\n")
	b.WriteString("| `POST " + v1 + "/chat/completions` | OpenAI Chat Completions |\n")
	b.WriteString("| `POST " + v1 + "/responses` | OpenAI Responses (Codex-style) |\n")
	b.WriteString("| `POST " + v1 + "/messages` | Anthropic Messages |\n")
	b.WriteString("| `GET " + v1 + "/models` | merged model catalog |\n")
	b.WriteString("| `* " + base + "/opencode-go/v1/*` | same endpoints, pinned to OpenCode Go |\n")
	b.WriteString("| `* " + base + "/commandcode/v1/*` | same endpoints, pinned to Command Code |\n")
	b.WriteString("| `GET " + base + "/healthz` | liveness |\n")
	b.WriteString("| `GET " + base + "/skills`, `/skill.md`, `/llms.txt` | this documentation |\n\n")

	b.WriteString("## Error semantics\n\n")
	b.WriteString("- **429** — every account is rate-limited. Honor `Retry-After` (seconds) before retrying.\n")
	b.WriteString("- **400 `context_length_exceeded`** — the history exceeds the model window; start a new\n")
	b.WriteString("  session or compact the conversation. The message includes the estimated size.\n")
	b.WriteString("- **401** — a proxy token is configured and the request's bearer does not match it.\n")
	b.WriteString("- **502** — the upstream account failed in a way no other account could cover.\n\n")

	b.WriteString("## Optional: inspect proxy state\n\n")
	b.WriteString("The management API on `" + admin + "` serves richer state (accounts, quotas, catalogs).\n")
	b.WriteString("It requires the admin bearer token from `~/.config/goproxy/admin-token`:\n\n")
	b.WriteString("```bash\ncurl -H \"Authorization: Bearer $(cat ~/.config/goproxy/admin-token)\" " + admin + "/api/state\n```\n")

	return b.String()
}
