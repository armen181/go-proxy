package proxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// Only the answer's own text counts, in every client format.
func TestScanCountsTheAnswersText(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		chars      int
		content    bool
		reasoning  bool
	}{
		{"chat text", `{"choices":[{"delta":{"content":"héllo"}}]}`, 5, true, false},
		{"chat reasoning", `{"choices":[{"delta":{"reasoning_content":"hmm"}}]}`, 3, true, true},
		{"chat reasoning, other name", `{"choices":[{"delta":{"content":null,"reasoning":"hmm"}}]}`, 3, true, true},
		{"chat tool call", `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"bash","arguments":"{}"}}]}}]}`, 6, true, false},
		{"chat role only", `{"choices":[{"delta":{"role":"assistant","content":""}}]}`, 0, false, false},
		{"chat end", `{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"completion_tokens":9}}`, 0, false, false},
		{"anthropic start", `{"type":"message_start","message":{"usage":{"input_tokens":5}}}`, 0, false, false},
		{"anthropic text", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"hello"}}`, 5, true, false},
		{"anthropic thinking", `{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"hmm"}}`, 3, true, true},
		{"anthropic tool", `{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{\"a\""}}`, 4, true, false},
		{"responses created", `{"type":"response.created","response":{"id":"r"}}`, 0, false, false},
		{"responses text", `{"type":"response.output_text.delta","delta":"hello"}`, 5, true, false},
		{"responses reasoning", `{"type":"response.reasoning_text.delta","delta":"hmm"}`, 3, true, true},
		{"responses summary", `{"type":"response.reasoning_summary_text.delta","delta":"hmm"}`, 3, true, true},
		{"responses tool", `{"type":"response.function_call_arguments.delta","delta":"{\"a\""}`, 4, true, false},
		{"responses custom tool", `{"type":"response.custom_tool_call_input.delta","delta":"ls"}`, 2, true, false},
		{"responses done repeats the text", `{"type":"response.output_text.done","text":"hello"}`, 0, false, false},
	} {
		var s sseScan
		got := s.line([]byte("data: " + tc.line + "\n"))
		if got.chars != tc.chars || got.any != tc.content || got.reasoning != tc.reasoning || s.content != tc.content {
			t.Errorf("%s: %+v, content seen %v; want %d chars, content %v, reasoning %v", tc.name, got, s.content, tc.chars, tc.content, tc.reasoning)
		}
	}
}

// meteredReply waits, writes tokens for a while, and closes late.
func meteredReply(before, writing, after time.Duration, field, usage string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		say := func(s string) {
			_, _ = io.WriteString(w, "data: "+s+"\n\n")
			w.(http.Flusher).Flush()
		}
		say(`{"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`)
		time.Sleep(before)
		for range 10 {
			say(`{"choices":[{"index":0,"delta":{"` + field + `":"some words "}}]}`)
			time.Sleep(writing / 10)
		}
		say(`{"choices":[{"index":0,"delta":{"content":"end"}}]}`)
		time.Sleep(after)
		say(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":` + usage + `}`)
		say(`[DONE]`)
	}
}

const meterBody = `{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`

// Speed is tokens over the time between the first and the last token: neither
// the wait before nor a slow end counts.
func TestSpeedIsMeasuredBetweenFirstAndLastToken(t *testing.T) {
	srv, _ := replyFake(t, map[string]http.HandlerFunc{
		"od1": meteredReply(300*time.Millisecond, 400*time.Millisecond, 500*time.Millisecond, "content", `{"prompt_tokens":10,"completion_tokens":200}`)})
	h, st := replyHarness(t, []config.Account{odAccount("od1")}, srv.URL)
	h.srv.opts.Bus = NewEventBus()
	events, stop := h.srv.opts.Bus.Subscribe()
	defer stop()
	if status, b, _ := h.post(t, "/open-design/v1/chat/completions", meterBody); status != 200 {
		t.Fatalf("status %d: %s", status, b)
	}
	rec := waitRecord(t, st)
	if rec.FirstTokenMS < 300 || rec.FirstTokenMS > 390 || rec.GenerationMS < 400 || rec.GenerationMS > 550 {
		t.Fatalf("first token %d ms, writing %d ms; want about 300 and 400", rec.FirstTokenMS, rec.GenerationMS)
	}
	if want := 200 / (float64(rec.GenerationMS) / 1000); rec.SpeedTPS < want-0.1 || rec.SpeedTPS > want+0.1 {
		t.Errorf("speed %v tok/s, want %v", rec.SpeedTPS, want)
	}
	for {
		select {
		case e := <-events:
			if e.Type != EventRequestDone {
				continue
			}
			if e.Request.SpeedTPS != rec.SpeedTPS {
				t.Errorf("the live event says %v tok/s, the record %v", e.Request.SpeedTPS, rec.SpeedTPS)
			}
			return
		case <-time.After(time.Second):
			t.Fatal("no event for the finished request")
		}
	}
}

