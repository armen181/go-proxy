package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/upstream"
)

// errReader yields its error on the first Read (after any MultiReader prefix).
type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// endlessReader yields 'x' forever and counts what it handed out.
type endlessReader struct{ n int }

func (e *endlessReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	e.n += len(p)
	return len(p), nil
}

// TestTruncatedChatStreamReportedFailed: an upstream chat stream that dies
// mid-tool-call must be reported to the client as response.failed, never as
// response.completed, and the open function call must be marked incomplete.
func TestTruncatedChatStreamReportedFailed(t *testing.T) {
	prefix := `data: {"choices":[{"delta":{"content":"Hel"}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"content":"lo"}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"f","arguments":"{\"a\":"}}]}}]}` + "\n\n"
	src := io.MultiReader(strings.NewReader(prefix), errReader{io.ErrUnexpectedEOF})
	var dst bytes.Buffer
	translateChatStreamToResponses(&dst, src, "m")
	out := dst.String()
	if strings.Contains(out, "response.completed") {
		t.Fatalf("truncated stream must not complete:\n%s", out)
	}
	if !strings.Contains(out, "response.failed") || !strings.Contains(out, "upstream_stream_truncated") {
		t.Fatalf("want response.failed with upstream_stream_truncated:\n%s", out)
	}
	if !strings.Contains(out, `"status":"incomplete"`) {
		t.Fatalf("open function call must be marked incomplete:\n%s", out)
	}
}

// TestChatStreamEOFWithoutFinishReported: a clean EOF with neither a finish
// reason nor [DONE] is also a truncation.
func TestChatStreamEOFWithoutFinishReported(t *testing.T) {
	src := strings.NewReader(`data: {"choices":[{"delta":{"content":"Hi"}}]}` + "\n\n")
	var dst bytes.Buffer
	translateChatStreamToResponses(&dst, src, "m")
	out := dst.String()
	if strings.Contains(out, "response.completed") || !strings.Contains(out, "upstream_stream_truncated") {
		t.Fatalf("EOF without finish must fail:\n%s", out)
	}
}

// TestAssembleCommandTrailingLineNoNewline: the final finish line arrives
// without a trailing newline and must still be converted.
func TestAssembleCommandTrailingLineNoNewline(t *testing.T) {
	stream := `{"type":"text-delta","text":"hello world"}` + "\n" +
		`{"type":"finish","rawFinishReason":"max_tokens","totalUsage":{"inputTokens":11,"outputTokens":7}}`
	body, tokens, gwErr := assembleCommandChatCompletion(strings.NewReader(stream), "m", nil)
	if gwErr != "" {
		t.Fatalf("gateway error: %s", gwErr)
	}
	var doc struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode: %v: %s", err, body)
	}
	if len(doc.Choices) != 1 || doc.Choices[0].FinishReason != "length" {
		t.Fatalf("finish_reason: %s", body)
	}
	if tokens.Input != 11 || tokens.Output != 7 {
		t.Fatalf("tokens = %+v, want input 11 output 7", tokens)
	}
}

// TestCommandToSSEReaderNoFramesAfterError: once the gateway sends an error
// line, nothing that arrives later on the wire may be converted.
func TestCommandToSSEReaderNoFramesAfterError(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	reader := &commandToSSEReader{src: pr, conv: &upstream.CommandStreamConverter{}}
	go func() {
		_, _ = pw.Write([]byte(`{"type":"text-delta","text":"a"}` + "\n"))
		_, _ = pw.Write([]byte(`{"type":"error","message":"boom"}` + "\n"))
		_, _ = pw.Write([]byte(`{"type":"text-delta","text":"AFTER"}` + "\n"))
		_ = pw.Close()
	}()
	done := make(chan []byte, 1)
	go func() {
		var got []byte
		buf := make([]byte, 4096)
		for {
			n, err := reader.Read(buf)
			got = append(got, buf[:n]...)
			if err != nil {
				break
			}
		}
		done <- got
	}()
	var got []byte
	select {
	case got = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reader did not reach EOF after the error frame")
	}
	if bytes.Contains(got, []byte("AFTER")) {
		t.Fatalf("frame emitted after error: %q", got)
	}
	if n := bytes.Count(got, []byte(`"boom"`)); n != 1 {
		t.Fatalf("error frame count = %d, want 1: %q", n, got)
	}
}

// TestCommandToSSEReaderLineCap: a gateway line that never ends must be cut
// off at the line cap with an error frame, not buffered without bound.
func TestCommandToSSEReaderLineCap(t *testing.T) {
	src := &endlessReader{}
	reader := &commandToSSEReader{src: src, conv: &upstream.CommandStreamConverter{}}
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(got, []byte("exceeds 16 MiB")) {
		t.Fatalf("want line-cap error frame, got %q", got)
	}
	if limit := upstream.MaxStreamLine + 64<<10; src.n > limit {
		t.Fatalf("read %d bytes before cutting off, want <= %d", src.n, limit)
	}
}
