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
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/upstream/upstreamtest"
)

// commandMock is a fake Command Code gateway: /alpha/billing/credits (usage),
// /alpha/generate (streaming NDJSON), and /alpha/whoami.
type commandMock struct {
	t         *testing.T
	usageBy   map[string]string
	streamBy  map[string]commandResult
	mu        sync.Mutex
	calls     map[string]int
	lastAuth  map[string]string // path → auth header
	lastModel map[string]string // path → model from the envelope
}

type commandResult struct {
	status int
	body   string // NDJSON stream
	extra  map[string]string
}

func newCommandMock(t *testing.T) *commandMock {
	return &commandMock{
		t:         t,
		usageBy:   map[string]string{},
		streamBy:  map[string]commandResult{},
		calls:     map[string]int{},
		lastAuth:  map[string]string{},
		lastModel: map[string]string{},
	}
}

func (m *commandMock) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/alpha/billing/credits":
			m.mu.Lock()
			m.lastAuth["credits"] = auth
			key := bearer(auth)
			body, ok := m.usageBy[key]
			m.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"type":"AuthError","message":"UNAUTHORIZED"}}`))
				return
			}
			_, _ = w.Write([]byte(body))
		case "/alpha/generate":
			var gb struct {
				Params struct {
					Model string `json:"model"`
				} `json:"params"`
			}
			_ = json.NewDecoder(r.Body).Decode(&gb)
			m.mu.Lock()
			m.lastAuth["generate"] = auth
			m.lastModel["generate"] = gb.Params.Model
			key := bearer(auth)
			res, ok := m.streamBy[key]
			if ok {
				m.calls["generate:"+key]++
			}
			m.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"type":"AuthError","message":"UNAUTHORIZED"}}`))
				return
			}
			for k, v := range res.extra {
				w.Header().Set(k, v)
			}
			w.WriteHeader(res.status)
			_, _ = w.Write([]byte(res.body))
		case "/alpha/billing/subscriptions":
			// Active GOAT plan → the monthly pool is anchored at $70.
			_, _ = w.Write([]byte(`{"success":true,"data":{"status":"active","planId":"individual-goat","currentPeriodEnd":"2026-09-18T18:33:20.000Z"}}`))
		case "/provider/v1/models":
			// Entitlement probe: GOAT-plan credential → 200 (entitled).
			_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
		default:
			m.t.Fatalf("unexpected path %q", r.URL.Path)
		}
	})
}

func (m *commandMock) callsFor(name string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[name]
}

func (m *commandMock) generateAuth() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastAuth["generate"]
}

func (m *commandMock) generateModel() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastModel["generate"]
}

const commandCreditsBody = `{
  "credits": {"belowThreshold": false, "monthlyCredits": 60, "purchasedCredits": 0, "freeCredits": 0},
  "windowLimits": {"limited": true, "fiveHour": {"used": 2, "cap": 14, "exceeded": false, "resetAt": 1786965931514},
    "weekly": {"used": 2, "cap": 35, "exceeded": false, "resetAt": 1787552731514}}
}`

const commandStreamOK = "" +
	`{"type":"start"}` + "\n" +
	`{"type":"text-delta","text":"hello from commandcode"}` + "\n" +
	`{"type":"finish","finishReason":"end_turn","totalUsage":{"inputTokens":9,"outputTokens":3,"inputTokenDetails":{"cacheReadTokens":4}}}` + "\n"

// buildCommandProxy wires a proxy with a commandcode account routed against
// the command mock.
func buildCommandProxy(t *testing.T, cm *commandMock, accts []config.Account) (*Server, *accounts.Registry, *store.Store, *EventBus) {
	t.Helper()
	cmdSrv := httptest.NewServer(cm.handler())
	t.Cleanup(cmdSrv.Close)
	client := upstream.New(upstreamtest.NewFakeOpenCode(t).URL)
	command := upstream.NewCommandClientWithClient(cmdSrv.URL, &http.Client{})

	cfg := config.New()
	cfg.Accounts = accts
	live := config.NewLiveConfig(cfg)
	reg := accounts.NewRegistry(client, command)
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
		Command:  command,
		Store:    st,
		Bus:      bus,
		Live:     live.Get,
	})
	return srv, reg, st, bus
}

