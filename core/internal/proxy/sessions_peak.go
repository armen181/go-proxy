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
)

// sessionCtx is one request's opencode session identity.
type sessionCtx struct {
	id, parent  string
	title       bool   // opencode's title-generation request
	firstPrompt string // only for a session's first request
}

// newSessionCtx reads the opencode session headers; nil when the request
// carries none (other clients are not listed as sessions).
func (s *Server) newSessionCtx(r *http.Request, body []byte) *sessionCtx {
	if s.opts.Sessions == nil || r == nil {
		return nil
	}
	id := strings.TrimSpace(r.Header.Get("x-opencode-session-id"))
	if id == "" {
		id = strings.TrimSpace(r.Header.Get("X-Session-Id"))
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

// peakPaused reports whether this request must wait for off-peak, and when
// the current peak window ends.
func (s *Server) peakPaused(sc *sessionCtx, model string, now time.Time) (bool, time.Time) {
	if sc == nil || sc.title || s.opts.Sessions == nil {
		return false, time.Time{}
	}
	sched, ok := s.peakSchedule()
	if !ok || !sched.Applies(model) {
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
func waitForOffPeak(ctx context.Context, end time.Time) bool {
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
	case <-t.C:
	}
	return !time.Now().Before(end)
}

// writePeakPause answers a paused request as a plain rate limit (opencode
// then waits Retry-After and retries by itself). The wording must not read
// like a quota/usage limit, which opencode classifies differently.
func writePeakPause(w http.ResponseWriter, end time.Time) {
	left := time.Until(end)
	secs := int((left + time.Second - 1) / time.Second)
	if secs > peakRetryAfter {
		secs = peakRetryAfter
	}
	if secs < 1 {
		secs = 1
	}
	msg := fmt.Sprintf("Paused for DeepSeek peak hours until %s UTC (%s left). GoProxy lets this session continue automatically after peak.",
		end.UTC().Format("15:04"), roundDuration(left))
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
