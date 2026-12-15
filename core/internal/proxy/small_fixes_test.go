package proxy

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/upstream/upstreamtest"
	"github.com/goproxy/goproxy-core/internal/vision"
)

// headerCapture records the headers of every request an upstream receives.
type headerCapture struct {
	mu   sync.Mutex
	seen []http.Header
}

func (h *headerCapture) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.seen = append(h.seen, r.Header.Clone())
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","model":"deepseek-v4.1-flash",` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	})
}

func (h *headerCapture) last(t *testing.T) http.Header {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.seen) == 0 {
		t.Fatalf("no request reached the upstream")
	}
	return h.seen[len(h.seen)-1]
}

// newOpenDesignHeaderServer wires a proxy whose only open-design account
// points at an upstream that records request headers.
func newOpenDesignHeaderServer(t *testing.T, hc *headerCapture) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(hc.handler())
	t.Cleanup(up.Close)
	reg := accounts.NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	reg.AddKnown("od1", "sk-amr-account", true, config.ProviderOpenDesign)
	rtr := router.New()
	rtr.Rebuild(reg, nil, config.DefaultSwitchThreshold)
	live := config.NewLiveConfig(config.New())
	s := New(Options{
		Accounts:   reg,
		Router:     rtr,
		OpenDesign: upstream.NewOpenDesignClientWithClient(up.URL+"/v1", "", &http.Client{}),
		Live:       live.Get,
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts
}

// TestOpenDesignSingleContentType: the client's Content-Type must not be
// copied on top of the proxy's own, which would send two Content-Type
// headers upstream.
func TestOpenDesignSingleContentType(t *testing.T) {
	hc := &headerCapture{}
	ts := newOpenDesignHeaderServer(t, hc)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/open-design/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if got := len(hc.last(t).Values("Content-Type")); got != 1 {
		t.Fatalf("upstream Content-Type values = %d, want 1", got)
	}
}

// TestForwardStripsCookies: client credentials and proxy-chain headers never
// reach the upstream provider.
func TestForwardStripsCookies(t *testing.T) {
	hc := &headerCapture{}
	ts := newOpenDesignHeaderServer(t, hc)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/open-design/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("Proxy-Authorization", "Basic c2VjcmV0")
	req.Header.Set("Forwarded", "for=10.0.0.1")
	req.Header.Set("X-Forwarded-For", "10.0.0.1")
	req.Header.Set("X-Forwarded-Host", "example.test")
	req.Header.Set("X-Real-Ip", "10.0.0.1")
	req.Header.Set("X-Keep-Me", "yes")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	got := hc.last(t)
	for _, h := range []string{"Cookie", "Proxy-Authorization", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host"} {
		if v := got.Values(h); len(v) != 0 {
			t.Errorf("upstream received %s = %q, want it stripped", h, v)
		}
	}
	if got.Get("X-Keep-Me") != "yes" {
		t.Errorf("ordinary client header dropped")
	}
}

// manyDeltasStream builds a gateway NDJSON stream of n one-token text deltas
// followed by a finish frame.
func manyDeltasStream(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString(`{"type":"text-delta","text":"w"}` + "\n")
	}
	b.WriteString(`{"type":"finish","rawFinishReason":"stop","totalUsage":{"inputTokens":1,"outputTokens":1}}`)
	return b.String()
}

// TestAssembleManyDeltasContent: every delta is kept, in order.
func TestAssembleManyDeltasContent(t *testing.T) {
	body, _, gwErr := assembleCommandChatCompletion(strings.NewReader(manyDeltasStream(5000)), "m", nil)
	if gwErr != "" {
		t.Fatalf("gateway error: %s", gwErr)
	}
	if !strings.Contains(string(body), `"content":"`+strings.Repeat("w", 5000)+`"`) {
		t.Fatalf("assembled content lost deltas: %.200s", body)
	}
}

// BenchmarkAssembleManyDeltas: 50k deltas must assemble in well under 50 ms
// (the previous string += was quadratic).
func BenchmarkAssembleManyDeltas(b *testing.B) {
	stream := manyDeltasStream(50000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, gwErr := assembleCommandChatCompletion(strings.NewReader(stream), "m", nil); gwErr != "" {
			b.Fatalf("gateway error: %s", gwErr)
		}
	}
}