// TestCommandCodeStreaming: a commandcode account serves /v1/chat/completions;
// the proxy converts the OpenAI body to the gateway envelope, forwards with
// the required headers, and converts the NDJSON response back to SSE.
func TestCommandCodeStreaming(t *testing.T) {
	cm := newCommandMock(t)
	cm.usageBy["sk-cmd"] = commandCreditsBody
	cm.streamBy["sk-cmd"] = commandResult{status: 200, body: commandStreamOK}

	accts := []config.Account{
		{ID: "acct-cmd", Name: "Command", Key: "sk-cmd", Enabled: true, Provider: config.ProviderCommandCode},
	}
	srv, _, _, _ := buildCommandProxy(t, cm, accts)
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"commandcode/deepseek/deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	s := string(body)
	if !strings.Contains(s, "data: ") {
		t.Fatalf("response not SSE: %.400s", s)
	}
	if !strings.Contains(s, "hello from commandcode") {
		t.Fatalf("converted text missing: %.400s", s)
	}
	if !strings.Contains(s, `"finish_reason":"stop"`) {
		t.Fatalf("finish chunk missing: %.400s", s)
	}
	if !strings.HasSuffix(strings.TrimSpace(s), "data: [DONE]") {
		t.Fatalf("no [DONE] terminator: %.400s", s)
	}
	// Usage sniffed from the finish event.
	if !strings.Contains(s, `"prompt_tokens":9`) {
		t.Fatalf("usage not surfaced: %.400s", s)
	}

	// The gateway call must carry the CommandCode headers + envelope. The
	// model is the bare gateway slug (extractModel strips the commandcode/
	// provider prefix opencode adds).
	if auth := cm.generateAuth(); !strings.HasPrefix(auth, "Bearer sk-cmd") {
		t.Fatalf("generate auth = %q", auth)
	}
	if m := cm.generateModel(); m != "deepseek/deepseek-v4-flash" {
		t.Fatalf("envelope model = %q", m)
	}
}

// TestCommandCodeFailoverToNext: account A (commandcode) hits insufficient
// credits → marked cooldown → fails over to account B (commandcode) which
// succeeds.
func TestCommandCodeFailoverToNext(t *testing.T) {
	cm := newCommandMock(t)
	cm.usageBy["sk-a"] = commandCreditsBody
	cm.usageBy["sk-b"] = commandCreditsBody
	cm.streamBy["sk-a"] = commandResult{status: 403, body: `{"error":{"message":"You have insufficient credits..."}}`}
	cm.streamBy["sk-b"] = commandResult{status: 200, body: commandStreamOK}

	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true, Provider: config.ProviderCommandCode},
		{ID: "acct-b", Name: "B", Key: "sk-b", Enabled: true, Provider: config.ProviderCommandCode},
	}
	srv, reg, _, _ := buildCommandProxy(t, cm, accts)
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"commandcode/deepseek/deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "hello from commandcode") {
		t.Fatalf("B's response not streamed: %s", body)
	}
	if cm.callsFor("generate:sk-a") != 1 {
		t.Fatalf("A generate calls = %d", cm.callsFor("generate:sk-a"))
	}
	if cm.callsFor("generate:sk-b") != 1 {
		t.Fatalf("B generate calls = %d", cm.callsFor("generate:sk-b"))
	}
	a, ok := reg.Get("acct-a")
	if !ok {
		t.Fatalf("acct-a missing")
	}
	// A is in cooldown (insufficient credits → usage-limit classification).
	if a.CooldownUntil.IsZero() {
		t.Fatalf("acct-a cooldown = zero (want cooldown after insufficient credits)")
	}
	if a.State != quota.StateRateLimited {
		t.Fatalf("acct-a state = %v, want rate-limited", a.State)
	}
}

// TestCommandCodeAuthInvalid: a 401 marks the account invalid and fails over.
func TestCommandCodeAuthInvalid(t *testing.T) {
	cm := newCommandMock(t)
	cm.usageBy["sk-a"] = commandCreditsBody
	cm.usageBy["sk-b"] = commandCreditsBody
	cm.streamBy["sk-a"] = commandResult{status: 401, body: `{"error":{"type":"AuthError","message":"UNAUTHORIZED"}}`}
	cm.streamBy["sk-b"] = commandResult{status: 200, body: commandStreamOK}

	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true, Provider: config.ProviderCommandCode},
		{ID: "acct-b", Name: "B", Key: "sk-b", Enabled: true, Provider: config.ProviderCommandCode},
	}
	srv, reg, _, _ := buildCommandProxy(t, cm, accts)
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"commandcode/deepseek/deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	a, ok := reg.Get("acct-a")
	if !ok {
		t.Fatalf("acct-a missing")
	}
	if !a.Invalid {
		t.Fatalf("acct-a should be marked invalid after 401")
	}
}

