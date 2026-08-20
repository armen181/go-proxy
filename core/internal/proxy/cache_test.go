package proxy

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCacheKeyStability(t *testing.T) {
	a := cacheKey(http.MethodPost, "/v1/chat/completions", "deepseek-v4-flash", []byte(
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":100,"temperature":0.7,"stream":false}`))
	b := cacheKey(http.MethodPost, "/v1/chat/completions", "deepseek-v4-flash", []byte(
		`{"max_tokens":100,"temperature":0.7,"stream":false,"messages":[{"role":"user","content":"hi"}],"model":"deepseek-v4-flash"}`))
	if a != b {
		t.Fatalf("semantically identical requests produced different keys")
	}

	// Model is part of the identity: a different model must hash differently
	// (also covers the provider-scoped routeModel, e.g. commandcode/).
	c := cacheKey(http.MethodPost, "/v1/chat/completions", "commandcode/deepseek/deepseek-v4-flash", []byte(
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":100,"temperature":0.7,"stream":false}`))
	if a == c {
		t.Fatalf("different models produced the same key")
	}

	// Stream flag is part of the identity.
	d := cacheKey(http.MethodPost, "/v1/chat/completions", "deepseek-v4-flash", []byte(
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":100,"temperature":0.7,"stream":true}`))
	if a == d {
		t.Fatalf("stream:true and stream:false produced the same key")
	}

	// Path and method are part of the identity.
	e := cacheKey(http.MethodPost, "/v1/responses", "deepseek-v4-flash", []byte(
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":100,"temperature":0.7,"stream":false}`))
	if a == e {
		t.Fatalf("different path produced the same key")
	}
	f := cacheKey("GET", "/v1/chat/completions", "deepseek-v4-flash", []byte(
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":100,"temperature":0.7,"stream":false}`))
	if a == f {
		t.Fatalf("different method produced the same key")
	}

	// Different message content must hash differently.
	g := cacheKey(http.MethodPost, "/v1/chat/completions", "deepseek-v4-flash", []byte(
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"bye"}],"max_tokens":100,"temperature":0.7,"stream":false}`))
	if a == g {
		t.Fatalf("different message content produced the same key")
	}
}

func TestCacheStoreAndHit(t *testing.T) {
	c := NewResponseCache(1 << 20) // 1 MB
	body := []byte(`{"id":"c1","choices":[]}`)
	key := cacheKey(http.MethodPost, "/v1/chat/completions", "deepseek-v4-flash", []byte(
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`))
	if _, ok := c.Get(key); ok {
		t.Fatalf("cache hit before store")
	}
	c.Put(key, 200, "application/json", body)
	got, ok := c.Get(key)
	if !ok {
		t.Fatalf("cache miss after store")
	}
	if got.status != 200 || got.ct != "application/json" {
		t.Fatalf("cached entry wrong: %+v", got)
	}
	if !bytes.Equal(got.body, body) {
		t.Fatalf("cached body wrong: %q", got.body)
	}
	// The cached body is a copy — mutating the source must not corrupt it.
	body[0] = 'x'
	if got.body[0] == 'x' {
		t.Fatalf("cache did not copy the body")
	}
}

func TestCacheLRUEviction(t *testing.T) {
	body := []byte(`{"id":"entry","body":"1234"}`)
	// Cap sized for exactly two entries.
	c := NewResponseCache(int64(len(body)) * 2)
	key1 := cacheKey(http.MethodPost, "/v1/chat/completions", "deepseek-v4-flash", []byte(
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"one"}]}`))
	key2 := cacheKey(http.MethodPost, "/v1/chat/completions", "deepseek-v4-flash", []byte(
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"two"}]}`))
	key3 := cacheKey(http.MethodPost, "/v1/chat/completions", "deepseek-v4-flash", []byte(
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"three"}]}`))

	// key1 is the oldest: adding key3 evicts key1 (LRU), key2 stays.
	c.Put(key1, 200, "application/json", body)
	c.Put(key2, 200, "application/json", body)
	c.Put(key3, 200, "application/json", body)
	if _, ok := c.Get(key1); ok {
		t.Fatalf("key1 (LRU) survived eviction under the size cap")
	}
	if _, ok := c.Get(key2); !ok {
		t.Fatalf("key2 evicted though it was more recently used than key1")
	}
	if _, ok := c.Get(key3); !ok {
		t.Fatalf("key3 (newest) missing")
	}

	// Touch key2 (now most recent), then add key3' → the LRU tail (key3) is
	// evicted and key2 survives.
	_, _ = c.Get(key2)
	key3prime := cacheKey(http.MethodPost, "/v1/chat/completions", "deepseek-v4-flash", []byte(
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"three-prime"}]}`))
	c.Put(key3prime, 200, "application/json", body)
	if _, ok := c.Get(key2); !ok {
		t.Fatalf("recently-touched key2 evicted before key3")
	}
	if _, ok := c.Get(key3prime); !ok {
		t.Fatalf("key3prime missing after replace")
	}
	if _, ok := c.Get(key3); ok {
		t.Fatalf("key3 (LRU tail) not evicted")
	}
}

func TestCacheOversizedEntryNotStored(t *testing.T) {
	c := NewResponseCache(10) // smaller than the body
	key := cacheKey(http.MethodPost, "/v1/chat/completions", "deepseek-v4-flash", []byte(
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`))
	c.Put(key, 200, "application/json", []byte(`{"id":"too-large-body"}`))
	if c.Len() != 0 {
		t.Fatalf("oversized entry stored: len = %d", c.Len())
	}
}

func TestCacheReplaceRefreshesSize(t *testing.T) {
	c := NewResponseCache(100)
	key := cacheKey(http.MethodPost, "/v1/chat/completions", "deepseek-v4-flash", []byte(
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`))
	c.Put(key, 200, "application/json", []byte(`{"a":"1234567890"}`)) // 16 bytes
	small := []byte(`{"a":"x"}`)                                      // 8 bytes
	c.Put(key, 200, "application/json", small)
	if c.Len() != 1 {
		t.Fatalf("replace changed entry count: %d", c.Len())
	}
	if c.Size() != int64(len(small)) {
		t.Fatalf("size after replace = %d, want %d", c.Size(), len(small))
	}
}

func TestRequestIsStreaming(t *testing.T) {
	if requestIsStreaming([]byte(`{"stream":true,"model":"m"}`)) != true {
		t.Fatalf("stream:true not detected")
	}
	if requestIsStreaming([]byte(`{"stream":false,"model":"m"}`)) != false {
		t.Fatalf("stream:false misdetected")
	}
	if requestIsStreaming([]byte(`{"model":"m"}`)) != false {
		t.Fatalf("absent stream misdetected")
	}
	if requestIsStreaming([]byte(`not json`)) != false {
		t.Fatalf("non-JSON body misdetected")
	}
}

func TestResponseCacheable(t *testing.T) {
	if !responseCacheable(200, "application/json") {
		t.Fatalf("200 JSON should be cacheable")
	}
	if !responseCacheable(200, "application/json; charset=utf-8") {
		t.Fatalf("200 JSON with charset should be cacheable")
	}
	if responseCacheable(200, "text/event-stream") {
		t.Fatalf("SSE must never be cached")
	}
	if responseCacheable(429, "application/json") {
		t.Fatalf("error status must never be cached")
	}
	if responseCacheable(200, "text/plain") {
		t.Fatalf("non-JSON content-type must never be cached")
	}
}

func TestResponseHasToolCalls(t *testing.T) {
	// A message with a tool_calls array must be excluded.
	if !responseHasToolCalls([]byte(`{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)) {
		t.Fatalf("message tool_calls not detected")
	}
	// A bare finish_reason of "tool_calls" (no tool_calls key) must be excluded.
	if !responseHasToolCalls([]byte(`{"choices":[{"message":{"role":"assistant","content":"x"},"finish_reason":"tool_calls"}]}`)) {
		t.Fatalf("finish_reason tool_calls not detected")
	}
	// A normal completion must stay cacheable.
	if responseHasToolCalls([]byte(`{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)) {
		t.Fatalf("normal completion flagged as a tool call")
	}
	if responseHasToolCalls([]byte(`{"id":"c1","choices":[]}`)) {
		t.Fatalf("empty completion flagged as a tool call")
	}
	if responseHasToolCalls(nil) {
		t.Fatalf("empty body flagged as a tool call")
	}
}

func TestCacheToolCallsNeverStored(t *testing.T) {
	c := NewResponseCache(1 << 20)
	key := cacheKey(http.MethodPost, "/v1/chat/completions", "deepseek-v4-flash", []byte(
		`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`))
	c.Put(key, 200, "application/json", []byte(
		`{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`))
	if c.Len() != 0 {
		t.Fatalf("tool-call response stored: len = %d", c.Len())
	}
	if _, ok := c.Get(key); ok {
		t.Fatalf("tool-call response reachable via Get")
	}
	// Sanity: the same key with a normal body still caches.
	c.Put(key, 200, "application/json", []byte(`{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`))
	if c.Len() != 1 {
		t.Fatalf("normal response not stored: len = %d", c.Len())
	}
}

// TestClassifyBodyPrefix: SSE framing is decisive even when the Content-Type
// lies; JSON bodies are decisive non-SSE; BOM/blank-line noise is tolerated;
// inconclusive prefixes stay undecided until the budget.
func TestClassifyBodyPrefix(t *testing.T) {
	cases := []struct {
		in    string
		sse   bool
		decis bool
	}{
		{"data: {\"x\":1}\n\n", true, true},
		{"event: message\n", true, true},
		{": keep-alive\n", true, true},
		{"\r\n\ndata: hi\n", true, true},
		{"\xef\xbb\xbfdata: bom\n", true, true},
		{"{\"id\":\"chatcmpl-1\"}", false, true},
		{"[{\"a\":1}]", false, true},
		{"  \n\t ", false, false},
		{"??", false, false},
	}
	for _, c := range cases {
		sse, decis := classifyBodyPrefix([]byte(c.in))
		if sse != c.sse || decis != c.decis {
			t.Fatalf("classifyBodyPrefix(%q) = (%v,%v), want (%v,%v)", c.in, sse, decis, c.sse, c.decis)
		}
	}
}

// TestCacheCaptureRejectsMislabeledSSE: a 200 response claiming
// application/json but streaming SSE frames is never cached.
func TestCacheCaptureRejectsMislabeledSSE(t *testing.T) {
	rec := httptest.NewRecorder()
	cw := &cacheCaptureWriter{ResponseWriter: rec}
	cw.Header().Set("Content-Type", "application/json")
	cw.WriteHeader(http.StatusOK)
	_, _ = cw.Write([]byte("data: {\"token\":\"a\"}\n\n"))
	_, _ = cw.Write([]byte("data: [DONE]\n\n"))
	if cw.cacheable {
		t.Fatalf("mislabeled SSE response must not be cacheable")
	}
	if len(cw.body) != 0 {
		t.Fatalf("body captured for an SSE stream: %q", cw.body)
	}
	// The client still received everything.
	if !bytes.Contains(rec.Body.Bytes(), []byte("data: [DONE]")) {
		t.Fatalf("client missed bytes: %q", rec.Body.String())
	}
}
