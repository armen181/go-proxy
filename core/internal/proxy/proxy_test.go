package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/aging"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/users"
	"github.com/goproxy/goproxy-core/internal/vision"
)

// zenMock is the deterministic fake Zen server for the integration test.
type zenMock struct {
	t       *testing.T
	usageBy map[string]string // key → usage JSON
	// modelsFixture names a file under core/testdata served at /v1/models.
	// Empty means models.json.
	modelsFixture string
	// chatBy maps key → chat endpoint behavior: status + body.
	chatBy map[string]zenResult
	mu     sync.Mutex
	calls  map[string]int // endpoint+key → call count
	// capturedAuth records the auth header used for each inference call.
	capturedAuth map[string][]string
	// bodies records the last request body per endpoint (for upstream
	// verification, e.g. M4 redaction must not touch the forwarded body).
	bodies map[string][]byte
}

type zenResult struct {
	status int
	body   string
	// headers added to error responses
	extraHeaders map[string]string
}

const successBody = `{"id":"chatcmpl-test","object":"chat.completion","model":"deepseek-v4-flash","choices":[{"index":0,"message":{"role":"assistant","content":"hello from zen"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`

const usageOK = `{"usage":{"rolling":{"status":"ok","percent":0,"resetsAt":"2026-08-16T19:19:12.330Z"},"weekly":{"status":"ok","percent":0,"resetsAt":"2026-08-17T00:00:00.330Z"},"monthly":{"status":"ok","percent":12,"resetsAt":"2026-08-25T12:53:38.330Z"}}}`

const usageLimited = `{"usage":{"rolling":{"status":"ok","percent":0,"resetsAt":"2026-08-16T19:19:12.330Z"},"weekly":{"status":"ok","percent":0,"resetsAt":"2026-08-17T00:00:00.330Z"},"monthly":{"status":"rate-limited","percent":100,"resetsAt":"2026-08-25T12:53:38.330Z"}}}`

// golimitBody is the scrubbed fixture (testdata/golimit.json).
const golimitBody = `{"type":"error","error":{"type":"GoUsageLimitError","message":"Monthly usage limit reached.","metadata":null},"metadata":{"workspace":"wrk_XXX","limitName":"monthly"}}`

func newZenMock(t *testing.T) *zenMock {
	return &zenMock{
		t:            t,
		usageBy:      map[string]string{},
		chatBy:       map[string]zenResult{},
		calls:        map[string]int{},
		capturedAuth: map[string][]string{},
		bodies:       map[string][]byte{},
	}
}

func (z *zenMock) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		name := z.modelsFixture
		if name == "" {
			name = "models.json"
		}
		data, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
		if err != nil {
			z.t.Fatalf("read models fixture: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	})
	mux.HandleFunc("/v1/usage", func(w http.ResponseWriter, r *http.Request) {
		key := bearer(r.Header.Get("Authorization"))
		body, ok := z.usageBy[key]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"type":"AuthError","message":"Missing API key."}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		key := ""
		if r.URL.Path == "/v1/messages" {
			key = r.Header.Get("x-api-key")
		} else {
			key = bearer(r.Header.Get("Authorization"))
		}
		z.mu.Lock()
		z.capturedAuth[r.URL.Path] = append(z.capturedAuth[r.URL.Path], key)
		z.mu.Unlock()
		res, ok := z.chatBy[key]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"type":"AuthError","message":"Missing API key."}}`))
			return
		}
		for k, v := range res.extraHeaders {
			w.Header().Set(k, v)
		}
		z.recordCall(r.URL.Path + ":" + key)
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			z.mu.Lock()
			z.bodies[r.URL.Path] = b
			z.mu.Unlock()
		}
		w.WriteHeader(res.status)
		w.Header().Set("Content-Type", "text/plain;charset=UTF-8")
		_, _ = w.Write([]byte(res.body))
	})
	return mux
}

func (z *zenMock) recordCall(name string) {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.calls[name]++
}

func (z *zenMock) callsFor(name string) int {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.calls[name]
}

// lastBody returns the most recently captured request body for an endpoint
// path ("" when none). Guarded by the mock's mutex.
func (z *zenMock) lastBody(path string) string {
	z.mu.Lock()
	defer z.mu.Unlock()
	return string(z.bodies[path])
}

func bearer(h string) string {
	if strings.HasPrefix(strings.ToLower(h), "bearer ") {
		return strings.TrimSpace(h[len("bearer "):])
	}
	return ""
}

// buildProxy assembles a full proxy stack against the mock (mirrors the
// daemon wiring). It starts the mock Zen server itself.
func buildProxy(t *testing.T, z *zenMock, accts []config.Account, rules []config.RoutingRule, settings config.Settings) (*Server, *accounts.Registry, *store.Store, *EventBus) {
	t.Helper()
	zenSrv := httptest.NewServer(z.handler())
	t.Cleanup(zenSrv.Close)
	client := upstream.NewWithClient(zenSrv.URL, &http.Client{})
	cfg := config.New()
	cfg.Accounts = accts
	cfg.Routing = rules
	cfg.Settings = settings
	live := config.NewLiveConfig(cfg)

	reg := accounts.NewRegistry(client, nil)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	reg.SetOnChange(func() {
		c := live.Get()
		rtr.Rebuild(reg, c.Routing, c.Settings.SwitchThreshold)
	})

	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	bus := NewEventBus()
	srv := New(Options{
		Accounts: reg,
		Router:   rtr,
		Client:   client,
		Store:    st,
		Bus:      bus,
		Live:     live.Get,
	})
	return srv, reg, st, bus
}

// setupServer starts a httptest server around the proxy handler.
func setupServer(t *testing.T, srv *Server) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func doChat(t *testing.T, url, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer incoming-client-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	return resp
}

// TestIntegrationTransparentFailover is the most important test: account A
// returns GoUsageLimitError, account B succeeds — the proxy must transparently
// retry on B and mark A's cooldown.
func TestIntegrationTransparentFailover(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.usageBy["sk-b"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 429, body: golimitBody, extraHeaders: map[string]string{"Retry-After": "772461"}}
	z.chatBy["sk-b"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
		{ID: "acct-b", Name: "B", Key: "sk-b", Enabled: true},
	}
	srv, reg, _, bus := buildProxy(t, z, accts, nil, config.DefaultSettings())
	ts := setupServer(t, srv)

	// Subscribe to events.
	events, cancel := bus.Subscribe()
	defer cancel()

	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200 (transparent failover): %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "hello from zen") {
		t.Fatalf("response from B not streamed: %s", body)
	}

	// Account A must be in cooldown until ~retry-after, window rate-limited.
	a, ok := reg.Get("acct-a")
	if !ok {
		t.Fatalf("acct-a missing")
	}
	if !a.CooldownUntil.After(time.Now().Add(8 * 24 * time.Hour)) {
		t.Fatalf("acct-a cooldownUntil = %v, want ~retry-after (772461s) from now", a.CooldownUntil)
	}
	if a.Quota.Monthly.Status != "rate-limited" || a.Quota.Monthly.Percent != 100 {
		t.Fatalf("acct-a monthly window not marked rate-limited: %+v", a.Quota.Monthly)
	}
	if a.State != quota.StateRateLimited {
		t.Fatalf("acct-a state = %v, want rate-limited", a.State)
	}

	// Both accounts must have been called (A then B).
	if z.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("account A chat calls = %d, want 1", z.callsFor("/v1/chat/completions:sk-a"))
	}
	if z.callsFor("/v1/chat/completions:sk-b") != 1 {
		t.Fatalf("account B chat calls = %d, want 1", z.callsFor("/v1/chat/completions:sk-b"))
	}

	// A second request should pick B directly (A in cooldown) — no A call.
	resp2 := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"again"}]}`)
	_, _ = io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if z.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("A called again despite cooldown: %d", z.callsFor("/v1/chat/completions:sk-a"))
	}

	// request.done SSE event must have been published.
	deadline := time.Now().Add(2 * time.Second)
	gotReqDone := false
	for time.Now().Before(deadline) {
		select {
		case e := <-events:
			if e.Type == EventRequestDone && e.Request != nil && e.Request.AccountID == "acct-b" && e.Request.Status == 200 {
				gotReqDone = true
			}
		default:
			time.Sleep(5 * time.Millisecond)
		}
		if gotReqDone {
			break
		}
	}
	if !gotReqDone {
		t.Fatalf("no request.done event with acct-b/200")
	}

	// Request log must record one outcome per proxied request (the final
	// account after transparent failover).
	recs, err := srv.opts.Store.Log.Recent(10)
	if err != nil {
		t.Fatalf("request log: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("request log len = %d, want 2", len(recs))
	}
	if recs[0].AccountID != "acct-b" || recs[0].Status != 200 {
		t.Fatalf("request log missing B's 200: %+v", recs[0])
	}
	if recs[1].AccountID != "acct-b" || recs[1].Status != 200 {
		t.Fatalf("request log missing second request: %+v", recs[1])
	}
}

