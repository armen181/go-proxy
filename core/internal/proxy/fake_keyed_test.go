package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// fakeReply is one canned upstream answer.
type fakeReply struct {
	Status int
	Body   string
	Header map[string]string
	Stream bool // 200 only: answer as SSE chunks + [DONE]
}

// keyedFake serves /v1/chat/completions (and /v1/responses, /v1/messages),
// choosing the reply by the request's Bearer token; it counts hits per token
// and remembers the last request body per token.
func keyedFake(t *testing.T, replies map[string]fakeReply) (*httptest.Server, func(token string) int, func(token string) string) {
	t.Helper()
	var mu sync.Mutex
	hits := map[string]int{}
	bodies := map[string]string{}
	h := func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if tok == "" {
			tok = r.Header.Get("x-api-key")
		}
		buf := new(strings.Builder)
		_, _ = fmt.Fprint(buf, readAllString(r))
		mu.Lock()
		hits[tok]++
		bodies[tok] = buf.String()
		mu.Unlock()
		rep, ok := replies[tok]
		if !ok {
			http.Error(w, `{"error":{"message":"unknown key"}}`, http.StatusUnauthorized)
			return
		}
		for k, v := range rep.Header {
			w.Header().Set(k, v)
		}
		if rep.Status == http.StatusOK && rep.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			for _, part := range []string{"hel", "lo"} {
				fmt.Fprintf(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", part)
				if fl != nil {
					fl.Flush()
				}
			}
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rep.Status)
		_, _ = w.Write([]byte(rep.Body))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", h)
	mux.HandleFunc("/v1/responses", h)
	mux.HandleFunc("/v1/messages", h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	count := func(tok string) int { mu.Lock(); defer mu.Unlock(); return hits[tok] }
	last := func(tok string) string { mu.Lock(); defer mu.Unlock(); return bodies[tok] }
	return srv, count, last
}

func readAllString(r *http.Request) string {
	b := new(strings.Builder)
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			return b.String()
		}
	}
}

// okChat is a minimal successful chat.completion body.
const okChat = `{"id":"chatcmpl-1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`

// failoverHarness wires a proxy Server over the given accounts. The router is
// rebuilt on every registry change, as the daemon does (main.go SetOnChange).
type failoverHarness struct {
	ts  *httptest.Server
	reg *accounts.Registry
	rtr *router.Router
	srv *Server
}

func newFailoverHarness(t *testing.T, accts []config.Account, wire func(o *Options)) *failoverHarness {
	t.Helper()
	reg := accounts.NewRegistry(upstream.New("http://127.0.0.1:1"), nil)
	cfg := config.New()
	cfg.Accounts = accts
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rebuild := func() { rtr.RebuildFull(reg, nil, config.DefaultSwitchThreshold, nil) }
	reg.SetOnChange(rebuild)
	rebuild()
	live := config.NewLiveConfig(cfg)
	opts := Options{Accounts: reg, Router: rtr, Live: live.Get}
	if wire != nil {
		wire(&opts)
	}
	srv := New(opts)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &failoverHarness{ts: ts, reg: reg, rtr: rtr, srv: srv}
}

func odAccount(id string) config.Account {
	return config.Account{ID: id, Name: id, Key: "sk-test-" + id, Enabled: true, Provider: config.ProviderOpenDesign}
}

// post sends a chat request and returns status, body and headers.
func (h *failoverHarness) post(t *testing.T, path, body string) (int, string, http.Header) {
	t.Helper()
	resp, err := http.Post(h.ts.URL+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b := new(strings.Builder)
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return resp.StatusCode, b.String(), resp.Header
}

func accountsAccountForTest() accounts.Account {
	return accounts.Account{ID: "x", Enabled: true, Provider: config.ProviderOpenDesign}
}
