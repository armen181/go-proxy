package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// chunkedCommandMock is a fake Command Code gateway that writes its NDJSON
// stream in two writes separated by a controlled delay, so an incremental
// reader must deliver the first frame before EOF.
type chunkedCommandMock struct {
	mu     sync.Mutex
	events []string // NDJSON lines (joined with \n on the wire)
	delay  time.Duration
}

func (m *chunkedCommandMock) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var gb struct {
			Params struct {
				Model string `json:"model"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&gb)
		m.mu.Lock()
		events := m.events
		delay := m.delay
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		// First write: everything but the final line.
		first := strings.Join(events[:len(events)-1], "\n") + "\n"
		_, _ = w.Write([]byte(first))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(delay)
		// Second write: the finish line.
		_, _ = w.Write([]byte(events[len(events)-1] + "\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	})
}

// TestCommandToSSEReaderIncremental: the reader must deliver the first SSE
// frame before the upstream EOF. A slow reader source that blocks between the
// first line and the finish line is consumed; the first Read that returns the
// text-delta frame must happen well before the writer's EOF delay.
func TestCommandToSSEReaderIncremental(t *testing.T) {
	pr, pw := io.Pipe()
	reader := &commandToSSEReader{src: pr, conv: &upstream.CommandStreamConverter{}}

	// Writer: first line, then block until the reader has delivered the
	// first-token frame (proceed), then finish + close. Blocking on a channel
	// instead of sleeping makes the ordering exact: the frame must come out
	// while the upstream is still mid-stream. The watchdog releases the writer
	// if the reader buffers until EOF, so that case fails instead of hanging.
	proceed := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(proceed) }) }
	watchdog := time.AfterFunc(10*time.Second, release)
	defer watchdog.Stop()
	defer release()
	go func() {
		_, _ = pw.Write([]byte(`{"type":"start"}` + "\n"))
		_, _ = pw.Write([]byte(`{"type":"text-delta","text":"first-token"}` + "\n"))
		<-proceed
		_, _ = pw.Write([]byte(`{"type":"finish","finishReason":"end_turn","totalUsage":{"inputTokens":9,"outputTokens":3,"inputTokenDetails":{"cacheReadTokens":4}}}` + "\n"))
		_ = pw.Close()
	}()

	// Read until the first-token frame arrives.
	buf := make([]byte, 4096)
	var firstAt bool
	var got []byte
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			got = append(got, buf[:n]...)
			if bytes.Contains(got, []byte("first-token")) && !firstAt {
				firstAt = true
				release()
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read: %v", err)
		}
	}
	if !bytes.Contains(got, []byte("first-token")) {
		t.Fatalf("first token missing: %q", got)
	}
	if !bytes.Contains(got, []byte("data: [DONE]")) {
		t.Fatalf("[DONE] missing: %q", got)
	}
	if !firstAt {
		t.Fatalf("first frame not delivered before the upstream finished — the reader buffered until EOF (B1 regression)")
	}
}

// TestCommandToSSEReaderPartialLineAcrossChunks: a line split across two
// upstream chunks must still be parsed exactly once.
func TestCommandToSSEReaderPartialLineAcrossChunks(t *testing.T) {
	pr, pw := io.Pipe()
	reader := &commandToSSEReader{src: pr, conv: &upstream.CommandStreamConverter{}}
	go func() {
		// Split the text-delta line across two writes.
		_, _ = pw.Write([]byte(`{"type":"text-delta","text":"hel`))
		_, _ = pw.Write([]byte(`lo"}` + "\n"))
		_, _ = pw.Write([]byte(`{"type":"finish","finishReason":"end_turn"}` + "\n"))
		_ = pw.Close()
	}()
	var got []byte
	buf := make([]byte, 4096)
	for {
		n, err := reader.Read(buf)
		got = append(got, buf[:n]...)
		if err == io.EOF {
			break
		}
	}
	if !bytes.Contains(got, []byte("hello")) {
		t.Fatalf("split line lost: %q", got)
	}
}

// TestCommandToSSEReaderMidStreamError: a gateway error line mid-stream must
// surface as an error frame and terminate (no hang, no [DONE]).
func TestCommandToSSEReaderMidStreamError(t *testing.T) {
	pr, pw := io.Pipe()
	reader := &commandToSSEReader{src: pr, conv: &upstream.CommandStreamConverter{}}
	go func() {
		_, _ = pw.Write([]byte(`{"type":"text-delta","text":"partial"}` + "\n"))
		_, _ = pw.Write([]byte(`{"type":"error","message":"boom mid-stream"}` + "\n"))
		_ = pw.Close()
	}()
	var got []byte
	buf := make([]byte, 4096)
	for {
		n, err := reader.Read(buf)
		got = append(got, buf[:n]...)
		if err == io.EOF {
			break
		}
	}
	if !bytes.Contains(got, []byte(`"error"`)) || !bytes.Contains(got, []byte("boom mid-stream")) {
		t.Fatalf("error frame missing: %q", got)
	}
	if bytes.Contains(got, []byte("data: [DONE]")) {
		t.Fatalf("error stream must not carry [DONE]: %q", got)
	}
	if n := bytes.Count(got, []byte(`"boom mid-stream"`)); n != 1 {
		t.Fatalf("error frame emitted %d times (want exactly 1): %q", n, got)
	}
}

// TestCommandCodeNonStreamingAssembly: a stream:false caller receives one
// application/json chat.completions body (with content, finish_reason and
// usage) — not SSE frames.
func TestCommandCodeNonStreamingAssembly(t *testing.T) {
	cm := newCommandMock(t)
	cm.usageBy["sk-cmd"] = commandCreditsBody
	cm.streamBy["sk-cmd"] = commandResult{status: 200, body: commandStreamOK}

	accts := []config.Account{
		{ID: "acct-cmd", Name: "Command", Key: "sk-cmd", Enabled: true, Provider: config.ProviderCommandCode},
	}
	srv, _, _, _ := buildCommandProxy(t, cm, accts)
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"commandcode/deepseek/deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	if cl := resp.Header.Get("Content-Length"); cl == "" || cl != itoa(len(body)) {
		t.Fatalf("Content-Length = %q, body len %d", cl, len(body))
	}
	if strings.Contains(string(body), "data: ") {
		t.Fatalf("non-streaming caller received SSE frames: %.400s", body)
	}
	var doc struct {
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("body not JSON: %v: %s", err, body)
	}
	if doc.Object != "chat.completion" {
		t.Fatalf("object = %q", doc.Object)
	}
	if doc.Model != "deepseek/deepseek-v4-flash" {
		t.Fatalf("model = %q, want the normalized gateway slug", doc.Model)
	}
	if len(doc.Choices) != 1 || doc.Choices[0].Message.Content != "hello from commandcode" {
		t.Fatalf("choices = %+v", doc.Choices)
	}
	if doc.Choices[0].FinishReason != "stop" {
		t.Fatalf("finish_reason = %q", doc.Choices[0].FinishReason)
	}
	if doc.Usage.PromptTokens != 9 || doc.Usage.CompletionTokens != 3 || doc.Usage.TotalTokens != 12 {
		t.Fatalf("usage = %+v", doc.Usage)
	}
}

