package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/peak"
	"github.com/goproxy/goproxy-core/internal/sessions"
	"github.com/goproxy/goproxy-core/internal/store"
)

// Peak-hour pause timing, measured against opencode v2.5.1: it waits 5
// minutes for response headers, honors Retry-After up to 15 minutes for a
// rate limit, and gives up after 11 retries. Holding each paused attempt just
// under the header timeout and then asking for the maximum wait makes every
// attempt cover ~20 minutes.
var (
	peakHoldMax    = 280 * time.Second
	peakRetryAfter = 900 // seconds
	// Streaming requests (opencode's main requests) are instead held open:
	// headers go out at once and an empty protocol-native SSE event every
	// peakKeepAlive keeps the connection alive and resets clients' stream-idle
	// timers (comments do not count; verified: opencode waits with no timeout
	// and no retry). peakStreamHoldMax is a safety cap beyond any peak window; the
	// owner wants a paused DSH or opencode turn to wait at least 10 hours
	// (DSH's idle limit from Set up DSH, machines.dshStreamIdleMs, is longer).
	peakKeepAlive     = 15 * time.Second
	peakStreamHoldMax = 12 * time.Hour
)

// sessionCtx is one request's opencode session identity.
type sessionCtx struct {
	id, parent  string
	title       bool   // opencode's title-generation request
	firstPrompt string // only for a session's first request
}

// newSessionCtx reads the opencode session headers; nil when the request
// carries none (other clients are not listed as sessions). DeepSeek Harness
// sends no session id (measured with 0.3.0): all of its traffic from one
// GoProxy user (one PC) is one session, named after it, so it gets the
// Sessions page, its statistics and "Pause in peak hours".
func (s *Server) newSessionCtx(r *http.Request, body []byte, userID, userName string) *sessionCtx {
	if s.opts.Sessions == nil || r == nil {
		return nil
	}
	id := strings.TrimSpace(r.Header.Get("x-opencode-session-id"))
	if id == "" {
		id = strings.TrimSpace(r.Header.Get("X-Session-Id"))
	}
	if id == "" && isDSHClient(r) {
		id, title := dshSession(userID, userName)
		s.opts.Sessions.EnsureRoot(id, title)
		return &sessionCtx{id: id}
	}
	if id == "" || len(id) > 128 {
		return nil
	}
	sc := &sessionCtx{id: id, parent: strings.TrimSpace(r.Header.Get("x-opencode-parent-session-id"))}
	sc.title = isTitleRequest(body)
	if !sc.title && !s.opts.Sessions.Known(id) {
		sc.firstPrompt = firstUserText(body)
	}
	return sc
}

// isDSHClient recognises DeepSeek Harness by its User-Agent
// ("deepseek-harness/<version> (+https://github.com/deepseek-ai/…)").
func isDSHClient(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("User-Agent"), "deepseek-harness/")
}

// dshSession is the session id and title of a GoProxy user's DSH traffic.
func dshSession(userID, userName string) (id, title string) {
	if userID == "" || len(userID) > 100 {
		return "dsh", "DeepSeek Harness"
	}
	if pc, ok := strings.CutPrefix(userName, "dsh on "); ok && pc != "" {
		return "dsh-" + userID, "DeepSeek Harness on " + pc
	}
	return "dsh-" + userID, "DeepSeek Harness (" + userName + ")"
}

type promptShape struct {
	System       json.RawMessage `json:"system"`
	Instructions json.RawMessage `json:"instructions"`
	Tools        json.RawMessage `json:"tools"`
	Messages     []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Input json.RawMessage `json:"input"`
}

// isTitleRequest recognises opencode's title-generation request: no tools
// and a system prompt about naming the conversation.
func isTitleRequest(body []byte) bool {
	if !bytes.Contains(body, []byte("conversation")) && !bytes.Contains(body, []byte("title")) {
		return false
	}
	var p promptShape
	if json.Unmarshal(body, &p) != nil {
		return false
	}
	if len(p.Tools) > 0 && string(p.Tools) != "null" && string(p.Tools) != "[]" {
		return false
	}
	sys := rawText(p.System) + " " + rawText(p.Instructions)
	for _, m := range p.Messages {
		if m.Role == "system" || m.Role == "developer" {
			sys += " " + rawText(m.Content)
			break
		}
	}
	sys = strings.ToLower(sys)
	return strings.Contains(sys, "you name conversations") || strings.Contains(sys, "title generator") ||
		strings.Contains(sys, "generate a title") || strings.Contains(sys, "generate a short title")
}

// firstUserText is the text of the conversation's first user message.
func firstUserText(body []byte) string {
	var p promptShape
	if json.Unmarshal(body, &p) != nil {
		return ""
	}
	for _, m := range p.Messages {
		if m.Role == "user" {
			return rawText(m.Content)
		}
	}
	var items []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(p.Input, &items) == nil {
		for _, it := range items {
			if it.Role == "user" {
				return rawText(it.Content)
			}
		}
	}
	return rawText(p.Input)
}

