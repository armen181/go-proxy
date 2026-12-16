package imageshrink

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"hash/crc32"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math/rand"
	"sync"
	"testing"
)

// screenshot draws a synthetic UI-like picture (flat panels, text-like
// strokes and a little noise) so the sizes behave like real screenshots. The
// pixels come from a fixed seed, so the same call always gives the same image.
func screenshot(w, h int) *image.NRGBA { return screenshotSeed(w, h, 0) }

// screenshotSeed is screenshot with a seed, so tests can make many different
// images of the same size.
func screenshotSeed(w, h, seed int) *image.NRGBA {
	key := [3]int{w, h, seed}
	if img, ok := drawn.Load(key); ok {
		return img.(*image.NRGBA)
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewSource(int64(w)*7919 + int64(h) + int64(seed)*104729))
	for y := 0; y < h; y++ {
		row := img.Pix[y*img.Stride : y*img.Stride+w*4]
		for x := 0; x < w; x++ {
			r, g, b := uint8(240), uint8(240), uint8(245)
			if (x/120+y/90)%3 == 0 {
				r, g, b = 40, 90, 160
			}
			if (x/7+y/11)%5 == 0 && y%13 < 6 {
				r, g, b = 20, 20, 20
			}
			n := uint8(rng.Intn(9))
			row[x*4], row[x*4+1], row[x*4+2], row[x*4+3] = r+n, g+n, b+n, 255
		}
	}
	drawn.Store(key, img)
	return img
}

// drawn and encoded keep the test pictures: drawing and encoding them takes
// seconds under the race detector, and no test changes one.
var drawn, encoded sync.Map

func encodePNG(t testing.TB, img image.Image) []byte {
	t.Helper()
	if data, ok := encoded.Load(img); ok {
		return data.([]byte)
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	encoded.Store(img, buf.Bytes())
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

// usedBytes reports the cost of the kept results.
func (c *Cache) usedBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}
