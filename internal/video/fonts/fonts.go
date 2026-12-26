// Package fonts provides embedded pre-rendered Geist Mono alpha-mask glyph
// atlases with zero external Go dependencies.
//
// Geist Mono is Copyright 2023-2024 Vercel Inc. and licensed under the
// SIL Open Font License, Version 1.1 (https://openfontlicense.org).
// The embedded atlas (geist_mono.gmf.gz) contains printable ASCII (U+0020..U+007E)
// plus multiplication sign (U+00D7) and horizontal ellipsis (U+2026) at:
//   - Medium:  64, 52, 44, 36, 24, 20 px
//   - Regular: 20 px
package fonts

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"io"
	"math"
	"sync"
)

//go:embed geist_mono.gmf.gz
var atlasGZ []byte

// Weight identifies a Geist Mono font weight.
type Weight uint8

const (
	WeightRegular Weight = 0
	WeightMedium  Weight = 1
)

type glyph struct {
	ox    int16
	oy    int16
	advQ  int16 // advance in 1/16 px
	w     uint16
	h     uint16
	alpha []byte
}

// Face holds pre-rendered glyph masks for a single weight and pixel size.
type Face struct {
	Weight  Weight
	Size    int
	Ascent  int
	Descent int
	glyphs  map[rune]glyph
}

type faceKey struct {
	weight Weight
	size   int
}

var (
	loadOnce sync.Once
	loadErr  error
	faces    map[faceKey]*Face
)

func loadAll() {
	loadOnce.Do(func() {
		gr, err := gzip.NewReader(bytes.NewReader(atlasGZ))
		if err != nil {
			loadErr = fmt.Errorf("fonts: open gzip: %w", err)
			return
		}
		defer gr.Close()
		data, err := io.ReadAll(gr)
		if err != nil {
			loadErr = fmt.Errorf("fonts: read atlas: %w", err)
			return
		}
		if len(data) < 6 || string(data[:4]) != "GMF1" {
			loadErr = fmt.Errorf("fonts: invalid atlas magic")
			return
		}
		off := 4
		numFaces := int(binary.LittleEndian.Uint16(data[off : off+2]))
		off += 2
		faces = make(map[faceKey]*Face, numFaces)

		for i := 0; i < numFaces; i++ {
			if off+9 > len(data) {
				loadErr = fmt.Errorf("fonts: truncated face header %d", i)
				return
			}
			wID := Weight(data[off])
			size := int(binary.LittleEndian.Uint16(data[off+1 : off+3]))
			ascent := int(int16(binary.LittleEndian.Uint16(data[off+3 : off+5])))
			descent := int(int16(binary.LittleEndian.Uint16(data[off+5 : off+7])))
			numGlyphs := int(binary.LittleEndian.Uint16(data[off+7 : off+9]))
			off += 9

			f := &Face{
				Weight:  wID,
				Size:    size,
				Ascent:  ascent,
				Descent: descent,
				glyphs:  make(map[rune]glyph, numGlyphs),
			}
			for g := 0; g < numGlyphs; g++ {
				if off+14 > len(data) {
					loadErr = fmt.Errorf("fonts: truncated glyph header")
					return
				}
				cp := rune(binary.LittleEndian.Uint32(data[off : off+4]))
				ox := int16(binary.LittleEndian.Uint16(data[off+4 : off+6]))
				oy := int16(binary.LittleEndian.Uint16(data[off+6 : off+8]))
				advQ := int16(binary.LittleEndian.Uint16(data[off+8 : off+10]))
				gw := binary.LittleEndian.Uint16(data[off+10 : off+12])
				gh := binary.LittleEndian.Uint16(data[off+12 : off+14])
				off += 14

				n := int(gw) * int(gh)
				if off+n > len(data) {
					loadErr = fmt.Errorf("fonts: truncated glyph alpha")
					return
				}
				var alpha []byte
				if n > 0 {
					alpha = data[off : off+n]
					off += n
				}
				f.glyphs[cp] = glyph{
					ox:    ox,
					oy:    oy,
					advQ:  advQ,
					w:     gw,
					h:     gh,
					alpha: alpha,
				}
			}
			faces[faceKey{weight: wID, size: size}] = f
		}
	})
}

// Get returns the embedded Geist Mono Face for the given weight and size.
// It panics only if the embedded atlas is corrupted.
func Get(weight Weight, size int) *Face {
	loadAll()
	if loadErr != nil {
		panic(loadErr)
	}
	f := faces[faceKey{weight: weight, size: size}]
	if f == nil {
		panic(fmt.Sprintf("fonts: missing Geist Mono face weight=%d size=%d", weight, size))
	}
	return f
}

// Measure returns the exact pixel advance width of s rendered with f.
func (f *Face) Measure(s string) int {
	var totalQ int
	for _, r := range s {
		g, ok := f.glyphs[r]
		if !ok {
			g = f.glyphs['?']
		}
		totalQ += int(g.advQ)
	}
	return int(math.Round(float64(totalQ) / 16.0))
}

// Draw alpha-blends s onto dst starting at pen (x, baselineY) in col and returns
// the updated pen x position (rounded to the nearest pixel).
func (f *Face) Draw(dst *image.RGBA, x, baselineY int, s string, col color.RGBA) int {
	b := dst.Bounds()
	penQ := x * 16
	sr := uint32(col.R)
	sg := uint32(col.G)
	sb := uint32(col.B)
	sa := uint32(col.A)

	for _, r := range s {
		g, ok := f.glyphs[r]
		if !ok {
			g = f.glyphs['?']
		}
		gx := int(math.Round(float64(penQ)/16.0)) + int(g.ox)
		gy := baselineY + int(g.oy)
		gw := int(g.w)
		gh := int(g.h)

		for row := 0; row < gh; row++ {
			py := gy + row
			if py < b.Min.Y || py >= b.Max.Y {
				continue
			}
			rowOff := row * gw
			for colIdx := 0; colIdx < gw; colIdx++ {
				px := gx + colIdx
				if px < b.Min.X || px >= b.Max.X {
					continue
				}
				a := uint32(g.alpha[rowOff+colIdx])
				if a == 0 {
					continue
				}
				// Effective alpha = srcAlpha * maskAlpha / 255
				effA := (a * sa) / 255
				if effA == 0 {
					continue
				}
				idx := dst.PixOffset(px, py)
				if effA == 255 {
					dst.Pix[idx] = byte(sr)
					dst.Pix[idx+1] = byte(sg)
					dst.Pix[idx+2] = byte(sb)
					dst.Pix[idx+3] = 0xff
					continue
				}
				invA := 255 - effA
				dr := uint32(dst.Pix[idx])
				dg := uint32(dst.Pix[idx+1])
				db := uint32(dst.Pix[idx+2])
				dst.Pix[idx] = byte((sr*effA + dr*invA + 127) / 255)
				dst.Pix[idx+1] = byte((sg*effA + dg*invA + 127) / 255)
				dst.Pix[idx+2] = byte((sb*effA + db*invA + 127) / 255)
				dst.Pix[idx+3] = 0xff
			}
		}
		penQ += int(g.advQ)
	}
	return int(math.Round(float64(penQ) / 16.0))
}
