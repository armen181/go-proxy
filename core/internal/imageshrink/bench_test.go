package imageshrink

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

// bench72 is an opencode-like request: 72 different 1280 x 720 screenshots,
// each as a chat image_url data URL (PNG), about the size of a real session.
func bench72(tb testing.TB) []byte {
	tb.Helper()
	var parts []string
	for i := 0; i < 72; i++ {
		png := encodePNG(tb, screenshotSeed(1280, 720, i+1))
		parts = append(parts, fmt.Sprintf(`{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}`,
			base64.StdEncoding.EncodeToString(png)))
	}
	return []byte(`{"model":"m","messages":[{"role":"user","content":[` + strings.Join(parts, ",") + `]}]}`)
}

// BenchmarkRewrite72First shrinks 72 screenshots with an empty cache.
func BenchmarkRewrite72First(b *testing.B) {
	body := bench72(b)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c := NewCache(32<<20, 0)
		out, st, err := RewriteBody(context.Background(), body, LevelMedium, c)
		if err != nil || st.Images != 72 {
			b.Fatalf("images=%d err=%v", st.Images, err)
		}
		b.ReportMetric(float64(len(body)), "bytes_in")
		b.ReportMetric(float64(len(out)), "bytes_out")
	}
}

// BenchmarkRewrite72Second shrinks the same 72 screenshots with a warm cache
// (the next turn of the same session).
func BenchmarkRewrite72Second(b *testing.B) {
	body := bench72(b)
	c := NewCache(32<<20, 0)
	if _, st, err := RewriteBody(context.Background(), body, LevelMedium, c); err != nil || st.Images != 72 {
		b.Fatalf("warm-up: images=%d err=%v", st.Images, err)
	}
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, st, err := RewriteBody(context.Background(), body, LevelMedium, c); err != nil || st.Images != 72 {
			b.Fatalf("images=%d err=%v", st.Images, err)
		}
	}
}