// TestIntegrationAllLimitedPassesErrorThrough verifies that when every
// account is hard-limited by the upstream chat endpoint, the final
// GoUsageLimitError (with retry-after) reaches opencode unchanged.
func TestIntegrationAllLimitedPassesErrorThrough(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageLimited
	z.usageBy["sk-b"] = usageLimited
	z.chatBy["sk-a"] = zenResult{status: 429, body: golimitBody, extraHeaders: map[string]string{"Retry-After": "772461"}}
	z.chatBy["sk-b"] = zenResult{status: 429, body: golimitBody, extraHeaders: map[string]string{"Retry-After": "772461"}}

	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
		{ID: "acct-b", Name: "B", Key: "sk-b", Enabled: true},
	}
	srv, reg, _, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())
	ts := setupServer(t, srv)

	// Both accounts are rate-limited in the usage API → router must
	// synthesize 429 without any upstream chat call. Apply usage so the
	// router sees the hard-limited windows (mirrors a poll result).
	limited := quota.Usage{Monthly: quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: time.Now().Add(9 * 24 * time.Hour)}}
	reg.ApplyUsage("acct-a", limited)
	reg.ApplyUsage("acct-b", limited)

	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 429 {
		t.Fatalf("status = %d, want 429", resp.StatusCode)
	}
	if ra := resp.Header.Get("Retry-After"); ra == "" {
		t.Fatalf("retry-after missing on synthesized error")
	}
	if !strings.Contains(string(body), "GoUsageLimitError") {
		t.Fatalf("body missing GoUsageLimitError: %s", body)
	}
	if z.callsFor("/v1/chat/completions:sk-a") != 0 || z.callsFor("/v1/chat/completions:sk-b") != 0 {
		t.Fatalf("chat endpoint should not have been called when all accounts are rate-limited")
	}
	_ = srv
}

// TestIntegrationBudgetExceeded verifies the per-user monthly budget
// enforcement: a user whose accumulated estimated spend already meets their
// monthly budget is rejected with 429 before any routing/upstream call, and
// the blocked request is recorded in the log.
func TestIntegrationBudgetExceeded(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, st, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())

	// Wire a users registry with one budgeted user.
	userReg := users.NewRegistry()
	userReg.ApplyConfig(&config.Config{Users: []config.User{{
		ID: "u1", Name: "Budgeted", TokenHash: users.HashToken("budget-token"),
		Enabled: true, MonthlyBudget: 10.0,
	}}})
	srv.opts.Users = userReg

	// Seed the request log with spend for u1 in the current month (at the cap).
	if err := st.Log.Append(store.RequestRecord{
		Time: time.Now().Add(-time.Hour), Model: "deepseek-v4-flash", UserID: "u1",
		UserName: "Budgeted", Status: 200, EstimatedCost: 10.0,
	}); err != nil {
		t.Fatalf("seed log: %v", err)
	}

	ts := setupServer(t, srv)

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer budget-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "user monthly budget exceeded") {
		t.Fatalf("body missing budget message: %s", body)
	}
	// No upstream call happened (blocked before routing).
	if z.callsFor("/v1/chat/completions:sk-a") != 0 {
		t.Fatalf("upstream called despite budget block")
	}

	// The blocked request is recorded (429 + error). Recent returns newest
	// first, so the blocked request is the first entry.
	recs, err := st.Log.Recent(0)
	if err != nil {
		t.Fatalf("request log: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("request log len = %d, want 2 (seed + blocked)", len(recs))
	}
	blocked := recs[0]
	if blocked.Status != http.StatusTooManyRequests || blocked.Error != "user monthly budget exceeded" {
		t.Fatalf("blocked record wrong: %+v", blocked)
	}
	if blocked.UserID != "u1" {
		t.Fatalf("blocked record user = %q, want u1", blocked.UserID)
	}
}

