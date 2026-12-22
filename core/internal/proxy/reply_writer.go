package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/goproxy/goproxy-core/internal/upstream"
)

// Every reply, native or translated, reaches the client through one
// attemptWriter. It answers three questions that decide what a broken reply
// means for the client: did it see any content yet, did the answer end, and
// is it between two events.
//
//   - No content yet: nothing was sent, so the next account can answer and
//     the client never notices.
//   - Content, but no end: the client gets one error event in its own format,
//     so it retries instead of taking half an answer for a whole one.
//   - Ended: whatever the provider sends or fails to send after that is not
//     an error.

var (
	// replyHoldBack is how long a stream without content is kept back. After
	// it the bytes are passed on, so the client sees a living connection.
	replyHoldBack = 60 * time.Second
	// maxHeldStream and maxHeldPlain bound what is kept in memory: a stream
	// before its first content, and a whole reply without streaming.
	maxHeldStream = 64 << 10
	maxHeldPlain  = 4 << 20
)

// errUpstreamReplyFailed marks a reply in which the provider itself (or a
// translator speaking for it) reported an error.
var errUpstreamReplyFailed = errors.New("the provider reported an error")

type replyKind int

const (
	replyUnknown replyKind = iota
	replySSE
	replyPlain
)

type attemptWriter struct {
	ctx       context.Context // done: the client left or the request was cancelled
	w         http.ResponseWriter
	hdr       http.Header
	status    int
	kind      replyKind
	committed bool  // the client has the headers
	writeErr  error // the client is gone; never an upstream failure

	started  time.Time
	held     []byte // whole events kept back until there is content
	line     []byte // the start of an event-stream line that has no end yet
	midEvent bool   // the last line sent was not the blank line ending an event
	unread   bool   // a line was too long to scan: the end cannot be judged
	scan     sseScan
	meter    *replyMeter
}

func newAttemptWriter(ctx context.Context, w http.ResponseWriter, meter *replyMeter) *attemptWriter {
	return &attemptWriter{ctx: ctx, w: w, meter: meter, hdr: make(http.Header), started: time.Now()}
}

func (a *attemptWriter) Header() http.Header { return a.hdr }

func (a *attemptWriter) WriteHeader(code int) {
	if a.status == 0 {
		a.status = code
	}
}

func (a *attemptWriter) Write(p []byte) (int, error) {
	if a.writeErr != nil {
		return 0, a.writeErr
	}
	if a.ctx.Err() != nil && !a.scan.ended {
		// What a translator says about the cut is not for the client.
		return 0, leftError(a.ctx)
	}
	if len(p) == 0 {
		return 0, nil
	}
	out := p
	if a.kindOf(p) == replySSE {
		out = a.wholeLines(p)
	}
	if !a.committed {
		a.held = append(a.held, out...)
		if !a.showable() {
			return len(p), nil
		}
		out = a.release()
	}
	return len(p), a.send(out)
}

