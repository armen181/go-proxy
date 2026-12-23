package proxy

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// odUpstreamErr is Open-Design's answer when its backend fails (live, 4 in
// 4000 requests, each followed by successes of the same size).
const odUpstreamErr = `{"error":{"code":"upstream_error","message":"[code=upstream_error] The request could not be completed.","type":"upstream_error"}}`

// seqFake answers each key with its replies in order (the last one repeats)
// and counts the hits per key.
func seqFake(t *testing.T, replies map[string][]fakeReply) (*httptest.Server, func(string) int) {
	t.Helper()
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		n := hits[tok]
		hits[tok]++
		mu.Unlock()
		seq := replies[tok]
		if len(seq) == 0 {
			http.Error(w, `{"error":{"message":"unknown key"}}`, http.StatusUnauthorized)
			return
		}
		rep := seq[min(n, len(seq)-1)]
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rep.Status)
		_, _ = w.Write([]byte(rep.Body))
	}))
	t.Cleanup(srv.Close)
	return srv, func(k string) int { mu.Lock(); defer mu.Unlock(); return hits[k] }
}

func TestOpenDesignUpstreamErrorIsTransient(t *testing.T) {
	resp := &http.Response{StatusCode: 400, Header: http.Header{}}
	if e := upstream.ParseOpenDesignError(resp, []byte(odUpstreamErr)); !upstream.IsTransientUpstream(e) {
		t.Fatalf("%+v not transient", e)
	}
	bad := `{"error":{"code":"invalid_request_error","message":"messages: field required","type":"invalid_request_error"}}`
	if e := upstream.ParseOpenDesignError(resp, []byte(bad)); upstream.IsTransientUpstream(e) {
		t.Fatalf("an ordinary 400 was taken as transient: %+v", e)
	}
}

// The only account: one retry on the same account, then success.
func TestTransientUpstreamErrorRetriedOnce(t *testing.T) {
	od, hits := seqFake(t, map[string][]fakeReply{
		"sk-test-od1": {{Status: 400, Body: odUpstreamErr}, {Status: 200, Body: okChat}},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("od1")}, odWire(od.URL))
	status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 200 || hits("sk-test-od1") != 2 {
		t.Fatalf("status=%d hits=%d body=%s; want 200 after one retry", status, hits("sk-test-od1"), body)
	}
}

// Still failing after the retry: a 502 the client retries, with the
// provider's message; never more than one extra try.
func TestTransientUpstreamErrorStillFailingIs502(t *testing.T) {
	od, hits := seqFake(t, map[string][]fakeReply{"sk-test-od1": {{Status: 400, Body: odUpstreamErr}}})
	h := newFailoverHarness(t, []config.Account{odAccount("od1")}, odWire(od.URL))
	status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != http.StatusBadGateway || !strings.Contains(body, "could not be completed") || hits("sk-test-od1") != 2 {
		t.Fatalf("status=%d hits=%d body=%s; want 502 after exactly one retry", status, hits("sk-test-od1"), body)
	}
}

// With another account the request moves on instead of retrying.
func TestTransientUpstreamErrorFailsOver(t *testing.T) {
	od, hits := seqFake(t, map[string][]fakeReply{
		"sk-test-od1": {{Status: 400, Body: odUpstreamErr}},
		"sk-test-od2": {{Status: 200, Body: okChat}},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), odAccount("od2")}, odWire(od.URL))
	status, _, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 200 || hits("sk-test-od1") != 1 || hits("sk-test-od2") != 1 {
		t.Fatalf("status=%d hits od1=%d od2=%d; want 200 from od2", status, hits("sk-test-od1"), hits("sk-test-od2"))
	}
}

// An ordinary 400 (a bad request) is passed through at once, not retried.
func TestOrdinary400NotRetried(t *testing.T) {
	bad := `{"error":{"code":"invalid_request_error","message":"messages: field required","type":"invalid_request_error"}}`
	od, hits := seqFake(t, map[string][]fakeReply{"sk-test-od1": {{Status: 400, Body: bad}}})
	h := newFailoverHarness(t, []config.Account{odAccount("od1")}, odWire(od.URL))
	status, _, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 400 || hits("sk-test-od1") != 1 {
		t.Fatalf("status=%d hits=%d; want the 400 passed through once", status, hits("sk-test-od1"))
	}
}

// A failed try is logged with the provider's request ids, the time it took
// and the request's shape (counts and sizes, never its text), so a failure
// can be reported to the provider and compared with the ones that work.
func TestFailedTryLogsIDsAndShape(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", "req-test-0001")
		w.Header().Set("Cf-Ray", "ray-test-FRA")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(odUpstreamErr))
	}))
	t.Cleanup(srv.Close)
	h := newFailoverHarness(t, []config.Account{odAccount("od1")}, odWire(srv.URL))
	req := `{"model":"deepseek-v4.1-flash","stream":true,"max_tokens":32000,"reasoning_effort":"high",
"tools":[{"type":"function","function":{"name":"read"}},{"type":"function","function":{"name":"bash"}}],
"messages":[{"role":"system","content":"SECRET-SYSTEM-TEXT"},{"role":"user","content":[{"type":"text","text":"SECRET-PROMPT-TEXT"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]},
{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
{"role":"tool","tool_call_id":"c1","content":"SECRET-FILE-CONTENT"},{"role":"user","content":"next"}]}`
	h.post(t, "/open-design/v1/chat/completions", req)
	got := logs.String()
	for _, want := range []string{"request-id req-test-0001", "cf-ray ray-test-FRA", "after ", "5 messages", "1 tool results", "1 images", "2 tools", "max_tokens 32000", "effort high", "stream true", "est ~"} {
		if !strings.Contains(got, want) {
			t.Errorf("log lacks %q:\n%s", want, got)
		}
	}
	for _, secret := range []string{"SECRET-SYSTEM-TEXT", "SECRET-PROMPT-TEXT", "SECRET-FILE-CONTENT", "AAAA"} {
		if strings.Contains(got, secret) {
			t.Fatalf("the log carries request text %q:\n%s", secret, got)
		}
	}
}
