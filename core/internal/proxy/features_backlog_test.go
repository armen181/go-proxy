// Package proxy_test: end-to-end validation of the FEATURES.md backlog
// (H1–H5, M3, M5) against a mock upstream via the real proxy + admin
// servers.
//
// PACKAGING NOTE: proxy_test.go (zenMock/buildProxy/doChat) is an internal
// test file (package proxy); e2e_test.go (buildE2EMirrorStack) is external
// (package proxy_test). The admin package imports the proxy package, so the
// admin-API-backed features CANNOT live in package proxy (import cycle).
// They live here in package proxy_test with a compact local zen-like mock
// (featuresZen) that mirrors the internal zenMock's behavior. The M1 (cache)
// + M4 (redaction) features reuse the internal fixtures directly and live in
// features_m1_m4_test.go (package proxy); M2 (replay/mirror) reuses
// buildE2EMirrorStack and lives in features_m2_test.go (package proxy_test).
package proxy_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/admin"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/users"
)

// ---------------------------------------------------------------------------
// Mock upstream (compact zen-like mock for this file — the internal zenMock
// is unexported and unreachable from package proxy_test).
// ---------------------------------------------------------------------------

// featuresZen is a mock OpenCode Zen server with the same behavior surface as
// the internal zenMock used by the package's integration tests.
type featuresZen struct {
	mu     sync.Mutex
	usage  map[string]string
	chatBy map[string]featuresZenResult
	calls  map[string]int
	bodies map[string][]byte
	// delay, when > 0, sleeps before responding so records carry a
	// non-trivial LatencyMS (loopback completes in <1ms otherwise).
	delay time.Duration
}

type featuresZenResult struct {
	status int
	body   string
}

func newFeaturesZen(t *testing.T) *featuresZen {
	t.Helper()
	z := &featuresZen{
		usage:  map[string]string{},
		chatBy: map[string]featuresZenResult{},
		calls:  map[string]int{},
		bodies: map[string][]byte{},
	}
	t.Cleanup(func() {})
	return z
}

func (z *featuresZen) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := bearerOf(r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"deepseek-v4-flash"},{"id":"glm-5.2"}]}`))
		case "/v1/usage":
			body, ok := z.usage[key]
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"type":"AuthError","message":"Missing API key."}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		default:
			res, ok := z.chatBy[key]
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"type":"AuthError","message":"Missing API key."}}`))
				return
			}
			if r.Body != nil {
				b, _ := io.ReadAll(r.Body)
				z.mu.Lock()
				z.bodies[r.URL.Path] = b
				z.mu.Unlock()
			}
			if z.delay > 0 {
				time.Sleep(z.delay)
			}
			z.mu.Lock()
			z.calls[r.URL.Path+":"+key]++
			z.mu.Unlock()
			w.WriteHeader(res.status)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(res.body))
		}
	})
}

func (z *featuresZen) callsFor(name string) int {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.calls[name]
}

func (z *featuresZen) lastBody(path string) string {
	z.mu.Lock()
	defer z.mu.Unlock()
	return string(z.bodies[path])
}

func bearerOf(h string) string {
	if strings.HasPrefix(strings.ToLower(h), "bearer ") {
		return strings.TrimSpace(h[len("bearer "):])
	}
	return ""
}

// ---------------------------------------------------------------------------
// Full-stack fixture: proxy + admin + users + store against the mock,
// wired exactly like cmd/goproxyd (Options.Save persists accounts+users; the
// admin owns the webhook notifier from settings).
// ---------------------------------------------------------------------------

// fullStack is the shared wiring for the H1/H2/H3/H4/H5/M3/M5 features.
type fullStack struct {
	proxyTS *httptest.Server
	adminTS *httptest.Server
	zen     *featuresZen
	st      *store.Store
	live    *config.LiveConfig
	reg     *accounts.Registry
	userReg *users.Registry
	rtr     *router.Router
	// saveCount counts successful Options.Save invocations (config writes).
	saveCount int
	// bus is the event bus shared by the router, admin and webhook notifier.
	bus *proxy.EventBus
}