// TestIntegrationBudgetNotReached verifies a user under their budget is not
// blocked (spend below the cap still routes normally).
func TestIntegrationBudgetNotReached(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, st, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())

	userReg := users.NewRegistry()
	userReg.ApplyConfig(&config.Config{Users: []config.User{{
		ID: "u1", Name: "Budgeted", TokenHash: users.HashToken("budget-token"),
		Enabled: true, MonthlyBudget: 100.0,
	}}})
	srv.opts.Users = userReg

	// Spend below the cap.
	if err := st.Log.Append(store.RequestRecord{
		Time: time.Now().Add(-time.Hour), Model: "deepseek-v4-flash", UserID: "u1",
		UserName: "Budgeted", Status: 200, EstimatedCost: 5.0,
	}); err != nil {
		t.Fatalf("seed log: %v", err)
	}

	ts := setupServer(t, srv)

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer budget-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if z.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("upstream not called for under-budget user")
	}

	// The served request recorded an estimated cost from its tokens.
	recs, err := st.Log.Recent(0)
	if err != nil {
		t.Fatalf("request log: %v", err)
	}
	last := recs[len(recs)-1]
	if last.Status != 200 || last.EstimatedCost <= 0 {
		t.Fatalf("served record missing cost: %+v", last)
	}
}

// TestIntegrationRateLimit verifies the per-user requests-per-minute
// enforcement: a user with RPM=1 is served on the first request and rejected
// with 429 + Retry-After on the second, with no upstream call for the blocked
// request.
func TestIntegrationRateLimit(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, st, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())

	userReg := users.NewRegistry()
	userReg.ApplyConfig(&config.Config{Users: []config.User{{
		ID: "u1", Name: "Limited", TokenHash: users.HashToken("limit-token"),
		Enabled: true, RPM: 1,
	}}})
	srv.opts.Users = userReg

	ts := setupServer(t, srv)

	do := func() *http.Response {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer limit-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("proxy request: %v", err)
		}
		return resp
	}

	// First request: within the limit → 200.
	resp := do()
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("first status = %d, want 200: %s", resp.StatusCode, body)
	}
	if z.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("upstream calls = %d, want 1 for the allowed request", z.callsFor("/v1/chat/completions:sk-a"))
	}

	// Second request: over the limit → 429, Retry-After set, no upstream call.
	resp = do()
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, want 429: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "RateLimitExceededError") {
		t.Fatalf("body missing RateLimitExceededError: %s", body)
	}
	if !strings.Contains(string(body), "user rate limit exceeded") {
		t.Fatalf("body missing rate-limit message: %s", body)
	}
	if ra := resp.Header.Get("Retry-After"); ra == "" {
		t.Fatalf("retry-after header missing on 429")
	}
	if z.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("upstream called despite rate-limit block: %d", z.callsFor("/v1/chat/completions:sk-a"))
	}

	// The blocked request is recorded (429 + error, attributed to u1).
	recs, err := st.Log.Recent(0)
	if err != nil {
		t.Fatalf("request log: %v", err)
	}
	blocked := recs[0]
	if blocked.Status != http.StatusTooManyRequests {
		t.Fatalf("blocked record status = %d, want 429", blocked.Status)
	}
	if blocked.UserID != "u1" {
		t.Fatalf("blocked record user = %q, want u1", blocked.UserID)
	}
	if !strings.Contains(blocked.Error, "user rate limit exceeded") {
		t.Fatalf("blocked record error = %q", blocked.Error)
	}
}

// TestIntegrationModelsServed verifies the model catalog passes through.
func TestIntegrationModelsServed(t *testing.T) {
	z := newZenMock(t)
	srv, _, _, _ := buildProxy(t, z, nil, nil, config.DefaultSettings())
	ts := setupServer(t, srv)

	resp, err := http.Get(ts.URL + "/v1/models")
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var list struct {
		Data []upstream.Model `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(list.Data) < 20 {
		t.Fatalf("model count = %d, want >= 20", len(list.Data))
	}
}

// TestIntegrationProxyToken verifies optional proxy.token enforcement.
func TestIntegrationProxyToken(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	settings := config.DefaultSettings()
	settings.ProxyToken = "proxy-secret"
	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, _, _ := buildProxy(t, z, accts, nil, settings)
	ts := setupServer(t, srv)

	// Wrong token → 401.
	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[]}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("wrong token: status = %d (%s)", resp.StatusCode, body)
	}
	if z.callsFor("/v1/chat/completions:sk-a") != 0 {
		t.Fatalf("upstream called despite auth failure")
	}

	// Correct token → 200.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4-flash","messages":[]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer proxy-secret")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	_, _ = io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Fatalf("correct token: status = %d", resp2.StatusCode)
	}
}

// TestIntegrationMessagesAuthStyle verifies x-api-key auth for /v1/messages
// (Bearer would be rejected upstream).
func TestIntegrationMessagesAuthStyle(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":4,"output_tokens":2}}`}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, _, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())
	ts := setupServer(t, srv)

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/messages", strings.NewReader(`{"model":"minimax-m3","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer whatever")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	// The mock captured the auth header it received: must be x-api-key, not Bearer.
	z.mu.Lock()
	auths := append([]string(nil), z.capturedAuth["/v1/messages"]...)
	z.mu.Unlock()
	if len(auths) == 0 || auths[0] != "sk-a" {
		t.Fatalf("messages auth captured = %v, want sk-a via x-api-key", auths)
	}
	// Also confirm the bearer token never leaked (mock would have 401'd on Bearer).
}

