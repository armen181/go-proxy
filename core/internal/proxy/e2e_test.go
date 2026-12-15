// Package proxy_test: end-to-end test covering the full dual-provider user
// journey against mock upstreams:
//
//  1. OpenCode + Command Code accounts added via the admin API (provider
//     selection on the account).
//  2. Quota polling picks up each provider's usage shape (OpenCode /v1/usage
//     windows; Command Code credits + fiveHour/weekly windows) with the
//     correct dollar allowances.
//  3. An opencode chat request is routed to an OpenCode account and streamed
//     back untouched.
//  4. A commandcode chat request is converted to the gateway envelope,
//     forwarded, and the gateway NDJSON response is converted back to OpenAI
//     SSE.
//  5. Failover: when the Command Code account hits "insufficient credits",
//     the request fails over to the next Command Code account.
//  6. The admin /api/state serves both the OpenCode catalog and the GOAT
//     commandCatalog with per-model prices + monthly allowances (the data the
//     app's Best Price view uses).
package proxy_test

import (
	"context"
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
// Mock upstreams
// ---------------------------------------------------------------------------

// e2eOpenMock is a mock OpenCode Zen server.
type e2eOpenMock struct {
	t          *testing.T
	usageBy    map[string]string
	chatBy     map[string]string // key → 200 chat body
	golimitBy  map[string]string // key → 429 GoUsageLimitError body
	mu         sync.Mutex
	chatCalls  map[string]int
	usageCalls int
}

func newE2EOpenMock(t *testing.T) *e2eOpenMock {
	return &e2eOpenMock{
		t: t, usageBy: map[string]string{}, chatBy: map[string]string{},
		golimitBy: map[string]string{}, chatCalls: map[string]int{},
	}
}

func (m *e2eOpenMock) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"deepseek-v4-flash"},{"id":"glm-5.2"}]}`))
	})
	mux.HandleFunc("/v1/usage", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.usageCalls++
		m.mu.Unlock()
		key := bearer(r.Header.Get("Authorization"))
		body, ok := m.usageBy[key]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"type":"AuthError","message":"bad key"}}`))
			return
		}
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		key := bearer(r.Header.Get("Authorization"))
		m.mu.Lock()
		m.chatCalls[r.URL.Path+":"+key]++
		m.mu.Unlock()
		if body, ok := m.golimitBy[key]; ok {
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(body))
			return
		}
		if body, ok := m.chatBy[key]; ok {
			_, _ = w.Write([]byte(body))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"type":"AuthError","message":"bad key"}}`))
	})
	return mux
}

// e2eCmdMock is a mock Command Code gateway.
type e2eCmdMock struct {
	t              *testing.T
	creditsBy      map[string]string
	subscriptionBy map[string]string
	summaryBy      map[string]string
	streamBy       map[string]string // key → NDJSON stream
	streamStatusBy map[string]int    // key → HTTP status (default 200)
	mu             sync.Mutex
	generateCalls  map[string]int
	lastGenerate   map[string]string // key → model from envelope
}

func newE2ECmdMock(t *testing.T) *e2eCmdMock {
	return &e2eCmdMock{
		t: t, creditsBy: map[string]string{}, subscriptionBy: map[string]string{},
		summaryBy: map[string]string{},
		streamBy:  map[string]string{}, streamStatusBy: map[string]int{},
		generateCalls: map[string]int{}, lastGenerate: map[string]string{},
	}
}

func (m *e2eCmdMock) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := bearer(r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/alpha/billing/credits":
			body, ok := m.creditsBy[key]
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"type":"AuthError","message":"bad key"}}`))
				return
			}
			_, _ = w.Write([]byte(body))
		case "/alpha/billing/subscriptions":
			body, ok := m.subscriptionBy[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"type":"NotFound","message":"no subscription"}}`))
				return
			}
			_, _ = w.Write([]byte(body))
		case "/alpha/usage/summary":
			body, ok := m.summaryBy[key]
			if !ok {
				body = `{"totalCost":0}`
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
			m.generateCalls[key]++
			m.lastGenerate[key] = gb.Params.Model
			stream, ok := m.streamBy[key]
			status := m.streamStatusBy[key]
			m.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"type":"AuthError","message":"bad key"}}`))
				return
			}
			if status != 0 {
				w.WriteHeader(status)
			}
			_, _ = w.Write([]byte(stream))
		case "/provider/v1/models":
			// Entitlement probe: GOAT-plan credential → 200 (entitled).
			_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
		default:
			m.t.Fatalf("unexpected path %q", r.URL.Path)
		}
	})
}

func (m *e2eCmdMock) generateCallsFor(key string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.generateCalls[key]
}

func (m *e2eCmdMock) lastModelFor(key string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastGenerate[key]
}

// bearer extracts a bearer token (duplicated from proxy_test to avoid import
// cycles — this file lives in package proxy_test).
func bearer(h string) string {
	if strings.HasPrefix(strings.ToLower(h), "bearer ") {
		return strings.TrimSpace(h[len("bearer "):])
	}
	return ""
}

// e2eMirrorMock is a mock upstream that counts calls per key and echoes the
// last body's model — used to verify traffic mirroring sends a copy to the
// mirror account.
type e2eMirrorMock struct {
	t       *testing.T
	mu      sync.Mutex
	calls   map[string]int
	models  map[string]string
	body    map[string]string
	status  map[string]int
	usageBy map[string]string
}

