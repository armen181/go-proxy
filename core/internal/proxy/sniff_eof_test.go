package proxy

import (
	"io"
	"strings"
	"testing"
)

// Item 7: a whole reply shorter than 256 bytes must still yield its usage —
// the sniffer has to parse at EOF, not only once 256 bytes have arrived.
func TestSniffReaderParsesSmallReplyAtEOF(t *testing.T) {
	small := `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`
	if len(small) >= 256 {
		t.Fatalf("fixture must be under 256 bytes, got %d", len(small))
	}
	sr := &sniffReader{r: strings.NewReader(small)}
	if _, err := io.Copy(io.Discard, sr); err != nil {
		t.Fatal(err)
	}
	if sr.tokens.Input != 5 || sr.tokens.Output != 3 || sr.tokens.Total != 8 {
		t.Fatalf("tokens = %+v, want input=5 output=3 total=8", sr.tokens)
	}
}