// TestCommandCodeNonStreamingError: a mid-stream gateway error on a
// stream:false request surfaces as a 502 JSON error (headers not yet
// committed), never as SSE.
func TestCommandCodeNonStreamingError(t *testing.T) {
	cm := newCommandMock(t)
	cm.usageBy["sk-cmd"] = commandCreditsBody
	stream := `{"type":"text-delta","text":"partial"}` + "\n" +
		`{"type":"error","message":"quota exceeded mid-stream"}` + "\n"
	cm.streamBy["sk-cmd"] = commandResult{status: 200, body: stream}

	accts := []config.Account{
		{ID: "acct-cmd", Name: "Command", Key: "sk-cmd", Enabled: true, Provider: config.ProviderCommandCode},
	}
	srv, _, _, _ := buildCommandProxy(t, cm, accts)
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"commandcode/deepseek/deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "quota exceeded mid-stream") {
		t.Fatalf("error message missing: %s", body)
	}
}

// TestCommandCodeStreamingErrorFrame: a gateway error mid-stream on a
// streaming request must surface as an error frame inside the SSE stream and
// terminate cleanly.
func TestCommandCodeStreamingErrorFrame(t *testing.T) {
	cm := newCommandMock(t)
	cm.usageBy["sk-cmd"] = commandCreditsBody
	stream := `{"type":"text-delta","text":"partial"}` + "\n" +
		`{"type":"error","message":"stream exploded"}` + "\n"
	cm.streamBy["sk-cmd"] = commandResult{status: 200, body: stream}

	accts := []config.Account{
		{ID: "acct-cmd", Name: "Command", Key: "sk-cmd", Enabled: true, Provider: config.ProviderCommandCode},
	}
	srv, _, _, _ := buildCommandProxy(t, cm, accts)
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"commandcode/deepseek/deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), `"error"`) || !strings.Contains(string(body), "stream exploded") {
		t.Fatalf("error frame missing: %.400s", body)
	}
}

// itoa is a tiny helper to avoid importing strconv in tests.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

// TestCommandToSSEReaderEmptyCompletionGuard: a 200 stream that finishes
// without producing any content terminates with a synthesized error frame —
// never a clean [DONE] (codex-router's empty-completion-guard; a contentless
// success would otherwise confuse the client).
func TestCommandToSSEReaderEmptyCompletionGuard(t *testing.T) {
	src := strings.NewReader(`{"type":"finish","finishReason":"end_turn","totalUsage":{"inputTokens":1,"outputTokens":0}}` + "\n")
	reader := &commandToSSEReader{src: src, conv: &upstream.CommandStreamConverter{}}
	out, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	s := string(out)
	if !strings.Contains(s, "empty completion") {
		t.Fatalf("missing synthesized empty-completion error frame: %s", s)
	}
	if strings.Contains(s, "[DONE]") {
		t.Fatalf("empty stream must not terminate with [DONE]: %s", s)
	}
}

// TestCommandToSSEReaderContentStreamStillDones: a stream WITH content is
// unaffected by the guard and terminates normally with [DONE].
func TestCommandToSSEReaderContentStreamStillDones(t *testing.T) {
	src := strings.NewReader(`{"type":"text-delta","text":"hi"}` + "\n" +
		`{"type":"finish","finishReason":"end_turn","totalUsage":{"inputTokens":1,"outputTokens":1}}` + "\n")
	reader := &commandToSSEReader{src: src, conv: &upstream.CommandStreamConverter{}}
	out, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	s := string(out)
	if strings.Contains(s, "empty completion") {
		t.Fatalf("guard fired on a stream with content: %s", s)
	}
	if !strings.Contains(s, "data: [DONE]") {
		t.Fatalf("content stream missing terminal [DONE]: %s", s)
	}
}
