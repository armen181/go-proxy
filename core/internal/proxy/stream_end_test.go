package proxy

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
)

// streamThenHold serves the frames of an SSE reply and then keeps the
// connection open until the caller is gone, like a provider that closes late.
func streamThenHold(frames ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range frames {
			_, _ = io.WriteString(w, f+"\n\n")
			w.(http.Flusher).Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	})
}

// readUntilThenLeave sends a streaming request, reads until a line contains
// last and closes the connection, as opencode does at the end of an answer.
func readUntilThenLeave(t *testing.T, url, body, last string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if strings.Contains(sc.Text(), last) {
			return
		}
	}
	t.Fatalf("stream ended before %q (%v)", last, sc.Err())
}

func waitRecord(t *testing.T, st *store.Store) store.RequestRecord {
	t.Helper()
	for range 100 {
		if recs, err := st.Log.Recent(5); err == nil && len(recs) > 0 {
			return recs[0]
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("request was not recorded")
	return store.RequestRecord{}
}

const (
	chatDelta  = `data: {"id":"x","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}`
	chatFinish = `data: {"id":"x","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`
)

// A client that has the whole answer often closes the connection before the
// provider does. That is a success, not "context canceled".
func TestClientLeavingAfterTheAnswerIsNoError(t *testing.T) {
	for name, tc := range map[string]struct {
		frames []string
		last   string
	}{
		"chat": {[]string{chatDelta, chatFinish, "data: [DONE]"}, "[DONE]"},
		"anthropic": {[]string{
			`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
			`event: message_stop` + "\n" + `data: {"type":"message_stop"}`,
		}, `"message_stop"`},
		"responses": {[]string{
			`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","delta":"hi"}`,
			`event: response.completed` + "\n" + `data: {"type":"response.completed","response":{"id":"r","status":"completed"}}`,
		}, `"response.completed"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, st, ts := newCustomProxy(t, streamThenHold(tc.frames...), config.DefaultSettings())
			readUntilThenLeave(t, ts.URL+"/v1/chat/completions", `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`, tc.last)
			if rec := waitRecord(t, st); rec.Error != "" || rec.Status != http.StatusOK {
				t.Errorf("status %d, error %q; want 200 and no error", rec.Status, rec.Error)
			}
		})
	}
}

// Leaving in the middle of an answer is still recorded, in words that say who
// ended it. Text that merely mentions an end marker does not count as the end.
func TestClientLeavingMidAnswerIsNamed(t *testing.T) {
	quoted := `data: {"id":"x","choices":[{"index":0,"delta":{"content":"it ends with data: [DONE]"},"finish_reason":null}]}`
	_, _, st, ts := newCustomProxy(t, streamThenHold(chatDelta, quoted), config.DefaultSettings())
	readUntilThenLeave(t, ts.URL+"/v1/chat/completions", `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`, "it ends with")
	if rec := waitRecord(t, st); rec.Error != errClientLeft.Error() {
		t.Errorf("error = %q, want %q", rec.Error, errClientLeft)
	}
}