// TestIntegrationStreamingSSE verifies SSE bodies pass through unchanged and
// are flushed (content-type preserved).
func TestIntegrationStreamingSSE(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	sse := "data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"lo\"}}]}\n\ndata: [DONE]\n\n"
	z.chatBy["sk-a"] = zenResult{status: 200, body: sse, extraHeaders: map[string]string{"Content-Type": "text/event-stream"}}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, _, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[],"stream":true}`)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("content-type = %q, want text/event-stream", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != sse {
		t.Fatalf("SSE body changed:\n got %q\nwant %q", body, sse)
	}
}

// TestIntegrationHealthz verifies /healthz.
func TestIntegrationHealthz(t *testing.T) {
	z := newZenMock(t)
	srv, _, _, _ := buildProxy(t, z, nil, nil, config.DefaultSettings())
	ts := setupServer(t, srv)
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("healthz status = %d", resp.StatusCode)
	}
	var hz map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&hz); err != nil {
		t.Fatalf("decode healthz: %v", err)
	}
	if hz["status"] != "ok" {
		t.Fatalf("healthz status field = %v", hz["status"])
	}
}

// TestIntegrationAuthErrorFailover: account A 401s mid-selection → marked
// invalid → request succeeds on B.
func TestIntegrationAuthErrorFailover(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.usageBy["sk-b"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 401, body: `{"error":{"type":"AuthError","message":"Missing API key."}}`}
	z.chatBy["sk-b"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
		{ID: "acct-b", Name: "B", Key: "sk-b", Enabled: true},
	}
	srv, reg, _, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, body)
	}
	a, _ := reg.Get("acct-a")
	if !a.Invalid {
		t.Fatalf("acct-a not marked invalid")
	}
}

// TestIntegrationPinnedChainOrder verifies routing rules are honored end to
// end (pin: chain [b, a]; both healthy → b first).
func TestIntegrationPinnedChainOrder(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.usageBy["sk-b"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
	z.chatBy["sk-b"] = zenResult{status: 200, body: successBody}

	rules := []config.RoutingRule{{Model: "kimi-k3", Chain: []string{"acct-b", "acct-a"}}}
	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
		{ID: "acct-b", Name: "B", Key: "sk-b", Enabled: true},
	}
	srv, _, _, _ := buildProxy(t, z, accts, rules, config.DefaultSettings())
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"kimi-k3","messages":[]}`)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if z.callsFor("/v1/chat/completions:sk-b") != 1 {
		t.Fatalf("pinned chain: B should be first")
	}
	if z.callsFor("/v1/chat/completions:sk-a") != 0 {
		t.Fatalf("pinned chain: A should not be called")
	}
}

// TestIntegrationBodyCap verifies the 32MB body cap.
func TestIntegrationBodyCap(t *testing.T) {
	z := newZenMock(t)
	srv, _, _, _ := buildProxy(t, z, nil, nil, config.DefaultSettings())
	ts := setupServer(t, srv)

	big := bytes.Repeat([]byte("x"), MaxBodyBytes+100)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", bytes.NewReader(big))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
}

// TestEventBusFanout covers the SSE fan-out mechanics: all subscribers
// receive events; slow subscribers don't block.
func TestEventBusFanout(t *testing.T) {
	bus := NewEventBus()
	ch1, c1 := bus.Subscribe()
	ch2, c2 := bus.Subscribe()
	defer c1()
	defer c2()

	bus.Publish(Event{Type: EventRequestDone})
	if bus.Subscribers() != 2 {
		t.Fatalf("subscribers = %d, want 2", bus.Subscribers())
	}
	select {
	case e := <-ch1:
		if e.Type != EventRequestDone {
			t.Fatalf("event type = %q", e.Type)
		}
	case <-time.After(time.Second):
		t.Fatalf("ch1 got no event")
	}
	select {
	case <-ch2:
	case <-time.After(time.Second):
		t.Fatalf("ch2 got no event")
	}

	c1()
	if bus.Subscribers() != 1 {
		t.Fatalf("subscribers after cancel = %d, want 1", bus.Subscribers())
	}
}

// TestIntegrationModelAccessDenied verifies the per-user model access control:
// a user whose denied list blocks the requested model gets 403 before any
// routing/upstream call, with a ModelAccessDeniedError JSON body.
func TestIntegrationModelAccessDenied(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, st, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())

	userReg := users.NewRegistry()
	userReg.ApplyConfig(&config.Config{Users: []config.User{{
		ID: "u1", Name: "Denied", TokenHash: users.HashToken("deny-token"),
		Enabled: true, DeniedModels: []string{"deepseek-v4-flash"},
	}}})
	srv.opts.Users = userReg

	ts := setupServer(t, srv)

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer deny-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "ModelAccessDeniedError") {
		t.Fatalf("body missing ModelAccessDeniedError: %s", body)
	}
	if !strings.Contains(string(body), "model not allowed for this user") {
		t.Fatalf("body missing denial message: %s", body)
	}
	// No upstream call happened (blocked before routing).
	if z.callsFor("/v1/chat/completions:sk-a") != 0 {
		t.Fatalf("upstream called despite model-access block")
	}

	// The blocked request is recorded (403 + error, attributed to u1).
	recs, err := st.Log.Recent(0)
	if err != nil {
		t.Fatalf("request log: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("request log len = %d, want 1", len(recs))
	}
	if recs[0].Status != http.StatusForbidden || recs[0].Error != "model not allowed for this user" {
		t.Fatalf("blocked record wrong: %+v", recs[0])
	}
	if recs[0].UserID != "u1" {
		t.Fatalf("blocked record user = %q, want u1", recs[0].UserID)
	}
}

// TestIntegrationModelAccessAllowed verifies a user on the allowed list routes
// normally (200), and an allowed list that does not cover the model yields 403.
func TestIntegrationModelAccessAllowed(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, _, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())

	userReg := users.NewRegistry()
	userReg.ApplyConfig(&config.Config{Users: []config.User{{
		ID: "u1", Name: "Only", TokenHash: users.HashToken("only-token"),
		Enabled: true, AllowedModels: []string{"deepseek-v4-flash"},
	}}})
	srv.opts.Users = userReg

	ts := setupServer(t, srv)

	do := func(model string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer only-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("proxy request: %v", err)
		}
		return resp
	}

	// Allowed model → 200 and upstream called.
	resp := do("deepseek-v4-flash")
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("allowed model status = %d, want 200", resp.StatusCode)
	}
	if z.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("upstream calls = %d, want 1 for the allowed request", z.callsFor("/v1/chat/completions:sk-a"))
	}

	// Not-on-the-list model → 403, no additional upstream call.
	resp = do("gpt-5.6-luna")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unlisted model status = %d, want 403: %s", resp.StatusCode, body)
	}
	if z.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("upstream called for unlisted model: %d", z.callsFor("/v1/chat/completions:sk-a"))
	}
}

// TestIntegrationModelAccessUnknownUser verifies requests without a matching
// (enabled) user token route normally — model access control only applies to
// attributed users.
// With an enabled API user the proxy requires auth (S1/S6): a request with no
// user key is refused before routing and never reaches the upstream.
func TestIntegrationModelAccessUnknownUser(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, _, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())

	// A user with an allowed list, but the request uses no matching token.
	userReg := users.NewRegistry()
	userReg.ApplyConfig(&config.Config{Users: []config.User{{
		ID: "u1", Name: "Restricted", TokenHash: users.HashToken("restricted-token"),
		Enabled: true, AllowedModels: []string{"deepseek-v4-flash"},
	}}})
	srv.opts.Users = userReg

	ts := setupServer(t, srv)
	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unattributed request status = %d, want 401 (auth required)", resp.StatusCode)
	}
	if z.callsFor("/v1/chat/completions:sk-a") != 0 {
		t.Fatalf("upstream called for an unauthenticated request")
	}
}