func newE2EMirrorMock(t *testing.T) *e2eMirrorMock {
	return &e2eMirrorMock{
		t: t, calls: map[string]int{}, models: map[string]string{},
		body: map[string]string{}, status: map[string]int{}, usageBy: map[string]string{},
	}
}

func (m *e2eMirrorMock) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := bearer(r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"deepseek-v4-flash"}]}`))
		case "/v1/usage":
			body, ok := m.usageBy[key]
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(body))
		default:
			var doc struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&doc)
			m.mu.Lock()
			m.calls[key]++
			m.models[key] = doc.Model
			m.body[key] = r.URL.Path
			st := m.status[key]
			m.mu.Unlock()
			if st != 0 {
				w.WriteHeader(st)
				_, _ = w.Write([]byte(`{"error":"boom"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ok","model":"` + doc.Model + `"}`))
		}
	})
}

func (m *e2eMirrorMock) callsFor(key string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[key]
}

func (m *e2eMirrorMock) modelFor(key string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.models[key]
}

// buildE2EMirrorStack wires a proxy + admin server against two independent
// mock upstreams (one per account) so mirroring can be verified end to end.
// It returns the proxy/admin servers, the two mocks, the store and the
// primary + mirror account ids.
func buildE2EMirrorStack(t *testing.T) (*httptest.Server, *httptest.Server, *e2eMirrorMock, *e2eMirrorMock, *store.Store, string, string) {
	t.Helper()
	primary := newE2EMirrorMock(t)
	primary.usageBy["sk-primary"] = `{"usage":{"rolling":{"status":"ok","percent":0,"resetsAt":"2026-08-17T20:00:00Z"},"weekly":{"status":"ok","percent":0,"resetsAt":"2026-08-24T00:00:00Z"},"monthly":{"status":"ok","percent":10,"resetsAt":"2026-08-25T12:00:00Z"}}}`
	mirror := newE2EMirrorMock(t)
	mirror.usageBy["sk-mirror"] = `{"usage":{"rolling":{"status":"ok","percent":0,"resetsAt":"2026-08-17T20:00:00Z"},"weekly":{"status":"ok","percent":0,"resetsAt":"2026-08-24T00:00:00Z"},"monthly":{"status":"ok","percent":5,"resetsAt":"2026-08-25T12:00:00Z"}}}`
	primarySrv := httptest.NewServer(primary.handler())
	t.Cleanup(primarySrv.Close)
	mirrorSrv := httptest.NewServer(mirror.handler())
	t.Cleanup(mirrorSrv.Close)

	client := upstream.NewWithClient(primarySrv.URL, &http.Client{})
	command := upstream.NewCommandClientWithClient(mirrorSrv.URL, &http.Client{})

	cfg := config.New()
	cfg.Settings.CaptureBodies = true
	cfg.Settings.MirrorEnabled = true
	cfg.Settings.MirrorAccountID = "acct-mirror"
	live := config.NewLiveConfig(cfg)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	reg := accounts.NewRegistry(client, command)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	reg.SetOnChange(func() {
		c := live.Get()
		rtr.Rebuild(reg, c.Routing, c.Settings.SwitchThreshold)
	})
	bus := proxy.NewEventBus()

	// Accounts: primary routes to the primary upstream, mirror account to the
	// mirror upstream. The mirror account's provider is commandcode so its
	// forward goes to the mirror server's /alpha/generate (a non-streaming
	// 200 with the gateway envelope decoded by the mock).
	primaryAcct := reg.AddKnown("primary", "sk-primary", true, config.ProviderOpenCode)
	mirrorAcct := reg.AddKnown("acct-mirror", "sk-mirror", true, config.ProviderCommandCode)

	// Point mirroring at the real (generated) mirror account id.
	if _, err := live.Update(func(c *config.Config) error {
		c.Settings.CaptureBodies = true
		c.Settings.MirrorEnabled = true
		c.Settings.MirrorAccountID = mirrorAcct.ID
		return nil
	}); err != nil {
		t.Fatalf("live update: %v", err)
	}
	_ = primaryAcct

	proxySrv := proxy.New(proxy.Options{
		Accounts: reg, Router: rtr, Client: client, Command: command,
		Store: st, Bus: bus, Live: live.Get,
	})
	proxyTS := httptest.NewServer(proxySrv.Handler())
	t.Cleanup(proxyTS.Close)

	adminSrv := admin.New(admin.Options{
		Token: "tok", Registry: reg, Router: rtr, Client: client, Command: command,
		Store: st, Bus: bus, Live: live, Proxy: proxySrv, Version: "e2e",
	})
	adminTS := httptest.NewServer(adminSrv.Handler())
	t.Cleanup(adminTS.Close)
	return proxyTS, adminTS, primary, mirror, st, primaryAcct.ID, mirrorAcct.ID
}

