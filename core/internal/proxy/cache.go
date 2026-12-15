package proxy

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
)

// maxCacheCaptureBytes bounds how much of a response the capture writer will
// buffer (matches the default cache cap — Put rejects anything larger anyway).
const maxCacheCaptureBytes = 64 << 20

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

// Get returns the cached response for key (nil when absent). Entries are
// IMMUTABLE — Put/Put-replace always install a fresh *cacheEntry rather than
// mutating a live one, so the returned pointer is safe to read lock-free even
// while a concurrent identical request completes and calls Put.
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
// executing the tool is wrong (see responseHasToolCalls). A replaced entry is
// swapped for a NEW immutable cacheEntry (never mutated in place) so a
// concurrent Get holding the old pointer keeps reading consistent bytes.
func (c *ResponseCache) Put(key [32]byte, status int, ct string, body []byte) {
	if responseHasToolCalls(body) {
		return
	}
	if int64(len(body)) > c.max {
		return // single response larger than the whole cache: never store
	}
	stored := &cacheEntry{key: key, status: status, ct: ct, body: append([]byte(nil), body...)}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		old := el.Value.(*cacheEntry)
		c.used += int64(len(stored.body)) - int64(len(old.body))
		el.Value = stored // swap, don't mutate — old pointer stays valid
		c.lru.MoveToFront(el)
		c.evictLocked()
		return
	}
	c.entries[key] = c.lru.PushFront(stored)
	c.used += int64(len(stored.body))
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
// method + path + routeModel + the ENTIRE canonical request body. Hashing the
// full body (not a field subset) is what makes hits safe: requests differing
// in tools/tool_choice/system/seed/top_p — or /v1/responses requests, which
// carry `input` instead of `messages` — never collide. The `stream` flag
// stays in the hash as defense-in-depth (lookups themselves are restricted to
// non-streaming requests). The model is the provider-scoped routeModel (e.g.
// "commandcode/deepseek/deepseek-v4-flash") so requests to the same model on
// different providers never share an entry.
func cacheKey(method, path, routeModel string, body []byte) [32]byte {
	canonical := body
	var m map[string]any
	if json.Unmarshal(body, &m) == nil {
		// json.Marshal sorts map keys, so the encoding is canonical
		// regardless of the caller's key order/whitespace.
		if b, err := json.Marshal(m); err == nil {
			canonical = b
		}
	}
	h := sha256.New()
	h.Write([]byte(method))
	h.Write([]byte{0})
	h.Write([]byte(path))
	h.Write([]byte{0})
	h.Write([]byte(routeModel))
	h.Write([]byte{0})
	h.Write(canonical)
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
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
// response body can be cached (M1). Only 200 JSON responses are cached — the
// verdict sniffs the FIRST body bytes rather than trusting Content-Type
// alone (some gateways mislabel SSE streams or omit the header;
// codex-router's sse-prefix.mjs). Everything else passes through untouched
// and is never cached. The Flusher/ReaderFrom interfaces are preserved so
// SSE and io.Copy fast paths keep working.
type cacheCaptureWriter struct {
	http.ResponseWriter
	cacheable bool
	// statusOk marks a 200 response (the only status eligible for caching).
	statusOk bool
	status   int
	ct       string
	body     []byte
	// sniff holds leading body bytes until the prefix classification is
	// decisive (SSE vs JSON) or the prefix budget is exhausted.
	sniff   []byte
	decided bool
}

// sniffPrefixBudget bounds how many leading bytes are held for classification.
const sniffPrefixBudget = 512

func (w *cacheCaptureWriter) WriteHeader(status int) {
	w.status = status
	w.statusOk = status == http.StatusOK
	ct := w.Header().Get("Content-Type")
	w.ct = ct
	// Provisional verdict from the Content-Type; the first body bytes get to
	// veto it (an SSE stream mislabeled application/json must not be cached).
	w.cacheable = responseCacheable(status, ct)
	w.ResponseWriter.WriteHeader(status)
}

func (w *cacheCaptureWriter) Write(p []byte) (int, error) {
	if w.statusOk && !w.decided {
		w.sniff = append(w.sniff, p...)
		if isSSE, decisive := classifyBodyPrefix(w.sniff); decisive {
			w.decided = true
			if isSSE {
				w.cacheable = false
			}
			if w.cacheable && len(w.sniff) > 0 {
				if int64(len(w.sniff)) <= maxCacheCaptureBytes {
					w.body = append(w.body, w.sniff...)
				} else {
					w.cacheable = false
				}
			}
			w.sniff = nil
		}
		return w.ResponseWriter.Write(p)
	}
	if w.cacheable {
		// Stop capturing once the body exceeds the cache cap — a huge 200 JSON
		// response would otherwise be fully duplicated in memory only to be
		// discarded by Put. The client still receives every byte.
		if int64(len(w.body)+len(p)) > maxCacheCaptureBytes {
			w.cacheable = false
		} else {
			w.body = append(w.body, p...)
		}
	}
	return w.ResponseWriter.Write(p)
}

// classifyBodyPrefix inspects the leading bytes of a response body and
// reports (isSSE, decisive). It tolerates a UTF-8 BOM and blank lines before
// the first frame. JSON bodies ('{' or '[') are decisive non-SSE; SSE framing
// lines (data:/event:/id:/: comment) are decisive SSE; anything else stays
// undecided until sniffPrefixBudget bytes accumulate (then the provisional
// Content-Type verdict stands).
func classifyBodyPrefix(b []byte) (bool, bool) {
	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
	b = bytes.TrimLeft(b, "\r\n \t")
	if len(b) == 0 {
		return false, false
	}
	for _, prefix := range []string{"data:", "event:", "id:", ":"} {
		if bytes.HasPrefix(b, []byte(prefix)) {
			return true, true
		}
	}
	if b[0] == '{' || b[0] == '[' {
		return false, true
	}
	if len(b) >= sniffPrefixBudget {
		return false, true // inconclusive: keep the Content-Type verdict
	}
	return false, false
}

func (w *cacheCaptureWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *cacheCaptureWriter) ReadFrom(r io.Reader) (int64, error) {
	if w.cacheable {
		// Do NOT io.Copy(w, r): w implements io.ReaderFrom, so that would
		// recurse into this method until stack overflow. Copy into the inner
		// writer while capturing via an explicit Write loop.
		buf := make([]byte, 32*1024)
		var written int64
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return written, werr
				}
				written += int64(n)
			}
			if rerr != nil {
				if rerr == io.EOF {
					return written, nil
				}
				return written, rerr
			}
		}
	}
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(w.ResponseWriter, r)
}
