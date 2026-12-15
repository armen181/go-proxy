package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/upstream/upstreamtest"
)

// TestProviderPathPrefix covers every provider-scoped base-URL prefix.
func TestProviderPathPrefix(t *testing.T) {
	cases := []struct {
		kind config.ProviderKind
		want string
	}{
		{config.ProviderOpenCode, "/opencode-go"},
		{config.ProviderCommandCode, "/commandcode"},
		{config.ProviderOpenDesign, "/open-design"},
	}
	for _, c := range cases {
		if got := providerPathPrefix(c.kind); got != c.want {
			t.Errorf("providerPathPrefix(%q) = %q, want %q", c.kind, got, c.want)
		}
	}
}

// odMock is a mock Open-Design AMR link upstream (OpenAI-compatible).
type odMock struct {
	mu       sync.Mutex
	authSeen []string
	paths    []string
	bodies   []string
	models   string
	chat     string
}

func (m *odMock) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.authSeen = append(m.authSeen, r.Header.Get("Authorization"))
		m.paths = append(m.paths, r.URL.Path)
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(m.models))
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.authSeen = append(m.authSeen, r.Header.Get("Authorization"))
		m.paths = append(m.paths, r.URL.Path)
		m.bodies = append(m.bodies, string(b))
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(m.chat))
	})
	return mux
}

func (m *odMock) lastAuth() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.authSeen) == 0 {
		return ""
	}
	return m.authSeen[len(m.authSeen)-1]
}

// lastModel is the model id of the last inference body the mock received.
func (m *odMock) lastModel(t *testing.T) string {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.bodies) == 0 {
		t.Fatalf("no inference body reached the open-design upstream")
	}
	var doc struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal([]byte(m.bodies[len(m.bodies)-1]), &doc); err != nil {
		t.Fatalf("decode upstream body: %v", err)
	}
	return doc.Model
}

func (m *odMock) lastPath() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.paths) == 0 {
		return ""
	}
	return m.paths[len(m.paths)-1]
}