// TestE2EMirrorSendsCopy verifies end to end that a mirrored request reaches
// the mirror account's upstream and both records (primary + mirror) land in
// the log.
func TestE2EMirrorSendsCopy(t *testing.T) {
	proxyTS, _, primary, mirror, st, primaryID, mirrorID := buildE2EMirrorStack(t)

	req, _ := http.NewRequest(http.MethodPost, proxyTS.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("primary status = %d", resp.StatusCode)
	}
	if primary.callsFor("sk-primary") != 1 {
		t.Fatalf("primary upstream calls = %d, want 1", primary.callsFor("sk-primary"))
	}
	// The mirror is written in the background: its record marks the end of
	// its upstream call.
	recs := waitForRecords(t, st, 2)
	if mirror.callsFor("sk-mirror") != 1 {
		t.Fatalf("mirror upstream calls = %d, want 1", mirror.callsFor("sk-mirror"))
	}
	if len(recs) != 2 {
		t.Fatalf("log len = %d, want 2", len(recs))
	}
	primaryRec, mirrorRec := recordByAccount(recs, primaryID), recordByAccount(recs, mirrorID)
	if !primaryRec.Mirrored || primaryRec.AccountID != primaryID {
		t.Fatalf("primary record wrong: %+v", primaryRec)
	}
	if !mirrorRec.Mirrored || mirrorRec.AccountID != mirrorID {
		t.Fatalf("mirror record wrong: %+v", mirrorRec)
	}
	// The primary was captured (captureBodies on) and both share the model.
	if !primaryRec.Captured || primaryRec.ID == "" {
		t.Fatalf("primary not captured: %+v", primaryRec)
	}
}

// TestE2EReplayCapturedBody verifies end to end: capture → replay via the
// admin API → the replayed record carries ReplayID and the same model.
func TestE2EReplayCapturedBody(t *testing.T) {
	proxyTS, adminTS, primary, _, st, _, _ := buildE2EMirrorStack(t)
	_ = proxyTS

	// 1. Capture a request.
	req, _ := http.NewRequest(http.MethodPost, proxyTS.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"replay me"}]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("primary status = %d", resp.StatusCode)
	}

	recs, _ := st.Log.Recent(0)
	var orig store.RequestRecord
	for _, r := range recs {
		if r.ReplayID == "" && r.Captured {
			orig = r
			break
		}
	}
	if orig.ID == "" {
		t.Fatalf("no captured original: %+v", recs)
	}
	before := primary.callsFor("sk-primary")

	// 2. Replay via the admin API.
	authReq := func(method, path string) *http.Response {
		r2, _ := http.NewRequest(method, adminTS.URL+path, nil)
		r2.Header.Set("Authorization", "Bearer tok")
		resp2, err := http.DefaultClient.Do(r2)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return resp2
	}
	replayResp := authReq(http.MethodPost, "/api/requests/"+orig.ID+"/replay")
	replayBody, _ := io.ReadAll(replayResp.Body)
	replayResp.Body.Close()
	if replayResp.StatusCode != 200 {
		t.Fatalf("replay status = %d: %s", replayResp.StatusCode, replayBody)
	}
	var out struct {
		ReplayID string `json:"replayId"`
		Model    string `json:"model"`
		Status   int    `json:"status"`
	}
	if err := json.Unmarshal(replayBody, &out); err != nil {
		t.Fatalf("unmarshal replay: %v", err)
	}
	if out.ReplayID != orig.ID {
		t.Fatalf("replayId = %q, want %q", out.ReplayID, orig.ID)
	}
	if out.Model != "deepseek-v4-flash" {
		t.Fatalf("replay model = %q", out.Model)
	}
	if out.Status != 200 {
		t.Fatalf("replay status = %d", out.Status)
	}

	// 3. The log now has a second record with ReplayID + same model.
	recs, _ = st.Log.Recent(0)
	if len(recs) != 3 {
		t.Fatalf("log len = %d, want 3 (primary + mirror + replay)", len(recs))
	}
	var replayRec *store.RequestRecord
	for i := range recs {
		if recs[i].ReplayID == orig.ID {
			replayRec = &recs[i]
			break
		}
	}
	if replayRec == nil {
		t.Fatalf("no replay record in log: %+v", recs)
	}
	if replayRec.Model != "deepseek-v4-flash" {
		t.Fatalf("replay record model = %q", replayRec.Model)
	}
	// The replay hit the upstream again (no mirror loop, no cache).
	if primary.callsFor("sk-primary") != before+1 {
		t.Fatalf("primary calls after replay = %d, want %d", primary.callsFor("sk-primary"), before+1)
	}
}

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

const e2eOpenUsageOK = `{"usage":{"rolling":{"status":"ok","percent":5,"resetsAt":"2026-08-17T20:00:00Z"},"weekly":{"status":"ok","percent":10,"resetsAt":"2026-08-24T00:00:00Z"},"monthly":{"status":"ok","percent":25,"resetsAt":"2026-08-25T12:00:00Z"}}}`

const e2eCmdCredits = `{"credits":{"belowThreshold":false,"creditThreshold":0,"monthlyCredits":60,"purchasedCredits":0,"freeCredits":0},
  "windowLimits":{"limited":true,"fiveHour":{"used":2.8,"cap":14,"exceeded":false,"resetAt":1786965931514},
  "weekly":{"used":3.5,"cap":35,"exceeded":false,"resetAt":1787552731514}}}`

const e2eCmdSummary = `{"totalCost":10}` // 10 spent + 60 remaining = 70 → monthly ≈14.3%

const e2eCmdSubscription = `{"success":true,"data":{"status":"active","planId":"individual-goat","currentPeriodEnd":"2026-09-18T18:33:20.000Z"}}`