// settingsWithCache returns DefaultSettings with the response cache enabled
// and a small size cap (test isolation between cache-enabled cases).
func settingsWithCache() config.Settings {
	s := config.DefaultSettings()
	s.ResponseCache = true
	s.ResponseCacheMaxMB = 1
	return s
}

// TestIntegrationCacheNonStreamingHit verifies M1 end to end: a non-streaming
// request is served upstream the first time (1 call), the response is cached,
// and the identical second request is served from the cache (0 extra calls,
// status 200, CacheHit=true in the request log, zero tokens).
func TestIntegrationCacheNonStreamingHit(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody, extraHeaders: map[string]string{"Content-Type": "application/json"}}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, st, _ := buildProxy(t, z, accts, nil, settingsWithCache())
	ts := setupServer(t, srv)

	reqBody := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`

	// First request: upstream.
	resp := doChat(t, ts.URL, reqBody)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("first status = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "hello from zen") {
		t.Fatalf("first response missing upstream body: %s", body)
	}
	if z.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("first request upstream calls = %d, want 1", z.callsFor("/v1/chat/completions:sk-a"))
	}

	// Second (identical) request: served from cache, no upstream call.
	resp2 := doChat(t, ts.URL, reqBody)
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Fatalf("second status = %d: %s", resp2.StatusCode, body2)
	}
	if string(body2) != string(body) {
		t.Fatalf("cached response differs from upstream: %q vs %q", body2, body)
	}
	if h := resp2.Header.Get("X-GoProxy-Cache"); h != "hit" {
		t.Fatalf("X-GoProxy-Cache = %q, want hit", h)
	}
	if z.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("cache hit still called upstream: %d calls", z.callsFor("/v1/chat/completions:sk-a"))
	}

	// Request log: first = upstream (tokens), second = cache hit (no tokens).
	recs, err := st.Log.Recent(0)
	if err != nil {
		t.Fatalf("request log: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("request log len = %d, want 2", len(recs))
	}
	hit := recs[0]
	if !hit.CacheHit {
		t.Fatalf("second record not marked CacheHit: %+v", hit)
	}
	if hit.Status != 200 || hit.Error != "" {
		t.Fatalf("cache hit record wrong: %+v", hit)
	}
	if hit.Tokens != (store.Tokens{}) {
		t.Fatalf("cache hit must have zero tokens: %+v", hit.Tokens)
	}
	miss := recs[1]
	if miss.CacheHit {
		t.Fatalf("first record marked CacheHit: %+v", miss)
	}
	if miss.Status != 200 {
		t.Fatalf("first record status = %d, want 200", miss.Status)
	}
}

// TestIntegrationCacheStreamingNeverCached verifies streaming requests always
// hit upstream — the streaming path is untouched (M1 safety rule).
func TestIntegrationCacheStreamingNeverCached(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	sse := "data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\ndata: [DONE]\n\n"
	z.chatBy["sk-a"] = zenResult{status: 200, body: sse, extraHeaders: map[string]string{"Content-Type": "text/event-stream"}}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, _, _ := buildProxy(t, z, accts, nil, settingsWithCache())
	ts := setupServer(t, srv)

	reqBody := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`
	resp := doChat(t, ts.URL, reqBody)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("first stream status = %d", resp.StatusCode)
	}
	resp = doChat(t, ts.URL, reqBody)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("second stream status = %d", resp.StatusCode)
	}
	if z.callsFor("/v1/chat/completions:sk-a") != 2 {
		t.Fatalf("streaming requests must never be cached: %d upstream calls, want 2", z.callsFor("/v1/chat/completions:sk-a"))
	}
}

// TestIntegrationCacheToolCallsNeverCached verifies a non-streaming 200 JSON
// response carrying tool_calls is excluded from the M1 cache: the second
// identical request must hit upstream again instead of being replayed.
func TestIntegrationCacheToolCallsNeverCached(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	toolBody := `{"id":"chatcmpl-tool","object":"chat.completion","model":"deepseek-v4-flash","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Berlin\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
	z.chatBy["sk-a"] = zenResult{status: 200, body: toolBody, extraHeaders: map[string]string{"Content-Type": "application/json"}}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, _, _ := buildProxy(t, z, accts, nil, settingsWithCache())
	ts := setupServer(t, srv)

	reqBody := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"weather in Berlin"}],"stream":false}`

	// Both identical requests must reach upstream — the tool-call response
	// must never be cached.
	for i := 0; i < 2; i++ {
		resp := doChat(t, ts.URL, reqBody)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("request %d status = %d: %s", i+1, resp.StatusCode, body)
		}
		if h := resp.Header.Get("X-GoProxy-Cache"); h == "hit" {
			t.Fatalf("request %d served from cache, want upstream", i+1)
		}
	}
	if z.callsFor("/v1/chat/completions:sk-a") != 2 {
		t.Fatalf("tool-call response must never be cached: %d upstream calls, want 2", z.callsFor("/v1/chat/completions:sk-a"))
	}
}

// TestIntegrationCacheDisabledNeverCached verifies the cache is off by default:
// identical non-streaming requests both hit upstream.
func TestIntegrationCacheDisabledNeverCached(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, _, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())
	ts := setupServer(t, srv)

	reqBody := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`
	resp := doChat(t, ts.URL, reqBody)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	resp = doChat(t, ts.URL, reqBody)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if z.callsFor("/v1/chat/completions:sk-a") != 2 {
		t.Fatalf("cache disabled must forward every request: %d upstream calls, want 2", z.callsFor("/v1/chat/completions:sk-a"))
	}
	if resp.Header.Get("X-GoProxy-Cache") == "hit" {
		t.Fatalf("cache disabled served a cached response")
	}
}

// TestIntegrationVisionBridgeStripOff verifies Phase A end to end: with a
// text-only model carrying an image part and the bridge OFF, the proxy strips
// the image into a "[Image ... could not be read" text part BEFORE forwarding
// — the upstream must never receive an image_url part (no raw 400), and the
// stripped body survives the retry/failover machinery unchanged.
func TestIntegrationVisionBridgeStripOff(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, st, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())
	// Wire a bridge that is OFF (zero-value Bridge: disabled, no capability).
	srv.opts.Vision = &vision.Bridge{}
	ts := setupServer(t, srv)

	reqBody := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":[
		{"type":"text","text":"what is this?"},
		{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}
	]}]}`

	resp := doChat(t, ts.URL, reqBody)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, body)
	}

	// The upstream body must have the placeholder and NO image part.
	upstreamBody := z.lastBody("/v1/chat/completions")
	if !strings.Contains(upstreamBody, "[Image 1 could not be read: vision bridge is off]") {
		t.Fatalf("upstream body missing strip placeholder: %s", upstreamBody)
	}
	if strings.Contains(upstreamBody, "image_url") {
		t.Fatalf("upstream body still carries image_url: %s", upstreamBody)
	}
	if !strings.Contains(upstreamBody, "what is this?") {
		t.Fatalf("leading text part lost upstream: %s", upstreamBody)
	}

	// The request log carries the (zero-valued) vision fields for Phase A.
	recs, err := st.Log.Recent(1)
	if err != nil {
		t.Fatalf("request log: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("request log len = %d, want 1", len(recs))
	}
	if recs[0].VisionReads != 0 || recs[0].VisionEngine != "" {
		t.Fatalf("Phase A record must have zero vision fields: %+v", recs[0])
	}
}

