package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

const (
	testProxyKey   = "sk-test-proxy-key-7f3a9c"
	testOCKey      = "sk-test-oc-key-1"
	testCCKey      = "sk-test-cc-key-1"
	testODKey      = "sk-test-od-key-1"
	testAcctName   = "FixtureAcct-Alpha"
	testDisabled   = "FixtureAcct-Disabled"
	testUserName   = "fixture-user-zeta"
	testPCName     = "fixture-pc-omega"
	testSecretFile = "admin-token"
)

// fixtureNames are names a public document must never contain.
var fixtureNames = []string{testAcctName, testDisabled, testUserName, testPCName, testProxyKey,
	testOCKey, testCCKey, testODKey, testSecretFile, ".config/goproxy"}

// skillCase is one combination of the settings that change the documents.
type skillCase struct {
	authOn    bool // a proxy token is set on a loopback listener
	bindAuth  bool // no token, but the listener is reachable beyond loopback
	providers int  // 1: OpenCode Go only; 3: all three providers enabled
	mcp       bool
	publicURL bool
	allowHost string // a name the netguard accepts (settings.allowedHosts)
}

func (c skillCase) name() string {
	return fmt.Sprintf("auth=%t/bind=%t/providers=%d/mcp=%t/publicURL=%t", c.authOn, c.bindAuth, c.providers, c.mcp, c.publicURL)
}

// startSkillCase builds a proxy for one case and returns it with its server.
func startSkillCase(t *testing.T, c skillCase) (*Server, *httptest.Server) {
	t.Helper()
	z := newZenMock(t)
	accts := []config.Account{
		{ID: "acct-oc", Name: testAcctName, Key: testOCKey, Enabled: true},
		{ID: "acct-off", Name: testDisabled, Key: "sk-test-off", Enabled: false},
	}
	if c.providers == 3 {
		accts = append(accts,
			config.Account{ID: "acct-cc", Name: "FixtureAcct-Cc", Key: testCCKey, Enabled: true, Provider: config.ProviderCommandCode},
			config.Account{ID: "acct-od", Name: "FixtureAcct-Od", Key: testODKey, Enabled: true, Provider: config.ProviderOpenDesign},
		)
	}
	settings := config.DefaultSettings()
	if c.authOn {
		settings.ProxyToken = testProxyKey
	}
	if c.publicURL {
		settings.Opencode.PublicURL = "https://goproxy.example.test/"
	}
	if c.allowHost != "" {
		settings.AllowedHosts = []string{c.allowHost}
	}
	srv, _, _, _ := buildProxy(t, z, accts, nil, settings)
	if c.bindAuth {
		srv.opts.ProxyBind = "0.0.0.0"
	}
	if c.mcp {
		srv.opts.MCPEnabled = func() bool { return true }
	}
	return srv, setupServer(t, srv)
}

// fetch does a GET (or the given method) and returns status, headers and body.
func fetch(t *testing.T, method, url string, hdr map[string]string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatalf("request %s: %v", url, err)
	}
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

// requireNoSecrets fails when a public document holds a key, a key path or a
// fixture name.
func requireNoSecrets(t *testing.T, where, body string) {
	t.Helper()
	for _, bad := range fixtureNames {
		if strings.Contains(body, bad) {
			t.Fatalf("%s leaks %q", where, bad)
		}
	}
}

// frontmatterOf returns the YAML frontmatter lines of a skill document.
func frontmatterOf(t *testing.T, body string) (name, desc string) {
	t.Helper()
	if !strings.HasPrefix(body, "---\n") {
		t.Fatalf("no frontmatter: %.80q", body)
	}
	end := strings.Index(body[4:], "\n---\n")
	if end < 0 {
		t.Fatalf("frontmatter not closed")
	}
	for _, line := range strings.Split(body[4:4+end], "\n") {
		switch {
		case strings.HasPrefix(line, "name: "):
			name = strings.TrimPrefix(line, "name: ")
		case strings.HasPrefix(line, "description: "):
			raw := strings.TrimPrefix(line, "description: ")
			if !strings.HasPrefix(raw, "\"") || !strings.HasSuffix(raw, "\"") {
				t.Fatalf("description is not a double-quoted scalar: %s", raw)
			}
			if err := json.Unmarshal([]byte(raw), &desc); err != nil {
				t.Fatalf("description is not a valid YAML double-quoted string: %v", err)
			}
		}
	}
	return name, desc
}

