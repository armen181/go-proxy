package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// parseStreamingUsage drains a non-streaming upstream response body and parses
// token usage from it (mirrors: the mirror call does not stream to any
// client, so the full body is available). Command Code gateway NDJSON finish
// events carry the usage in totalUsage (OpenAI/Anthropic shapes are handled by
// parseUsageTokens).
func parseStreamingUsage(resp *http.Response) store.Tokens {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return store.Tokens{}
	}
	// NDJSON: scan each line for a finish event with totalUsage.
	var doc struct {
		Type       string `json:"type"`
		TotalUsage *struct {
			InputTokens       int `json:"inputTokens"`
			OutputTokens      int `json:"outputTokens"`
			TotalTokens       int `json:"totalTokens"`
			InputTokenDetails *struct {
				CacheReadTokens *int `json:"cacheReadTokens"`
			} `json:"inputTokenDetails"`
		} `json:"totalUsage"`
	}
	lines := strings.Split(string(body), "\n")
	for _, ln := range lines {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		if json.Unmarshal([]byte(ln), &doc) == nil && doc.TotalUsage != nil {
			t := doc.TotalUsage
			// The gateway's inputTokens includes cache reads (OpenAI-style);
			// keep them as the Cached subset and never re-add them to Total.
			cached := 0
			cachePresent := false
			if t.InputTokenDetails != nil && t.InputTokenDetails.CacheReadTokens != nil {
				cached = *t.InputTokenDetails.CacheReadTokens
				cachePresent = true
			}
			provenance := store.CacheUnknown
			if cachePresent {
				if cached > 0 {
					provenance = store.CacheObserved
				} else {
					provenance = store.CacheSynthesized
				}
			}
			return store.Tokens{
				Input:           t.InputTokens,
				Output:          t.OutputTokens,
				Cached:          cached,
				Total:           t.InputTokens + t.OutputTokens,
				Reported:        true,
				CacheProvenance: provenance,
			}
		}
	}
	return parseUsageTokens(body)
}

// pipeResponse streams an upstream response to the client byte-for-byte,
// flushing after every chunk. It returns parsed token usage if available.
// Command Code responses (gateway NDJSON) are converted to OpenAI SSE on the
// fly; a caller that asked for a whole response (stream:false) gets one JSON
// body assembled from the stream instead of an SSE stream it never asked for.
//
// The returned error is the first failed copy (an upstream read or a client
// write), or nil when the whole answer had come through by then. The status
// line is already sent, so the caller records it on the request instead of
// retrying.
func (s *Server) pipeResponse(w http.ResponseWriter, resp *http.Response, isCommand bool, streaming bool, model string) (store.Tokens, error) {
	defer func() { _ = resp.Body.Close() }()
	copyInferenceHeaders(w.Header(), resp.Header)
	if isCommand && !streaming {
		// Non-streaming caller: assemble the chat.completions body from the
		// converted chunks and write it once, with a real Content-Length
		// (codex-router relay.mjs:111-130). Headers are not yet committed,
		// so a mid-stream gateway error can still surface as a 502.
		return s.pipeCommandNonStreaming(w, resp.StatusCode, model, resp), nil
	}
	if isCommand {
		w.Header().Set("Content-Type", "text/event-stream")
	}
	w.WriteHeader(resp.StatusCode)

	var tokens store.Tokens
	if flusher, ok := w.(http.Flusher); ok {
		fw := &flushWriter{w: w, f: flusher}
		if isCommand {
			// Convert gateway NDJSON → OpenAI SSE incrementally (first
			// frame before upstream EOF) and sniff usage from the
			// converted stream (usage arrives in the finish event).
			conv := &upstream.CommandStreamConverter{}
			conv.RestoreToolNames(upstream.ToolNameRestore(resp.Request))
			pr := &sniffReader{r: &commandToSSEReader{src: resp.Body, conv: conv}}
			_, copyErr := io.Copy(fw, pr)
			return pr.tokens, pr.copyError(copyErr)
		}
		// Sniff a small prefix so we can parse usage for JSON/SSE responses
		// while still streaming transparently.
		pr := &sniffReader{r: resp.Body}
		_, copyErr := io.Copy(fw, pr)
		return pr.tokens, pr.copyError(copyErr)
	}
	_, copyErr := io.Copy(w, resp.Body)
	return tokens, copyErr
}

// sniffWindow is how much of a reply the sniffer keeps at each end: the first
// sniffWindow bytes (Anthropic message_start and any early usage) and the last
// sniffWindow bytes (the final usage of a chat, Responses or SSE reply).
const sniffWindow = 64 << 10

// sniffReader forwards a reply unchanged while recording its usage. It keeps a
// head and a tail window and parses them once, when the reply ends (EOF or a
// read error), so a reply of any size is sniffed in one pass with no per-read
// re-parse. A reply shorter than sniffWindow is parsed whole.
type sniffReader struct {
	r      io.Reader
	head   []byte
	tail   []byte
	total  int
	parsed bool
	tokens store.Tokens
}

func (s *sniffReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.observe(p[:n])
	}
	if err != nil && !s.parsed {
		s.parse()
	}
	return n, err
}