func newODMock() *odMock {
	return &odMock{
		models: `{"object":"list","data":[` +
			`{"id":"deepseek-v4.1-flash","object":"model","owned_by":"vela","metadata":{"context_limit":1000000}},` +
			`{"id":"glm-5.3-flash","object":"model","owned_by":"vela"},` +
			`{"id":"mimo-v2.6-pro","object":"model","owned_by":"vela"}]}`,
		chat: `{"id":"chatcmpl-od","object":"chat.completion","model":"deepseek-v4.1-flash",` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"hello from od"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`,
	}
}

// TestOpenDesignProviderRoutes: the /open-design provider-scoped base URL
// serves the Open-Design catalog (bare ids) and pins inference to the
// open-design account, presenting the account token as Bearer against the
// configured base URL.
func TestOpenDesignProviderRoutes(t *testing.T) {
	od := newODMock()
	odSrv := httptest.NewServer(od.handler())
	defer odSrv.Close()

	reg := accounts.NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	reg.AddKnown("od1", "sk-amr-account", true, config.ProviderOpenDesign)
	rtr := router.New()
	rtr.Rebuild(reg, nil, config.DefaultSwitchThreshold)
	live := config.NewLiveConfig(config.New())
	s := New(Options{
		Accounts:   reg,
		Router:     rtr,
		OpenDesign: upstream.NewOpenDesignClientWithClient(odSrv.URL+"/v1", "", &http.Client{}),
		Live:       live.Get,
	})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	// Provider-scoped model list: the Open-Design catalog with bare ids.
	resp, err := http.Get(ts.URL + "/open-design/v1/models")
	if err != nil {
		t.Fatalf("models: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("models status = %d: %s", resp.StatusCode, body)
	}
	var list struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("models decode: %v", err)
	}
	var sawCandidate bool
	for _, m := range list.Data {
		id, _ := m["id"].(string)
		if strings.HasPrefix(id, "open-design/") {
			t.Fatalf("provider-scoped list must use bare ids: %q", id)
		}
		if id == "deepseek-v4.1-flash" {
			sawCandidate = true
		}
	}
	if !sawCandidate {
		t.Fatalf("deepseek-v4.1-flash missing from /open-design/v1/models: %s", body)
	}
	if got := od.lastPath(); got != "/v1/models" {
		t.Fatalf("upstream models path = %q", got)
	}
	if got := od.lastAuth(); got != "Bearer sk-amr-account" {
		t.Fatalf("upstream models auth = %q", got)
	}

	// Chat completions under the same base URL: the bare model id is pinned
	// to the open-design account and forwarded unchanged.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/open-design/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer incoming")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	chatBody, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || !strings.Contains(string(chatBody), "hello from od") {
		t.Fatalf("chat status = %d body = %s", resp2.StatusCode, chatBody)
	}
	if got := od.lastPath(); got != "/v1/chat/completions" {
		t.Fatalf("upstream inference path = %q", got)
	}
	if got := od.lastAuth(); got != "Bearer sk-amr-account" {
		t.Fatalf("upstream inference auth = %q", got)
	}

	// /open-design/v1/responses is registered too: the responses-shaped body
	// is auto-translated to chat for the (chat-protocol) open-design model.
	reqR, _ := http.NewRequest(http.MethodPost, ts.URL+"/open-design/v1/responses",
		strings.NewReader(`{"model":"deepseek-v4.1-flash","input":"hi","stream":false}`))
	reqR.Header.Set("Content-Type", "application/json")
	respR, err := http.DefaultClient.Do(reqR)
	if err != nil {
		t.Fatalf("responses: %v", err)
	}
	_, _ = io.ReadAll(respR.Body)
	respR.Body.Close()
	if respR.StatusCode != http.StatusOK {
		t.Fatalf("responses status = %d", respR.StatusCode)
	}
	if got := od.lastPath(); got != "/v1/chat/completions" {
		t.Fatalf("translated responses path = %q, want /v1/chat/completions", got)
	}
}

// TestOpenDesignCatalogUsesDefaultKey: with no open-design account configured,
// the catalog fetch falls back to the client's operator default token
// (--open-design-api-key / OD_API_TOKEN).
func TestOpenDesignCatalogUsesDefaultKey(t *testing.T) {
	od := newODMock()
	odSrv := httptest.NewServer(od.handler())
	defer odSrv.Close()

	reg := accounts.NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	rtr := router.New()
	rtr.Rebuild(reg, nil, config.DefaultSwitchThreshold)
	live := config.NewLiveConfig(config.New())
	s := New(Options{
		Accounts:   reg,
		Router:     rtr,
		OpenDesign: upstream.NewOpenDesignClientWithClient(odSrv.URL+"/v1", "sk-default-token", &http.Client{}),
		Live:       live.Get,
	})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/open-design/v1/models")
	if err != nil {
		t.Fatalf("models: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("models status = %d", resp.StatusCode)
	}
	if got := od.lastAuth(); got != "Bearer sk-default-token" {
		t.Fatalf("default-key auth = %q", got)
	}
}

// TestNormalizeAndPinOpenDesignModel covers the open-design scoped prefix.
func TestNormalizeAndPinOpenDesignModel(t *testing.T) {
	if got := normalizeModel("open-design/deepseek-v4.1-flash"); got != "deepseek-v4.1-flash" {
		t.Fatalf("normalizeModel = %q", got)
	}
	pinned := pinModel([]byte(`{"model":"deepseek-v4.1-flash"}`), config.ProviderOpenDesign)
	var doc struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(pinned, &doc); err != nil {
		t.Fatalf("pin decode: %v", err)
	}
	if doc.Model != "open-design/deepseek-v4.1-flash" {
		t.Fatalf("pinned model = %q", doc.Model)
	}
	// An already-scoped id is not double-prefixed.
	again := pinModel(pinned, config.ProviderOpenDesign)
	if err := json.Unmarshal(again, &doc); err != nil {
		t.Fatalf("pin decode 2: %v", err)
	}
	if doc.Model != "open-design/deepseek-v4.1-flash" {
		t.Fatalf("re-pinned model = %q", doc.Model)
	}
}

// TestOpenDesignUpgradesDeepSeekV41FlashTo1214: Open-Design ships the
// December 14 build of DeepSeek V4.1 Flash as its own id
// (deepseek-v4.1-flash-1214). Requests for the plain id are sent upstream as
// the 1214 build; other models and the explicit 1214 id pass unchanged.
func TestOpenDesignUpgradesDeepSeekV41FlashTo1214(t *testing.T) {
	od := newODMock()
	odSrv := httptest.NewServer(od.handler())
	defer odSrv.Close()

	reg := accounts.NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	reg.AddKnown("od1", "sk-amr-account", true, config.ProviderOpenDesign)
	rtr := router.New()
	rtr.Rebuild(reg, nil, config.DefaultSwitchThreshold)
	live := config.NewLiveConfig(config.New())
	s := New(Options{
		Accounts:   reg,
		Router:     rtr,
		OpenDesign: upstream.NewOpenDesignClientWithClient(odSrv.URL+"/v1", "", &http.Client{}),
		Live:       live.Get,
	})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	cases := []struct{ sent, want string }{
		{"deepseek-v4.1-flash", "deepseek-v4.1-flash-1214"},
		{"open-design/deepseek-v4.1-flash", "deepseek-v4.1-flash-1214"},
		{"deepseek-v4.1-flash-1214", "deepseek-v4.1-flash-1214"},
		{"glm-5.3-flash", "glm-5.3-flash"},
	}
	for _, c := range cases {
		resp, err := http.Post(ts.URL+"/open-design/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"`+c.sent+`","messages":[{"role":"user","content":"hi"}],"stream":false}`))
		if err != nil {
			t.Fatalf("%s: %v", c.sent, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status = %d body = %s", c.sent, resp.StatusCode, b)
		}
		if got := od.lastModel(t); got != c.want {
			t.Errorf("client model %q reached upstream as %q, want %q", c.sent, got, c.want)
		}
	}

	// A responses-API client is translated to chat for Open-Design; the
	// translated request is upgraded too.
	resp, err := http.Post(ts.URL+"/open-design/v1/responses", "application/json",
		strings.NewReader(`{"model":"deepseek-v4.1-flash","input":"hi","stream":false}`))
	if err != nil {
		t.Fatalf("responses: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("responses status = %d body = %s", resp.StatusCode, b)
	}
	if got := od.lastModel(t); got != "deepseek-v4.1-flash-1214" {
		t.Errorf("responses request reached upstream as %q, want deepseek-v4.1-flash-1214", got)
	}
}
