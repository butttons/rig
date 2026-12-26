package visual

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
)

// MaskRegion defines a rectangular pixel region ignored during visual diffing.
type MaskRegion struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

func (m MaskRegion) contains(x, y int) bool {
	return x >= m.X && x < m.X+m.Width && y >= m.Y && y < m.Y+m.Height
}

// DiffOptions configures pixel diff sensitivity and masked regions.
type DiffOptions struct {
	Tolerance uint8        `json:"tolerance,omitempty"` // max per-channel delta ignored (0-255)
	Masks     []MaskRegion `json:"masks,omitempty"`
}

// DiffResult summarizes a pixel-by-pixel comparison between two PNG images.
type DiffResult struct {
	Width          int     `json:"width"`
	Height         int     `json:"height"`
	TotalPixels    int     `json:"total_pixels"`
	ChangedPixels  int     `json:"changed_pixels"`
	ChangedPercent float64 `json:"changed_percent"`
	Identical      bool    `json:"identical"`
	SizeMismatch   bool    `json:"size_mismatch,omitempty"`
	DiffPNG        []byte  `json:"-"`
}

// ComparePNG decodes baseline and actual PNG bytes and returns the pixel diff.
func ComparePNG(baselineBytes, actualBytes []byte, opts DiffOptions) (*DiffResult, error) {
	baseImg, err := png.Decode(bytes.NewReader(baselineBytes))
	if err != nil {
		return nil, fmt.Errorf("decode baseline PNG: %w", err)
	}
	actImg, err := png.Decode(bytes.NewReader(actualBytes))
	if err != nil {
		return nil, fmt.Errorf("decode actual PNG: %w", err)
	}
	return CompareImages(baseImg, actImg, opts)
}

// CompareImages performs a fast RGBA pixel diff with optional per-channel tolerance
// and masked regions. Changed pixels are highlighted in magenta (#ff00b4).
func CompareImages(baseImg, actImg image.Image, opts DiffOptions) (*DiffResult, error) {
	bBounds := baseImg.Bounds()
	aBounds := actImg.Bounds()
	bW, bH := bBounds.Dx(), bBounds.Dy()
	aW, aH := aBounds.Dx(), aBounds.Dy()

	w := maxInt(bW, aW)
	h := maxInt(bH, aH)
	total := w * h
	sizeMismatch := bW != aW || bH != aH

	diff := image.NewNRGBA(image.Rect(0, 0, w, h))
	tol := int(opts.Tolerance)
	changed := 0

	baseRGBA := toNRGBA(baseImg)
	actRGBA := toNRGBA(actImg)

	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if isMasked(opts.Masks, x, y) {
				// Subtle desaturated tint to show masked region in diff PNG.
				if x < aW && y < aH {
					c := actRGBA.NRGBAAt(x, y)
					gray := uint8((int(c.R) + int(c.G) + int(c.B)) / 3)
					diff.SetNRGBA(x, y, color.NRGBA{R: gray / 2, G: gray/2 + 20, B: gray/2 + 40, A: 255})
				} else {
					diff.SetNRGBA(x, y, color.NRGBA{R: 32, G: 48, B: 64, A: 255})
				}
				continue
			}

			inBase := x < bW && y < bH
			inAct := x < aW && y < aH
			if !inBase || !inAct {
				changed++
				diff.SetNRGBA(x, y, color.NRGBA{R: 255, G: 0, B: 180, A: 255})
				continue
			}

			bc := baseRGBA.NRGBAAt(x, y)
			ac := actRGBA.NRGBAAt(x, y)
			if absDiff(bc.R, ac.R) > tol || absDiff(bc.G, ac.G) > tol || absDiff(bc.B, ac.B) > tol || absDiff(bc.A, ac.A) > tol {
				changed++
				diff.SetNRGBA(x, y, color.NRGBA{R: 255, G: 0, B: 180, A: 255})
			} else {
				// Dim unchanged pixels so magenta diff highlights pop immediately.
				diff.SetNRGBA(x, y, color.NRGBA{
					R: uint8((int(ac.R) + 255*2) / 3),
					G: uint8((int(ac.G) + 255*2) / 3),
					B: uint8((int(ac.B) + 255*2) / 3),
					A: 255,
				})
			}
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, diff); err != nil {
		return nil, fmt.Errorf("encode diff PNG: %w", err)
	}

	pct := 0.0
	if total > 0 {
		pct = float64(changed) * 100.0 / float64(total)
	}

	return &DiffResult{
		Width:          w,
		Height:         h,
		TotalPixels:    total,
		ChangedPixels:  changed,
		ChangedPercent: pct,
		Identical:      changed == 0,
		SizeMismatch:   sizeMismatch,
		DiffPNG:        buf.Bytes(),
	}, nil
}

func toNRGBA(src image.Image) *image.NRGBA {
	b := src.Bounds()
	dst := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			dst.Set(x, y, src.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return dst
}

func isMasked(masks []MaskRegion, x, y int) bool {
	for _, m := range masks {
		if m.contains(x, y) {
			return true
		}
	}
	return false
}

func absDiff(a, b uint8) int {
	if a > b {
		return int(a - b)
	}
	return int(b - a)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