// TestIntegrationVisionBridgeNoImagePassthrough verifies a text-only request
// with the bridge wired passes through byte-identical (no re-encode drift):
// the upstream must receive exactly the same JSON the client sent.
func TestIntegrationVisionBridgeNoImagePassthrough(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, _, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())
	srv.opts.Vision = &vision.Bridge{Capability: func(string) bool { return false }}
	ts := setupServer(t, srv)

	reqBody := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`
	resp := doChat(t, ts.URL, reqBody)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	// extractModel rewrites only the model when a prefix is present; this
	// bare id is untouched, so the forwarded body must equal the input.
	if got := z.lastBody("/v1/chat/completions"); got != reqBody {
		t.Fatalf("no-image body changed upstream:\n got %s\nwant %s", got, reqBody)
	}
}

// visionReadBody renders a text-only chat body with an image part.
func visionReadBody() string {
	return `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":[{"type":"text","text":"what is this?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}],"stream":false}`
}

// TestIntegrationVisionBridgeReadsAsRecords verifies R6.3 end to end: a
// bridged turn produces the main request record PLUS one synthetic request
// record per vision-engine read in the store log. The engine record carries
// the engine's model/account (not the main model), replayed:false, and the
// same user attribution as the main request. The vision engine call itself
// hits the same upstream mock with the engine's account key.
func TestIntegrationVisionBridgeReadsAsRecords(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.usageBy["sk-vision"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
	// The vision engine returns a conforming evidence transcript.
	z.chatBy["sk-vision"] = zenResult{status: 200, body: `{"choices":[{"message":{"content":"## Summary\nchart\n## Identification\nbar chart\n## Text\n(no text)\n## Layout\n- chart, center\n## Data\nA: 1\n## Uncertain\n(nothing)"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`}

	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
		// The vision engine account (named with the vision model so the
		// auto-resolver picks it).
		{ID: "acct-vision", Name: "gpt-5.6-luna", Key: "sk-vision", Enabled: true, Provider: config.ProviderOpenCode},
	}
	srv, _, st, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())
	// Wire an auto-resolving bridge: engine account = acct-vision.
	srv.opts.Vision = &vision.Bridge{
		Enabled:    true,
		Capability: func(string) bool { return false }, // text-only target
		Reader:     vision.NewReader(srv.opts.Client, nil, srv.opts.Accounts),
		RankedVision: func() []vision.Engine {
			return []vision.Engine{{AccountID: "acct-vision", Model: "gpt-5.6-luna"}}
		},
	}
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, visionReadBody())
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	// The vision engine must have been called once with the engine account's
	// key; the main upstream call once with acct-a.
	if z.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("main upstream calls = %d, want 1", z.callsFor("/v1/chat/completions:sk-a"))
	}
	if z.callsFor("/v1/chat/completions:sk-vision") != 1 {
		t.Fatalf("vision engine calls = %d, want 1", z.callsFor("/v1/chat/completions:sk-vision"))
	}

	recs, err := st.Log.Recent(10)
	if err != nil {
		t.Fatalf("request log: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("request log len = %d, want 2 (1 main + 1 vision read): %+v", len(recs), recs)
	}
	// Newest first (Recent returns newest-first): find both records.
	var mainRec, visionRec *store.RequestRecord
	for i := range recs {
		if recs[i].Model == "deepseek-v4-flash" {
			mainRec = &recs[i]
		}
		if recs[i].Model == "gpt-5.6-luna" && recs[i].AccountID == "acct-vision" {
			visionRec = &recs[i]
		}
	}
	if mainRec == nil || visionRec == nil {
		t.Fatalf("expected 1 main + 1 vision record, got %d", len(recs))
	}
	if visionRec.Status != 200 {
		t.Fatalf("vision record status = %d, want 200", visionRec.Status)
	}
	if visionRec.ReplayID != "" {
		t.Fatalf("vision record must be replayed:false, got replayId=%q", visionRec.ReplayID)
	}
	if visionRec.Provider != string(config.ProviderOpenCode) {
		t.Fatalf("vision record provider = %q, want opencode", visionRec.Provider)
	}
	if mainRec.VisionReads != 1 || mainRec.VisionEngine != "gpt-5.6-luna" {
		t.Fatalf("main record vision fields = reads:%d engine:%q, want 1/gpt-5.6-luna", mainRec.VisionReads, mainRec.VisionEngine)
	}
}

// TestIntegrationVisionBridgeReadFailsRecords502 verifies a failed vision read
// still produces a synthetic 502 request record (R6.3: status + latency are
// recorded even on failure) while the main request proceeds (the image
// degrades to a placeholder).
func TestIntegrationVisionBridgeReadFailsRecords502(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.usageBy["sk-vision"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
	z.chatBy["sk-vision"] = zenResult{status: 500, body: `{"error":"boom"}`}

	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
		{ID: "acct-vision", Name: "gpt-5.6-luna", Key: "sk-vision", Enabled: true, Provider: config.ProviderOpenCode},
	}
	srv, _, st, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())
	srv.opts.Vision = &vision.Bridge{
		Enabled:    true,
		Capability: func(string) bool { return false },
		Reader:     vision.NewReader(srv.opts.Client, nil, srv.opts.Accounts),
		RankedVision: func() []vision.Engine {
			return []vision.Engine{{AccountID: "acct-vision", Model: "gpt-5.6-luna"}}
		},
	}
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, visionReadBody())
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200 (degraded image, turn proceeds)", resp.StatusCode)
	}
	// The upstream must receive the placeholder, not the raw image.
	upstreamBody := z.lastBody("/v1/chat/completions")
	if strings.Contains(upstreamBody, "image_url") {
		t.Fatalf("upstream body still carries image_url: %s", upstreamBody)
	}

	recs, err := st.Log.Recent(10)
	if err != nil {
		t.Fatalf("request log: %v", err)
	}
	var visionRec *store.RequestRecord
	for i := range recs {
		if recs[i].Model == "gpt-5.6-luna" && recs[i].AccountID == "acct-vision" {
			visionRec = &recs[i]
		}
	}
	if visionRec == nil {
		t.Fatalf("failed vision read must still be recorded, got %d records", len(recs))
	}
	if visionRec.Status != http.StatusBadGateway {
		t.Fatalf("vision record status = %d, want 502", visionRec.Status)
	}
	if visionRec.Error == "" {
		t.Fatalf("failed vision record must carry the error")
	}
}

// agingToolTurn renders a multi-turn tool body: user → assistant tool_calls →
// large tool result → assistant reply. The tool result is > 32 KiB so it
// qualifies for aging when enabled.
func agingToolTurn(toolID, toolName, content string) string {
	big, _ := json.Marshal(content)
	return `{"role":"assistant","tool_calls":[{"id":"` + toolID + `","type":"function","function":{"name":"` + toolName + `","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"` + toolID + `","content":` + string(big) + `}`
}

func agingToolBody() (string, string) {
	big := strings.Repeat("big-tool-output-", 3000) // ~48 KiB
	// Four small filler tool turns follow the target so it sits OUTSIDE the
	// protected frontier window (the last 4 tool messages are always intact).
	filler := ""
	for i := 0; i < 4; i++ {
		id := "call-f" + string(rune('0'+i))
		filler += "," + agingToolTurn(id, "bash", "tiny")
	}
	return `{"model":"deepseek-v4-flash","stream":false,"messages":[` +
			`{"role":"user","content":"run it"},` +
			agingToolTurn("call-1", "bash", big) + filler +
			`,{"role":"assistant","content":"done"}]}`,
		big
}

// TestIntegrationToolResultAging verifies Phase B end to end: with aging
// enabled, a multi-turn tool body is aged before forwarding — the upstream
// receives the receipt (not the original), tool_call_id is preserved, and the
// request log carries toolResultsAged + toolResultBytesSaved. With aging
// disabled the SAME body flows through unaged.
func TestIntegrationToolResultAging(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, st, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())
	// Wire the aging retention state (receipts-only: no originals persisted).
	srv.opts.Aging = aging.NewState("", 0)
	ts := setupServer(t, srv)

	reqBody, big := agingToolBody()

	// Disabled (default): the SAME body reaches upstream unaged.
	resp := doChat(t, ts.URL, reqBody)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("disabled status = %d", resp.StatusCode)
	}
	if got := z.lastBody("/v1/chat/completions"); got != reqBody {
		t.Fatalf("disabled: upstream body changed:\n got %s", got)
	}

	// Enable aging via the live config (settings change without restart).
	lc := config.NewLiveConfig(&config.Config{Settings: func() config.Settings {
		s := config.DefaultSettings()
		s.ToolResultAging = &config.ToolResultAgingSettings{Enabled: true, MinBytes: 32 << 10, Frontier: 4}
		return s
	}()})
	srv.opts.Live = lc.Get

	resp = doChat(t, ts.URL, reqBody)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("enabled status = %d", resp.StatusCode)
	}

	upstreamBody := z.lastBody("/v1/chat/completions")
	if !strings.Contains(upstreamBody, "Older tool result compacted by GoProxy") {
		t.Fatalf("enabled: upstream body missing receipt: %s", upstreamBody)
	}
	// The receipt's previews carry the first/last ~1 KiB of the original, so
	// check the FULL original string is not present (not just a prefix).
	if strings.Contains(upstreamBody, big) {
		t.Fatalf("enabled: upstream body still carries the full original bytes")
	}
	if !strings.Contains(upstreamBody, `"tool_call_id":"call-1"`) {
		t.Fatalf("enabled: tool_call_id lost: %s", upstreamBody)
	}
	if !strings.Contains(upstreamBody, `"content":"done"`) {
		t.Fatalf("enabled: later assistant message lost: %s", upstreamBody)
	}

	// The request log records the aging counters on the aged request.
	recs, err := st.Log.Recent(0)
	if err != nil {
		t.Fatalf("request log: %v", err)
	}
	aged := recs[0]
	if aged.ToolResultsAged != 1 {
		t.Fatalf("aged record toolResultsAged = %d, want 1: %+v", aged.ToolResultsAged, aged)
	}
	if aged.ToolResultBytesSaved <= 0 {
		t.Fatalf("aged record toolResultBytesSaved = %d, want > 0", aged.ToolResultBytesSaved)
	}
	// The unaged (disabled) record has zero aging counters.
	if recs[len(recs)-1].ToolResultsAged != 0 || recs[len(recs)-1].ToolResultBytesSaved != 0 {
		t.Fatalf("disabled record must have zero aging counters: %+v", recs[len(recs)-1])
	}
}

// TestIntegrationToolResultAgingDisabledSetting verifies the three-case
// semantics end to end: an explicit block with Enabled=false (not absent)
// leaves the body untouched.
func TestIntegrationToolResultAgingDisabledSetting(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	settings := config.DefaultSettings()
	settings.ToolResultAging = &config.ToolResultAgingSettings{Enabled: false}
	srv, _, _, _ := buildProxy(t, z, accts, nil, settings)
	// Wire the aging state so the hook is live; the disabled setting must
	// keep the body untouched.
	srv.opts.Aging = aging.NewState("", 0)
	ts := setupServer(t, srv)

	reqBody, _ := agingToolBody()
	resp := doChat(t, ts.URL, reqBody)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got := z.lastBody("/v1/chat/completions"); got != reqBody {
		t.Fatalf("explicit-off: upstream body changed:\n got %s\nwant %s", got, reqBody)
	}
}

// flakyUpstream closes the connection before headers for the first `fails`
// requests, then serves a normal chat completion — simulating transient
// transport resets.
type flakyUpstream struct {
	fails    int32
	attempts atomic.Int32
}

func (f *flakyUpstream) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := f.attempts.Add(1)
		if n <= f.fails {
			hj, ok := w.(http.Hijacker)
			if !ok {
				panic("no hijacker")
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(successBody))
	})
}

// TestTransportRetrySameAccount: transient connection resets before response
// headers are retried on the SAME account (up to twice) instead of burning an
// account switch — the turn succeeds and exactly fails+1 upstream attempts
// were made.
func TestTransportRetrySameAccount(t *testing.T) {
	flaky := &flakyUpstream{fails: 2}
	upSrv := httptest.NewServer(flaky.handler())
	t.Cleanup(upSrv.Close)

	client := upstream.NewWithClient(upSrv.URL, &http.Client{})
	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	cfg := config.New()
	cfg.Accounts = accts
	cfg.Settings = config.DefaultSettings()
	live := config.NewLiveConfig(cfg)
	reg := accounts.NewRegistry(client, nil)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	srv := New(Options{Accounts: reg, Router: rtr, Client: client, Store: st, Bus: NewEventBus(), Live: live.Get})
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200 after transport retries: %s", resp.StatusCode, body)
	}
	if got := flaky.attempts.Load(); got != 3 {
		t.Fatalf("upstream attempts = %d, want 3 (2 resets + 1 success)", got)
	}
}

// TestTransportRetryExhausted: when every attempt resets, the client gets a
// 502 after the bounded retries (3 attempts total, then failure).
func TestTransportRetryExhausted(t *testing.T) {
	flaky := &flakyUpstream{fails: 100}
	upSrv := httptest.NewServer(flaky.handler())
	t.Cleanup(upSrv.Close)

	client := upstream.NewWithClient(upSrv.URL, &http.Client{})
	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	cfg := config.New()
	cfg.Accounts = accts
	cfg.Settings = config.DefaultSettings()
	live := config.NewLiveConfig(cfg)
	reg := accounts.NewRegistry(client, nil)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	srv := New(Options{Accounts: reg, Router: rtr, Client: client, Store: st, Bus: NewEventBus(), Live: live.Get})
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 after exhausted transport retries", resp.StatusCode)
	}
	if got := flaky.attempts.Load(); got != 3 {
		t.Fatalf("upstream attempts = %d, want 3 (initial + 2 retries)", got)
	}
}

