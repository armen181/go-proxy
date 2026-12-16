package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math/rand"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// shrinkSettings returns DefaultSettings with screenshot shrinking at level.
func shrinkSettings(level string) config.Settings {
	s := config.DefaultSettings()
	s.ShrinkImages = level
	return s
}

// screenshotPNG is a 1280 x 720 PNG shaped like a UI screenshot: flat panels,
// text-like strokes and a little noise. The seed makes each image different.
func screenshotPNG(t testing.TB, seed int) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 1280, 720))
	rng := rand.New(rand.NewSource(int64(seed) + 1))
	for y := 0; y < 720; y++ {
		for x := 0; x < 1280; x++ {
			c := color.NRGBA{R: 240, G: 240, B: 245, A: 255}
			if (x/120+y/90+seed)%3 == 0 {
				c = color.NRGBA{R: 40, G: 90, B: 160, A: 255}
			}
			if (x/7+y/11)%5 == 0 && y%13 < 6 {
				c = color.NRGBA{R: 20, G: 20, B: 20, A: 255}
			}
			n := uint8(rng.Intn(9))
			c.R, c.G, c.B = c.R+n, c.G+n, c.B+n
			img.SetNRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// imageChatBody is an opencode-like chat request with n screenshots.
func imageChatBody(t testing.TB, n int) string {
	t.Helper()
	var parts []string
	for i := 0; i < n; i++ {
		parts = append(parts, fmt.Sprintf(`{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}`, screenshotPNG(t, i)))
	}
	return `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":[{"type":"text","text":"what is on screen"},` +
		strings.Join(parts, ",") + `]}]}`
}

// upstreamBodies returns the forwarded inference bodies for one path, in order.
func (z *zenMock) upstreamBodies(path string) []string {
	z.mu.Lock()
	defer z.mu.Unlock()
	var out []string
	for _, b := range z.allBodies {
		if strings.HasPrefix(b, path+" ") {
			out = append(out, strings.TrimPrefix(b, path+" "))
		}
	}
	return out
}

// TestShrinkOffForwardsTheBodyWithOriginalImages: the default (off) sends the
// screenshots exactly as received.
func TestShrinkOffForwardsTheBodyWithOriginalImages(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, _, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())
	ts := setupServer(t, srv)

	reqBody := imageChatBody(t, 2)
	resp := doChat(t, ts.URL, reqBody)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	got := z.upstreamBodies("/v1/chat/completions")
	if len(got) != 1 {
		t.Fatalf("upstream calls = %d, want 1", len(got))
	}
	if !strings.Contains(got[0], "image/png;base64,") || strings.Contains(got[0], "image/jpeg") {
		t.Fatal("off must forward the original PNG screenshots")
	}
}

// TestShrinkSendsSmallerImagesAndRecordsIt: with medium, the upstream body
// carries JPEG images, the record counts them, and the log names no content.
func TestShrinkSendsSmallerImagesAndRecordsIt(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, st, _ := buildProxy(t, z, accts, nil, shrinkSettings("medium"))
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, imageChatBody(t, 3))
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	got := z.upstreamBodies("/v1/chat/completions")
	if len(got) != 1 || strings.Contains(got[0], "image/png") || strings.Count(got[0], "data:image/jpeg;base64,") != 3 {
		t.Fatalf("upstream did not get three JPEG screenshots")
	}
	recs, err := st.Log.Recent(0)
	if err != nil || len(recs) != 1 {
		t.Fatalf("records = %d err=%v", len(recs), err)
	}
	if recs[0].ImagesShrunk != 3 || recs[0].ImageBytesSaved <= 0 {
		t.Fatalf("record: imagesShrunk=%d imageBytesSaved=%d", recs[0].ImagesShrunk, recs[0].ImageBytesSaved)
	}
}

// TestShrinkRetryAfterRateLimitSendsTheShrunkBody: the first account answers
// 429, the second one takes the request; both attempts carry the same smaller
// body.
func TestShrinkRetryAfterRateLimitSendsTheShrunkBody(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.usageBy["sk-b"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 429, body: `{"error":{"type":"rate_limit","message":"slow down"}}`}
	z.chatBy["sk-b"] = zenResult{status: 200, body: successBody}
	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
		{ID: "acct-b", Name: "B", Key: "sk-b", Enabled: true},
	}
	srv, _, _, _ := buildProxy(t, z, accts, nil, shrinkSettings("small"))
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, imageChatBody(t, 2))
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	got := z.upstreamBodies("/v1/chat/completions")
	if len(got) < 2 {
		t.Fatalf("upstream attempts = %d, want the 429 and the retry", len(got))
	}
	for i, b := range got {
		if strings.Contains(b, "image/png") || strings.Count(b, "data:image/jpeg;base64,") != 2 {
			t.Fatalf("attempt %d did not carry the shrunk body", i)
		}
	}
	if got[0] != got[1] {
		t.Fatal("the retry body differs from the first attempt")
	}
}

// TestShrinkKeepsTheCapturedBodyOriginal: the body log keeps the screenshots
// as received, while the upstream got the smaller ones.
func TestShrinkKeepsTheCapturedBodyOriginal(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	settings := shrinkSettings("medium")
	settings.CaptureBodies = true
	srv, _, st, _ := buildProxy(t, z, accts, nil, settings)
	ts := setupServer(t, srv)

	reqBody := imageChatBody(t, 1)
	resp := doChat(t, ts.URL, reqBody)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	recs, err := st.Log.Recent(0)
	if err != nil || len(recs) != 1 || recs[0].ID == "" {
		t.Fatalf("records = %d err=%v", len(recs), err)
	}
	body, ok := st.GetBody(recs[0].ID)
	if !ok {
		t.Fatal("no captured body")
	}
	if !json.Valid(body.RequestJSON) || !bytes.Contains(body.RequestJSON, []byte("image/png;base64,")) {
		t.Fatal("captured body is not the original request")
	}
	if got := z.upstreamBodies("/v1/chat/completions"); len(got) != 1 || !strings.Contains(got[0], "image/jpeg") {
		t.Fatal("upstream did not get the shrunk body")
	}
}

// TestShrinkWithoutScreenshotsKeepsTheBody: a request with no images is
// forwarded byte for byte even with shrinking on.
func TestShrinkWithoutScreenshotsKeepsTheBody(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, _, _ := buildProxy(t, z, accts, nil, shrinkSettings("medium"))
	ts := setupServer(t, srv)

	reqBody := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi  there"}]}`
	resp := doChat(t, ts.URL, reqBody)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	got := z.upstreamBodies("/v1/chat/completions")
	if len(got) != 1 || got[0] != reqBody {
		t.Fatalf("body changed without images: %q", got)
	}
}