// customUpstream serves /v1/usage as healthy and every other path with h.
func customUpstream(h http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/usage", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(usageOK))
	})
	mux.Handle("/", h)
	return mux
}

// newCustomProxy builds a proxy with one opencode account whose upstream is
// the given handler. The live config is returned so tests can toggle settings.
func newCustomProxy(t testing.TB, h http.Handler, settings config.Settings) (*Server, *config.LiveConfig, *store.Store, *httptest.Server) {
	t.Helper()
	up := httptest.NewServer(customUpstream(h))
	t.Cleanup(up.Close)
	cfg := config.New()
	cfg.Accounts = []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	cfg.Settings = settings
	live := config.NewLiveConfig(cfg)
	reg := accounts.NewRegistry(upstream.NewWithClient(up.URL, &http.Client{}), nil)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	srv := New(Options{
		Accounts: reg,
		Router:   rtr,
		Client:   upstream.NewWithClient(up.URL, &http.Client{}),
		Store:    st,
		Bus:      NewEventBus(),
		Live:     live.Get,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, live, st, ts
}

// abortAfterPartial writes the start of a 100 KB JSON body, then aborts the
// connection so the client sees a truncated, failed read.
func abortAfterPartial(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", "100000")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"id":"chatcmpl-cut","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"partial`))
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	panic(http.ErrAbortHandler)
}

// TestMidStreamResetRecordedAsError: a copy failure after the status line was
// sent is recorded on the request record, not silently dropped.
func TestMidStreamResetRecordedAsError(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			abortAfterPartial(w)
		}
	})
	_, _, st, ts := newCustomProxy(t, h, config.DefaultSettings())
	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	recs, err := st.Log.Recent(5)
	if err != nil || len(recs) == 0 {
		t.Fatalf("request log: %v (%d records)", err, len(recs))
	}
	if recs[0].Error == "" {
		t.Fatalf("mid-stream copy failure not recorded as an error: %+v", recs[0])
	}
}

// TestCacheNotPoisonedByTruncatedBody: a response cut short by a copy error
// must never be stored; the identical retry reaches the upstream again and
// gets the complete body.
func TestCacheNotPoisonedByTruncatedBody(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			return
		}
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			abortAfterPartial(w)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(successBody))
	})
	_, _, _, ts := newCustomProxy(t, h, settingsWithCache())
	reqBody := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`
	for i := 0; i < 2; i++ {
		resp := doChat(t, ts.URL, reqBody)
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 2 {
		t.Fatalf("upstream calls = %d, want 2 (truncated response must not be cached)", calls)
	}
}

// TestCacheToggleNoNilDeref: enabling the response cache after startup (or
// disabling it again) must neither panic nor keep serving a stale cache.
func TestCacheToggleNoNilDeref(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			return
		}
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(successBody))
	})
	_, live, _, ts := newCustomProxy(t, h, config.DefaultSettings())
	reqBody := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`
	send := func() string {
		resp := doChat(t, ts.URL, reqBody)
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.Header.Get("X-GoProxy-Cache")
	}
	setCache := func(on bool) {
		if _, err := live.Update(func(c *config.Config) error {
			c.Settings.ResponseCache = on
			c.Settings.ResponseCacheMaxMB = 1
			return nil
		}); err != nil {
			t.Fatalf("update: %v", err)
		}
	}
	send() // cache off
	setCache(true)
	if got := send(); got == "hit" {
		t.Fatalf("first request after enabling must not be a hit")
	}
	if got := send(); got != "hit" {
		t.Fatalf("second identical request after enabling = %q, want hit", got)
	}
	setCache(false)
	send()
	mu.Lock()
	defer mu.Unlock()
	if calls != 3 {
		t.Fatalf("upstream calls = %d, want 3 (cache disabled again)", calls)
	}
}