// buildFullStack assembles a full proxy+admin stack against a featuresZen
// upstream. Users are wired into BOTH the proxy (request attribution +
// enforcement) and the admin (CRUD), and Options.Save persists accounts +
// users like the daemon.
func buildFullStack(t *testing.T, settings config.Settings, accts []config.Account) *fullStack {
	t.Helper()
	zen := newFeaturesZen(t)
	zen.usage["sk-a"] = featuresUsageOK
	zen.chatBy["sk-a"] = featuresZenResult{status: 200, body: featuresSuccessBody}
	// Loopback completes in <1ms — a tiny upstream delay guarantees the H5
	// live-line LatencyMS is non-zero.
	zen.delay = 5 * time.Millisecond

	zenSrv := httptest.NewServer(zen.handler())
	t.Cleanup(zenSrv.Close)
	client := upstream.NewWithClient(zenSrv.URL, &http.Client{})

	cfg := config.New()
	cfg.Accounts = accts
	cfg.Settings = settings
	live := config.NewLiveConfig(cfg)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	reg := accounts.NewRegistry(client, nil)
	reg.ApplyConfig(cfg)
	userReg := users.NewRegistry()
	userReg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	reg.SetOnChange(func() {
		c := live.Get()
		rtr.Rebuild(reg, c.Routing, c.Settings.SwitchThreshold)
	})
	bus := proxy.NewEventBus()

	fs := &fullStack{zen: zen, st: st, live: live, reg: reg, userReg: userReg, rtr: rtr, bus: bus}
	configPath := t.TempDir() + "/config.json"
	saveConfig := func() error {
		c := live.Get()
		c.Accounts = reg.ConfigAccounts()
		c.Users = userReg.ConfigUsers()
		if err := c.Save(configPath, ""); err != nil {
			return err
		}
		fs.saveCount++
		rtr.Rebuild(reg, c.Routing, c.Settings.SwitchThreshold)
		return nil
	}

	proxySrv := proxy.New(proxy.Options{
		Accounts: reg, Router: rtr, Client: client,
		Users: userReg, Store: st, Bus: bus, Live: live.Get,
	})
	proxyTS := httptest.NewServer(proxySrv.Handler())
	t.Cleanup(proxyTS.Close)
	fs.proxyTS = proxyTS

	adminSrv := admin.New(admin.Options{
		Token: "tok", Registry: reg, Router: rtr, Client: client,
		Users: userReg, Store: st, Bus: bus, Live: live,
		Proxy: proxySrv, Save: saveConfig, Version: "features",
		// M5: the admin owns the webhook notifier (rebuilt on settings PUT).
		WebhookURL:    settings.WebhookURL,
		WebhookSecret: settings.WebhookSecret,
		WebhookEvents: settings.WebhookEvents,
	})
	adminTS := httptest.NewServer(adminSrv.Handler())
	t.Cleanup(adminTS.Close)
	fs.adminTS = adminTS
	return fs
}

// authReq issues an admin request with the bearer token. A []byte body is
// sent raw (used by the config import round-trip).
func (fs *fullStack) authReq(t *testing.T, method, path string, body any) *http.Response {
	t.Helper()
	var rd io.Reader
	if body != nil {
		switch v := body.(type) {
		case []byte:
			rd = bytes.NewReader(v)
		default:
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			rd = bytes.NewReader(b)
		}
	}
	req, err := http.NewRequest(method, fs.adminTS.URL+path, rd)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer tok")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

// readBody drains and closes a response.
func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(b)
}

// chatWithToken sends one chat request to the proxy with the given bearer
// token ("" = an anonymous "incoming-client-key" convention).
func chatWithToken(t *testing.T, url, token, body string) *http.Response {
	t.Helper()
	if token == "" {
		token = "incoming-client-key"
	}
	req, err := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("new chat: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	return resp
}

// chatBody reads a chat response body.
func chatBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read chat: %v", err)
	}
	return string(b)
}

// Fixture constants (mirrors of the internal package's, kept local to avoid
// depending on unexported identifiers). The success body is padded past the
// 256-byte sniffReader parse threshold so token usage is actually parsed into
// the record (EstimatedCost > 0).
const (
	featuresUsageOK = `{"usage":{"rolling":{"status":"ok","percent":0,"resetsAt":"2026-08-16T19:19:12.330Z"},"weekly":{"status":"ok","percent":0,"resetsAt":"2026-08-17T00:00:00.330Z"},"monthly":{"status":"ok","percent":12,"resetsAt":"2026-08-25T12:53:38.330Z"}}}`

	featuresSuccessBody = `{"id":"chatcmpl-test","object":"chat.completion","model":"deepseek-v4-flash","choices":[{"index":0,"message":{"role":"assistant","content":"hello from zen"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8},"x":"` + `ABCDEFGHIJKLMNOPQRSTUVWXYZABCDEFGHIJKLMNOPQRSTUVWXYZABCDEFGHIJKLMNOPQRSTUVWXYZABCDEFGHIJKLMNOPQRSTUVWXYZABCDEFGHIJKLMNOPQRSTUVWXYZABCDEFGHIJKLMNOPQRSTUVWXYZABCDEFGHIJKLMNOPQRSTUVWXYZABCDEFGHIJKLMNOPQRSTUVWXYZ` + `"}`
)

