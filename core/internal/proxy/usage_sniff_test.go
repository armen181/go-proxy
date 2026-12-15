package proxy

import (
	"io"
	"strings"
	"testing"
)

// TestSniffReaderNonStreamingOver64KB: a non-streaming JSON reply larger than
// the sniff window has its usage at the end, past the head. The tail must
// still yield the counts.
func TestSniffReaderNonStreamingOver64KB(t *testing.T) {
	body := `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"` +
		strings.Repeat("a", 70*1024) +
		`"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":9,"total_tokens":14}}`
	sr := &sniffReader{r: strings.NewReader(body)}
	if _, err := io.Copy(io.Discard, sr); err != nil {
		t.Fatal(err)
	}
	if sr.tokens.Input != 5 || sr.tokens.Output != 9 {
		t.Fatalf("tokens = %+v, want input 5 output 9", sr.tokens)
	}
}

// TestSniffReaderTinyBody: a reply of about 110 bytes still reports usage.
func TestSniffReaderTinyBody(t *testing.T) {
	body := `{"choices":[{"message":{"role":"assistant","content":"k"}}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`
	if len(body) > 120 {
		t.Fatalf("fixture too large: %d", len(body))
	}
	sr := &sniffReader{r: strings.NewReader(body)}
	if _, err := io.Copy(io.Discard, sr); err != nil {
		t.Fatal(err)
	}
	if sr.tokens.Output != 1 {
		t.Fatalf("tokens = %+v, want output 1", sr.tokens)
	}
}

// TestAnthropicMessageStartUsageCounted: Anthropic reports input in
// message_start (message.usage) and the output count in message_delta.
func TestAnthropicMessageStartUsageCounted(t *testing.T) {
	sse := "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"m1","usage":{"input_tokens":42,"output_tokens":1}}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}` + "\n\n"
	sr := &sniffReader{r: strings.NewReader(sse)}
	if _, err := io.Copy(io.Discard, sr); err != nil {
		t.Fatal(err)
	}
	if sr.tokens.Input != 42 || sr.tokens.Output != 7 {
		t.Fatalf("tokens = %+v, want input 42 output 7", sr.tokens)
	}
}

// TestAnthropicLargeStreamUsageMerged: on a stream larger than the sniff
// window, message_start is in the head and message_delta in the tail; both
// must contribute.
func TestAnthropicLargeStreamUsageMerged(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`data: {"type":"message_start","message":{"usage":{"input_tokens":42,"output_tokens":1}}}` + "\n\n")
	delta := `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"` + strings.Repeat("z", 200) + `"}}` + "\n\n"
	for sb.Len() < 200*1024 {
		sb.WriteString(delta)
	}
	sb.WriteString(`data: {"type":"message_delta","usage":{"output_tokens":7}}` + "\n\n")
	sr := &sniffReader{r: strings.NewReader(sb.String())}
	if _, err := io.Copy(io.Discard, sr); err != nil {
		t.Fatal(err)
	}
	if sr.tokens.Input != 42 || sr.tokens.Output != 7 {
		t.Fatalf("tokens = %+v, want input 42 output 7", sr.tokens)
	}
}