// rawText extracts text from a JSON string or an array of content parts.
func rawText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Text != "" {
				if b.Len() > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return ""
}

func (s *Server) peakSchedule() (peak.Schedule, bool) {
	if s.opts.PeakSchedule == nil {
		return peak.Schedule{}, false
	}
	return s.opts.PeakSchedule(), true
}

// sessionSchedule is the schedule that pauses this session: its own hours
// when set (custom=true; they apply to any model), else the global peak
// schedule (DeepSeek models only).
func (s *Server) sessionSchedule(sc *sessionCtx) (peak.Schedule, bool, bool) {
	if w := s.opts.Sessions.PauseWindows(sc.id, sc.parent); len(w) > 0 {
		if sched, err := peak.Parse(w, nil); err == nil {
			return sched, true, true
		}
	}
	sched, ok := s.peakSchedule()
	return sched, false, ok
}

// peakPaused reports whether this request must wait for off-peak, and when
// the current peak window ends.
func (s *Server) peakPaused(sc *sessionCtx, model string, now time.Time) (bool, time.Time) {
	if sc == nil || sc.title || s.opts.Sessions == nil {
		return false, time.Time{}
	}
	sched, custom, ok := s.sessionSchedule(sc)
	if !ok || (!custom && !sched.Applies(model)) {
		return false, time.Time{}
	}
	active, end := sched.Active(now)
	if !active || !s.opts.Sessions.PausePeak(sc.id, sc.parent) || s.opts.Sessions.Resumed(sc.id, sc.parent, now) {
		return false, time.Time{}
	}
	return true, end
}

// waitForOffPeak holds a paused request for up to peakHoldMax (under the
// client's header timeout). It reports true when the peak window ended
// meanwhile, so the request can simply be forwarded.
func (s *Server) waitForOffPeak(ctx context.Context, end time.Time) bool {
	d := time.Until(end)
	if d <= 0 {
		return true
	}
	if d > peakHoldMax {
		d = peakHoldMax
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-s.ShutdownCh():
		return false
	case <-t.C:
	}
	return !time.Now().Before(end) && !s.shuttingDown()
}

// writePeakPause answers a paused request as a plain rate limit (opencode
// then waits Retry-After and retries by itself). The wording must not read
// like a quota/usage limit, which opencode classifies differently.
// pauseLabel names what a session is waiting for, for messages.
func (s *Server) pauseLabel(sc *sessionCtx) string {
	if _, custom, _ := s.sessionSchedule(sc); custom {
		return "this session's pause hours"
	}
	return "DeepSeek peak hours"
}

func writePeakPause(w http.ResponseWriter, end time.Time, label string) {
	left := time.Until(end)
	secs := int((left + time.Second - 1) / time.Second)
	if secs > peakRetryAfter {
		secs = peakRetryAfter
	}
	if secs < 1 {
		secs = 1
	}
	msg := fmt.Sprintf("Paused for %s until %s UTC (%s left). GoProxy lets this session continue automatically afterwards.",
		label, end.UTC().Format("15:04"), roundDuration(left))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", fmt.Sprintf("%d", secs))
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"type": "rate_limit_error", "code": "peak_pause", "message": msg},
	})
}

func roundDuration(d time.Duration) string {
	d = d.Round(time.Minute)
	if d < time.Minute {
		return "<1m"
	}
	return strings.TrimSuffix(d.String(), "0s")
}

// recordSession updates the session registry after a forwarded request.
func (s *Server) recordSession(sc *sessionCtx, model, accountID string, tokens store.Tokens, title string) {
	if sc == nil || s.opts.Sessions == nil {
		return
	}
	if sc.title {
		s.opts.Sessions.SetTitle(sc.id, title)
		return
	}
	s.opts.Sessions.Observe(sessions.Request{
		ID: sc.id, ParentID: sc.parent, Model: model, Account: accountID, Time: time.Now(),
		FirstPrompt: sc.firstPrompt, Input: tokens.Input, Cached: tokens.Cached, Output: tokens.Output,
	})
}

// titleCapture tees (up to 64 KiB of) a title response for the registry.
type titleCapture struct {
	http.ResponseWriter
	buf bytes.Buffer
}

func (c *titleCapture) Write(p []byte) (int, error) {
	if room := 64<<10 - c.buf.Len(); room > 0 {
		if len(p) < room {
			room = len(p)
		}
		c.buf.Write(p[:room])
	}
	return c.ResponseWriter.Write(p)
}

