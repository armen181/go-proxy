package imageshrink

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

func TestShrinkMediumCapsLongestSideAt1024(t *testing.T) {
	in := encodePNG(t, screenshot(1280, 720))
	out, ok := Shrink(in, "medium")
	if !ok {
		t.Fatal("medium: want a smaller result for a 1280x720 screenshot")
	}
	cfg := mustDecodeConfig(t, out)
	if cfg.Width != 1024 || cfg.Height != 576 {
		t.Fatalf("medium size = %dx%d, want 1024x576", cfg.Width, cfg.Height)
	}
	if len(out)*10 > len(in)*9 {
		t.Fatalf("medium result %d bytes is not 10%% smaller than %d", len(out), len(in))
	}
}

func TestShrinkSmallCapsLongestSideAt768(t *testing.T) {
	in := encodePNG(t, screenshot(1280, 720))
	out, ok := Shrink(in, "small")
	if !ok {
		t.Fatal("small: want a smaller result")
	}
	cfg := mustDecodeConfig(t, out)
	if cfg.Width != 768 || cfg.Height != 432 {
		t.Fatalf("small size = %dx%d, want 768x432", cfg.Width, cfg.Height)
	}
}

func TestShrinkKeepsAspectRatioForPortraitImages(t *testing.T) {
	in := encodePNG(t, screenshot(1000, 2000))
	out, ok := Shrink(in, "medium")
	if !ok {
		t.Fatal("want a result for a portrait image")
	}
	cfg := mustDecodeConfig(t, out)
	if cfg.Width != 512 || cfg.Height != 1024 {
		t.Fatalf("size = %dx%d, want 512x1024", cfg.Width, cfg.Height)
	}
}

func TestShrinkNeverEnlarges(t *testing.T) {
	// Already inside the limit: the size stays, and the result (if any) is not
	// larger than the input.
	in := encodeJPEG(t, screenshot(300, 200), 95)
	out, ok := Shrink(in, "medium")
	if !ok {
		return // not smaller: unchanged is correct
	}
	cfg := mustDecodeConfig(t, out)
	if cfg.Width != 300 || cfg.Height != 200 {
		t.Fatalf("size = %dx%d, want 300x200 (never enlarged)", cfg.Width, cfg.Height)
	}
}

func TestShrinkUsesAreaAverageNotNearestNeighbour(t *testing.T) {
	// 1-pixel black and white columns: nearest neighbour keeps pure black or
	// white; an area average gives mid grey.
	img := image.NewGray(image.Rect(0, 0, 2048, 1024))
	for y := 0; y < 1024; y++ {
		for x := 0; x < 2048; x++ {
			v := uint8(0)
			if x%2 == 1 {
				v = 255
			}
			img.SetGray(x, y, color.Gray{Y: v})
		}
	}
	out, ok := Shrink(encodePNG(t, img), "medium")
	if !ok {
		t.Fatal("want a result for the striped image")
	}
	dec, err := jpeg.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	r, _, _, _ := dec.At(dec.Bounds().Dx()/2, dec.Bounds().Dy()/2).RGBA()
	if v := int(r >> 8); v < 100 || v > 156 {
		t.Fatalf("centre luma = %d, want about 128 (area average)", v)
	}
}

func TestShrinkIsDeterministic(t *testing.T) {
	in := encodePNG(t, screenshot(1280, 720))
	a, okA := Shrink(in, "medium")
	b, okB := Shrink(in, "medium")
	if okA != okB || !bytes.Equal(a, b) {
		t.Fatal("two runs over the same input gave different bytes")
	}
}

func TestShrinkRejectsTinyImagesThatDoNotGetSmaller(t *testing.T) {
	in := encodePNG(t, image.NewNRGBA(image.Rect(0, 0, 8, 8)))
	if out, ok := Shrink(in, "medium"); ok {
		t.Fatalf("want unchanged for an 8x8 image, got %d bytes", len(out))
	}
}

