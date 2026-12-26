package visual

import (
	"bytes"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"sync"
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
	// Fast path: byte-for-byte identical PNGs need only header dimensions (no full decode or re-encode).
	if bytes.Equal(baselineBytes, actualBytes) {
		cfg, err := png.DecodeConfig(bytes.NewReader(actualBytes))
		if err != nil {
			return nil, fmt.Errorf("decode actual PNG: %w", err)
		}
		return &DiffResult{
			Width:          cfg.Width,
			Height:         cfg.Height,
			TotalPixels:    cfg.Width * cfg.Height,
			ChangedPixels:  0,
			ChangedPercent: 0,
			Identical:      true,
		}, nil
	}

	var (
		baseImg, actImg image.Image
		baseErr, actErr error
		wg              sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		baseImg, baseErr = png.Decode(bytes.NewReader(baselineBytes))
	}()
	go func() {
		defer wg.Done()
		actImg, actErr = png.Decode(bytes.NewReader(actualBytes))
	}()
	wg.Wait()
	if baseErr != nil {
		return nil, fmt.Errorf("decode baseline PNG: %w", baseErr)
	}
	if actErr != nil {
		return nil, fmt.Errorf("decode actual PNG: %w", actErr)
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

	tol := int(opts.Tolerance)
	hasMasks := len(opts.Masks) > 0

	baseRGBA := toNRGBA(baseImg)
	actRGBA := toNRGBA(actImg)

	// Fast pass: count changed pixels directly on Pix slices without allocating
	// or encoding a diff image unless at least one pixel actually differs.
	changed := 0
	if !sizeMismatch && !hasMasks && tol == 0 && bytes.Equal(baseRGBA.Pix, actRGBA.Pix) && baseRGBA.Stride == actRGBA.Stride {
		return &DiffResult{
			Width:          w,
			Height:         h,
			TotalPixels:    total,
			ChangedPixels:  0,
			ChangedPercent: 0,
			Identical:      true,
		}, nil
	}

	bPix, bStride := baseRGBA.Pix, baseRGBA.Stride
	aPix, aStride := actRGBA.Pix, actRGBA.Stride

	// Pre-filter active masks per row so unmasked scanlines execute with zero
	// mask checks inside the tight per-pixel loop.
	var rowMasks []MaskRegion
	if hasMasks {
		rowMasks = make([]MaskRegion, 0, len(opts.Masks))
	}

	for y := 0; y < h; y++ {
		if hasMasks {
			rowMasks = rowMasks[:0]
			for _, m := range opts.Masks {
				if y >= m.Y && y < m.Y+m.Height {
					rowMasks = append(rowMasks, m)
				}
			}
		}
		bRow := y * bStride
		aRow := y * aStride
		inBaseY := y < bH
		inActY := y < aH
		hasRowMasks := len(rowMasks) > 0
		for x := 0; x < w; x++ {
			if hasRowMasks && isMaskedX(rowMasks, x) {
				continue
			}
			if !inBaseY || !inActY || x >= bW || x >= aW {
				changed++
				continue
			}
			bOff := bRow + x*4
			aOff := aRow + x*4
			if absDiff(bPix[bOff], aPix[aOff]) > tol ||
				absDiff(bPix[bOff+1], aPix[aOff+1]) > tol ||
				absDiff(bPix[bOff+2], aPix[aOff+2]) > tol ||
				absDiff(bPix[bOff+3], aPix[aOff+3]) > tol {
				changed++
			}
		}
	}

	if changed == 0 {
		return &DiffResult{
			Width:          w,
			Height:         h,
			TotalPixels:    total,
			ChangedPixels:  0,
			ChangedPercent: 0,
			Identical:      true,
			SizeMismatch:   sizeMismatch,
		}, nil
	}

	// Render diff image only when pixels actually changed.
	diff := image.NewNRGBA(image.Rect(0, 0, w, h))
	dPix, dStride := diff.Pix, diff.Stride

	for y := 0; y < h; y++ {
		if hasMasks {
			rowMasks = rowMasks[:0]
			for _, m := range opts.Masks {
				if y >= m.Y && y < m.Y+m.Height {
					rowMasks = append(rowMasks, m)
				}
			}
		}
		bRow := y * bStride
		aRow := y * aStride
		dRow := y * dStride
		inBaseY := y < bH
		inActY := y < aH
		hasRowMasks := len(rowMasks) > 0
		for x := 0; x < w; x++ {
			dOff := dRow + x*4
			if hasRowMasks && isMaskedX(rowMasks, x) {
				if inActY && x < aW {
					aOff := aRow + x*4
					gray := uint8((int(aPix[aOff]) + int(aPix[aOff+1]) + int(aPix[aOff+2])) / 3)
					dPix[dOff] = gray / 2
					dPix[dOff+1] = gray/2 + 20
					dPix[dOff+2] = gray/2 + 40
					dPix[dOff+3] = 255
				} else {
					dPix[dOff] = 32
					dPix[dOff+1] = 48
					dPix[dOff+2] = 64
					dPix[dOff+3] = 255
				}
				continue
			}

			if !inBaseY || !inActY || x >= bW || x >= aW {
				dPix[dOff] = 255
				dPix[dOff+1] = 0
				dPix[dOff+2] = 180
				dPix[dOff+3] = 255
				continue
			}

			bOff := bRow + x*4
			aOff := aRow + x*4
			if absDiff(bPix[bOff], aPix[aOff]) > tol ||
				absDiff(bPix[bOff+1], aPix[aOff+1]) > tol ||
				absDiff(bPix[bOff+2], aPix[aOff+2]) > tol ||
				absDiff(bPix[bOff+3], aPix[aOff+3]) > tol {
				dPix[dOff] = 255
				dPix[dOff+1] = 0
				dPix[dOff+2] = 180
				dPix[dOff+3] = 255
			} else {
				// Dim unchanged pixels so magenta diff highlights pop immediately.
				dPix[dOff] = uint8((int(aPix[aOff]) + 510) / 3)
				dPix[dOff+1] = uint8((int(aPix[aOff+1]) + 510) / 3)
				dPix[dOff+2] = uint8((int(aPix[aOff+2]) + 510) / 3)
				dPix[dOff+3] = 255
			}
		}
	}

	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, diff); err != nil {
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
		Identical:      false,
		SizeMismatch:   sizeMismatch,
		DiffPNG:        buf.Bytes(),
	}, nil
}

func toNRGBA(src image.Image) *image.NRGBA {
	b := src.Bounds()
	if nrgba, ok := src.(*image.NRGBA); ok && b.Min.X == 0 && b.Min.Y == 0 {
		return nrgba
	}
	dst := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
	return dst
}

func isMaskedX(masks []MaskRegion, x int) bool {
	for _, m := range masks {
		if x >= m.X && x < m.X+m.Width {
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
