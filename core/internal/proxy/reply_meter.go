package proxy

import (
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

// replyMeter times a streamed reply by its own text: when the first and the
// last token came. Keep-alives, empty role chunks and events around the answer
// do not count. A reply without streaming is never timed.
type replyMeter struct {
	first, last time.Time
	reasoning   bool // reasoning was part of the reply
	active      *activeTrack
}

func (m *replyMeter) add(t replyText) {
	if m == nil || !t.any {
		return
	}
	m.last = time.Now()
	if m.first.IsZero() {
		m.first = m.last
	}
	m.reasoning = m.reasoning || t.reasoning
	m.active.addOutput(t.chars, m.last)
}

// record notes the times of the reply that answered the request.
func (m *replyMeter) record(rec *store.RequestRecord, start time.Time) {
	if m.first.IsZero() {
		return
	}
	rec.FirstTokenMS = max(1, m.first.Sub(start).Milliseconds())
	rec.GenerationMS = max(1, m.last.Sub(m.first).Milliseconds())
	if !m.reasoning {
		rec.UnseenTokens = rec.Tokens.Reasoning
	}
}
