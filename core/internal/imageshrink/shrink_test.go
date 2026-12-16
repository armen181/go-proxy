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

func TestShrinkFlattensTransparencyOnWhite(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 4, 4)) // all alpha 0, colour black
	flat := flatten(img)
	c := flat.RGBAAt(2, 2)
	if c.R != 255 || c.G != 255 || c.B != 255 || c.A != 255 {
		t.Fatalf("transparent pixel flattened to %v, want opaque white", c)
	}
	half := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	half.SetNRGBA(0, 0, color.NRGBA{R: 0, G: 0, B: 0, A: 128})
	if v := flatten(half).RGBAAt(0, 0).R; v < 120 || v > 135 {
		t.Fatalf("half-transparent black flattened to R=%d, want about 127", v)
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
		"over 40M pixels":   pngHeaderOnly(6001, 6667),
		"zero width header": pngHeaderOnly(0, 720),
	}
	for name, data := range cases {
		if out, ok := Shrink(data, "medium"); ok {
			t.Errorf("%s: want unchanged, got %d bytes", name, len(out))
		}
	}
}