func (a *attemptWriter) Flush() {
	if !a.committed {
		return
	}
	if f, ok := a.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (a *attemptWriter) kindOf(first []byte) replyKind {
	if a.kind == replyUnknown {
		ct := strings.ToLower(a.hdr.Get("Content-Type"))
		start := bytes.TrimLeft(first, " \r\n")
		switch {
		case strings.Contains(ct, "text/event-stream"),
			ct == "" && (bytes.HasPrefix(start, []byte("data:")) || bytes.HasPrefix(start, []byte("event:"))):
			a.kind = replySSE
		default:
			a.kind = replyPlain
		}
	}
	return a.kind
}

// wholeLines scans p and returns the lines that are complete. The rest waits
// for its end, so a cut never leaves the client with half a line.
func (a *attemptWriter) wholeLines(p []byte) []byte {
	i := bytes.LastIndexByte(p, '\n')
	if i < 0 {
		a.line = append(a.line, p...)
		if len(a.line) <= upstream.MaxStreamLine {
			return nil
		}
		a.unread = true
		out := a.line
		a.line = nil
		return out
	}
	out := p[:i+1]
	if len(a.line) > 0 {
		out = append(a.line, out...)
	}
	a.line = append([]byte(nil), p[i+1:]...)
	for l := range bytes.Lines(out) {
		a.meter.add(a.scan.line(l))
		a.midEvent = len(bytes.TrimSpace(l)) > 0
	}
	return out
}

// showable reports whether the held bytes may go to the client now.
func (a *attemptWriter) showable() bool {
	if a.kind != replySSE {
		return len(a.held) > maxHeldPlain
	}
	if a.scan.failure != "" {
		return false
	}
	return a.scan.content || a.scan.ended || a.unread ||
		len(a.held) > maxHeldStream || time.Since(a.started) > replyHoldBack
}

// release sends the headers and returns what was held.
func (a *attemptWriter) release() []byte {
	if !a.committed {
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
	out := a.held
	a.held = nil
	return out
}

func (a *attemptWriter) send(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	if _, err := a.w.Write(p); err != nil {
		a.writeErr = err
		return err
	}
	return nil
}

// failure says why the reply is not a whole answer (nil when it is).
// copyErr is the error the copy from the provider ended with.
func (a *attemptWriter) failure(copyErr error) error {
	sse := a.kindOf(nil) == replySSE
	if sse && len(a.line) > 0 {
		a.scan.line(a.line) // the last line may come without its newline
	}
	switch {
	case a.scan.failure != "":
		return fmt.Errorf("%w: %s", errUpstreamReplyFailed, a.scan.failure)
	case sse && a.scan.complete():
		return nil
	case copyErr != nil:
		return copyErr
	case !a.committed && a.status >= http.StatusInternalServerError:
		// A translator could not read the whole reply and wrote its own 502.
		return fmt.Errorf("%w: %s", errUpstreamReplyFailed, clipLog(string(bytes.TrimSpace(a.held))))
	case sse && !a.unread:
		return errUpstreamStreamTruncated
	}
	return nil
}

// finish sends everything that is still held. Without it an uncommitted
// reply was never seen by the client.
func (a *attemptWriter) finish() {
	if a.writeErr != nil {
		return
	}
	out := append(a.release(), a.line...)
	a.line = nil
	_ = a.send(out)
	a.Flush()
}

// abort ends a reply the client has seen a part of: with an error event in
// its own format, unless an error already went out (the provider's own, or
// the one every translator writes). A plain reply has no place for one; it
// stays invalid JSON, which clients refuse.
func (a *attemptWriter) abort(protocol string, err error) {
	a.line = nil
	if a.writeErr != nil || a.kind != replySSE || a.scan.failure != "" {
		return
	}
	if a.midEvent {
		_ = a.send([]byte("\n"))
	}
	typ, code := "upstream_error", ""
	switch protocol {
	case "messages":
		typ = "api_error"
	case "responses":
		code = "upstream_stream_error"
	}
	_ = a.send(streamErrorFrame(protocol, typ, code, "upstream stream interrupted: "+err.Error()))
	a.Flush()
}

// deliverOwnError sends a reply that never got to its content because the
// provider reported an error, in the provider's words. It returns false when
// there is no such report to send.
func (a *attemptWriter) deliverOwnError() bool {
	if a.committed || a.writeErr != nil || len(a.held) == 0 || (a.scan.failure == "" && a.status < http.StatusInternalServerError) {
		return false
	}
	a.finish()
	return true
}

// sseScan follows an event stream in any of the three client formats (chat
// chunks, Anthropic messages, Responses).
type sseScan struct {
	content bool   // text, reasoning or a tool call was seen
	ended   bool   // the end of the answer was seen
	failure string // the error event's message
	// args collects a chat tool call's arguments per call. OpenCode's gateway
	// may close after a complete tool call without a finish reason.
	args     map[int][]byte
	argBytes int
}

// maxScanArgs bounds the tool arguments kept for sseScan.complete.
const maxScanArgs = 4 << 20

// complete reports whether the answer is whole: its end was seen, or it stops
// right after complete tool calls.
func (s *sseScan) complete() bool {
	if s.ended {
		return true
	}
	for _, a := range s.args {
		if !json.Valid(a) {
			return false
		}
	}
	return len(s.args) > 0
}

// replyText is the part of the answer in one line: how much text, reasoning
// and tool-call arguments it carries.
type replyText struct {
	any       bool // the line is part of the answer, even without readable text
	chars     int
	reasoning bool
}

func (t *replyText) add(text string, reasoning bool) {
	if text != "" {
		t.any = true
		t.chars += utf8.RuneCountInString(text)
		t.reasoning = t.reasoning || reasoning
	}
}

// eventDelta is the "delta" of an Anthropic event (an object) or of a
// Responses event (the text itself).
type eventDelta struct {
	whole       string
	Text        string `json:"text"`
	Thinking    string `json:"thinking"`
	PartialJSON string `json:"partial_json"`
	StopReason  string `json:"stop_reason"`
}

func (d *eventDelta) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, &d.whole)
	}
	type object eventDelta
	return json.Unmarshal(b, (*object)(d))
}

