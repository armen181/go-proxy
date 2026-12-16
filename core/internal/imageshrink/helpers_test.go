package imageshrink

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math/rand"
	"testing"
)

// screenshot draws a synthetic UI-like picture (flat panels, text-like
// strokes and a little noise) so the sizes behave like real screenshots. The
// pixels come from a fixed seed, so the same call always gives the same image.
func screenshot(w, h int) *image.NRGBA { return screenshotSeed(w, h, 0) }

// screenshotSeed is screenshot with a seed, so tests can make many different
// images of the same size.
func screenshotSeed(w, h, seed int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewSource(int64(w)*7919 + int64(h) + int64(seed)*104729))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.NRGBA{R: 240, G: 240, B: 245, A: 255}
			if (x/120+y/90)%3 == 0 {
				c = color.NRGBA{R: 40, G: 90, B: 160, A: 255}
			}
			if (x/7+y/11)%5 == 0 && y%13 < 6 {
				c = color.NRGBA{R: 20, G: 20, B: 20, A: 255}
			}
			n := uint8(rng.Intn(9))
			c.R += n
			c.G += n
			c.B += n
			img.SetNRGBA(x, y, c)
		}
	}
	return img
}

func encodePNG(t testing.TB, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func encodeJPEG(t testing.TB, img image.Image, q int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: q}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func encodeGIF(t testing.TB, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// pngHeaderOnly returns a PNG whose IHDR claims w x h (valid CRC) and that
// has no pixel data. It is used to test the pixel limit without allocating.
func pngHeaderOnly(w, h uint32) []byte {
	var b bytes.Buffer
	b.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	ihdr := make([]byte, 0, 13)
	ihdr = append(ihdr, be32(w)...)
	ihdr = append(ihdr, be32(h)...)
	ihdr = append(ihdr, 8, 2, 0, 0, 0) // 8-bit RGB, no interlace
	chunk := append([]byte("IHDR"), ihdr...)
	b.Write(be32(13))
	b.Write(chunk)
	b.Write(be32(crc32.ChecksumIEEE(chunk)))
	return b.Bytes()
}

func be32(v uint32) []byte {
	return []byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
}

func dataURL(mediaType string, data []byte) string {
	return fmt.Sprintf("data:%s;base64,%s", mediaType, base64.StdEncoding.EncodeToString(data))
}

func mustDecodeConfig(t testing.TB, data []byte) image.Config {
	t.Helper()
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode config: %v", err)
	}
	if format != "jpeg" {
		t.Fatalf("format = %q, want jpeg", format)
	}
	return cfg
}

func image8x8() *image.NRGBA { return image.NewNRGBA(image.Rect(0, 0, 8, 8)) }
