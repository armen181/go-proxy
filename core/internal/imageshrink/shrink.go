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
	// so a small file that claims huge dimensions cannot use gigabytes: four
	// images are decoded at a time, at up to 4 bytes per pixel.
	maxPixels = 20_000_000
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
	dst := resize(src, w, h)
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

// resize scales img to w x h (never larger than img) over white. Each new pixel
// is the average of the area it covers, where a source pixel on the border
// counts by the part that lies inside: with a plain block average, 1280 to 1024
// would blend some columns and copy others, and small text would look uneven.
// Integers only, so the result is the same on every machine. Rows are handled
// one by one, which keeps the memory small for large images.
func resize(img image.Image, w, h int) *image.RGBA {
	b := img.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	row := image.NewRGBA(image.Rect(0, 0, sw, 1))
	line := make([]uint64, w*3) // one source row, scaled in x
	sum := make([]uint64, w*3)  // the new row being collected
	area := uint64(sw) * uint64(sh)
	// In units of 1/(sw*w) of the width, source pixel x covers [x*w, (x+1)*w)
	// and new pixel i covers [i*sw, (i+1)*sw); the same for rows with h and sh.
	dy := 0
	for y := 0; y < sh; y++ {
		draw.Draw(row, row.Rect, image.White, image.Point{}, draw.Src)
		draw.Draw(row, row.Rect, img, image.Pt(b.Min.X, b.Min.Y+y), draw.Over)
		clear(line)
		dx := 0
		for x := 0; x < sw; x++ {
			px := row.Pix[x*4 : x*4+3]
			for lo, hi := x*w, (x+1)*w; lo < hi; {
				end := min(hi, (dx+1)*sw)
				part := uint64(end - lo)
				line[dx*3] += part * uint64(px[0])
				line[dx*3+1] += part * uint64(px[1])
				line[dx*3+2] += part * uint64(px[2])
				if lo = end; lo == (dx+1)*sw {
					dx++
				}
			}
		}
		for lo, hi := y*h, (y+1)*h; lo < hi; {
			end := min(hi, (dy+1)*sh)
			part := uint64(end - lo)
			for i, v := range line {
				sum[i] += part * v
			}
			if lo = end; lo == (dy+1)*sh {
				o := dst.PixOffset(0, dy)
				for i := 0; i < w; i++ {
					dst.Pix[o+i*4] = uint8((sum[i*3] + area/2) / area)
					dst.Pix[o+i*4+1] = uint8((sum[i*3+1] + area/2) / area)
					dst.Pix[o+i*4+2] = uint8((sum[i*3+2] + area/2) / area)
					dst.Pix[o+i*4+3] = 255
				}
				clear(sum)
				dy++
			}
		}
	}
	return dst
}