// TestCacheHitAfterVisionBridge: the cache key is computed from the body that
// is forwarded (after the vision bridge rewrote the image), so an identical
// second request with the same image is served from the cache.
func TestCacheHitAfterVisionBridge(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.usageBy["sk-vision"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody, extraHeaders: map[string]string{"Content-Type": "application/json"}}
	z.chatBy["sk-vision"] = zenResult{status: 200, body: `{"choices":[{"message":{"content":"## Summary\nchart\n## Identification\nbar chart\n## Text\n(no text)\n## Layout\n- chart, center\n## Data\nA: 1\n## Uncertain\n(nothing)"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`}
	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
		{ID: "acct-vision", Name: "gpt-5.6-luna", Key: "sk-vision", Enabled: true, Provider: config.ProviderOpenCode},
	}
	srv, _, _, _ := buildProxy(t, z, accts, nil, settingsWithCache())
	srv.opts.Vision = &vision.Bridge{
		Enabled:    true,
		Capability: func(string) bool { return false },
		Reader:     vision.NewReader(srv.opts.Client, nil, srv.opts.Accounts),
		RankedVision: func() []vision.Engine {
			return []vision.Engine{{AccountID: "acct-vision", Model: "gpt-5.6-luna"}}
		},
	}
	ts := setupServer(t, srv)
	var hits []string
	for i := 0; i < 2; i++ {
		resp := doChat(t, ts.URL, visionReadBody())
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		hits = append(hits, resp.Header.Get("X-GoProxy-Cache"))
	}
	if hits[0] == "hit" || hits[1] != "hit" {
		t.Fatalf("cache headers = %v, want [miss hit]", hits)
	}
	if n := z.callsFor("/v1/chat/completions:sk-a"); n != 1 {
		t.Fatalf("main upstream calls = %d, want 1", n)
	}
}

// BenchmarkServeInferenceSmallBody: allocations per small non-streaming
// request through the full handler (upstream stubbed, cache off).
func BenchmarkServeInferenceSmallBody(b *testing.B) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(successBody))
		}
	})
	_, _, _, ts := newCustomProxy(b, h, config.DefaultSettings())
	reqBody := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp := doChat(b, ts.URL, reqBody)
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
}

// TestHealthzNilLive: a server built without a live config still answers
// /healthz (it used to dereference a nil Live).
func TestHealthzNilLive(t *testing.T) {
	s := New(Options{Router: router.New()})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz status = %d, want 200", resp.StatusCode)
	}
}

// TestReplayKeepsProviderPin: a captured body replays with the provider-scoped
// route model it was pinned to, not the bare id the stored copy carries.
func TestReplayKeepsProviderPin(t *testing.T) {
	got := replayBody(store.BodyRecord{
		RouteModel:  "open-design/deepseek-v4.1-flash",
		RequestJSON: []byte(`{"model":"deepseek-v4.1-flash","messages":[]}`),
	})
	var doc struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatalf("decode replay body: %v", err)
	}
	if doc.Model != "open-design/deepseek-v4.1-flash" {
		t.Fatalf("replay model = %q, want the provider-scoped route model", doc.Model)
	}
	if pin := pinnedProvider(doc.Model); pin != config.ProviderOpenDesign {
		t.Fatalf("replay pin = %q, want open-design", pin)
	}
}

// TestReplayRefusesRedactedBody: a body whose stored copy was redacted is
// never forwarded; the replay reports store.ErrBodyRedacted.
func TestReplayRefusesRedactedBody(t *testing.T) {
	var calls atomic.Int32
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(successBody))
	})
	srv, _, _, _ := newCustomProxy(t, h, config.DefaultSettings())
	_, err := srv.ReplayRequest(store.BodyRecord{
		ID: "b1", Path: "/v1/chat/completions", Method: http.MethodPost,
		RequestJSON: []byte(`{"model":"deepseek-v4-flash","messages":[]}`),
		Redacted:    true,
	})
	if !errors.Is(err, store.ErrBodyRedacted) {
		t.Fatalf("replay error = %v, want ErrBodyRedacted", err)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("redacted body reached the upstream %d times", n)
	}
}
