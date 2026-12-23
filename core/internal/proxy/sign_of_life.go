package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// opencode and DSH give up on a request 5 minutes after they sent it, when no
// answer has begun. A large request on a slow line, a long prefill or a second
// try can take longer. A stream therefore gets its headers and an empty event
// after signOfLifeAfter, and one more every signOfLifeEvery, until the answer
// begins. Later than that an error can no longer have its own HTTP status (it
// arrives as an event), so it does not happen sooner than needed.
var (
	signOfLifeAfter = 2 * time.Minute
	signOfLifeEvery = 15 * time.Second
)

// keepOpen starts the sign of life of a stream that arrived at start. It ends
// with the first use of the writer by the request itself, or with quiet.
func (h *holdableWriter) keepOpen(model string, start time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.beat != nil || h.sent {
		return
	}
	d := time.Until(start.Add(signOfLifeAfter))
	if h.held {
		d = signOfLifeEvery
	}
	var t *time.Timer
	t = time.AfterFunc(max(d, 0), func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.beat != t {
			return
		}
		h.startHold()
		if writeHoldKeepAlive(h.ResponseWriter, h.protocol, model, time.Now()) != nil {
			h.beat = nil // the client is gone
			return
		}
		h.flushNow()
		t.Reset(signOfLifeEvery)
	})
	h.beat = t
}

// quiet ends the sign of life. When it returns, nothing is being written and
// nothing more will be.
func (h *holdableWriter) quiet() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.beat != nil {
		h.beat.Stop()
		h.beat = nil
	}
}

// startHold sends the 200 and the headers of an event stream, once.
func (h *holdableWriter) startHold() {
	if h.held {
		return
	}
	hd := h.ResponseWriter.Header()
	hd.Set("Content-Type", "text/event-stream")
	hd.Set("Cache-Control", "no-cache")
	h.ResponseWriter.WriteHeader(http.StatusOK)
	h.held = true
}

func (h *holdableWriter) flushNow() {
	if f, ok := h.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// note writes a line into the chat of a stream that waits. Only the chat format
// has a place for it before the answer, and only a stream with a sign of life
// (keepOpen) takes one.
func (h *holdableWriter) note(model, text string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.beat == nil || h.protocol != "chat" {
		return
	}
	h.startHold()
	b, _ := json.Marshal(map[string]any{
		"id": "chatcmpl-goproxy-note", "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model,
		"choices": []map[string]any{{"index": 0, "finish_reason": nil, "delta": map[string]any{"role": "assistant", "content": text}}},
	})
	_, _ = fmt.Fprintf(h.ResponseWriter, "data: %s\n\n", b)
	h.flushNow()
	h.beat.Reset(signOfLifeEvery)
}
