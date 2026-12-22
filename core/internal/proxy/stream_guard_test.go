package proxy

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

const goodStream = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n" +
	"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
	"data: [DONE]\n\n"

// A stream that fails before any byte reached the client fails over silently
// to the next account.
func TestStalledStreamBeforeContentFailsOver(t *testing.T) {
	old := upstreamStreamStall
	upstreamStreamStall = 100 * time.Millisecond
	t.Cleanup(func() { upstreamStreamStall = old })

	var od1Hits, od2Hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if tok == "sk-test-od1" {
			od1Hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		od2Hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, goodStream)
	}))
	t.Cleanup(srv.Close)
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), odAccount("od2")}, odWire(srv.URL))
	status, body, _ := h.post(t, "/open-design/v1/chat/completions",
		`{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if status != 200 || !strings.Contains(body, `"content":"hello"`) || !strings.Contains(body, "[DONE]") {
		t.Fatalf("status=%d body=%s; want the second account's stream", status, body)
	}
	if strings.Contains(body, "upstream stream interrupted") {
		t.Fatalf("the failed try leaked an error after failover: %s", body)
	}
	if od1Hits.Load() != 1 || od2Hits.Load() != 1 {
		t.Fatalf("hits od1=%d od2=%d, want 1 and 1", od1Hits.Load(), od2Hits.Load())
	}
}

// A clean EOF before the first byte (no finish event) is also a failed try
// and fails over silently.
func TestEmptyStreamBeforeContentFailsOver(t *testing.T) {
	var od1Hits, od2Hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		w.Header().Set("Content-Type", "text/event-stream")
		if tok == "sk-test-od1" {
			od1Hits.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		od2Hits.Add(1)
		_, _ = io.WriteString(w, goodStream)
	}))
	t.Cleanup(srv.Close)
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), odAccount("od2")}, odWire(srv.URL))
	status, body, _ := h.post(t, "/open-design/v1/chat/completions",
		`{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if status != 200 || !strings.Contains(body, "[DONE]") || od1Hits.Load() != 1 || od2Hits.Load() != 1 {
		t.Fatalf("status=%d body=%s hits=%d/%d", status, body, od1Hits.Load(), od2Hits.Load())
	}
}

// A stream that stalls after content reached the client ends with a protocol
// error event instead of a clean end.
func TestStalledStreamAfterContentSendsErrorEvent(t *testing.T) {
	old := upstreamStreamStall
	upstreamStreamStall = 100 * time.Millisecond
	t.Cleanup(func() { upstreamStreamStall = old })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"partial"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	h := newFailoverHarness(t, []config.Account{odAccount("od1")}, odWire(srv.URL))
	status, body, _ := h.post(t, "/open-design/v1/chat/completions",
		`{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if status != 200 || !strings.Contains(body, "partial") {
		t.Fatalf("status=%d body=%s; want the partial content", status, body)
	}
	if !strings.Contains(body, `"type":"upstream_error"`) || !strings.Contains(body, "stream stalled") {
		t.Fatalf("no stream error event after the stall: %s", body)
	}
	if strings.Contains(body, "[DONE]") {
		t.Fatalf("a stalled stream must not look complete: %s", body)
	}
}

// A clean EOF without the finish event after content is reported as an error
// event too.
func TestTruncatedStreamAfterContentSendsErrorEvent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"partial"}}]}`+"\n\n")
	}))
	t.Cleanup(srv.Close)
	h := newFailoverHarness(t, []config.Account{odAccount("od1")}, odWire(srv.URL))
	status, body, _ := h.post(t, "/open-design/v1/chat/completions",
		`{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if status != 200 || !strings.Contains(body, "partial") || !strings.Contains(body, "upstream stream interrupted") {
		t.Fatalf("status=%d body=%s; want partial content plus an error event", status, body)
	}
}

// Holds send protocol-native empty data events (counted by clients), never
// SSE comments.
func TestHoldKeepAliveUsesCountedDataEvents(t *testing.T) {
	now := time.Unix(1700000000, 0)
	for _, tc := range []struct {
		protocol, model string
		wants           []string
	}{
		{"chat", "m1", []string{"data: ", `"object":"chat.completion.chunk"`, `"delta":{}`, `"model":"m1"`}},
		{"messages", "m1", []string{"event: ping\ndata: ", `"type":"ping"`}},
		{"responses", "m1", []string{"event: response.in_progress\ndata: ", `"type":"response.in_progress"`}},
	} {
		var b bytes.Buffer
		if err := writeHoldKeepAlive(&b, tc.protocol, tc.model, now); err != nil {
			t.Fatalf("%s: %v", tc.protocol, err)
		}
		out := b.String()
		if strings.HasPrefix(out, ":") {
			t.Fatalf("%s sent an SSE comment: %q", tc.protocol, out)
		}
		for _, want := range tc.wants {
			if !strings.Contains(out, want) {
				t.Fatalf("%s output misses %q: %q", tc.protocol, want, out)
			}
		}
	}
}