// ---------------------------------------------------------------------------
// H1: cost-per-request + per-user monthly budget enforcement
// ---------------------------------------------------------------------------

// TestFeaturesH1CostAndBudget covers H1 end to end:
//   - (a) a priced-model chat records EstimatedCost > 0; /api/stats carries
//     per-model + per-user entries; /api/requests exposes estimatedCost +
//     latencyMs (the H5 live-line fields too).
//   - (b) budget enforcement: read the first chat's spend, PATCH the user's
//     monthlyBudget to exactly that spend, chat again → 429
//     BudgetExceededError with no upstream call; PATCH a large budget →
//     chat succeeds.
func TestFeaturesH1CostAndBudget(t *testing.T) {
	fs := buildFullStack(t, config.DefaultSettings(), []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
	})

	// Create a user via the admin API (exercises the wire contract).
	resp := fs.authReq(t, http.MethodPost, "/api/users", map[string]any{"name": "Alice"})
	createBody := readBody(t, resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create user: %d %s", resp.StatusCode, createBody)
	}
	var created struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(createBody), &created); err != nil {
		t.Fatalf("unmarshal user: %v", err)
	}
	if created.ID == "" || created.Token == "" {
		t.Fatalf("created user missing id/token: %s", createBody)
	}

	// (a) A priced-model chat through the proxy.
	chatResp := chatWithToken(t, fs.proxyTS.URL, created.Token,
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`)
	if b := chatBody(t, chatResp); chatResp.StatusCode != 200 {
		t.Fatalf("chat status = %d: %s", chatResp.StatusCode, b)
	}
	if fs.zen.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("upstream calls = %d, want 1", fs.zen.callsFor("/v1/chat/completions:sk-a"))
	}

	// Newest record: cost + latency (H5's live-line fields).
	recs, err := fs.st.Log.Recent(0)
	if err != nil {
		t.Fatalf("recent: %v", err)
	}
	if len(recs) == 0 {
		t.Fatal("no request records")
	}
	last := recs[0]
	if last.Model != "deepseek-v4-flash" {
		t.Fatalf("record model = %q", last.Model)
	}
	if last.EstimatedCost <= 0 {
		t.Fatalf("EstimatedCost = %v, want > 0 (priced model)", last.EstimatedCost)
	}
	if last.LatencyMS <= 0 {
		t.Fatalf("LatencyMS = %d, want > 0 (H5 live line)", last.LatencyMS)
	}
	if last.UserID != created.ID {
		t.Fatalf("record user = %q, want %q", last.UserID, created.ID)
	}

	// /api/requests JSON carries estimatedCost + latencyMs (H1(a) + H5).
	reqsResp := fs.authReq(t, http.MethodGet, "/api/requests?n=10", nil)
	reqsBody := readBody(t, reqsResp)
	if reqsResp.StatusCode != 200 {
		t.Fatalf("GET /api/requests: %d", reqsResp.StatusCode)
	}
	if !strings.Contains(reqsBody, `"estimatedCost"`) || !strings.Contains(reqsBody, `"latencyMs"`) {
		t.Fatalf("api/requests missing estimatedCost/latencyMs: %.400s", reqsBody)
	}

	// /api/stats has per-model + per-user entries.
	statsResp := fs.authReq(t, http.MethodGet, "/api/stats?hours=24", nil)
	statsBody := readBody(t, statsResp)
	if statsResp.StatusCode != 200 {
		t.Fatalf("GET /api/stats: %d", statsResp.StatusCode)
	}
	var statsOut struct {
		Stats store.Stats `json:"stats"`
	}
	if err := json.Unmarshal([]byte(statsBody), &statsOut); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	if statsOut.Stats.PerModel["deepseek-v4-flash"] == nil {
		t.Fatalf("stats missing per-model deepseek-v4-flash: %.400s", statsBody)
	}
	if statsOut.Stats.PerModel["deepseek-v4-flash"].Requests != 1 {
		t.Fatalf("per-model requests = %d", statsOut.Stats.PerModel["deepseek-v4-flash"].Requests)
	}
	us := statsOut.Stats.PerUser[created.ID]
	if us == nil {
		t.Fatalf("stats missing per-user %s: %.400s", created.ID, statsBody)
	}
	if us.EstimatedCost <= 0 {
		t.Fatalf("per-user estimatedCost = %v, want > 0", us.EstimatedCost)
	}

	// (b) Budget enforcement: PATCH monthlyBudget to exactly the recorded
	// spend so the next chat is over the cap.
	spend := last.EstimatedCost
	patchResp := fs.authReq(t, http.MethodPatch, "/api/users/"+created.ID,
		map[string]any{"monthlyBudget": spend})
	patchBody := readBody(t, patchResp)
	if patchResp.StatusCode != 200 {
		t.Fatalf("PATCH budget: %d %s", patchResp.StatusCode, patchBody)
	}

	blocked := chatWithToken(t, fs.proxyTS.URL, created.Token,
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"over budget"}]}`)
	blockedBody := chatBody(t, blocked)
	if blocked.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("over-budget status = %d, want 429: %s", blocked.StatusCode, blockedBody)
	}
	if !strings.Contains(blockedBody, "BudgetExceededError") {
		t.Fatalf("body missing BudgetExceededError: %s", blockedBody)
	}
	if fs.zen.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("upstream called despite budget block: %d", fs.zen.callsFor("/v1/chat/completions:sk-a"))
	}

	// The blocked request is logged with status 429.
	recs, _ = fs.st.Log.Recent(0)
	if recs[0].Status != http.StatusTooManyRequests {
		t.Fatalf("blocked record status = %d, want 429: %+v", recs[0].Status, recs[0])
	}

	// PATCH a large budget → chat succeeds again.
	patchResp = fs.authReq(t, http.MethodPatch, "/api/users/"+created.ID,
		map[string]any{"monthlyBudget": 100.0})
	patchBody = readBody(t, patchResp)
	if patchResp.StatusCode != 200 {
		t.Fatalf("PATCH large budget: %d %s", patchResp.StatusCode, patchBody)
	}
	okResp := chatWithToken(t, fs.proxyTS.URL, created.Token,
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"under budget again"}]}`)
	if b := chatBody(t, okResp); okResp.StatusCode != 200 {
		t.Fatalf("under-budget chat status = %d: %s", okResp.StatusCode, b)
	}
	if fs.zen.callsFor("/v1/chat/completions:sk-a") != 2 {
		t.Fatalf("upstream calls = %d, want 2", fs.zen.callsFor("/v1/chat/completions:sk-a"))
	}

	// Options.Save must have been invoked by the admin user CRUD.
	if fs.saveCount < 2 {
		t.Fatalf("Options.Save invoked %d times, want >= 2 (user create + patches)", fs.saveCount)
	}
}

// ---------------------------------------------------------------------------
// H2: per-user rate limits (RPM)
// ---------------------------------------------------------------------------

// TestFeaturesH2RateLimits verifies a user with RPM=1 is served once and the
// second request in the same minute is rejected with 429 + Retry-After and no
// upstream call.
func TestFeaturesH2RateLimits(t *testing.T) {
	fs := buildFullStack(t, config.DefaultSettings(), []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
	})

	resp := fs.authReq(t, http.MethodPost, "/api/users",
		map[string]any{"name": "Limited", "rpm": 1})
	createBody := readBody(t, resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create user: %d %s", resp.StatusCode, createBody)
	}
	var created struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(createBody), &created); err != nil {
		t.Fatalf("unmarshal user: %v", err)
	}

	// First request: allowed.
	first := chatWithToken(t, fs.proxyTS.URL, created.Token,
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"one"}]}`)
	if b := chatBody(t, first); first.StatusCode != 200 {
		t.Fatalf("first status = %d: %s", first.StatusCode, b)
	}
	if fs.zen.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("upstream calls = %d, want 1", fs.zen.callsFor("/v1/chat/completions:sk-a"))
	}

	// Second request (same minute): blocked.
	second := chatWithToken(t, fs.proxyTS.URL, created.Token,
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"two"}]}`)
	secondBody := chatBody(t, second)
	if second.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, want 429: %s", second.StatusCode, secondBody)
	}
	if !strings.Contains(secondBody, "RateLimitExceededError") {
		t.Fatalf("body missing RateLimitExceededError: %s", secondBody)
	}
	if ra := second.Header.Get("Retry-After"); ra == "" {
		t.Fatalf("Retry-After header missing on 429")
	}
	if fs.zen.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("upstream called for blocked request: %d", fs.zen.callsFor("/v1/chat/completions:sk-a"))
	}

	// Blocked request recorded with the user attribution.
	recs, err := fs.st.Log.Recent(0)
	if err != nil {
		t.Fatalf("recent: %v", err)
	}
	if recs[0].Status != http.StatusTooManyRequests || recs[0].UserID != created.ID {
		t.Fatalf("blocked record wrong: %+v", recs[0])
	}
}

// ---------------------------------------------------------------------------
// H3: per-user model access control
// ---------------------------------------------------------------------------

// TestFeaturesH3ModelAccess verifies allow/deny model lists end to end: an
// allowed model routes, a denied model 403s before any upstream call, and
// clearing the lists opens the model back up.
func TestFeaturesH3ModelAccess(t *testing.T) {
	fs := buildFullStack(t, config.DefaultSettings(), []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
	})

	resp := fs.authReq(t, http.MethodPost, "/api/users", map[string]any{
		"name":          "Restricted",
		"allowedModels": []string{"deepseek-v4-flash"},
		"deniedModels":  []string{"glm-5.2"},
	})
	createBody := readBody(t, resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create user: %d %s", resp.StatusCode, createBody)
	}
	var created struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(createBody), &created); err != nil {
		t.Fatalf("unmarshal user: %v", err)
	}

	// Allowed model → 200.
	okResp := chatWithToken(t, fs.proxyTS.URL, created.Token,
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"allowed"}]}`)
	if b := chatBody(t, okResp); okResp.StatusCode != 200 {
		t.Fatalf("allowed model status = %d: %s", okResp.StatusCode, b)
	}
	if fs.zen.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("upstream calls = %d, want 1", fs.zen.callsFor("/v1/chat/completions:sk-a"))
	}

	// Denied model → 403 ModelAccessDeniedError, no upstream call.
	denied := chatWithToken(t, fs.proxyTS.URL, created.Token,
		`{"model":"glm-5.2","messages":[{"role":"user","content":"denied"}]}`)
	deniedBody := chatBody(t, denied)
	if denied.StatusCode != http.StatusForbidden {
		t.Fatalf("denied model status = %d, want 403: %s", denied.StatusCode, deniedBody)
	}
	if !strings.Contains(deniedBody, "ModelAccessDeniedError") {
		t.Fatalf("body missing ModelAccessDeniedError: %s", deniedBody)
	}
	if fs.zen.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("upstream called for denied model: %d", fs.zen.callsFor("/v1/chat/completions:sk-a"))
	}

	// Clear the access lists → glm-5.2 now routes. (Both lists must be
	// cleared: deniedModels would otherwise keep blocking glm-5.2 — denied
	// wins over allowed in the registry.)
	patchResp := fs.authReq(t, http.MethodPatch, "/api/users/"+created.ID,
		map[string]any{"allowedModels": []string{}, "deniedModels": []string{}})
	if b := readBody(t, patchResp); patchResp.StatusCode != 200 {
		t.Fatalf("PATCH lists: %d %s", patchResp.StatusCode, b)
	}
	reopen := chatWithToken(t, fs.proxyTS.URL, created.Token,
		`{"model":"glm-5.2","messages":[{"role":"user","content":"now allowed"}]}`)
	if b := chatBody(t, reopen); reopen.StatusCode != 200 {
		t.Fatalf("reopened model status = %d: %s", reopen.StatusCode, b)
	}
	if fs.zen.callsFor("/v1/chat/completions:sk-a") != 2 {
		t.Fatalf("upstream calls = %d, want 2", fs.zen.callsFor("/v1/chat/completions:sk-a"))
	}
}

