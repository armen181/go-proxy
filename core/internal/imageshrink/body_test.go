package imageshrink

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// pngURL is a data URL of a 1280x720 synthetic screenshot (PNG).
func pngURL(t testing.TB) string {
	return dataURL("image/png", encodePNG(t, screenshot(640, 360)))
}

// decodeDataURL returns the media type and the decoded bytes of a data URL.
func decodeDataURL(t testing.TB, u string) (string, []byte) {
	t.Helper()
	const marker = ";base64,"
	i := strings.Index(u, marker)
	if !strings.HasPrefix(u, "data:") || i < 0 {
		t.Fatalf("not a base64 data URL: %.40s", u)
	}
	raw, err := base64.StdEncoding.DecodeString(u[i+len(marker):])
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	return u[len("data:"):i], raw
}

func mustValidJSON(t testing.TB, b []byte) {
	t.Helper()
	if !json.Valid(b) {
		t.Fatalf("output is not valid JSON: %.200s", b)
	}
}

func rewrite(t testing.TB, body []byte, c *Cache) ([]byte, Stats) {
	t.Helper()
	if c == nil {
		c = NewCache(32<<20, 4)
	}
	out, st, err := RewriteBody(context.Background(), body, "medium", c)
	if err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	mustValidJSON(t, out)
	return out, st
}

func TestRewriteChatImageURLObject(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"` + pngURL(t) + `"}}]}]}`)
	out, st := rewrite(t, body, nil)
	if st.Images != 1 {
		t.Fatalf("Images = %d, want 1", st.Images)
	}
	var doc struct {
		Messages []struct {
			Content []struct {
				Type     string `json:"type"`
				ImageURL struct {
					URL string `json:"url"`
				} `json:"image_url"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	media, raw := decodeDataURL(t, doc.Messages[0].Content[1].ImageURL.URL)
	if media != "image/jpeg" {
		t.Fatalf("media = %q, want image/jpeg", media)
	}
	cfg := mustDecodeConfig(t, raw)
	if cfg.Width != 640 {
		t.Fatalf("width = %d, want 640 (the picture is below the medium cap)", cfg.Width)
	}
}

func TestRewriteChatImageURLString(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":"` + pngURL(t) + `"}]}]}`)
	out, st := rewrite(t, body, nil)
	if st.Images != 1 || bytes.Contains(out, []byte("image/png")) {
		t.Fatalf("Images=%d, image still PNG: %v", st.Images, bytes.Contains(out, []byte("image/png")))
	}
}

func TestRewriteResponsesInputImage(t *testing.T) {
	body := []byte(`{"model":"m","input":[{"role":"user","content":[{"type":"input_text","text":"x"},{"type":"input_image","image_url":"` + pngURL(t) + `"}]}]}`)
	out, st := rewrite(t, body, nil)
	if st.Images != 1 {
		t.Fatalf("Images = %d, want 1", st.Images)
	}
	if !bytes.Contains(out, []byte(`{"type":"input_text","text":"x"}`)) {
		t.Fatal("text item changed")
	}
}

func TestRewriteAnthropicBase64Source(t *testing.T) {
	png := encodePNG(t, screenshot(640, 360))
	body := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` +
		base64.StdEncoding.EncodeToString(png) + `"}}]}]}`)
	out, st := rewrite(t, body, nil)
	if st.Images != 1 {
		t.Fatalf("Images = %d, want 1", st.Images)
	}
	var doc struct {
		Messages []struct {
			Content []struct {
				Source struct {
					Type      string `json:"type"`
					MediaType string `json:"media_type"`
					Data      string `json:"data"`
				} `json:"source"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	src := doc.Messages[0].Content[0].Source
	if src.Type != "base64" || src.MediaType != "image/jpeg" {
		t.Fatalf("source type=%q media=%q, want base64 image/jpeg", src.Type, src.MediaType)
	}
	raw, err := base64.StdEncoding.DecodeString(src.Data)
	if err != nil {
		t.Fatal(err)
	}
	mustDecodeConfig(t, raw)
}

func TestRewriteNestedToolResults(t *testing.T) {
	u := pngURL(t)
	png := base64.StdEncoding.EncodeToString(encodePNG(t, screenshot(640, 360)))
	bodies := map[string]string{
		"chat tool message": `{"messages":[{"role":"tool","tool_call_id":"c1","content":[{"type":"image_url","image_url":{"url":"` + u + `"}}]}]}`,
		"anthropic tool_result": `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"ok"},` +
			`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + png + `"}}]}]}]}`,
		"responses function output": `{"input":[{"type":"function_call_output","call_id":"c","output":[{"type":"input_image","image_url":"` + u + `"}]}]}`,
		"deep nesting":              `{"messages":[{"role":"tool","content":{"parts":[[{"x":{"type":"image_url","image_url":{"url":"` + u + `"}}}]]}}]}`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			_, st := rewrite(t, []byte(body), nil)
			if st.Images != 1 {
				t.Fatalf("Images = %d, want 1", st.Images)
			}
		})
	}
}

