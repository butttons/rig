package visual

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func TestComparePNGMultipleMaskRegionsAndUnmaskedChange(t *testing.T) {
	w, h := 40, 40
	baseImg := image.NewNRGBA(image.Rect(0, 0, w, h))
	actImg := image.NewNRGBA(image.Rect(0, 0, w, h))
	bg := color.NRGBA{R: 240, G: 240, B: 240, A: 255}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			baseImg.SetNRGBA(x, y, bg)
			actImg.SetNRGBA(x, y, bg)
		}
	}

	// Simulate non-deterministic map canvas (0,0,40,15) and video widget (25,25,15,15).
	for y := 0; y < 15; y++ {
		for x := 0; x < 40; x++ {
			actImg.SetNRGBA(x, y, color.NRGBA{R: 20, G: 140, B: 220, A: 255})
		}
	}
	for y := 25; y < 40; y++ {
		for x := 25; x < 40; x++ {
			actImg.SetNRGBA(x, y, color.NRGBA{R: 200, G: 50, B: 50, A: 255})
		}
	}

	masks := []MaskRegion{
		{X: 0, Y: 0, Width: 40, Height: 15},
		{X: 25, Y: 25, Width: 15, Height: 15},
	}

	var bBuf, aBuf bytes.Buffer
	_ = png.Encode(&bBuf, baseImg)
	_ = png.Encode(&aBuf, actImg)

	res, err := ComparePNG(bBuf.Bytes(), aBuf.Bytes(), DiffOptions{Masks: masks})
	if err != nil {
		t.Fatalf("ComparePNG masked: %v", err)
	}
	if !res.Identical || res.ChangedPixels != 0 {
		t.Fatalf("expected identical when all changes are masked, got %+v", res)
	}

	// Now introduce a 2x2 change outside both masks (at x=5..6, y=20..21).
	for y := 20; y < 22; y++ {
		for x := 5; x < 7; x++ {
			actImg.SetNRGBA(x, y, color.NRGBA{R: 10, G: 10, B: 10, A: 255})
		}
	}
	aBuf.Reset()
	_ = png.Encode(&aBuf, actImg)

	res2, err := ComparePNG(bBuf.Bytes(), aBuf.Bytes(), DiffOptions{Masks: masks})
	if err != nil {
		t.Fatalf("ComparePNG with unmasked change: %v", err)
	}
	if res2.Identical || res2.ChangedPixels != 4 {
		t.Fatalf("expected exactly 4 changed pixels outside masks, got %+v", res2)
	}
	diffImg, err := png.Decode(bytes.NewReader(res2.DiffPNG))
	if err != nil {
		t.Fatalf("decode diff png: %v", err)
	}
	c := color.NRGBAModel.Convert(diffImg.At(5, 20)).(color.NRGBA)
	if c.R != 255 || c.G != 0 || c.B != 180 {
		t.Fatalf("expected magenta highlight at unmasked changed pixel (5,20), got %+v", c)
	}
}