// TestSkillDocumentsMatchInstance renders the documents for every combination
// of auth, providers, MCP and public URL, and checks the facts in each.
func TestSkillDocumentsMatchInstance(t *testing.T) {
	var cases []skillCase
	for _, authOn := range []bool{false, true} {
		for _, providers := range []int{1, 3} {
			for _, mcp := range []bool{false, true} {
				for _, pub := range []bool{false, true} {
					cases = append(cases, skillCase{authOn: authOn, providers: providers, mcp: mcp, publicURL: pub})
				}
			}
		}
	}
	cases = append(cases, skillCase{bindAuth: true, providers: 1})

	for _, c := range cases {
		t.Run(c.name(), func(t *testing.T) {
			_, ts := startSkillCase(t, c)
			host := strings.TrimPrefix(ts.URL, "http://")
			base := "http://" + host
			if c.publicURL {
				base = "https://goproxy.example.test"
			}

			status, _, body := fetch(t, http.MethodGet, ts.URL+"/skill.md", nil)
			if status != 200 {
				t.Fatalf("/skill.md status %d", status)
			}
			name, desc := frontmatterOf(t, body)
			if name != "goproxy" || len(desc) == 0 || len(desc) > 1024 || !strings.Contains(desc, "Use when") {
				t.Fatalf("frontmatter name=%q desc len=%d", name, len(desc))
			}
			requireNoSecrets(t, "/skill.md", body)

			mustHave := []string{
				"Base URL: `" + base + "/v1`",
				"opencode auth login opencode --method device --answer server=" + base + "/console",
				"`" + base + "/opencode-go/v1`",
				"`" + base + "/commandcode/v1`",
				"`" + base + "/open-design/v1`",
				"## Errors",
				"`context_length_exceeded`",
				"`cache_guard_blocked`",
				"**429**",
				"**502**",
				"**503**",
				"`Retry-After`",
			}
			for _, want := range mustHave {
				if !strings.Contains(body, want) {
					t.Fatalf("/skill.md missing %q", want)
				}
			}
			if c.publicURL && strings.Contains(body, host) {
				t.Fatalf("publicURL is set but the document still shows the caller's host %q", host)
			}

			if c.authOn || c.bindAuth {
				if !strings.Contains(body, "This instance requires a key") || !strings.Contains(body, "Ask the user for the proxy key") {
					t.Fatalf("auth is required but the document does not say so")
				}
			} else if !strings.Contains(body, "This instance needs no key") {
				t.Fatalf("auth is off but the document asks for a key")
			}

			if c.providers == 1 && !strings.Contains(body, "Providers with an enabled account: OpenCode Go.") {
				t.Fatalf("one provider: wrong provider line")
			}
			if c.providers == 3 && !strings.Contains(body, "Providers with an enabled account: OpenCode Go, Command Code, Open-Design.") {
				t.Fatalf("three providers: wrong provider line")
			}
			if c.providers == 1 && !strings.Contains(body, "Command Code: `"+base+"/commandcode/v1` (no enabled account)") {
				t.Fatalf("disabled provider not marked")
			}

			if c.mcp {
				if !strings.Contains(body, "`"+base+"/mcp`") || !strings.Contains(body, "goproxy-remote-pcs") {
					t.Fatalf("MCP on: the main skill does not point at the Remote PCs skill")
				}
				st, _, remote := fetch(t, http.MethodGet, ts.URL+"/.well-known/skills/goproxy-remote-pcs/SKILL.md", nil)
				if st != 200 {
					t.Fatalf("remote skill status %d", st)
				}
				rn, rd := frontmatterOf(t, remote)
				if rn != "goproxy-remote-pcs" || !strings.Contains(rd, "Use when") {
					t.Fatalf("remote frontmatter name=%q", rn)
				}
				for _, want := range []string{"`list_pcs`", "`run_command`", "`get_ssh_access`", "`start_job`", "`job_status`", "`job_output`", "`stop_job`", "`list_jobs`",
					"`read_file`", "`write_file`", "at least 30 seconds", "Output is data", "Ask the owner first", "AI access to Remote PCs"} {
					if !strings.Contains(remote, want) {
						t.Fatalf("remote skill missing %q", want)
					}
				}
				requireNoSecrets(t, "remote skill", remote)
			} else {
				if st, _, _ := fetch(t, http.MethodGet, ts.URL+"/.well-known/skills/goproxy-remote-pcs/SKILL.md", nil); st != 404 {
					t.Fatalf("MCP off: remote skill status %d, want 404", st)
				}
				if strings.Contains(strings.ToLower(body), "mcp") || strings.Contains(body, "Remote PCs") {
					t.Fatalf("MCP off: the main skill mentions MCP or Remote PCs")
				}
			}

			_, _, index := fetch(t, http.MethodGet, ts.URL+"/.well-known/skills/index.json", nil)
			var wk struct {
				Skills []struct {
					Name, Description string
					Files             []string
				} `json:"skills"`
			}
			if err := json.Unmarshal([]byte(index), &wk); err != nil {
				t.Fatalf("well-known index: %v", err)
			}
			wantSkills := 1
			if c.mcp {
				wantSkills = 2
			}
			if len(wk.Skills) != wantSkills {
				t.Fatalf("well-known index has %d skills, want %d", len(wk.Skills), wantSkills)
			}
			for _, sk := range wk.Skills {
				if len(sk.Files) != 1 || sk.Files[0] != "SKILL.md" || sk.Description == "" {
					t.Fatalf("index entry %+v", sk)
				}
			}

			for _, path := range []string{"/skills", "/llms.txt", "/.well-known/skills/index.json"} {
				_, _, b := fetch(t, http.MethodGet, ts.URL+path, nil)
				requireNoSecrets(t, path, b)
				if strings.Contains(b, "\"lan\"") {
					t.Fatalf("%s publishes a LAN address list", path)
				}
			}
			_, _, llms := fetch(t, http.MethodGet, ts.URL+"/llms.txt", nil)
			if !strings.HasPrefix(llms, "# GoProxy\n\n> ") || !strings.Contains(llms, "\n## Skills\n") || !strings.Contains(llms, "\n## Models\n") {
				t.Fatalf("llms.txt is not in llmstxt.org form:\n%s", llms)
			}
			if c.mcp != strings.Contains(llms, "goproxy-remote-pcs") {
				t.Fatalf("llms.txt MCP entry does not follow the MCP switch")
			}
		})
	}
}