func TestRewriteLeavesUntouchedMessagesByteIdentical(t *testing.T) {
	textMsg := `{"role":"system",  "content" : "keep   exactly  this"}`
	body := []byte(`{"model":"m","messages":[` + textMsg + `,{"role":"user","content":[{"type":"image_url","image_url":{"detail":"high","url":"` + pngURL(t) + `"}}]}],"stream":true}`)
	out, st := rewrite(t, body, nil)
	if st.Images != 1 {
		t.Fatalf("Images = %d, want 1", st.Images)
	}
	if !bytes.Contains(out, []byte(textMsg)) {
		t.Fatal("untouched message bytes changed")
	}
	if !bytes.Contains(out, []byte(`{"detail":"high","url":"data:`)) && !bytes.Contains(out, []byte(`"detail":"high","url":"data:image/jpeg`)) {
		t.Fatal("key order or sibling keys of the image part changed")
	}
	if !bytes.HasSuffix(out, []byte(`],"stream":true}`)) {
		t.Fatal("trailing fields changed")
	}
}

func TestRewriteIgnoresImageLikeText(t *testing.T) {
	u := pngURL(t)
	body := []byte(`{"messages":[{"role":"user","content":"see data:image/png;base64,` + strings.TrimPrefix(u, "data:image/png;base64,") + `"},` +
		`{"role":"user","content":[{"type":"text","text":"` + u + `"}]}]}`)
	out, st := rewrite(t, body, nil)
	if st.Images != 0 || !bytes.Equal(out, body) {
		t.Fatalf("image-like text was touched: images=%d", st.Images)
	}
}

func TestRewriteSkipsRemoteURLs(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`)
	out, st := rewrite(t, body, nil)
	if st.Images != 0 || !bytes.Equal(out, body) {
		t.Fatalf("remote URL changed: images=%d", st.Images)
	}
}

func TestRewriteWithoutImagesKeepsBytes(t *testing.T) {
	body := []byte(`{"model":"m", "messages":[{"role":"user","content":"hi"}], "big":12345678901234567890}`)
	out, st := rewrite(t, body, nil)
	if st.Images != 0 || !bytes.Equal(out, body) {
		t.Fatal("body without images changed")
	}
}

func TestRewriteOffGivesIdenticalBody(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + pngURL(t) + `"}}]}]}`)
	out, st, err := RewriteBody(context.Background(), body, "", NewCache(32<<20, 4))
	if err != nil || st.Images != 0 || !bytes.Equal(out, body) {
		t.Fatalf("level off changed the body: err=%v images=%d", err, st.Images)
	}
}

func TestRewriteUnchangedImageKeepsBody(t *testing.T) {
	tiny := dataURL("image/png", encodePNG(t, image8x8()))
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + tiny + `"}}]}]}`)
	out, st := rewrite(t, body, nil)
	if st.Images != 0 || !bytes.Equal(out, body) {
		t.Fatal("an image that does not get smaller must keep its bytes")
	}
}

func TestRewriteIsDeterministic(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + pngURL(t) + `"}}]}]}`)
	a, _ := rewrite(t, body, nil)
	b, _ := rewrite(t, body, nil)
	if !bytes.Equal(a, b) {
		t.Fatal("two runs gave different bytes")
	}
	// After the cache has dropped every entry, the bytes must still match.
	small := NewCache(1, 4)
	c, _ := rewrite(t, body, small)
	rewrite(t, []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"`+dataURL("image/png", encodePNG(t, screenshot(900, 500)))+`"}}]}]}`), small)
	d, _ := rewrite(t, body, small)
	if !bytes.Equal(a, c) || !bytes.Equal(a, d) {
		t.Fatal("bytes changed after the cache dropped the entry")
	}
}

func TestRewriteDuplicateImagesComputeOnce(t *testing.T) {
	u := pngURL(t)
	var parts []string
	for i := 0; i < 72; i++ {
		parts = append(parts, `{"type":"image_url","image_url":{"url":"`+u+`"}}`)
	}
	body := []byte(`{"messages":[{"role":"user","content":[` + strings.Join(parts, ",") + `]}]}`)
	c := NewCache(32<<20, 4)
	_, st := rewrite(t, body, c)
	if st.Images != 72 {
		t.Fatalf("Images = %d, want 72", st.Images)
	}
	if n := c.computes.Load(); n != 1 {
		t.Fatalf("computed %d times, want 1", n)
	}
	if st.Saved() <= 0 {
		t.Fatalf("Saved = %d, want > 0", st.Saved())
	}
}

func TestRewriteBrokenDataIsLeftAlone(t *testing.T) {
	bad := `data:image/png;base64,` + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1, 2, 3}, 100))
	trunc := encodeJPEG(t, screenshot(640, 360), 90)
	truncURL := dataURL("image/jpeg", trunc[:len(trunc)/3])
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + bad + `"}},{"type":"image_url","image_url":{"url":"` + truncURL + `"}},{"type":"image_url","image_url":{"url":"data:image/png;base64,@@@"}}]}]}`)
	out, st := rewrite(t, body, nil)
	if st.Images != 0 || !bytes.Equal(out, body) {
		t.Fatalf("broken data changed: images=%d", st.Images)
	}
}

func TestRewriteInvalidJSONIsLeftAlone(t *testing.T) {
	body := []byte(`{"messages":[{"type":"image_url","image_url":{"url":"` + pngURL(t) + `"}}`)
	out, st, err := RewriteBody(context.Background(), body, "medium", NewCache(32<<20, 4))
	if err != nil || st.Images != 0 || !bytes.Equal(out, body) {
		t.Fatalf("invalid JSON changed: err=%v images=%d", err, st.Images)
	}
}

func TestRewriteStopsWhenContextEnds(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + pngURL(t) + `"}}]}]}`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out, st, err := RewriteBody(ctx, body, "medium", NewCache(32<<20, 4))
	if err == nil || st.Images != 0 || !bytes.Equal(out, body) {
		t.Fatalf("cancelled: err=%v images=%d", err, st.Images)
	}
}