func TestShrinkRejectsUnknownLevelAndOff(t *testing.T) {
	in := encodePNG(t, screenshot(1280, 720))
	for _, level := range []string{"", "large", "MEDIUM"} {
		if _, ok := Shrink(in, level); ok {
			t.Fatalf("level %q: want unchanged", level)
		}
	}
}

func TestResizePutsTransparencyOnWhite(t *testing.T) {
	clear := image.NewNRGBA(image.Rect(0, 0, 4, 4)) // all alpha 0, colour black
	if c := resize(clear, 2, 2).RGBAAt(1, 1); c != (color.RGBA{R: 255, G: 255, B: 255, A: 255}) {
		t.Fatalf("transparent pixel became %v, want opaque white", c)
	}
	half := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	half.SetNRGBA(0, 0, color.NRGBA{A: 128})
	if v := resize(half, 1, 1).RGBAAt(0, 0).R; v < 125 || v > 129 {
		t.Fatalf("half-transparent black became R=%d, want about 127", v)
	}
}

// A thin line must keep the same weight wherever it is. A plain block average
// from 1280 to 1024 keeps some lines at full strength and halves others, which
// makes small text uneven.
func TestResizeKeepsThinLinesEven(t *testing.T) {
	for _, vertical := range []bool{true, false} {
		for x := 0; x < 10; x++ {
			img := image.NewNRGBA(image.Rect(0, 0, 10, 10))
			for a := 0; a < 10; a++ {
				for b := 0; b < 10; b++ {
					c := color.NRGBA{A: 255}
					if (vertical && a == x) || (!vertical && b == x) {
						c = color.NRGBA{R: 255, G: 255, B: 255, A: 255}
					}
					img.SetNRGBA(a, b, c)
				}
			}
			out, total := resize(img, 8, 8), 0
			for k := 0; k < 8; k++ {
				if vertical {
					total += int(out.RGBAAt(k, 3).R)
				} else {
					total += int(out.RGBAAt(3, k).R)
				}
			}
			if total < 202 || total > 206 { // 255 * 8/10 = 204
				t.Errorf("line %d (vertical %v): weight %d, want about 204", x, vertical, total)
			}
		}
	}
}

func TestResizeSameSizeKeepsThePixels(t *testing.T) {
	img := screenshot(37, 23)
	out := resize(img, 37, 23)
	for y := 0; y < 23; y++ {
		for x := 0; x < 37; x++ {
			want, got := img.NRGBAAt(x, y), out.RGBAAt(x, y)
			if want.A == 255 && (got.R != want.R || got.G != want.G || got.B != want.B) {
				t.Fatalf("pixel %d,%d = %v, want %v", x, y, got, want)
			}
		}
	}
}

func TestShrinkRejectsBrokenTruncatedAndNonImageData(t *testing.T) {
	jpg := encodeJPEG(t, screenshot(1280, 720), 90)
	png := encodePNG(t, screenshot(1280, 720))
	gifData := encodeGIF(t, image.NewPaletted(image.Rect(0, 0, 1280, 720), color.Palette{color.Black, color.White}))
	cases := map[string][]byte{
		"empty":             {},
		"random":            bytes.Repeat([]byte{0x5a, 0x13, 0xf7}, 400),
		"truncated jpeg":    jpg[:len(jpg)/2],
		"truncated png":     png[:len(png)/2],
		"gif":               gifData,
		"webp-looking":      append([]byte("RIFF\x00\x00\x00\x00WEBPVP8 "), make([]byte, 256)...),
		"text":              []byte("data:image/png;base64,AAAA"),
		"huge pixel count":  pngHeaderOnly(20000, 20000),
		"over 20M pixels":   pngHeaderOnly(5001, 4001),
		"zero width header": pngHeaderOnly(0, 720),
	}
	for name, data := range cases {
		if out, ok := Shrink(data, "medium"); ok {
			t.Errorf("%s: want unchanged, got %d bytes", name, len(out))
		}
	}
}