// TestSkillModelsAreTheLiveList: the listed models come from the live catalog,
// each once, with the default first and at most eight rows.
func TestSkillModelsAreTheLiveList(t *testing.T) {
	for _, providers := range []int{1, 3} {
		srv, ts := startSkillCase(t, skillCase{providers: providers})
		srv.opts.Command = upstream.NewCommandClientWithClient("http://127.0.0.1:1", &http.Client{}) // its built-in model list
		_, _, body := fetch(t, http.MethodGet, ts.URL+"/skill.md", nil)
		// What opencode is offered is what is known to route, so the document
		// must show those ids unchanged.
		routable := map[string][]string{}
		for _, m := range srv.OpencodeModels(context.Background()) {
			routable[m.ID] = m.Providers
		}
		var ids []string
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(line, "| `") {
				ids = append(ids, strings.Split(line, "`")[1])
			}
		}
		if len(ids) == 0 || len(ids) > skillModelLimit || ids[0] != "deepseek-v4.1-flash" {
			t.Fatalf("%d providers: listed %v; want 1 to %d, the default first", providers, ids, skillModelLimit)
		}
		seen := map[string]bool{}
		for _, id := range ids {
			served, ok := routable[id]
			if !ok {
				t.Errorf("%d providers: %q is not an id GoProxy routes", providers, id)
			}
			if providers == 1 && !slices.Contains(served, "OpenCode Go") {
				t.Errorf("%q is listed, but only %v serve it and they have no account", id, served)
			}
			if seen[id] {
				t.Errorf("%q listed twice", id)
			}
			seen[id] = true
		}
		if !strings.Contains(body, "\"model\": \"goproxy/deepseek-v4.1-flash\"") {
			t.Errorf("manual block does not select the default model")
		}
	}
}

// With only a Command Code account, the document lists that provider's models
// under the prefixed ids that route, and nothing of the other providers.
func TestSkillModelsOfTheOnlyProvider(t *testing.T) {
	srv, _ := startSkillCase(t, skillCase{providers: 1})
	srv.opts.Command = upstream.NewCommandClientWithClient("http://127.0.0.1:1", &http.Client{})
	routable := map[string][]string{}
	for _, m := range srv.OpencodeModels(context.Background()) {
		routable[m.ID] = m.Providers
	}
	only := []skillProvider{{Title: "OpenCode Go"}, {Title: "Command Code", Enabled: true}, {Title: "Open-Design"}}
	list := srv.skillModelList(httptest.NewRequest(http.MethodGet, "/skill.md", nil), only)
	want := 0
	for _, served := range routable {
		if slices.Contains(served, "Command Code") {
			want++
		}
	}
	if want == 0 || len(list) != want {
		t.Fatalf("%d models, want %d (and more than none)", len(list), want)
	}
	for _, m := range list {
		if !slices.Contains(routable[m.ID], "Command Code") {
			t.Errorf("%q does not route, or Command Code does not serve it", m.ID)
		}
	}
}

