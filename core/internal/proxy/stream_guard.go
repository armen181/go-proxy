package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// upstreamStreamStall is how long an upstream reply may go silent (after the
// response headers arrived) before the attempt is aborted. A silent stream is
// indistinguishable from a dead connection; aborting it lets the client retry
// instead of hanging forever.
var upstreamStreamStall = 5 * time.Minute

// errUpstreamStreamStalled marks a body read stopped by the stall watchdog.
var errUpstreamStreamStalled = errors.New("upstream stream stalled")

// errUpstreamStreamTruncated marks an SSE reply that ended (clean EOF or a
// transport error) without its finish event ([DONE], message_stop or a final
// response event).
var errUpstreamStreamTruncated = errors.New("upstream stream ended before completion")

// stallReadCloser aborts a response body that produces no data for a while.
// The timer is re-armed on every successful read. When it fires, the body is
// closed and the next Read returns an error wrapping errUpstreamStreamStalled.
type stallReadCloser struct {
	rc      io.ReadCloser
	timeout time.Duration
	mu      sync.Mutex
	timer   *time.Timer
	closed  bool
	stalled atomic.Bool
}

func newStallReadCloser(rc io.ReadCloser, timeout time.Duration) *stallReadCloser {
	s := &stallReadCloser{rc: rc, timeout: timeout}
	if timeout > 0 {
		s.arm()
	}
	return s
}

func (s *stallReadCloser) arm() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.timeout <= 0 {
		return
	}
	if s.timer == nil {
		s.timer = time.AfterFunc(s.timeout, s.onStall)
	} else {
		s.timer.Reset(s.timeout)
	}
}

func (s *stallReadCloser) onStall() {
	s.stalled.Store(true)
	_ = s.rc.Close()
}

func (s *stallReadCloser) Read(p []byte) (int, error) {
	n, err := s.rc.Read(p)
	if n > 0 {
		s.arm()
	}
	if err != nil {
		s.stop()
		if s.stalled.Load() {
			return n, fmt.Errorf("%w (no data for %s)", errUpstreamStreamStalled, s.timeout)
		}
	}
	return n, err
}

func (s *stallReadCloser) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.timer != nil {
		s.timer.Stop()
	}
}

func (s *stallReadCloser) Close() error {
	s.stop()
	return s.rc.Close()
}

// attemptWriter stages a response's headers and status until the first body
// bytes are written. A try that fails before any content therefore leaves
// the client untouched and can fail over silently to the next account. It also
// remembers a failure writing to the client, so that is not mistaken for an
// upstream stream failure.
type attemptWriter struct {
	w         http.ResponseWriter
	hdr       http.Header
	status    int
	committed bool
	writeErr  error
}

func newAttemptWriter(w http.ResponseWriter) *attemptWriter {
	return &attemptWriter{w: w, hdr: make(http.Header)}
}

func (a *attemptWriter) Header() http.Header { return a.hdr }

func (a *attemptWriter) WriteHeader(code int) {
	if a.status == 0 {
		a.status = code
	}
}

func (a *attemptWriter) commit() {
	if a.committed {
		return
	}
	if a.status == 0 {
		a.status = http.StatusOK
	}
	dst := a.w.Header()
	for k, vv := range a.hdr {
		dst[k] = append([]string(nil), vv...)
	}
	a.w.WriteHeader(a.status)
	a.committed = true
}

func (a *attemptWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	a.commit()
	n, err := a.w.Write(p)
	if err != nil && a.writeErr == nil {
		a.writeErr = err
	}
	return n, err
}

func (a *attemptWriter) Flush() {
	if !a.committed {
		return
	}
	if f, ok := a.w.(http.Flusher); ok {
		f.Flush()
	}
}

// writeStreamErrorEvent writes a protocol-native SSE error event after the
// response was committed, so the client retries instead of accepting a
// truncated answer as complete.
func writeStreamErrorEvent(w http.ResponseWriter, path string, err error) {
	msg := "upstream stream interrupted: " + err.Error()
	var frame []byte
	switch path {
	case "/v1/messages":
		b, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": msg}})
		frame = append([]byte("event: error\ndata: "), b...)
		frame = append(frame, "\n\n"...)
	case "/v1/responses":
		b, _ := json.Marshal(map[string]any{"type": "error", "code": "upstream_stream_error", "message": msg})
		frame = append([]byte("event: error\ndata: "), b...)
		frame = append(frame, "\n\n"...)
	default:
		b, _ := json.Marshal(map[string]any{"error": map[string]any{"type": "upstream_error", "message": msg}})
		frame = append([]byte("data: "), b...)
		frame = append(frame, "\n\n"...)
	}
	_, _ = w.Write(frame)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// clientStreamProtocol names the SSE format the client speaks for an
// inference path (chat completions, Anthropic messages or Responses). chat is
// true when the client speaks chat (including a responses->chat translation).
func clientStreamProtocol(path string, chat bool) string {
	if chat {
		return "chat"
	}
	if path == "/v1/messages" {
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

// isSSEResponse reports whether an upstream response is an event stream.
func isSSEResponse(resp *http.Response) bool {
	return strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
}

// writeShutdownStreamError tells a client whose stream is already committed
// that GoProxy is restarting, in its protocol's error event, so it retries.
func writeShutdownStreamError(w http.ResponseWriter, protocol string) {
	msg := "GoProxy is restarting; retry the request."
	var frame []byte
	switch protocol {
	case "messages":
		b, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": "overloaded_error", "message": msg}})
		frame = append([]byte("event: error\ndata: "), b...)
		frame = append(frame, "\n\n"...)
	case "responses":
		b, _ := json.Marshal(map[string]any{"type": "error", "code": "server_error", "message": msg})
		frame = append([]byte("event: error\ndata: "), b...)
		frame = append(frame, "\n\n"...)
	default:
		b, _ := json.Marshal(map[string]any{"error": map[string]any{"type": "server_error", "code": "goproxy_restarting", "message": msg}})
		frame = append([]byte("data: "), b...)
		frame = append(frame, "\n\n"...)
	}
	_, _ = w.Write(frame)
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