const e2eCmdStreamOK = "" +
	`{"type":"start"}` + "\n" +
	`{"type":"text-delta","text":"hello from cc"}` + "\n" +
	`{"type":"finish","finishReason":"end_turn","totalUsage":{"inputTokens":10,"outputTokens":5,"inputTokenDetails":{"cacheReadTokens":3}}}` + "\n"

const e2eCmdInsufficient = `{"error":{"message":"You have insufficient credits..."}}`

const e2eOpenChatOK = `{"id":"chatcmpl-1","object":"chat.completion","model":"deepseek-v4-flash","choices":[{"index":0,"message":{"role":"assistant","content":"hello from open"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`

// ---------------------------------------------------------------------------
// E2E
// ---------------------------------------------------------------------------

// TestE2EDualProviderFullJourney drives the whole flow: admin account CRUD with
// providers, quota polling, per-provider request routing, failover, and the
// model catalog the app's Best Price view consumes.
func TestE2EDualProviderFullJourney(t *testing.T) {
	// --- upstreams ---
	open := newE2EOpenMock(t)
	open.usageBy["sk-open-1"] = e2eOpenUsageOK
	open.chatBy["sk-open-1"] = e2eOpenChatOK
	openSrv := httptest.NewServer(open.handler())
	defer openSrv.Close()

	cmd := newE2ECmdMock(t)
	cmd.creditsBy["sk-cc-1"] = e2eCmdCredits
	cmd.subscriptionBy["sk-cc-1"] = e2eCmdSubscription
	cmd.summaryBy["sk-cc-1"] = e2eCmdSummary
	cmd.streamBy["sk-cc-1"] = e2eCmdStreamOK
	cmd.creditsBy["sk-cc-2"] = e2eCmdCredits
	cmd.subscriptionBy["sk-cc-2"] = e2eCmdSubscription
	cmd.summaryBy["sk-cc-2"] = e2eCmdSummary
	cmd.streamBy["sk-cc-2"] = e2eCmdStreamOK
	cmdSrv := httptest.NewServer(cmd.handler())
	defer cmdSrv.Close()

	// --- wiring (mirrors cmd/goproxyd/main.go) ---
	client := upstream.NewWithClient(openSrv.URL, &http.Client{})
	command := upstream.NewCommandClientWithClient(cmdSrv.URL, &http.Client{})

	cfg := config.New()
	live := config.NewLiveConfig(cfg)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	defer st.Close()

	reg := accounts.NewRegistry(client, command)
	userReg := users.NewRegistry()
	userReg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	// The fast poller (1s) can retire an upstream-derived cooldown with a
	// healthy poll before the assertion below runs, so remember the mark the
	// moment MarkCooldown fires (it notifies synchronously).
	var ccCooldownMu sync.Mutex
	ccCooled := false
	reg.SetOnChange(func() {
		c := live.Get()
		rtr.Rebuild(reg, c.Routing, c.Settings.SwitchThreshold)
		for _, a := range reg.List() {
			if a.Name == "CC Work" && !a.CooldownUntil.IsZero() {
				ccCooldownMu.Lock()
				ccCooled = true
				ccCooldownMu.Unlock()
			}
		}
	})

	bus := proxy.NewEventBus()
	poller := quota.NewPoller(reg, client, quota.PollerOptions{
		Interval:     time.Second,
		FastInterval: time.Second,
		CommandFetch: command,
		FastMode:     func() bool { return false },
	})
	poller.Start()
	defer poller.Stop()

	saveConfig := func() error {
		// Mirror the daemon: persist the registry's accounts into the live
		// config AND the on-disk file so admin validation sees them.
		_, err := live.Update(func(c *config.Config) error {
			c.Accounts = reg.ConfigAccounts()
			c.Users = userReg.ConfigUsers()
			return nil
		})
		if err != nil {
			return err
		}
		return live.Get().Save(t.TempDir()+"/config.json", "")
	}

	proxySrv := proxy.New(proxy.Options{
		Accounts: reg, Router: rtr, Client: client, Command: command,
		Users: userReg, Store: st, Bus: bus, Live: live.Get, Poller: poller,
	})
	proxyTS := httptest.NewServer(proxySrv.Handler())
	defer proxyTS.Close()

	adminSrv := admin.New(admin.Options{
		Token: "tok", Registry: reg, Router: rtr, Client: client, Command: command,
		Users: userReg, Store: st, Bus: bus, Poller: poller, Live: live, Proxy: proxySrv,
		Save: saveConfig, Version: "e2e",
	})
	adminTS := httptest.NewServer(adminSrv.Handler())
	defer adminTS.Close()

	ctx := context.Background()
	_ = ctx
	authReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = strings.NewReader(string(b))
		}
		req, _ := http.NewRequest(method, adminTS.URL+path, rd)
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return resp
	}
	readBody := func(resp *http.Response) string {
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}

	// --- 1. Add accounts via the admin API with provider selection ---
	post := func(name, key, provider string) {
		t.Helper()
		resp := authReq("POST", "/api/accounts", map[string]any{
			"name": name, "key": key, "enabled": true, "provider": provider,
		})
		body := readBody(resp)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("add %s: status %d: %s", name, resp.StatusCode, body)
		}
		if !strings.Contains(body, `"provider":"`+provider+`"`) {
			t.Fatalf("add %s: provider not echoed: %s", name, body)
		}
	}
	post("OpenCode Work", "sk-open-1", "opencode")
	post("CC Work", "sk-cc-1", "commandcode")
	post("CC Backup", "sk-cc-2", "commandcode")

	// Routing: the commandcode model (post-normalization:
	// commandcode/deepseek/deepseek-v4-flash → deepseek/deepseek-v4-flash)
	// → CC chain (Work first, Backup fallback); everything else → the
	// OpenCode account (global order).
	ccWorkID, ccBackupID := "", ""
	for _, a := range reg.List() {
		switch a.Name {
		case "CC Work":
			ccWorkID = a.ID
		case "CC Backup":
			ccBackupID = a.ID
		}
	}
	if ccWorkID == "" || ccBackupID == "" {
		t.Fatalf("cc account ids missing: work=%q backup=%q", ccWorkID, ccBackupID)
	}
	respR := authReq("PUT", "/api/routing", map[string]any{
		"rules": []map[string]any{
			{"model": "commandcode/deepseek/deepseek-v4-flash", "chain": []string{ccWorkID, ccBackupID}},
		},
	})
	if body := readBody(respR); respR.StatusCode != 200 {
		t.Fatalf("routing: status %d: %s", respR.StatusCode, body)
	}
	// Sanity: the pinned chain must resolve to the CC accounts.
	if cands := rtr.Candidates("commandcode/deepseek/deepseek-v4-flash"); len(cands) != 2 ||
		cands[0] != ccWorkID || cands[1] != ccBackupID {
		t.Fatalf("candidates = %v (want [%s %s])", cands, ccWorkID, ccBackupID)
	}

	// --- 2. Quota polling: allowances + per-provider usage shapes ---
	// Give the poller a moment to run its first pass.
	deadline := time.Now().Add(5 * time.Second)
	var ccAcct accounts.Account
	for time.Now().Before(deadline) {
		if a, ok := reg.Get("cc-2"); ok && a.Quota.Rolling.Percent > 0 {
			ccAcct = a
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if ccAcct.ID == "" {
		// The account ids are generated; find by name.
		for _, a := range reg.List() {
			if a.Name == "CC Work" {
				ccAcct = a
				break
			}
		}
	}
	if ccAcct.ID == "" {
		t.Fatal("command code account not found")
	}
	// Command Code usage: fiveHour 2.8/14 → 20%; weekly 3.5/35 → 10%;
	// monthly 10/(10+60) → 14.3%; allowances $14 / $35 / $70.
	if ccAcct.Quota.Rolling.Percent < 19 || ccAcct.Quota.Rolling.Percent > 21 {
		t.Fatalf("cc rolling percent = %v (want ~20)", ccAcct.Quota.Rolling.Percent)
	}
	if ccAcct.Quota.Rolling.Allowance != 14 {
		t.Fatalf("cc rolling allowance = %v (want 14)", ccAcct.Quota.Rolling.Allowance)
	}
	if ccAcct.Quota.Weekly.Allowance != 35 {
		t.Fatalf("cc weekly allowance = %v (want 35)", ccAcct.Quota.Weekly.Allowance)
	}
	if ccAcct.Quota.Monthly.Percent < 14 || ccAcct.Quota.Monthly.Percent > 15 {
		t.Fatalf("cc monthly percent = %v (want ~14.3)", ccAcct.Quota.Monthly.Percent)
	}
	if ccAcct.Quota.Monthly.Allowance < 69 || ccAcct.Quota.Monthly.Allowance > 71 {
		t.Fatalf("cc monthly allowance = %v (want ~70)", ccAcct.Quota.Monthly.Allowance)
	}

	// --- 3. Route an opencode chat request through the proxy ---
	doChat := func(model string) (int, string) {
		t.Helper()
		body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":true}`
		req, _ := http.NewRequest(http.MethodPost, proxyTS.URL+"/v1/chat/completions",
			strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer incoming")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("chat: %v", err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	status, body := doChat("glm-5.2")
	if status != 200 || !strings.Contains(body, "hello from open") {
		t.Fatalf("opencode chat: status %d body %s", status, body)
	}

	// --- 4. Route a commandcode chat request (converted both ways) ---
	status, body = doChat("commandcode/deepseek/deepseek-v4-flash")
	if status != 200 {
		t.Fatalf("commandcode chat status = %d: %s", status, body)
	}
	if !strings.Contains(body, "hello from cc") {
		t.Fatalf("commandcode chat text missing: %s", body)
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("commandcode chat missing [DONE]: %s", body)
	}
	// The gateway received the bare slug (provider prefix stripped).
	if got := cmd.lastModelFor("sk-cc-1"); got != "deepseek/deepseek-v4-flash" {
		t.Fatalf("cc envelope model = %q", got)
	}

	// --- 4b. Provider-scoped base URLs: per-provider lists + path pinning ---
	respOM, err := http.Get(proxyTS.URL + "/commandcode/v1/models")
	if err != nil {
		t.Fatalf("cc models: %v", err)
	}
	var ccModels struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.NewDecoder(respOM.Body).Decode(&ccModels); err != nil {
		t.Fatalf("cc models decode: %v", err)
	}
	respOM.Body.Close()
	sawBare := false
	for _, m := range ccModels.Data {
		id, _ := m["id"].(string)
		if strings.HasPrefix(id, "commandcode/") {
			t.Fatalf("provider-scoped list must use bare ids: %q", id)
		}
		if id == "deepseek/deepseek-v4.1-flash" {
			sawBare = true
			if m["context_length"] != float64(1000000) || m["max_output_tokens"] != float64(64000) {
				t.Fatalf("cc models row facts = %v", m)
			}
		}
	}
	if !sawBare {
		t.Fatalf("deepseek/deepseek-v4.1-flash missing from /commandcode/v1/models")
	}
	respOO, err := http.Get(proxyTS.URL + "/opencode-go/v1/models")
	if err != nil {
		t.Fatalf("oc models: %v", err)
	}
	var ocModels struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.NewDecoder(respOO.Body).Decode(&ocModels); err != nil {
		t.Fatalf("oc models decode: %v", err)
	}
	respOO.Body.Close()
	if len(ocModels.Data) < 2 {
		t.Fatalf("oc models = %d, want the OpenCode roster", len(ocModels.Data))
	}
	for _, m := range ocModels.Data {
		if id, _ := m["id"].(string); strings.HasPrefix(id, "commandcode/") {
			t.Fatalf("opencode list leaked a cc id: %q", id)
		}
	}

	// A bare slug under /commandcode/v1 pins routing to the CC account even
	// though the same bare id also exists on OpenCode.
	reqPin, _ := http.NewRequest(http.MethodPost, proxyTS.URL+"/commandcode/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	reqPin.Header.Set("Content-Type", "application/json")
	reqPin.Header.Set("Authorization", "Bearer incoming")
	respPin, err := http.DefaultClient.Do(reqPin)
	if err != nil {
		t.Fatalf("pinned cc chat: %v", err)
	}
	pinBody, _ := io.ReadAll(respPin.Body)
	respPin.Body.Close()
	if respPin.StatusCode != 200 {
		t.Fatalf("pinned cc status=%d body=%s", respPin.StatusCode, pinBody)
	}
	if got := cmd.lastModelFor("sk-cc-1"); got != "deepseek/deepseek-v4.1-flash" {
		t.Fatalf("pinned cc model = %q", got)
	}

	// --- 5. Failover: CC Work hits insufficient credits → CC Backup serves ---
	cmd.mu.Lock()
	cmd.streamBy["sk-cc-1"] = e2eCmdInsufficient
	cmd.streamStatusBy["sk-cc-1"] = http.StatusForbidden // 403 → usage-limit failover
	cmd.mu.Unlock()
	status, body = doChat("commandcode/deepseek/deepseek-v4-flash")
	if status != 200 || !strings.Contains(body, "hello from cc") {
		t.Fatalf("cc failover: status %d body %s", status, body)
	}
	t.Logf("cc calls after failover: cc-1=%d cc-2=%d", cmd.generateCallsFor("sk-cc-1"), cmd.generateCallsFor("sk-cc-2"))
	if cmd.generateCallsFor("sk-cc-1") < 2 || cmd.generateCallsFor("sk-cc-2") < 1 {
		t.Fatalf("cc calls: cc-1=%d cc-2=%d", cmd.generateCallsFor("sk-cc-1"), cmd.generateCallsFor("sk-cc-2"))
	}
	// CC Work should have entered cooldown (insufficient credits → cooldown
	// marked). Assert the observed mark rather than the current state: the
	// 1s-tick poller may already have retired it with a healthy poll (see
	// ApplyUsage).
	ccCooldownMu.Lock()
	marked := ccCooled
	ccCooldownMu.Unlock()
	if !marked {
		t.Fatalf("CC Work should be in cooldown after insufficient credits")
	}

	// --- 6. Admin /api/state serves both catalogs (Best Price data) ---
	resp := authReq("GET", "/api/state", nil)
	stateBody := readBody(resp)
	if resp.StatusCode != 200 {
		t.Fatalf("state status %d: %s", resp.StatusCode, stateBody)
	}
	var state map[string]any
	if err := json.Unmarshal([]byte(stateBody), &state); err != nil {
		t.Fatalf("state unmarshal: %v", err)
	}
	// OpenCode models.
	models, _ := state["models"].([]any)
	if len(models) == 0 {
		t.Fatalf("state models empty")
	}
	// GOAT command catalog with prices + monthly allowances.
	cc, _ := state["commandCatalog"].([]any)
	if len(cc) == 0 {
		t.Fatalf("state commandCatalog empty")
	}
	foundDS, foundV41 := false, false
	for _, e := range cc {
		m := e.(map[string]any)
		switch m["slug"] {
		case "deepseek/deepseek-v4-flash":
			foundDS = true
			if m["input"] != 0.15 || m["output"] != 0.60 {
				t.Fatalf("deepseek GOAT price wrong: %v", m)
			}
			if m["monthly"] != float64(60) {
				t.Fatalf("deepseek GOAT monthly = %v", m["monthly"])
			}
		case "deepseek/deepseek-v4.1-flash":
			foundV41 = true
			if m["input"] != 0.15 || m["output"] != 0.60 || m["monthly"] != float64(60) {
				t.Fatalf("deepseek v4.1 GOAT row wrong: %v", m)
			}
			if m["vision"] != true {
				t.Fatalf("deepseek v4.1 must advertise vision: %v", m)
			}
			if m["contextWindow"] != float64(1000000) {
				t.Fatalf("deepseek v4.1 contextWindow = %v, want 1000000", m["contextWindow"])
			}
			if m["maxOutput"] != float64(64000) {
				t.Fatalf("deepseek v4.1 maxOutput = %v, want 64000", m["maxOutput"])
			}
		}
	}
	if !foundDS {
		t.Fatalf("deepseek/deepseek-v4-flash missing from commandCatalog")
	}
	if !foundV41 {
		t.Fatalf("deepseek/deepseek-v4.1-flash missing from commandCatalog")
	}

	// --- 6b. /v1/models merges Command Code under its scoped id ---
	reqM, _ := http.NewRequest(http.MethodGet, proxyTS.URL+"/v1/models", nil)
	reqM.Header.Set("Authorization", "Bearer incoming")
	respM, err := http.DefaultClient.Do(reqM)
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	defer respM.Body.Close()
	if respM.StatusCode != 200 {
		t.Fatalf("/v1/models status = %d", respM.StatusCode)
	}
	var modelList struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.NewDecoder(respM.Body).Decode(&modelList); err != nil {
		t.Fatalf("decode /v1/models: %v", err)
	}
	if len(modelList.Data) < 2 {
		t.Fatalf("/v1/models rows = %d, want the merged upstream+CC list", len(modelList.Data))
	}
	foundScoped := false
	foundOpenCtx := false
	for _, m := range modelList.Data {
		if m["id"] == "commandcode/deepseek/deepseek-v4.1-flash" && m["owned_by"] == "commandcode" {
			foundScoped = true
			if m["context_length"] != float64(1000000) || m["max_output_tokens"] != float64(64000) {
				t.Fatalf("cc model config facts = %v", m)
			}
		}
		if m["id"] == "deepseek-v4-flash" {
			if m["context_length"] != float64(1000000) {
				t.Fatalf("opencode model context_length = %v", m["context_length"])
			}
			foundOpenCtx = true
		}
	}
	if !foundScoped {
		t.Fatalf("commandcode/deepseek/deepseek-v4.1-flash missing from /v1/models")
	}
	if !foundOpenCtx {
		t.Fatalf("deepseek-v4-flash missing from the merged /v1/models list")
	}

	// --- 7. Accounts carry their provider in the snapshot (app wiring) ---
	resp = authReq("GET", "/api/state?showKeys=1", nil)
	snapBody := readBody(resp)
	for _, want := range []string{`"provider":"opencode"`, `"provider":"commandcode"`} {
		if !strings.Contains(snapBody, want) {
			t.Fatalf("state missing %s: %.400s", want, snapBody)
		}
	}

	// --- 8. Users: create → token → attribute proxied requests → stats ---
	resp = authReq("POST", "/api/users", map[string]any{"name": "Alice"})
	userBody := readBody(resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create user status %d: %s", resp.StatusCode, userBody)
	}
	var createdUser struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(userBody), &createdUser); err != nil {
		t.Fatalf("unmarshal user: %v", err)
	}
	if createdUser.ID == "" || createdUser.Token == "" {
		t.Fatalf("create user missing id/token: %s", userBody)
	}

	// The user's token is presented on the proxy port; the request must be
	// attributed to the user in the request log.
	req, _ := http.NewRequest(http.MethodPost, proxyTS.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+createdUser.Token)
	chatResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("attributed chat: %v", err)
	}
	_, _ = io.Copy(io.Discard, chatResp.Body)
	chatResp.Body.Close()

	// Request log carries the userId + userName.
	recs, _ := st.Log.Recent(0)
	var logged *store.RequestRecord
	for i := range recs {
		if recs[i].UserID == createdUser.ID {
			logged = &recs[i]
			break
		}
	}
	if logged == nil {
		t.Fatalf("no request attributed to user %s", createdUser.ID)
	}
	if logged.UserName != "Alice" {
		t.Fatalf("attributed userName = %q", logged.UserName)
	}

	// Stats reflect the user's usage (content-free).
	resp = authReq("GET", "/api/stats?hours=24", nil)
	statsBody := readBody(resp)
	if resp.StatusCode != 200 {
		t.Fatalf("stats status %d: %s", resp.StatusCode, statsBody)
	}
	var statsOut struct {
		Stats store.Stats `json:"stats"`
	}
	if err := json.Unmarshal([]byte(statsBody), &statsOut); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	if statsOut.Stats.PerUser[createdUser.ID] == nil {
		t.Fatalf("stats missing user %s: %s", createdUser.ID, statsBody)
	}
	if statsOut.Stats.PerUser[createdUser.ID].Requests < 1 {
		t.Fatalf("user requests = %d", statsOut.Stats.PerUser[createdUser.ID].Requests)
	}
	if statsOut.Stats.PerModel["glm-5.2"] == nil {
		t.Fatalf("stats missing glm-5.2 model")
	}
	// No prompt content leaks into stats.
	if strings.Contains(statsBody, `"content":"hi"`) {
		t.Fatalf("stats leaked prompt content: %s", statsBody)
	}
}

// ---------------------------------------------------------------------------
// Provider group e2e: a group of accounts acts as ONE provider — the router
// picks the first eligible member, and when that member hits its usage limit
// mid-traffic the proxy fails over to the next member transparently. The
// group's model allow-list gates which models its accounts may serve.
// ---------------------------------------------------------------------------

func TestE2EProviderGroupFailover(t *testing.T) {
	// One mock OpenCode upstream serving both account keys.
	open := newE2EOpenMock(t)
	open.usageBy["sk-a"] = e2eOpenUsageOK
	open.chatBy["sk-a"] = e2eOpenChatOK
	open.usageBy["sk-b"] = e2eOpenUsageOK
	open.chatBy["sk-b"] = `{"id":"chatcmpl-2","object":"chat.completion","model":"deepseek-v4-flash","choices":[{"index":0,"message":{"role":"assistant","content":"hello from b"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`
	openSrv := httptest.NewServer(open.handler())
	defer openSrv.Close()

	client := upstream.NewWithClient(openSrv.URL, &http.Client{})
	cfg := config.New()
	live := config.NewLiveConfig(cfg)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	defer st.Close()

	reg := accounts.NewRegistry(client, nil)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	reg.SetOnChange(func() {
		c := live.Get()
		rtr.RebuildFull(reg, c.Routing, c.Settings.SwitchThreshold, c.Groups)
	})
	bus := proxy.NewEventBus()

	// Add the two accounts + create a group via the admin API.
	saveConfig := func() error {
		_, err := live.Update(func(c *config.Config) error {
			c.Accounts = reg.ConfigAccounts()
			return nil
		})
		if err != nil {
			return err
		}
		return live.Get().Save(t.TempDir()+"/config.json", "")
	}
	proxySrv := proxy.New(proxy.Options{
		Accounts: reg, Router: rtr, Client: client, Store: st, Bus: bus, Live: live.Get,
	})
	proxyTS := httptest.NewServer(proxySrv.Handler())
	defer proxyTS.Close()
	adminSrv := admin.New(admin.Options{
		Token: "tok", Registry: reg, Router: rtr, Client: client, Store: st,
		Bus: bus, Live: live, Proxy: proxySrv, Save: saveConfig, Version: "e2e",
	})
	adminTS := httptest.NewServer(adminSrv.Handler())
	defer adminTS.Close()

	authReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = strings.NewReader(string(b))
		}
		req, _ := http.NewRequest(method, adminTS.URL+path, rd)
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return resp
	}
	readBody := func(resp *http.Response) string {
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}

	addAcct := func(name, key string) string {
		t.Helper()
		resp := authReq("POST", "/api/accounts", map[string]any{
			"name": name, "key": key, "enabled": true, "provider": "opencode",
		})
		body := readBody(resp)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("add %s: status %d: %s", name, resp.StatusCode, body)
		}
		var acct struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(body), &acct); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return acct.ID
	}
	idA := addAcct("Group A", "sk-a")
	idB := addAcct("Group B", "sk-b")

	// Create the provider group (both accounts, allow-list deepseek only).
	resp := authReq("POST", "/api/groups", map[string]any{
		"name": "DS Pool", "accounts": []string{idA, idB},
		"models": []string{"deepseek-v4-flash"}, "enabled": true,
	})
	body := readBody(resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create group: %d: %s", resp.StatusCode, body)
	}
	var grp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &grp); err != nil {
		t.Fatalf("unmarshal group: %v", err)
	}

	// The router resolves the group: deepseek → A first (group order).
	if cands := rtr.Candidates("deepseek-v4-flash"); len(cands) != 2 || cands[0] != idA || cands[1] != idB {
		t.Fatalf("group candidates = %v (want [%s %s])", cands, idA, idB)
	}
	// A model outside the allow-list is NOT served by the group (and the
	// only accounts are grouped → no candidates).
	if cands := rtr.Candidates("glm-5.2"); len(cands) != 0 {
		t.Fatalf("out-of-allow-list candidates = %v, want empty", cands)
	}

	doChat := func(model string) (int, string) {
		t.Helper()
		body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":false}`
		req, _ := http.NewRequest(http.MethodPost, proxyTS.URL+"/v1/chat/completions",
			strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer incoming")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("chat: %v", err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	// 1. In-scope model → served by the group's first member (A).
	status, out := doChat("deepseek-v4-flash")
	if status != 200 || !strings.Contains(out, "hello from open") {
		t.Fatalf("group chat: status %d body %s", status, out)
	}
	if calls := open.chatCalls["/v1/chat/completions:sk-a"]; calls < 1 {
		t.Fatalf("account A not used: %d", calls)
	}

	// 2. A hits its usage limit → transparent failover to B (same request).
	open.mu.Lock()
	open.golimitBy["sk-a"] = `{"type":"error","error":{"type":"GoUsageLimitError","message":"monthly limit reached"},"metadata":{"limitName":"monthly"}}`
	open.mu.Unlock()
	status, out = doChat("deepseek-v4-flash")
	if status != 200 || !strings.Contains(out, "hello from b") {
		t.Fatalf("failover chat: status %d body %s", status, out)
	}
	if open.chatCalls["/v1/chat/completions:sk-b"] < 1 {
		t.Fatalf("account B not used after failover")
	}

	// 3. The picked record carries the group id (dashboard grouping).
	recs, _ := st.Log.Recent(0)
	if len(recs) == 0 {
		t.Fatal("no request records")
	}
	groupSeen := false
	for i := range recs {
		if recs[i].GroupID == grp.ID {
			groupSeen = true
			break
		}
	}
	if !groupSeen {
		t.Fatalf("no request record carries group id %s", grp.ID)
	}
}