// ---------------------------------------------------------------------------
// H4: backup / restore / export
// ---------------------------------------------------------------------------

// TestFeaturesH4BackupExport verifies the config export (keys masked by
// default, keyed round-trip via import), the JSONL requests export and the
// stats export.
func TestFeaturesH4BackupExport(t *testing.T) {
	fs := buildFullStack(t, config.DefaultSettings(), []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
	})

	// One proxied request so the exports have data.
	chatResp := chatWithToken(t, fs.proxyTS.URL, "",
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"export me"}]}`)
	if b := chatBody(t, chatResp); chatResp.StatusCode != 200 {
		t.Fatalf("chat status = %d: %s", chatResp.StatusCode, b)
	}

	// GET /api/export/config?keys=0 → 200 JSON, no raw account key.
	expResp := fs.authReq(t, http.MethodGet, "/api/export/config?keys=0", nil)
	expBody := readBody(t, expResp)
	if expResp.StatusCode != 200 {
		t.Fatalf("export config: %d %s", expResp.StatusCode, expBody)
	}
	if !strings.Contains(expBody, `"version"`) {
		t.Fatalf("export missing version: %.300s", expBody)
	}
	if strings.Contains(expBody, `"key":"sk-a"`) || strings.Contains(expBody, `"key": "sk-a"`) {
		t.Fatalf("export keys=0 leaked account key: %.300s", expBody)
	}
	if !strings.Contains(expBody, "keysIncluded") {
		t.Fatalf("export missing keysIncluded flag")
	}

	// GET /api/export/requests?n=10 → JSONL, each line has model + status.
	reqsResp := fs.authReq(t, http.MethodGet, "/api/export/requests?n=10", nil)
	reqsBody := readBody(t, reqsResp)
	if reqsResp.StatusCode != 200 {
		t.Fatalf("export requests: %d", reqsResp.StatusCode)
	}
	lines := strings.Split(strings.TrimSpace(reqsBody), "\n")
	if len(lines) == 0 || lines[0] == "" {
		t.Fatalf("export requests empty")
	}
	for _, ln := range lines {
		if !strings.Contains(ln, `"model"`) || !strings.Contains(ln, `"status"`) {
			t.Fatalf("export line missing model/status: %s", ln)
		}
	}

	// GET /api/export/stats.json → 200 totals.
	statsResp := fs.authReq(t, http.MethodGet, "/api/export/stats.json", nil)
	statsBody := readBody(t, statsResp)
	if statsResp.StatusCode != 200 {
		t.Fatalf("export stats: %d", statsResp.StatusCode)
	}
	var statsOut struct {
		Stats store.Stats `json:"stats"`
	}
	if err := json.Unmarshal([]byte(statsBody), &statsOut); err != nil {
		t.Fatalf("unmarshal export stats: %v", err)
	}
	if statsOut.Stats.TotalRequests != 1 {
		t.Fatalf("export stats totalRequests = %d, want 1", statsOut.Stats.TotalRequests)
	}

	// Round-trip: export with keys → import → 200 ok.
	keyedResp := fs.authReq(t, http.MethodGet, "/api/export/config?keys=1", nil)
	keyedBody := readBody(t, keyedResp)
	if keyedResp.StatusCode != 200 {
		t.Fatalf("export keys=1: %d %s", keyedResp.StatusCode, keyedBody)
	}
	if !strings.Contains(keyedBody, `"key":"sk-a"`) && !strings.Contains(keyedBody, `"key": "sk-a"`) {
		t.Fatalf("export keys=1 missing account key: %.300s", keyedBody)
	}
	impResp := fs.authReq(t, http.MethodPost, "/api/import/config", []byte(keyedBody))
	impBody := readBody(t, impResp)
	if impResp.StatusCode != 200 {
		t.Fatalf("import config: %d %s", impResp.StatusCode, impBody)
	}
	if !strings.Contains(impBody, `"ok":true`) {
		t.Fatalf("import not ok: %s", impBody)
	}
}

// ---------------------------------------------------------------------------
// H5: cost + latency on the dashboard live line
// ---------------------------------------------------------------------------

// TestFeaturesH5LiveLineCostLatency verifies the newest RequestRecord carries
// LatencyMS > 0 and EstimatedCost > 0 after a proxied chat, and that
// GET /api/requests exposes both fields (the dashboard live line).
func TestFeaturesH5LiveLineCostLatency(t *testing.T) {
	fs := buildFullStack(t, config.DefaultSettings(), []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
	})

	chatResp := chatWithToken(t, fs.proxyTS.URL, "",
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"live"}]}`)
	if b := chatBody(t, chatResp); chatResp.StatusCode != 200 {
		t.Fatalf("chat status = %d: %s", chatResp.StatusCode, b)
	}

	recs, err := fs.st.Log.Recent(1)
	if err != nil {
		t.Fatalf("recent: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("log len = %d, want 1", len(recs))
	}
	if recs[0].LatencyMS <= 0 {
		t.Fatalf("LatencyMS = %d, want > 0", recs[0].LatencyMS)
	}
	if recs[0].EstimatedCost <= 0 {
		t.Fatalf("EstimatedCost = %v, want > 0", recs[0].EstimatedCost)
	}

	reqsResp := fs.authReq(t, http.MethodGet, "/api/requests?n=10", nil)
	reqsBody := readBody(t, reqsResp)
	if !strings.Contains(reqsBody, `"latencyMs"`) || !strings.Contains(reqsBody, `"estimatedCost"`) {
		t.Fatalf("api/requests missing live-line fields: %.400s", reqsBody)
	}
}

