package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// pipelineChatBody builds a chat request of about size bytes: alternating
// user/assistant text turns, one big integer (M2) and a streaming flag off.
// It is deterministic so benchmark runs are comparable.
func pipelineChatBody(size int) []byte {
	var b strings.Builder
	b.Grow(size + 1024)
	b.WriteString(`{"model":"deepseek-v4-flash","seed":12345678901234567891,"max_tokens":4096,"stream":false,"messages":[`)
	text := strings.Repeat("lorem ipsum dolor sit amet, consectetur adipiscing elit. ", 24)
	for i := 0; b.Len() < size; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		fmt.Fprintf(&b, `{"role":%q,"content":"turn %d %s"}`, role, i, text)
	}
	b.WriteString(`]}`)
	return []byte(b.String())
}

// pipelineUpstream is a fake OpenCode chat upstream: it drains the forwarded
// body and answers a fixed, valid completion.
func pipelineUpstream(tb testing.TB) *httptest.Server {
	tb.Helper()
	const reply = `{"id":"chatcmpl-bench","object":"chat.completion","model":"deepseek-v4-flash",` +
		`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(reply))
	})
	srv := httptest.NewServer(mux)
	tb.Cleanup(srv.Close)
	return srv
}

// newPipelineServer wires a Server with one OpenCode account against the fake
// upstream. It mirrors the harness used by the other proxy tests.
func newPipelineServer(tb testing.TB) *Server {
	tb.Helper()
	up := pipelineUpstream(tb)
	reg := accounts.NewRegistry(upstream.New(up.URL), nil)
	reg.AddKnown("oc1", "sk-test-bench", true, config.ProviderOpenCode)
	rtr := router.New()
	rtr.Rebuild(reg, nil, config.DefaultSwitchThreshold)
	live := config.NewLiveConfig(config.New())
	return New(Options{
		Accounts: reg,
		Router:   rtr,
		Client:   upstream.New(up.URL),
		Live:     live.Get,
	})
}

// BenchmarkServeInferencePipeline pushes a 4.5 MB chat body through the full
// serveInference path (fake upstream, no capture, no cache). Its B/op is the
// parse-once target: below 3x the body size.
func BenchmarkServeInferencePipeline(b *testing.B) {
	const size = 4_500_000
	srv := newPipelineServer(b)
	body := pipelineChatBody(size)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-test-client")
		w := httptest.NewRecorder()
		var rec store.RequestRecord
		srv.serveInference(req.Context(), w, req, "/v1/chat/completions", http.MethodPost, upstream.AuthBearer, body, &rec)
		if w.Code != http.StatusOK {
			b.Fatalf("status = %d: %s", w.Code, w.Body.String())
		}
	}
}