// line scans one line and returns the part of the answer in it.
func (s *sseScan) line(l []byte) replyText {
	var text replyText
	data, ok := bytes.CutPrefix(bytes.TrimSpace(l), []byte("data:"))
	if !ok || s.ended || s.failure != "" {
		return text
	}
	data = bytes.TrimSpace(data)
	if string(data) == "[DONE]" {
		s.ended = true
		return text
	}
	var ev struct {
		Type     string          `json:"type"`
		Error    json.RawMessage `json:"error"`
		Message  string          `json:"message"`
		Delta    eventDelta      `json:"delta"`
		Response struct {
			Error json.RawMessage `json:"error"`
		} `json:"response"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Delta        struct {
				Content          json.RawMessage `json:"content"`
				ReasoningContent string          `json:"reasoning_content"`
				Reasoning        string          `json:"reasoning"`
				ToolCalls        []struct {
					Index    int `json:"index"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
	}
	// A field of another type only leaves that field empty.
	var typeErr *json.UnmarshalTypeError
	if err := json.Unmarshal(data, &ev); err != nil && !errors.As(err, &typeErr) {
		return text
	}
	switch {
	case ev.Type == "response.failed":
		s.failure = errorText(ev.Response.Error, "response.failed")
	case ev.Type == "error", isSet(ev.Error):
		s.failure = errorText(ev.Error, ev.Message)
	case ev.Type == "message_stop", ev.Type == "message_delta" && ev.Delta.StopReason != "",
		ev.Type == "response.completed", ev.Type == "response.incomplete":
		s.ended = true
	case ev.Type == "content_block_delta":
		text.any = true // also a signature, which has no text
		text.add(ev.Delta.Text+ev.Delta.PartialJSON, false)
		text.add(ev.Delta.Thinking, true)
	case strings.HasPrefix(ev.Type, "response.") && strings.HasSuffix(ev.Type, ".delta"):
		text.any = true
		text.add(ev.Delta.whole, strings.HasPrefix(ev.Type, "response.reasoning"))
	}
	for _, c := range ev.Choices {
		if c.FinishReason != "" {
			s.ended = true
		}
		var content string
		if json.Unmarshal(c.Delta.Content, &content) != nil && isSet(c.Delta.Content) {
			text.any = true // a list of parts
		}
		text.add(content, false)
		text.add(c.Delta.ReasoningContent, true)
		text.add(c.Delta.Reasoning, true)
		for _, tc := range c.Delta.ToolCalls {
			text.any = true
			text.add(tc.Function.Name+tc.Function.Arguments, false)
			if s.argBytes += len(tc.Function.Arguments); s.argBytes > maxScanArgs {
				s.args = nil
				continue
			}
			if s.args == nil {
				s.args = map[int][]byte{}
			}
			s.args[tc.Index] = append(s.args[tc.Index], tc.Function.Arguments...)
		}
	}
	s.content = s.content || text.any
	return text
}

func isSet(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

// errorText is the short message of an error value: a string, or an object
// with a message.
func errorText(raw json.RawMessage, fallback string) string {
	var o struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	}
	var str string
	_ = json.Unmarshal(raw, &o)
	_ = json.Unmarshal(raw, &str)
	for _, m := range []string{o.Message, str, fallback, o.Type} {
		if m != "" {
			return clipLog(m)
		}
	}
	return "unknown error"
}