// --- OpenCode identity headers (F4) ---

// TestApplyOpenCodeIdentityFillsGaps: the Zen Go edge rejects a request with
// `400 MissingSessionID` unless it carries x-opencode-session. Clients other
// than the opencode CLI (Codex speaks the responses API) send none of the
// x-opencode-* headers, so the proxy must supply them.
func TestApplyOpenCodeIdentityFillsGaps(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "https://example.test/v1/chat/completions", nil)
	applyOpenCodeIdentity(req, []byte(`{"model":"m","messages":[{"role":"user","content":"hello"}]}`))

	for _, h := range []string{"x-opencode-session", "x-opencode-project", "x-opencode-client", "x-opencode-request"} {
		if req.Header.Get(h) == "" {
			t.Fatalf("header %s not filled in", h)
		}
	}
	if !strings.HasPrefix(req.Header.Get("x-opencode-session"), "goproxy-") {
		t.Fatalf("session = %q, want a goproxy- prefix", req.Header.Get("x-opencode-session"))
	}
}

// TestApplyOpenCodeIdentityPreservesClientHeaders: headers the opencode CLI
// sent itself are passed through untouched; only gaps are filled.
func TestApplyOpenCodeIdentityPreservesClientHeaders(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "https://example.test/v1/chat/completions", nil)
	req.Header.Set("x-opencode-session", "sess-from-cli")
	req.Header.Set("x-opencode-project", "my-project")
	req.Header.Set("x-opencode-request", "req-from-cli")
	req.Header.Set("x-opencode-client", "opencode-cli")

	applyOpenCodeIdentity(req, []byte(`{"model":"m"}`))

	for h, want := range map[string]string{
		"x-opencode-session": "sess-from-cli",
		"x-opencode-project": "my-project",
		"x-opencode-request": "req-from-cli",
		"x-opencode-client":  "opencode-cli",
	} {
		if got := req.Header.Get(h); got != want {
			t.Fatalf("%s = %q, want %q", h, got, want)
		}
	}
}