func (c *titleCapture) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// extractCompletionText returns the assistant text of a chat/responses/
// anthropic response body, streamed (SSE) or not.
func extractCompletionText(b []byte) string {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return ""
	}
	if b[0] == '{' {
		return completionTextJSON(b)
	}
	var out strings.Builder
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 64<<10)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var ev struct {
			Type    string `json:"type"`
			Delta   json.RawMessage
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(data), &ev) != nil {
			continue
		}
		for _, c := range ev.Choices {
			out.WriteString(c.Delta.Content)
		}
		switch ev.Type {
		case "response.output_text.delta": // Responses API
			var d string
			if json.Unmarshal(ev.Delta, &d) == nil {
				out.WriteString(d)
			}
		case "content_block_delta": // Anthropic
			var d struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(ev.Delta, &d) == nil {
				out.WriteString(d.Text)
			}
		}
	}
	return out.String()
}

func completionTextJSON(b []byte) string {
	var doc struct {
		Choices []struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Output []struct {
			Content json.RawMessage `json:"content"`
		} `json:"output"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return ""
	}
	for _, c := range doc.Choices {
		if t := rawText(c.Message.Content); t != "" {
			return t
		}
	}
	for _, o := range doc.Output {
		if t := rawText(o.Content); t != "" {
			return t
		}
	}
	return rawText(doc.Content)
}

// holdStreamForOffPeak holds a paused streaming request open until the pause
// ends (window over, switch off, or "Resume now" — re-checked every tick).
// It reports true when the request should now be forwarded on the same
// (already 200/SSE) response, false when the client left or the safety cap
// was hit (an SSE error event was written).
func (s *Server) holdStreamForOffPeak(ctx context.Context, w http.ResponseWriter, sc *sessionCtx, model string, end time.Time, chatClient bool, path string) bool {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-GoProxy-Peak-Pause", "until "+end.UTC().Format(time.RFC3339))
	w.WriteHeader(http.StatusOK)
	flush := func() {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	if chatClient {
		// Visible in opencode: the reply starts with why it is waiting and
		// when it continues; the model's answer follows on the same stream.
		b, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-goproxy-pause", "object": "chat.completion.chunk",
			"created": time.Now().Unix(), "model": model,
			"choices": []map[string]any{{"index": 0, "finish_reason": nil,
				"delta": map[string]any{"role": "assistant", "content": pauseNotice(s.pauseLabel(sc), end, time.Now())}}},
		})
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return false
		}
		flush()
	}
	started := time.Now()
	var lastMark time.Time
	protocol := clientStreamProtocol(path, chatClient)
	t := time.NewTicker(peakKeepAlive)
	defer t.Stop()
	if s.shuttingDown() {
		writeShutdownStreamError(w, protocol)
		return false
	}
	for {
		now := time.Now()
		paused, _ := s.peakPaused(sc, model, now)
		if !paused {
			return true
		}
		if now.Sub(lastMark) >= time.Minute {
			s.opts.Sessions.Observe(sessions.Request{ID: sc.id, ParentID: sc.parent, Model: model,
				FirstPrompt: sc.firstPrompt, Time: now, Paused: true})
			lastMark = now
		}
		if now.Sub(started) > peakStreamHoldMax {
			b, _ := json.Marshal(map[string]any{"error": map[string]any{"type": "rate_limit_error", "code": "peak_pause",
				"message": "Paused for " + s.pauseLabel(sc) + "; still waiting after " + roundDuration(now.Sub(started)) + "."}})
			fmt.Fprintf(w, "data: %s\n\n", b)
			flush()
			return false
		}
		if err := writeHoldKeepAlive(w, protocol, model, now); err != nil {
			return false
		}
		flush()
		select {
		case <-ctx.Done():
			return false
		case <-s.ShutdownCh():
			writeShutdownStreamError(w, protocol)
			return false
		case <-t.C:
		}
	}
}

// pauseNotice is the line opencode shows while a request waits: what it is
// waiting for and when it continues (proxy-local time, plus UTC).
func pauseNotice(label string, end, now time.Time) string {
	at := end.Local().Format("15:04")
	if end.Local().Format("2006-01-02") != now.Local().Format("2006-01-02") {
		at = end.Local().Format("Mon 15:04")
	}
	return fmt.Sprintf("\u23f8 GoProxy: Paused for %s. This session continues automatically at %s (%s UTC) \u2014 no need to type anything. To continue now, press \"Resume now\" on the GoProxy Sessions page.\n\n",
		label, at, end.UTC().Format("15:04"))
}

// committedSSE wraps a response whose 200/SSE headers were already sent
// during a peak hold: a later error status cannot be sent any more, so the
// error body is delivered as an SSE error event instead.
type committedSSE struct {
	http.ResponseWriter
	failed bool
}

func (c *committedSSE) WriteHeader(code int) {
	if code >= 400 {
		c.failed = true
	}
}

func (c *committedSSE) Write(p []byte) (int, error) {
	if !c.failed {
		return c.ResponseWriter.Write(p)
	}
	if _, err := fmt.Fprintf(c.ResponseWriter, "data: %s\n\n", bytes.TrimSpace(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *committedSSE) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