// Reasoning that the provider only counts was written before the first token
// that can be seen, so it must not make the rest look faster.
func TestReasoningThatIsNotShownIsNoSpeed(t *testing.T) {
	const chatUsage = `{"prompt_tokens":10,"completion_tokens":1000,"completion_tokens_details":{"reasoning_tokens":900}}`
	for name, tc := range map[string]struct {
		field, usage string
		unseen       int
	}{
		"hidden":           {"content", chatUsage, 900},
		"shown":            {"reasoning_content", chatUsage, 0},
		"hidden, other":    {"content", `{"input_tokens":10,"output_tokens":1000,"output_tokens_details":{"reasoning_tokens":900}}`, 900},
		"more than output": {"content", `{"prompt_tokens":10,"completion_tokens":40,"completion_tokens_details":{"reasoning_tokens":900}}`, 40},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv, _ := replyFake(t, map[string]http.HandlerFunc{"od1": meteredReply(0, 300*time.Millisecond, 0, tc.field, tc.usage)})
			h, st := replyHarness(t, []config.Account{odAccount("od1")}, srv.URL)
			h.post(t, "/open-design/v1/chat/completions", meterBody)
			rec := waitRecord(t, st)
			if rec.UnseenTokens != tc.unseen {
				t.Errorf("unseen tokens = %d, want %d", rec.UnseenTokens, tc.unseen)
			}
		})
	}
}

// A reply without streaming has no speed.
func TestPlainReplyHasNoSpeed(t *testing.T) {
	srv, _ := replyFake(t, map[string]http.HandlerFunc{"od1": func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, strings.Replace(okChat, `"completion_tokens":2`, `"completion_tokens":200`, 1))
	}})
	h, st := replyHarness(t, []config.Account{odAccount("od1")}, srv.URL)
	h.post(t, "/open-design/v1/chat/completions", strings.Replace(meterBody, `"stream":true,`, "", 1))
	if rec := waitRecord(t, st); rec.FirstTokenMS != 0 || rec.GenerationMS != 0 || rec.SpeedTPS != 0 || rec.Tokens.Output != 200 {
		t.Errorf("first token %d, writing %d, speed %v, output %d; want 0, 0, 0, 200", rec.FirstTokenMS, rec.GenerationMS, rec.SpeedTPS, rec.Tokens.Output)
	}
}

// liveRequest sends a request in the background. The end of the test cancels
// it; an open one would block the test server from closing.
func liveRequest(t *testing.T, h *failoverHarness, body string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := http.Post(h.ts.URL+"/open-design/v1/chat/completions", "application/json", strings.NewReader(body))
		if err != nil {
			t.Errorf("live request: %v", err)
			return
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !strings.Contains(string(b), "cancelled in GoProxy") {
			t.Errorf("live request ended by itself: %d %.300s", resp.StatusCode, b)
		}
	}()
	t.Cleanup(func() {
		for {
			for _, a := range h.srv.ActiveRequests() {
				h.srv.CancelActive(a.ID)
			}
			select {
			case <-done:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	})
}

// The live panel counts the text, not the JSON around it.
func TestLiveRequestCountsTokensNotBytes(t *testing.T) {
	srv, _ := replyFake(t, map[string]http.HandlerFunc{"od1": func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for range 100 {
			_, _ = io.WriteString(w, strings.Replace(chatDelta, `"hi"`, `"four"`, 1)+"\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(11 * time.Millisecond)
		}
		hang(w, r)
	}})
	h, _ := replyHarness(t, []config.Account{odAccount("od1")}, srv.URL)
	liveRequest(t, h, meterBody)
	waitActive(t, h, "streaming")
	time.Sleep(1500 * time.Millisecond) // the text ended a while ago
	a := waitActive(t, h, "streaming")
	if a.OutputTokens != 100 || a.SpeedTPS < 60 || a.SpeedTPS > 93 || a.FirstTokenMS <= 0 {
		t.Errorf("%d tokens at %v tok/s, first token %d ms; want 100 at about 90", a.OutputTokens, a.SpeedTPS, a.FirstTokenMS)
	}
}

// slowUpload is a connection that takes a request only when told to.
type slowUpload struct {
	net.Conn
	take   chan struct{}
	closed chan struct{}
	once   sync.Once
}

func (c *slowUpload) Write(p []byte) (int, error) {
	select {
	case <-c.take:
		return c.Conn.Write(p)
	case <-c.closed:
		return 0, net.ErrClosed
	}
}

func (c *slowUpload) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// "waiting for the first token" starts when the request is sent, not before.
func TestLiveRequestPhases(t *testing.T) {
	srv, _ := replyFake(t, map[string]http.HandlerFunc{"od1": hang})
	h, _ := replyHarness(t, []config.Account{odAccount("od1")}, srv.URL)
	take := make(chan struct{})
	h.srv.opts.OpenDesign = upstream.NewOpenDesignClientWithDialContext(srv.URL+"/v1", "", func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := new(net.Dialer).DialContext(ctx, network, addr)
		return &slowUpload{Conn: c, take: take, closed: make(chan struct{})}, err
	})
	liveRequest(t, h, strings.Replace(meterBody, "hi", strings.Repeat("words ", 50000), 1))
	waitActive(t, h, "uploading")
	time.Sleep(100 * time.Millisecond)
	if a := waitActive(t, h, "uploading"); a.AccountID != "od1" {
		t.Errorf("account %q, want od1", a.AccountID)
	}
	close(take)
	waitActive(t, h, "waiting_first_token")
}

func TestLiveRequestNamesTheAccountAfterFailover(t *testing.T) {
	srv, _ := replyFake(t, map[string]http.HandlerFunc{"od2": hang, "od1": func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"no"}}`, http.StatusUnauthorized)
	}})
	h, _ := replyHarness(t, []config.Account{odAccount("od1"), odAccount("od2")}, srv.URL)
	liveRequest(t, h, meterBody)
	for range 100 {
		if a := waitActive(t, h, "waiting_first_token"); a.AccountID == "od2" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("the panel never named od2")
}
