package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"time"
)

// maxFirstTokenScan bounds the bytes buffered while looking for the first
// content-bearing event; past it the request is marked at that moment.
const maxFirstTokenScan = 256 << 10

// firstByteWriter notes when the forwarded reply first carried model output
// to the client (the request's time to first token, for statistics). For an
// SSE stream that is the first event with text, reasoning or a tool call —
// keep-alive comments, empty role chunks and lifecycle events such as
// response.created or message_start do not count. Non-stream replies are
// never marked (they are not timing samples).
type firstByteWriter struct {
	http.ResponseWriter
	first time.Time
	done  bool   // stop scanning (marked, or not an SSE reply)
	carry []byte // partial line between writes
	// onFirst / onBytes let the active request registry follow the reply.
	onFirst func(time.Time)
	onBytes func(int)
}

func (f *firstByteWriter) Write(p []byte) (int, error) {
	if !f.done && len(p) > 0 {
		f.scan(p)
	}
	if f.onBytes != nil && len(p) > 0 {
		f.onBytes(len(p))
	}
	return f.ResponseWriter.Write(p)
}

func (f *firstByteWriter) scan(p []byte) {
	if len(f.carry) == 0 && f.first.IsZero() {
		// A reply that does not start like SSE is a plain JSON body.
		trimmed := bytes.TrimLeft(p, " \r\n")
		if len(trimmed) > 0 && trimmed[0] == '{' {
			f.done = true
			return
		}
	}
	f.carry = append(f.carry, p...)
	for {
		i := bytes.IndexByte(f.carry, '\n')
		if i < 0 {
			break
		}
		line := bytes.TrimSpace(f.carry[:i])
		f.carry = f.carry[i+1:]
		if data, ok := bytes.CutPrefix(line, []byte("data:")); ok && contentBearing(bytes.TrimSpace(data)) {
			f.mark()
			return
		}
	}
	if len(f.carry) > maxFirstTokenScan {
		f.mark()
	}
}

func (f *firstByteWriter) mark() {
	f.first = time.Now()
	f.done = true
	f.carry = nil
	if f.onFirst != nil {
		f.onFirst(f.first)
	}
}

// contentBearing reports whether an SSE data payload carries model output:
// chat deltas with content / reasoning / tool calls, responses text,
// reasoning or tool-argument deltas, or Anthropic content_block_delta.
func contentBearing(data []byte) bool {
	if len(data) == 0 || data[0] != '{' {
		return false
	}
	for _, ev := range [][]byte{
		[]byte(`"response.output_text.delta"`),
		[]byte(`"response.reasoning_summary_text.delta"`),
		[]byte(`"response.reasoning_text.delta"`),
		[]byte(`"response.function_call_arguments.delta"`),
		[]byte(`"content_block_delta"`),
	} {
		if bytes.Contains(data, ev) {
			return true
		}
	}
	var c struct {
		Choices []struct {
			Delta struct {
				Content          any               `json:"content"`
				ReasoningContent string            `json:"reasoning_content"`
				Reasoning        string            `json:"reasoning"`
				ToolCalls        []json.RawMessage `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &c) != nil {
		return false
	}
	for _, ch := range c.Choices {
		d := ch.Delta
		if s, ok := d.Content.(string); (ok && s != "") || (!ok && d.Content != nil) ||
			d.ReasoningContent != "" || d.Reasoning != "" || len(d.ToolCalls) > 0 {
			return true
		}
	}
	return false
}

func (f *firstByteWriter) Flush() {
	if fl, ok := f.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (f *firstByteWriter) Unwrap() http.ResponseWriter { return f.ResponseWriter }
