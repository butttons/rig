package visual

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func makeBenchPNG(b *testing.B, w, h int, deltaX, deltaY, deltaW, deltaH int) []byte {
	b.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.NRGBA{R: uint8(x % 256), G: uint8(y % 256), B: 120, A: 255}
			if deltaW > 0 && x >= deltaX && x < deltaX+deltaW && y >= deltaY && y < deltaY+deltaH {
				c.R = 255 - c.R
			}
			img.SetNRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		b.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func BenchmarkComparePNGIdentical_1280x800(b *testing.B) {
	pngBytes := makeBenchPNG(b, 1280, 800, 0, 0, 0, 0)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := ComparePNG(pngBytes, pngBytes, DiffOptions{})
		if err != nil || !res.Identical {
			b.Fatalf("unexpected result: res=%+v err=%v", res, err)
		}
	}
}

func BenchmarkComparePNGMaskedMatch_1280x800(b *testing.B) {
	base := makeBenchPNG(b, 1280, 800, 0, 0, 0, 0)
	act := makeBenchPNG(b, 1280, 800, 100, 100, 80, 24)
	opts := DiffOptions{
		Tolerance: 2,
		Masks:     []MaskRegion{{X: 100, Y: 100, Width: 80, Height: 24}},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := ComparePNG(base, act, opts)
		if err != nil || !res.Identical {
			b.Fatalf("unexpected result: res=%+v err=%v", res, err)
		}
	}
}

func BenchmarkComparePNGDiff_1280x800(b *testing.B) {
	base := makeBenchPNG(b, 1280, 800, 0, 0, 0, 0)
	act := makeBenchPNG(b, 1280, 800, 100, 100, 80, 24)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := ComparePNG(base, act, DiffOptions{})
		if err != nil || res.Identical {
			b.Fatalf("unexpected result: res=%+v err=%v", res, err)
		}
	}
}
