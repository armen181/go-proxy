package proxy

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

// ResponseCache is a bounded in-memory LRU keyed by a SHA-256 hash of the
// normalized request identity. Only non-streaming requests with a 2xx JSON
// response are cached (M1: "cache identical requests to avoid re-billing
// upstream"). It is safe for concurrent use.
type ResponseCache struct {
	mu      sync.Mutex
	max     int64 // total byte cap of cached bodies
	used    int64
	entries map[[32]byte]*list.Element
	lru     *list.List // front = most recently used
}

// cacheEntry is one cached response.
type cacheEntry struct {
	key    [32]byte
	status int
	ct     string // Content-Type
	body   []byte
}

// NewResponseCache builds a bounded response cache with a max size in bytes.
func NewResponseCache(maxBytes int64) *ResponseCache {
	if maxBytes <= 0 {
		maxBytes = 64 << 20
	}
	return &ResponseCache{
		max:     maxBytes,
		entries: map[[32]byte]*list.Element{},
		lru:     list.New(),
	}
}

// Get returns the cached response for key (nil when absent). The returned
// entry is owned by the cache — callers must not mutate it.
func (c *ResponseCache) Get(key [32]byte) (*cacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	c.lru.MoveToFront(el)
	return el.Value.(*cacheEntry), true
}

// Put stores a response, evicting the LRU tail while over the size cap.
// Responses carrying tool calls are never stored — replaying one without
// executing the tool is wrong (see responseHasToolCalls).
func (c *ResponseCache) Put(key [32]byte, status int, ct string, body []byte) {
	if responseHasToolCalls(body) {
		return
	}
	if int64(len(body)) > c.max {
		return // single response larger than the whole cache: never store
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// Replace an existing entry (refresh its LRU position + size).
	if el, ok := c.entries[key]; ok {
		e := el.Value.(*cacheEntry)
		c.used += int64(len(body)) - int64(len(e.body))
		e.status = status
		e.ct = ct
		e.body = append(e.body[:0], body...)
		c.lru.MoveToFront(el)
		c.evictLocked()
		return
	}
	c.entries[key] = c.lru.PushFront(&cacheEntry{key: key, status: status, ct: ct, body: append([]byte(nil), body...)})
	c.used += int64(len(body))
	c.evictLocked()
}

// Len returns the number of cached entries (for tests/diagnostics).
func (c *ResponseCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Size returns the total cached body bytes (for tests/diagnostics).
func (c *ResponseCache) Size() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}

func (c *ResponseCache) evictLocked() {
	for c.used > c.max {
		el := c.lru.Back()
		if el == nil {
			return
		}
		e := el.Value.(*cacheEntry)
		c.used -= int64(len(e.body))
		delete(c.entries, e.key)
		c.lru.Remove(el)
	}
}

// cacheKey computes the SHA-256 hash of the normalized request identity:
// method + path + model + normalized messages JSON + max_tokens + temperature
// + stream flag. The model is the provider-scoped routeModel (e.g.
// "commandcode/deepseek/deepseek-v4-flash") so requests to the same model on
// different providers never share a cache entry.
func cacheKey(method, path, routeModel string, body []byte) [32]byte {
	var m map[string]any
	_ = json.Unmarshal(body, &m) // non-JSON bodies simply contribute no fields
	stream := "false"
	if v, ok := m["stream"].(bool); ok && v {
		stream = "true"
	}
	maxTokens := ""
	switch v := m["max_tokens"].(type) {
	case float64:
		maxTokens = fmt.Sprintf("%.0f", v)
	case string:
		maxTokens = v
	}
	temperature := ""
	switch v := m["temperature"].(type) {
	case float64:
		temperature = fmt.Sprintf("%.6f", v)
	case string:
		temperature = v
	}
	messages := normalizeMessages(m["messages"])
	canonical := method + "\x00" + path + "\x00" + routeModel + "\x00" +
		maxTokens + "\x00" + temperature + "\x00" + stream + "\x00" + messages
	return sha256.Sum256([]byte(canonical))
}

// normalizeMessages renders the request's messages array canonically so
// semantically identical payloads hash the same regardless of key order or
// whitespace. Non-JSON messages fall back to the raw JSON text.
func normalizeMessages(v any) string {
	if v == nil {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

// requestIsStreaming reports whether the request body asks for streaming
// (stream: true). Non-JSON bodies are treated as non-streaming.
func requestIsStreaming(body []byte) bool {
	var doc struct {
		Stream bool `json:"stream"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return false
	}
	return doc.Stream
}

// responseCacheable reports whether an upstream response is safe to cache:
// exactly 200 with an application/json content type. Streaming (SSE), error
// and tool-calling responses are excluded.
func responseCacheable(status int, ct string) bool {
	if status != http.StatusOK {
		return false
	}
	return strings.HasPrefix(strings.ToLower(ct), "application/json")
}

// responseHasToolCalls reports whether a captured JSON response body carries a
// tool call: either a message with a "tool_calls" array or a "finish_reason"
// of "tool_calls". Such responses must never be cached — replaying them would
// pretend the tool was executed without actually running it. The substring
// checks are cheap and safe: tool calls cannot otherwise appear in a
// cache-safe response.
func responseHasToolCalls(body []byte) bool {
	if bytes.Contains(body, []byte(`"tool_calls"`)) {
		return true
	}
	return bytes.Contains(body, []byte(`"finish_reason":"tool_calls"`))
}

// cacheKeyHex renders a cache key as hex (used in the request log for hits).
func cacheKeyHex(key [32]byte) string {
	return hex.EncodeToString(key[:])
}

// cacheCaptureWriter wraps the client ResponseWriter during a forward so the
// response body can be cached (M1). It only records responses that satisfy the
// safety rule (200 + application/json); everything else passes through
// untouched and is never cached. The Flusher/ReaderFrom interfaces are
// preserved so SSE and io.Copy fast paths keep working.
type cacheCaptureWriter struct {
	http.ResponseWriter
	cacheable bool
	status    int
	ct        string
	body      []byte
}

func (w *cacheCaptureWriter) WriteHeader(status int) {
	ct := w.Header().Get("Content-Type")
	if responseCacheable(status, ct) {
		w.cacheable = true
		w.status = status
		w.ct = ct
	} else {
		w.cacheable = false
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *cacheCaptureWriter) Write(p []byte) (int, error) {
	if w.cacheable {
		w.body = append(w.body, p...)
	}
	return w.ResponseWriter.Write(p)
}

func (w *cacheCaptureWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *cacheCaptureWriter) ReadFrom(r io.Reader) (int64, error) {
	if w.cacheable {
		n, err := io.Copy(w, r)
		return n, err
	}
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(w.ResponseWriter, r)
}