// The key belongs in the environment, not in the config file, and the block
// asks for it only when a key is needed.
func TestSkillManualBlockTakesTheKeyFromTheEnvironment(t *testing.T) {
	for _, authOn := range []bool{true, false} {
		_, ts := startSkillCase(t, skillCase{providers: 1, authOn: authOn})
		_, _, body := fetch(t, http.MethodGet, ts.URL+"/skill.md", nil)
		if got := strings.Contains(body, `"apiKey": "{env:GOPROXY_API_KEY}"`); got != authOn {
			t.Errorf("auth %v: block has the key line: %v", authOn, got)
		}
	}
}

// TestSkillHostHeader: a valid host[:port] appears in the documents; anything
// else falls back to the configured loopback address. The hostile values go
// straight to the handler, because netguard refuses unknown names before it.
func TestSkillHostHeader(t *testing.T) {
	srv, ts := startSkillCase(t, skillCase{providers: 1, allowHost: "goproxy.lan.test"})
	port := fmt.Sprint(srv.proxyPort())

	_, _, good := fetch(t, http.MethodGet, ts.URL+"/skill.md", map[string]string{"Host": "goproxy.lan.test:4880"})
	if !strings.Contains(good, "Base URL: `http://goproxy.lan.test:4880/v1`") {
		t.Fatalf("valid host not used")
	}

	for _, hostile := range []string{`evil.test"><script>`, "bad host/../x", "a.test:99999", "x\u00e9.test", "[::1"} {
		req := httptest.NewRequest(http.MethodGet, "/skill.md", nil)
		req.Host = hostile
		rec := httptest.NewRecorder()
		srv.handleSkillMD(rec, req)
		b := rec.Body.String()
		if strings.Contains(b, "<script>") || strings.Contains(b, "bad host") || strings.Contains(b, "evil.test") || strings.Contains(b, "99999") {
			t.Fatalf("hostile host %q reached the document", hostile)
		}
		if !strings.Contains(b, "Base URL: `http://127.0.0.1:"+port+"/v1`") {
			t.Fatalf("hostile host %q: no fallback to the configured address", hostile)
		}
	}
}

// TestSkillContentNegotiationAndMethods: browsers get text, HEAD works, other
// methods are refused.
func TestSkillContentNegotiationAndMethods(t *testing.T) {
	_, ts := startSkillCase(t, skillCase{providers: 1})

	_, hdr, _ := fetch(t, http.MethodGet, ts.URL+"/skill.md", map[string]string{"Accept": "text/markdown"})
	if hdr.Get("Content-Type") != "text/markdown; charset=utf-8" {
		t.Fatalf("markdown content type = %q", hdr.Get("Content-Type"))
	}
	_, hdr, _ = fetch(t, http.MethodGet, ts.URL+"/skill.md", map[string]string{"Accept": "text/html,application/xhtml+xml"})
	if hdr.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("browser content type = %q, want text/plain", hdr.Get("Content-Type"))
	}

	st, _, body := fetch(t, http.MethodHead, ts.URL+"/skill.md", nil)
	if st != 200 || body != "" {
		t.Fatalf("HEAD /skill.md status=%d body=%d bytes", st, len(body))
	}
	for _, p := range []string{"/skills", "/skills.json", "/llms.txt", "/.well-known/skills/index.json", "/.well-known/skills/goproxy/SKILL.md"} {
		if st, _, _ := fetch(t, http.MethodHead, ts.URL+p, nil); st != 200 {
			t.Fatalf("HEAD %s status %d", p, st)
		}
		if st, _, _ := fetch(t, http.MethodPost, ts.URL+p, nil); st != http.StatusMethodNotAllowed {
			t.Fatalf("POST %s status %d, want 405", p, st)
		}
	}
	for _, p := range []string{"/.well-known/skills/nope/SKILL.md", "/.well-known/skills/goproxy/README.md", "/.well-known/skills/goproxy"} {
		if st, _, _ := fetch(t, http.MethodGet, ts.URL+p, nil); st != 404 {
			t.Fatalf("GET %s status %d, want 404", p, st)
		}
	}
}

