package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

var (
	// upstreamStreamStall is how long an upstream reply may go silent (after
	// the response headers arrived) before the attempt is aborted. A silent
	// stream is indistinguishable from a dead connection; aborting it lets the
	// client retry instead of hanging forever.
	upstreamStreamStall = 5 * time.Minute
	// upstreamFirstContent limits the wait for a stream's first content, from
	// the moment the provider answered with the headers. The upload does not
	// count: over a slow line it can take minutes, and cutting the reply off
	// then would only start it again. The longest prefill seen (1M tokens)
	// takes a little over 2 minutes. A provider without headers is given up
	// after the transport's own limit (upstream.NewTransport).
	upstreamFirstContent = 240 * time.Second
)

// errUpstreamStreamStalled marks a body read stopped by the stall watchdog.
var errUpstreamStreamStalled = errors.New("upstream stream stalled")

// errUpstreamStreamTruncated marks an SSE reply that ended (clean EOF or a
// transport error) without the end of the answer.
var errUpstreamStreamTruncated = errors.New("upstream stream ended before completion")

// stallReadCloser aborts a reply whose provider goes silent. The timer runs
// only while a read waits for the provider, so a slow client is never taken
// for a silent provider. When it fires, the body is closed and the read
// returns an error wrapping errUpstreamStreamStalled.
type stallReadCloser struct {
	rc io.ReadCloser
	// limit is how long the next read may wait.
	limit   func() time.Duration
	stalled atomic.Bool
}

func newStallReadCloser(rc io.ReadCloser, limit func() time.Duration) *stallReadCloser {
	return &stallReadCloser{rc: rc, limit: limit}
}

func (s *stallReadCloser) Read(p []byte) (int, error) {
	limit := s.limit()
	timer := time.AfterFunc(max(limit, 0), func() {
		s.stalled.Store(true)
		_ = s.rc.Close()
	})
	n, err := s.rc.Read(p)
	timer.Stop()
	if err != nil && s.stalled.Load() {
		return n, fmt.Errorf("%w (waited %s)", errUpstreamStreamStalled, limit.Round(time.Millisecond))
	}
	return n, err
}

func (s *stallReadCloser) Close() error { return s.rc.Close() }

// streamErrorFrame is an error as an event in the stream format the client
// speaks. A client treats it as a failed reply and retries; without it a cut
// stream could pass for a whole answer.
func streamErrorFrame(protocol, typ, code, msg string) []byte {
	event := "event: error\n"
	var v any
	switch protocol {
	case "messages":
		v = map[string]any{"type": "error", "error": map[string]any{"type": typ, "message": msg}}
	case "responses":
		v = map[string]any{"type": "error", "code": code, "message": msg}
	default:
		event = ""
		e := map[string]any{"type": typ, "message": msg}
		if code != "" {
			e["code"] = code
		}
		v = map[string]any{"error": e}
	}
	b, _ := json.Marshal(v)
	return fmt.Appendf(nil, "%sdata: %s\n\n", event, b)
}

// clientStreamProtocol names the SSE format of an inference endpoint: chat
// completions, Anthropic messages or Responses.
func clientStreamProtocol(path string) string {
	switch path {
	case "/v1/chat/completions":
		return "chat"
	case "/v1/messages":
		return "messages"
	}
	return "responses"
}

// writeHoldKeepAlive sends an empty protocol-native SSE event. Unlike a
// comment (ignored by clients), an empty delta/ping event resets clients'
// stream idle limits (DSH's streamIdleTimeoutMs) without showing text.
func writeHoldKeepAlive(w io.Writer, protocol, model string, now time.Time) error {
	switch protocol {
	case "messages":
		_, err := io.WriteString(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
		return err
	case "responses":
		b, _ := json.Marshal(map[string]any{
			"type":     "response.in_progress",
			"response": map[string]any{"id": "resp_goproxy_hold", "object": "response", "status": "in_progress", "output": []any{}},
		})
		_, err := fmt.Fprintf(w, "event: response.in_progress\ndata: %s\n\n", b)
		return err
	default:
		b, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-goproxy-keepalive", "object": "chat.completion.chunk",
			"created": now.Unix(), "model": model,
			"choices": []map[string]any{{"index": 0, "finish_reason": nil, "delta": map[string]any{}}},
		})
		_, err := fmt.Fprintf(w, "data: %s\n\n", b)
		return err
	}
}

// writeShutdownStreamError tells a client whose stream is already committed
// that GoProxy is restarting, so it retries.
func writeShutdownStreamError(w http.ResponseWriter, protocol string) {
	typ := "server_error"
	if protocol == "messages" {
		typ = "overloaded_error"
	}
	code := "goproxy_restarting"
	if protocol == "responses" {
		code = "server_error"
	}
	_, _ = w.Write(streamErrorFrame(protocol, typ, code, "GoProxy is restarting; retry the request."))
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// writeShutdownRetry answers a request whose hold was interrupted before any
// response headers were sent with a retryable 503.
func writeShutdownRetry(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "5")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"type": "server_error", "code": "goproxy_restarting",
			"message": "GoProxy is restarting; retry the request."},
	})
}