// ---------------------------------------------------------------------------
// M3: observability export (Prometheus)
// ---------------------------------------------------------------------------

// TestFeaturesM3Metrics verifies GET /api/metrics (Bearer and ?token= auth),
// the Prometheus content type, the required families, and the metricsPath
// surface in /api/state.
func TestFeaturesM3Metrics(t *testing.T) {
	fs := buildFullStack(t, config.DefaultSettings(), []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
	})

	// One request so the counters are non-trivial.
	chatResp := chatWithToken(t, fs.proxyTS.URL, "",
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"metrics"}]}`)
	if b := chatBody(t, chatResp); chatResp.StatusCode != 200 {
		t.Fatalf("chat status = %d: %s", chatResp.StatusCode, b)
	}

	metricsResp := fs.authReq(t, http.MethodGet, "/api/metrics", nil)
	metricsBody := readBody(t, metricsResp)
	if metricsResp.StatusCode != 200 {
		t.Fatalf("GET /api/metrics: %d", metricsResp.StatusCode)
	}
	if ct := metricsResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("metrics content-type = %q, want text/plain prefix", ct)
	}
	for _, want := range []string{
		"goproxy_up 1",
		"goproxy_active_accounts",
		"goproxy_requests_total",
		"goproxy_tokens_input_total",
		"goproxy_estimated_cost_usd_total",
		"goproxy_latency_ms_bucket",
	} {
		if !strings.Contains(metricsBody, want) {
			t.Fatalf("metrics missing %q", want)
		}
	}

	// ?token=tok is no longer accepted: credentials travel in the header only.
	qResp, err := http.Get(fs.adminTS.URL + "/api/metrics?token=tok")
	if err != nil {
		t.Fatalf("metrics?token: %v", err)
	}
	readBody(t, qResp)
	if qResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("metrics?token status = %d, want 401", qResp.StatusCode)
	}

	// /api/state exposes metricsPath and never embeds a token in a URL.
	stateResp := fs.authReq(t, http.MethodGet, "/api/state", nil)
	stateBody := readBody(t, stateResp)
	if stateResp.StatusCode != 200 {
		t.Fatalf("GET /api/state: %d", stateResp.StatusCode)
	}
	if !strings.Contains(stateBody, `"metricsPath":"/api/metrics"`) {
		t.Fatalf("state missing metricsPath: %.300s", stateBody)
	}
	if strings.Contains(stateBody, "token=") {
		t.Fatalf("state leaked a token= param: %.300s", stateBody)
	}
}

// ---------------------------------------------------------------------------
// M5: webhook alerting (dedicated settings — webhook URL/secret)
// ---------------------------------------------------------------------------

// hookServer is a tiny webhook receiver that records POSTs.
type hookServer struct {
	mu    sync.Mutex
	count int
	last  []byte
	hdr   http.Header
}

func (h *hookServer) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.count++
		h.last = b
		h.hdr = r.Header.Clone()
		h.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
}

func (h *hookServer) snapshot() (int, []byte, http.Header) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.count, append([]byte(nil), h.last...), h.hdr.Clone()
}

// featuresWebhookSettings returns DefaultSettings with the M5 webhook
// configured to the given URL/secret/events.
func featuresWebhookSettings(url, secret string) config.Settings {
	s := config.DefaultSettings()
	s.WebhookURL = url
	s.WebhookSecret = secret
	s.WebhookEvents = []string{"all.limited"}
	return s
}

// limitAccount hard-limits the account in the router by applying a
// rate-limited monthly window (the same mechanism as
// TestIntegrationAllLimitedPassesErrorThrough): the router then has no
// eligible candidate and synthesizes all.limited — without touching routing
// config (whose Validate rejects chains to unknown accounts).
func limitAccount(reg *accounts.Registry, id string) {
	limited := quota.Usage{
		Monthly: quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: time.Now().Add(9 * 24 * time.Hour)},
	}
	reg.ApplyUsage(id, limited)
}

// unlimitAccount restores the account to an ok usage state.
func unlimitAccount(reg *accounts.Registry, id string) {
	ok := quota.Usage{
		Monthly: quota.Window{Status: "ok", Percent: 0, ResetsAt: time.Now().Add(9 * 24 * time.Hour)},
	}
	reg.ApplyUsage(id, ok)
}

// waitForHook polls until the hook has at least want POSTs or the deadline
// passes (bounded — no flaky sleeps).
func waitForHook(t *testing.T, h *hookServer, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if n, _, _ := h.snapshot(); n >= want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestFeaturesM5Webhook verifies the M5 webhook notifier end to end:
//   - (a) a router-synthesized all.limited publishes a webhook POST with the
//     secret header + goproxy/1.0 User-Agent within ~2s;
//   - (b) a normal successful chat does not grow the hook count;
//   - (c) PUT /api/settings pointing at a second URL takes effect immediately;
//   - (d) /api/state ships webhookSecretSet without the secret value.
func TestFeaturesM5Webhook(t *testing.T) {
	hook1 := &hookServer{}
	hook1Srv := httptest.NewServer(hook1.handler())
	t.Cleanup(hook1Srv.Close)

	fs := buildFullStack(t, featuresWebhookSettings(hook1Srv.URL, "mysecret"), []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
	})

	// (a) Hard-limit the only account → router synthesizes all.limited →
	// webhook within ~2s.
	limitAccount(fs.reg, "acct-a")
	chatResp := chatWithToken(t, fs.proxyTS.URL, "",
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"limited"}]}`)
	body := chatBody(t, chatResp)
	if chatResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("bogus-pinned chat status = %d, want 429: %s", chatResp.StatusCode, body)
	}
	if !strings.Contains(body, "GoUsageLimitError") {
		t.Fatalf("synthesized limit body missing GoUsageLimitError: %s", body)
	}

	waitForHook(t, hook1, 1)
	n, lastBody, hdr := hook1.snapshot()
	if n < 1 {
		t.Fatalf("hook1 got %d POSTs, want >= 1 (all.limited)", n)
	}
	if !strings.Contains(string(lastBody), `"event":"all.limited"`) {
		t.Fatalf("hook1 payload missing all.limited: %s", lastBody)
	}
	if got := hdr.Get("X-Webhook-Secret"); got != "mysecret" {
		t.Fatalf("X-Webhook-Secret = %q, want mysecret", got)
	}
	if got := hdr.Get("User-Agent"); got != "goproxy/1.0" {
		t.Fatalf("User-Agent = %q, want goproxy/1.0", got)
	}

	// (b) A normal successful chat (un-limit first) must not grow the hook
	// count. A request.done event must never fire the notifier at all (the
	// 10s debounce would also suppress a same-type retry).
	unlimitAccount(fs.reg, "acct-a")
	okResp := chatWithToken(t, fs.proxyTS.URL, "",
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"fine"}]}`)
	if b := chatBody(t, okResp); okResp.StatusCode != 200 {
		t.Fatalf("normal chat status = %d: %s", okResp.StatusCode, b)
	}
	// Barrier instead of a sleep: the bus delivers in order and the notifier
	// judges events in order, so once a sentinel all.limited (which must fire)
	// is posted, the normal chat's events have been judged and must not have
	// added a post.
	fs.bus.Publish(proxy.Event{Type: proxy.EventAllLimited, AccountID: "sentinel"})
	waitForHook(t, hook1, n+1)
	if n2, _, _ := hook1.snapshot(); n2 != n+1 {
		t.Fatalf("hook count on a normal chat: %d → %d (want only the sentinel, %d)", n, n2, n+1)
	}

	// (c) Rebuild to hook2 via PUT /api/settings (full settings body). The
	// admin rebuilds the notifier from the live config on settings PUT.
	hook2 := &hookServer{}
	hook2Srv := httptest.NewServer(hook2.handler())
	t.Cleanup(hook2Srv.Close)

	st := fs.live.Get().Settings
	st.WebhookURL = hook2Srv.URL
	st.WebhookSecret = "secret2"
	st.WebhookEvents = []string{"all.limited"}
	putResp := fs.authReq(t, http.MethodPut, "/api/settings", st)
	if b := readBody(t, putResp); putResp.StatusCode != 200 {
		t.Fatalf("PUT /api/settings: %d %s", putResp.StatusCode, b)
	}

	// Re-trigger all.limited → hook2 receives it (>= 1; the notifier was
	// rebuilt so the debounce state is fresh).
	limitAccount(fs.reg, "acct-a")
	chatResp = chatWithToken(t, fs.proxyTS.URL, "",
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"limited again"}]}`)
	_ = chatBody(t, chatResp)
	waitForHook(t, hook2, 1)
	n2, lastBody2, hdr2 := hook2.snapshot()
	if n2 < 1 {
		t.Fatalf("hook2 got %d POSTs, want >= 1", n2)
	}
	if !strings.Contains(string(lastBody2), `"event":"all.limited"`) {
		t.Fatalf("hook2 payload missing all.limited: %s", lastBody2)
	}
	if got := hdr2.Get("X-Webhook-Secret"); got != "secret2" {
		t.Fatalf("hook2 X-Webhook-Secret = %q, want secret2", got)
	}

	// (d) /api/state ships webhookSecretSet + URL but never the secret value.
	stateResp := fs.authReq(t, http.MethodGet, "/api/state", nil)
	stateBody := readBody(t, stateResp)
	if !strings.Contains(stateBody, `"webhookSecretSet":true`) {
		t.Fatalf("state missing webhookSecretSet:true: %.300s", stateBody)
	}
	if strings.Contains(stateBody, "mysecret") || strings.Contains(stateBody, "secret2") {
		t.Fatalf("state leaked the webhook secret: %.300s", stateBody)
	}
}