// TestSkillsIndexKeepsFields: the index keeps its keys, and its entries point
// at the documents of this instance.
func TestSkillsIndexKeepsFields(t *testing.T) {
	_, ts := startSkillCase(t, skillCase{providers: 1, mcp: true, publicURL: true})
	_, _, body := fetch(t, http.MethodGet, ts.URL+"/skills", nil)
	var idx struct {
		Skills []struct {
			Name, Description, URL, ContentType string
		} `json:"skills"`
		LlmsTxt   string         `json:"llmsTxt"`
		Addresses map[string]any `json:"addresses"`
	}
	if err := json.Unmarshal([]byte(body), &idx); err != nil {
		t.Fatalf("decode /skills: %v", err)
	}
	if len(idx.Skills) != 2 || idx.Skills[0].URL != "https://goproxy.example.test/skill.md" {
		t.Fatalf("skills = %+v", idx.Skills)
	}
	if idx.Skills[1].URL != "https://goproxy.example.test/.well-known/skills/goproxy-remote-pcs/SKILL.md" {
		t.Fatalf("remote skill url = %q", idx.Skills[1].URL)
	}
	if idx.LlmsTxt != "https://goproxy.example.test/llms.txt" {
		t.Fatalf("llmsTxt = %q", idx.LlmsTxt)
	}
	for _, k := range []string{"requestedVia", "local", "lanEnabled"} {
		if _, ok := idx.Addresses[k]; !ok {
			t.Fatalf("addresses lost %q", k)
		}
	}
	if _, ok := idx.Addresses["lan"]; ok {
		t.Fatalf("addresses still lists LAN addresses")
	}
}

// TestSkillAuthFollowsAuthRequired: the auth rule is authRequired(), so a
// listener beyond loopback needs a key even without a proxy token.
func TestSkillAuthFollowsAuthRequired(t *testing.T) {
	srv, ts := startSkillCase(t, skillCase{bindAuth: true, providers: 1})
	if !srv.authRequired() {
		t.Fatalf("precondition: authRequired should be true")
	}
	_, _, body := fetch(t, http.MethodGet, ts.URL+"/skill.md", nil)
	if !strings.Contains(body, "This instance requires a key") {
		t.Fatalf("document does not follow authRequired()")
	}
}

// TestSkillLinksAreNotFoundByMissingModels: with no catalog, the document
// still renders and says what to do.
func TestSkillDocumentWithoutModels(t *testing.T) {
	srv := New(Options{Live: func() *config.Config { return config.New() }})
	req := httptest.NewRequest(http.MethodGet, "/skill.md", nil)
	req.Host = "goproxy.test:4880"
	rec := httptest.NewRecorder()
	srv.handleSkillMD(rec, req)
	body := rec.Body.String()
	if !strings.Contains(body, "No model is listed right now") {
		t.Fatalf("empty catalog not explained")
	}
	requireNoSecrets(t, "/skill.md without models", body)
}

// The setup of each MCP client, as checked against the real programs, is in
// the Remote PCs skill with this instance's address, and the JSON is valid.
func TestRemotePCSkillHasClientSetup(t *testing.T) {
	_, ts := startSkillCase(t, skillCase{providers: 1, mcp: true})
	_, _, body := fetch(t, http.MethodGet, ts.URL+"/.well-known/skills/goproxy-remote-pcs/SKILL.md", nil)
	_, rest, _ := strings.Cut(body, "```json\n")
	block, _, ok := strings.Cut(rest, "```")
	var cfg struct {
		MCP struct {
			Servers map[string]struct {
				URL     string
				Headers map[string]string
				Timeout struct{ Execution int }
			}
		}
	}
	if err := json.Unmarshal([]byte(block), &cfg); !ok || err != nil {
		t.Fatalf("opencode block: %v\n%s", err, block)
	}
	srv := cfg.MCP.Servers["goproxy-pcs"]
	if srv.URL != ts.URL+"/mcp" || srv.Headers["Authorization"] != "Bearer {env:GOPROXY_MCP_KEY}" || srv.Timeout.Execution < 600000 {
		t.Errorf("opencode server = %+v", srv)
	}
	for _, want := range []string{"claude mcp add --transport http goproxy-pcs " + ts.URL + "/mcp", "bearer_token_env_var = \"GOPROXY_MCP_KEY\""} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
}