// TestCommandCodePlanGateRemembers: a /alpha/generate 403 with the plan-gate
// shape (upgrade_required) marks the account NoApiAccess (NOT invalid) and
// remembers the key's entitlement, so the next attempt can short-circuit
// without burning another generate call (surfaced via the account flag).
func TestCommandCodePlanGateRemembers(t *testing.T) {
	cm := newCommandMock(t)
	cm.usageBy["sk-a"] = commandCreditsBody
	cm.usageBy["sk-b"] = commandCreditsBody
	// A returns the plan-gate 403 on generate; B serves fine.
	cm.streamBy["sk-a"] = commandResult{status: 403, body: `{"error":{"type":"upgrade_required","message":"Your Go plan doesn't include API access"}}`}
	cm.streamBy["sk-b"] = commandResult{status: 200, body: commandStreamOK}

	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true, Provider: config.ProviderCommandCode},
		{ID: "acct-b", Name: "B", Key: "sk-b", Enabled: true, Provider: config.ProviderCommandCode},
	}
	srv, reg, _, _ := buildCommandProxy(t, cm, accts)
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"commandcode/deepseek/deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	a, ok := reg.Get("acct-a")
	if !ok {
		t.Fatalf("acct-a missing")
	}
	if !a.NoApiAccess {
		t.Fatalf("acct-a should be flagged NoApiAccess after plan-gate 403")
	}
	if a.Invalid {
		t.Fatalf("acct-a must NOT be marked invalid (plan gate ≠ bad key)")
	}
	if entitled, known := srv.opts.Command.Entitlement("sk-a"); !known || entitled {
		t.Fatalf("sk-a should be remembered as not entitled (entitled=%v known=%v)", entitled, known)
	}
}

// TestCommandCodeModelProbeViaAdmin: the admin account test path probes the
// command catalog.
func TestCommandCodeModelProbeViaAdmin(t *testing.T) {
	cm := newCommandMock(t)
	cm.usageBy["sk-cmd"] = commandCreditsBody
	accts := []config.Account{
		{ID: "acct-cmd", Name: "Command", Key: "sk-cmd", Enabled: true, Provider: config.ProviderCommandCode},
	}
	srv, reg, _, _ := buildCommandProxy(t, cm, accts)
	_ = srv
	_ = reg
	// Probe dispatch is covered by accounts tests; here we just confirm the
	// registry holds the provider.
	a, ok := reg.Get("acct-cmd")
	if !ok || a.Provider != config.ProviderCommandCode {
		t.Fatalf("provider not preserved: %+v", a)
	}
}

// TestMalformedBodyIs400: a request body that cannot be decoded is a CLIENT
// error. The Command Code converter's JSON failure used to be returned as a
// transport error, so it surfaced as 502 Bad Gateway, blamed the upstream, and
// walked the failover chain trying other accounts that could never help.
func TestMalformedBodyIs400(t *testing.T) {
	cm := newCommandMock(t)
	cm.usageBy["sk-cmd"] = commandCreditsBody
	cm.streamBy["sk-cmd"] = commandResult{status: 200, body: commandStreamOK}
	cm.usageBy["sk-cmd-2"] = commandCreditsBody
	cm.streamBy["sk-cmd-2"] = commandResult{status: 200, body: commandStreamOK}

	accts := []config.Account{
		{ID: "acct-cmd", Name: "Command", Key: "sk-cmd", Enabled: true, Provider: config.ProviderCommandCode},
		{ID: "acct-cmd-2", Name: "Command2", Key: "sk-cmd-2", Enabled: true, Provider: config.ProviderCommandCode},
	}
	srv, _, _, _ := buildCommandProxy(t, cm, accts)
	ts := setupServer(t, srv)

	// Truncated JSON: the model is unreadable, so routing falls to the
	// configured order and the body dies inside the converter.
	resp := doChat(t, ts.URL, `{"model":"deepseek/deepseek-v4-flash","messages":[`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "malformed request body") {
		t.Fatalf("body = %s, want a malformed-body error", body)
	}
	// Neither account was contacted and no failover was attempted.
	for _, k := range []string{"sk-cmd", "sk-cmd-2"} {
		if n := cm.callsFor("generate:" + k); n != 0 {
			t.Fatalf("account %s got %d upstream calls, want 0", k, n)
		}
	}
}