// copyError drops a copy error that came after the end of the answer. Clients
// such as opencode close the connection at the end marker, often before the
// provider has closed its side; nothing was lost.
func (s *sniffReader) copyError(err error) error {
	if err != nil && streamEnded(s.tail) {
		return nil
	}
	return err
}

// observe appends one chunk to the head window and the sliding tail window.
func (s *sniffReader) observe(b []byte) {
	s.total += len(b)
	if room := sniffWindow - len(s.head); room > 0 {
		k := min(room, len(b))
		s.head = append(s.head, b[:k]...)
	}
	s.tail = append(s.tail, b...)
	// Trim lazily: let the tail grow to twice the window, then keep the last
	// window, so the copy cost is amortized instead of per read.
	if len(s.tail) > 2*sniffWindow {
		s.tail = append(s.tail[:0:0], s.tail[len(s.tail)-sniffWindow:]...)
	}
}

// parse extracts usage once the reply has ended. A whole reply is parsed from
// the head. A larger one folds the head (early usage) and the tail (final
// usage) together, the tail winning for any counter it reports.
func (s *sniffReader) parse() {
	s.parsed = true
	var tokens store.Tokens
	if s.total <= len(s.head) {
		tokens = parseUsageTokens(s.head)
	} else {
		tokens = parseUsageTokens(s.head)
		if tail, ok := parseTailUsage(s.tail); ok {
			tokens = mergeUsage(tokens, tail)
		} else {
			tokens = mergeUsage(tokens, parseUsageTokens(s.tail))
		}
	}
	if tokens.Reported || tokens.Input > 0 || tokens.Output > 0 || tokens.Total > 0 ||
		tokens.Cached > 0 || tokens.CacheWrite > 0 {
		s.tokens = tokens
	}
}

// writeUpstreamError passes an upstream error response through unchanged
// (status, retry-after, content-type, body).
func writeUpstreamError(w http.ResponseWriter, resp *http.Response, uerr *upstream.Error, body []byte) {
	h := w.Header()
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		h.Set("Content-Type", ct)
	} else {
		h.Set("Content-Type", "text/plain;charset=UTF-8")
	}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		h.Set("Retry-After", ra)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func writeBadGateway(w http.ResponseWriter, err error) {
	http.Error(w, "upstream request failed: "+err.Error(), http.StatusBadGateway)
}

// writeMalformedBody renders an unusable client body as the 400 it is. Before
// this, a body that failed JSON decoding inside the Command Code converter was
// returned as a transport error and surfaced as 502 Bad Gateway, blaming the
// upstream for a client mistake.
func writeMalformedBody(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    "invalid_request_error",
			"message": err.Error(),
		},
	})
}

func writeAuthError(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"type": "AuthError", "message": msg},
	})
}

// writeBudgetExceeded renders the per-user monthly budget rejection as a 429
// JSON error (opencode surfaces the message to the user).
func writeBudgetExceeded(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    "BudgetExceededError",
			"message": "user monthly budget exceeded",
		},
	})
}

// writeRateLimitExceeded renders the per-user rate-limit rejection as a 429
// JSON error with a Retry-After header (seconds until the minute bucket
// rolls over).
func writeRateLimitExceeded(w http.ResponseWriter, retryAfterSecs int) {
	if retryAfterSecs < 1 {
		retryAfterSecs = 1
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfterSecs))
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    "RateLimitExceededError",
			"message": fmt.Sprintf("user rate limit exceeded (retry in %ds)", retryAfterSecs),
		},
	})
}

// writeUnsupportedProtocol renders the refusal for a model that the proxy
// cannot serve over the requested endpoint (400 invalid_request_error).
func writeUnsupportedProtocol(w http.ResponseWriter, model, path string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    "invalid_request_error",
			"message": fmt.Sprintf("model %s is not served over %s", model, path),
		},
	})
}

// writeModelAccessDenied renders the per-user model access rejection as a 403
// JSON error (opencode surfaces the message to the user).
func writeModelAccessDenied(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    "ModelAccessDeniedError",
			"message": "model not allowed for this user",
		},
	})
}

// writeSynthesizedLimit renders a router-synthesized GoUsageLimitError as an
// HTTP response with retry-after preserved.
func writeSynthesizedLimit(w http.ResponseWriter, err *upstream.Error) {
	h := w.Header()
	h.Set("Content-Type", "text/plain;charset=UTF-8")
	if err.RetryAfterSecs > 0 {
		h.Set("Retry-After", fmt.Sprintf("%d", err.RetryAfterSecs))
	}
	w.WriteHeader(err.StatusCode)
	payload := map[string]any{
		"type":  "error",
		"error": map[string]any{"type": err.Type, "message": err.Message},
		"metadata": map[string]any{
			"workspace": err.Workspace,
			"limitName": err.LimitName,
		},
	}
	_ = json.NewEncoder(w).Encode(payload)
}

// flushWriter flushes after every write so SSE chunks reach opencode promptly.
type flushWriter struct {
	w io.Writer
	f http.Flusher
}

func (fw *flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if err == nil {
		fw.f.Flush()
	}
	return n, err
}

var _ io.Writer = (*flushWriter)(nil)
