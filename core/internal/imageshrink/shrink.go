// Package imageshrink makes screenshots smaller before they are sent upstream.
//
// opencode sends every earlier screenshot again with each step, so a long
// session uploads tens of megabytes of the same PNG and JPEG images. Shrink
// scales one image down (longest side 1024 or 768 px) and re-encodes it as
// JPEG at quality 60. The result is used only when it is at least 10 percent
// smaller. The same input always gives the same bytes, so the provider's
// prompt cache keeps working.
package imageshrink

import (
	"bytes"
	"image"
	"image/draw"
	"image/jpeg"
	_ "image/png" // PNG input
	"math"

	_ "image/jpeg" // JPEG input: registers the decoder for DecodeConfig
)

const (
	// LevelMedium scales the longest side to at most 1024 px.
	LevelMedium = "medium"
	// LevelSmall scales the longest side to at most 768 px.
	LevelSmall = "small"

	// maxPixels bounds the decoded size. Above it the image is left alone,
	// so a small file that claims huge dimensions cannot use gigabytes.
	maxPixels = 40_000_000
	// jpegQuality is the quality of every shrunk image.
	jpegQuality = 60
)

// maxSide returns the longest-side limit of a level, or 0 when the level is
// unknown (off).
func maxSide(level string) int {
	switch level {
	case LevelMedium:
		return 1024
	case LevelSmall:
		return 768
	}
	return 0
}

// ValidLevel reports whether level is "medium" or "small". The empty string
// (off) is not a level.
func ValidLevel(level string) bool { return maxSide(level) > 0 }

// Shrink scales data (a JPEG or PNG image) down to level and returns the
// JPEG bytes. It returns ok=false, and the caller keeps the original, for an
// unknown level, a format it does not handle, data that does not decode, an
// image above the pixel limit, or a result that is not at least 10 percent
// smaller.
func Shrink(data []byte, level string) (out []byte, ok bool) {
	limit := maxSide(level)
	if limit == 0 {
		return nil, false
	}
	defer func() {
		// The decoders should not panic on hostile input; a panic must not
		// take the daemon down, so it counts as "does not decode".
		if recover() != nil {
			out, ok = nil, false
		}
	}()
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "jpeg" && format != "png") {
		return nil, false
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxPixels {
		return nil, false
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, false
	}
	w, h := scaleTo(src.Bounds().Dx(), src.Bounds().Dy(), limit)
	flat := flatten(src)
	dst := boxResize(flat, w, h)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: jpegQuality}); err != nil {
		return nil, false
	}
	// At least 10 percent smaller: out <= 0.9 * in, in integers.
	if buf.Len()*10 > len(data)*9 {
		return nil, false
	}
	return buf.Bytes(), true
}

// scaleTo returns the size that fits the longest side in limit and keeps the
// aspect ratio. An image already inside the limit keeps its size (never
// enlarged).
func scaleTo(w, h, limit int) (int, int) {
	long := max(w, h)
	if long <= limit {
		return w, h
	}
	f := float64(limit) / float64(long)
	nw := max(1, int(math.Round(float64(w)*f)))
	nh := max(1, int(math.Round(float64(h)*f)))
	return nw, nh
}

// flatten draws img over white into an opaque RGBA image, origin (0,0).
// Transparent parts become white. The common decoder outputs are converted
// directly; anything else goes through image/draw.
func flatten(img image.Image) *image.RGBA {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	switch src := img.(type) {
	case *image.RGBA:
		// Premultiplied: over white, each channel gains 255 - alpha.
		for y := 0; y < h; y++ {
			si := src.PixOffset(b.Min.X, b.Min.Y+y)
			di := out.PixOffset(0, y)
			for x := 0; x < w; x++ {
				a := src.Pix[si+3]
				inv := 255 - a
				out.Pix[di+0] = satAdd(src.Pix[si+0], inv)
				out.Pix[di+1] = satAdd(src.Pix[si+1], inv)
				out.Pix[di+2] = satAdd(src.Pix[si+2], inv)
				out.Pix[di+3] = 255
				si += 4
				di += 4
			}
		}
		return out
	case *image.NRGBA:
		for y := 0; y < h; y++ {
			si := src.PixOffset(b.Min.X, b.Min.Y+y)
			di := out.PixOffset(0, y)
			for x := 0; x < w; x++ {
				a := uint32(src.Pix[si+3])
				for c := 0; c < 3; c++ {
					v := (uint32(src.Pix[si+c])*a + 255*(255-a) + 127) / 255
					out.Pix[di+c] = uint8(v)
				}
				out.Pix[di+3] = 255
				si += 4
				di += 4
			}
		}
		return out
	}
	draw.Draw(out, out.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(out, out.Bounds(), img, b.Min, draw.Over)
	return out
}

// satAdd returns a+b clamped to 255.
func satAdd(a, b uint8) uint8 {
	if s := uint16(a) + uint16(b); s < 256 {
		return uint8(s)
	}
	return 255
}

// boxResize scales src to w x h by averaging the source pixels under each
// destination pixel (area average). Every source pixel counts once, so the
// result is smooth and the same on every run.
func boxResize(src *image.RGBA, w, h int) *image.RGBA {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for dy := 0; dy < h; dy++ {
		y0, y1 := span(dy, sh, h)
		for dx := 0; dx < w; dx++ {
			x0, x1 := span(dx, sw, w)
			var r, g, b, n uint64
			for y := y0; y < y1; y++ {
				row := src.Pix[y*src.Stride+x0*4 : y*src.Stride+x1*4]
				for i := 0; i+3 < len(row); i += 4 {
					r += uint64(row[i])
					g += uint64(row[i+1])
					b += uint64(row[i+2])
					n++
				}
			}
			o := dst.PixOffset(dx, dy)
			dst.Pix[o+0] = uint8((r + n/2) / n)
			dst.Pix[o+1] = uint8((g + n/2) / n)
			dst.Pix[o+2] = uint8((b + n/2) / n)
			dst.Pix[o+3] = 255
		}
	}
	return dst
}

// span returns the source range [lo, hi) that destination index i of n covers
// out of size source pixels. It is never empty.
func span(i, size, n int) (int, int) {
	lo := i * size / n
	hi := (i + 1) * size / n
	if hi <= lo {
		hi = lo + 1
	}
	return lo, hi
}