// TestApplyOpenCodeIdentityFillsMissingOnly: a partially-populated request gets
// exactly the missing headers.
func TestApplyOpenCodeIdentityFillsMissingOnly(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "https://example.test/v1/chat/completions", nil)
	req.Header.Set("x-opencode-project", "given")
	applyOpenCodeIdentity(req, []byte(`{"model":"m"}`))
	if got := req.Header.Get("x-opencode-project"); got != "given" {
		t.Fatalf("project = %q, want given", got)
	}
	if req.Header.Get("x-opencode-session") == "" {
		t.Fatal("session not filled")
	}
}

// TestOpenCodeSessionIDStableAcrossTurns: the edge uses the session id for
// prompt-cache routing, so it must stay identical as a conversation grows and
// differ between conversations.
func TestOpenCodeSessionIDStableAcrossTurns(t *testing.T) {
	turn1 := `{"model":"m","messages":[{"role":"user","content":"hello"}]}`
	turn2 := `{"model":"m","messages":[` +
		`{"role":"user","content":"hello"},` +
		`{"role":"assistant","content":"hi"},` +
		`{"role":"user","content":"more"}]}`
	if openCodeSessionID([]byte(turn1)) != openCodeSessionID([]byte(turn2)) {
		t.Fatal("session id changed as the history grew")
	}

	other := `{"model":"m","messages":[{"role":"user","content":"a different conversation"}]}`
	if openCodeSessionID([]byte(turn1)) == openCodeSessionID([]byte(other)) {
		t.Fatal("different conversations share a session id")
	}

	// A different model is a different session too.
	otherModel := `{"model":"other","messages":[{"role":"user","content":"hello"}]}`
	if openCodeSessionID([]byte(turn1)) == openCodeSessionID([]byte(otherModel)) {
		t.Fatal("different models share a session id")
	}

	// Responses shape (input array) is supported.
	if id := openCodeSessionID([]byte(`{"model":"m","input":[{"role":"user","content":"hello"}]}`)); id == "" {
		t.Fatal("responses-shaped body produced no id")
	}
	// Unparseable bodies still yield a usable id.
	if id := openCodeSessionID([]byte("not json at all")); id == "" || !strings.HasPrefix(id, "goproxy-") {
		t.Fatalf("garbage body produced %q", id)
	}
}
