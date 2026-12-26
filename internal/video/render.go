package video

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math"
	"strings"

	"github.com/butttons/rig/internal/video/fonts"
)

// Colour tokens matching Paper file `rig` -> `Suite Video Reel` (all opaque).
var (
	tokCanvas     = color.RGBA{R: 0x0E, G: 0x0F, B: 0x12, A: 0xFF} // #0E0F12
	tokSurface    = color.RGBA{R: 0x16, G: 0x18, B: 0x1C, A: 0xFF} // #16181C
	tokRaised     = color.RGBA{R: 0x1E, G: 0x21, B: 0x26, A: 0xFF} // #1E2126
	tokGrid       = color.RGBA{R: 0x17, G: 0x19, B: 0x1D, A: 0xFF} // #17191D
	tokLine       = color.RGBA{R: 0x24, G: 0x27, B: 0x2D, A: 0xFF} // #24272D
	tokLineStrong = color.RGBA{R: 0x3A, G: 0x3E, B: 0x46, A: 0xFF} // #3A3E46
	tokText       = color.RGBA{R: 0xF4, G: 0xF5, B: 0xF6, A: 0xFF} // #F4F5F6
	tokText2      = color.RGBA{R: 0xA3, G: 0xA7, B: 0xAF, A: 0xFF} // #A3A7AF
	tokText3      = color.RGBA{R: 0x85, G: 0x8A, B: 0x94, A: 0xFF} // #858A94
	tokSegDone    = color.RGBA{R: 0x64, G: 0x69, B: 0x73, A: 0xFF} // #646973
	tokPass       = color.RGBA{R: 0x34, G: 0xD3, B: 0x99, A: 0xFF} // #34D399
	tokPassBG     = color.RGBA{R: 0x10, G: 0x29, B: 0x1F, A: 0xFF} // #10291F
	tokFail       = color.RGBA{R: 0xFB, G: 0x71, B: 0x85, A: 0xFF} // #FB7185
	tokFailBG     = color.RGBA{R: 0x34, G: 0x18, B: 0x1F, A: 0xFF} // #34181F
	tokFailDim    = color.RGBA{R: 0x6B, G: 0x2F, B: 0x3B, A: 0xFF} // #6B2F3B
)

// suitePalette is a 256-color GIF palette seeded with all UI colour tokens so
// dark greys never shift, followed by a balanced 6x6x6 web cube and grayscale ramp.
var suitePalette = buildSuitePalette()

func buildSuitePalette() color.Palette {
	pal := make(color.Palette, 0, 256)
	tokens := []color.RGBA{
		tokCanvas, tokSurface, tokRaised, tokGrid, tokLine, tokLineStrong,
		tokText, tokText2, tokText3, tokSegDone,
		tokPass, tokPassBG, tokFail, tokFailBG, tokFailDim,
		{R: 0x00, G: 0x00, B: 0x00, A: 0xFF},
		{R: 0xFF, G: 0xFF, B: 0xFF, A: 0xFF},
		{R: 0x0B, G: 0x0C, B: 0x0F, A: 0xFF}, // shadow core
		{R: 0x11, G: 0x13, B: 0x17, A: 0xFF},
		{R: 0x1C, G: 0x1E, B: 0x23, A: 0xFF},
		{R: 0x2C, G: 0x30, B: 0x37, A: 0xFF},
		{R: 0x4A, G: 0x4F, B: 0x58, A: 0xFF},
		{R: 0xC8, G: 0xCC, B: 0xD2, A: 0xFF},
	}
	for _, c := range tokens {
		pal = append(pal, c)
	}
	// 6x6x6 RGB cube (216 colors) -> total 239
	levels := [6]uint8{0x00, 0x33, 0x66, 0x99, 0xCC, 0xFF}
	for _, r := range levels {
		for _, g := range levels {
			for _, b := range levels {
				if len(pal) >= 256 {
					break
				}
				pal = append(pal, color.RGBA{R: r, G: g, B: b, A: 0xFF})
			}
		}
	}
	// Fill remaining slots (up to 256) with fine neutral greys for smooth UI chrome.
	rem := 256 - len(pal)
	for i := 0; i < rem; i++ {
		v := uint8(math.Round(float64(i+1) * 255.0 / float64(rem+1)))
		pal = append(pal, color.RGBA{R: v, G: v, B: v, A: 0xFF})
	}
	return pal
}

// FormatDuration formats milliseconds as compact human text matching Artboard 1
// (e.g. "2.4s" for >= 1000ms, "450ms" for < 1000ms).
func FormatDuration(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000.0)
}

func formatIndex(idx, total int) (string, string) {
	if total < 100 {
		return fmt.Sprintf("%02d", idx+1), fmt.Sprintf(" / %02d", total)
	}
	return fmt.Sprintf("%d", idx+1), fmt.Sprintf(" / %d", total)
}

func viewportLabel(w, h int) (string, string) {
	if w <= 0 || h <= 0 {
		w, h = SuiteMP4Width, SuiteMP4Height
	}
	kind := " Desktop"
	if w < 600 {
		kind = " Mobile"
	}
	return fmt.Sprintf("%d×%d", w, h), kind
}

func truncateEnd(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return "…"
	}
	return string(r[:maxRunes-1]) + "…"
}

func truncateMiddleToWidth(s string, face *fonts.Face, maxW int) string {
	if face.Measure(s) <= maxW {
		return s
	}
	r := []rune(s)
	if len(r) <= 2 {
		return "…"
	}
	for keep := len(r) - 1; keep >= 2; keep-- {
		left := (keep + 1) / 2
		right := keep - left
		cand := string(r[:left]) + "…" + string(r[len(r)-right:])
		if face.Measure(cand) <= maxW {
			return cand
		}
	}
	return "…"
}

// renderTitleSlate renders Artboard 1 (1280x800 Flow Title Slate).
func renderTitleSlate(seg Segment, idx int, total int, statuses []bool) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, SuiteMP4Width, SuiteMP4Height))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: tokCanvas}, image.Point{}, draw.Src)

	// Grid lines: x = 64, 352, 640, 928, 1214; 2px wide, y 0..800.
	for _, gx := range []int{64, 352, 640, 928, 1214} {
		fillRect(img, gx, 0, 2, SuiteMP4Height, tokGrid)
	}

	// Index (03 / 11): x=80, baseline 88, 24 Medium.
	f24m := fonts.Get(fonts.WeightMedium, 24)
	curStr, totStr := formatIndex(idx, total)
	nx := f24m.Draw(img, 80, 88, curStr, tokText)
	f24m.Draw(img, nx, 88, totStr, tokText3)

	// Flow ID: x=76, baseline 467, step down 64 -> 52 -> 44 -> 36 until width fits 1120px.
	flowText := seg.Flow
	var titleFace *fonts.Face
	for _, sz := range []int{64, 52, 44, 36} {
		f := fonts.Get(fonts.WeightMedium, sz)
		titleFace = f
		if f.Measure(flowText) <= 1120 {
			break
		}
	}
	flowText = truncateMiddleToWidth(flowText, titleFace, 1120)
	titleFace.Draw(img, 76, 467, flowText, tokText)

	// Rule: x=64, y=504, 1152x2, line-strong.
	fillRect(img, 64, 504, 1152, 2, tokLineStrong)

	// Labels: x = 80, 368, 656, 944; baseline 553; 20 Regular, text-3.
	f20r := fonts.Get(fonts.WeightRegular, 20)
	f20m := fonts.Get(fonts.WeightMedium, 20)
	f20r.Draw(img, 80, 553, "Status", tokText3)
	f20r.Draw(img, 368, 553, "Actor", tokText3)
	f20r.Draw(img, 656, 553, "Viewport", tokText3)
	f20r.Draw(img, 944, 553, "Duration", tokText3)

	// Status pill: x=80, y=572, w=100, h=40, r=20.
	pillBG := tokPassBG
	pillFG := tokPass
	statusLabel := "PASS"
	if !seg.Passed {
		pillBG = tokFailBG
		pillFG = tokFail
		statusLabel = "FAIL"
	}
	fillRoundedRectAA(img, 80, 572, 100, 40, 20, pillBG)
	fillCircleAA(img, 96, 587, 10, pillFG)
	f20m.Draw(img, 116, 599, statusLabel, pillFG)

	// Actor pill: x=368, y=572, h=40, r=20, raised, cap at 18 chars + '…'.
	actorStr := strings.TrimSpace(seg.Actor)
	if actorStr == "" {
		actorStr = "default"
	}
	actorStr = truncateEnd(actorStr, 18)
	actorW := f20m.Measure(actorStr) + 32
	fillRoundedRectAA(img, 368, 572, actorW, 40, 20, tokRaised)
	f20m.Draw(img, 368+16, 599, actorStr, tokText)

	// Viewport pill: x=656, y=572, h=40, r=20, raised.
	dimsStr, kindStr := viewportLabel(seg.Width, seg.Height)
	vpW := f20m.Measure(dimsStr) + f20m.Measure(kindStr) + 32
	fillRoundedRectAA(img, 656, 572, vpW, 40, 20, tokRaised)
	vx := f20m.Draw(img, 656+16, 599, dimsStr, tokText)
	f20m.Draw(img, vx, 599, kindStr, tokText2)

	// Duration: x=944, baseline 599, 20 Medium, text, no pill.
	durMS := seg.DurationMS
	if durMS <= 0 {
		durMS = DurationMS(seg.Frames)
	}
	f20m.Draw(img, 944, 599, FormatDuration(durMS), tokText)

	// Progress bar: y=728, h=8.
	drawProgressBar(img, 728, idx, total, statuses)
	return img
}

// stageLayout holds precomputed geometry for a framed (non-1280x800) clip.
type stageLayout struct {
	screenX int
	screenY int
	screenW int
	screenH int
	screenR float64
	bezelX  int
	bezelY  int
	bezelW  int
	bezelH  int
	bezelR  float64
	ringX   int
	ringY   int
	ringW   int
	ringH   int
	ringR   float64
}

func computeStageLayout(srcW, srcH int) stageLayout {
	// Default canonical phone dimensions from Artboard 2 (390x844 -> 300x650 screen).
	sw, sh := 300, 650
	if srcW > 0 && srcH > 0 && !(srcW == 390 && srcH == 844) {
		const maxW = 960.0
		const maxH = 650.0
		scale := math.Min(maxW/float64(srcW), maxH/float64(srcH))
		sw = int(math.Round(float64(srcW)*scale/2.0)) * 2
		sh = int(math.Round(float64(srcH)*scale/2.0)) * 2
		if sw < 2 {
			sw = 2
		}
		if sh < 2 {
			sh = 2
		}
	}
	// Center on (640, 415).
	sx := 640 - sw/2
	sy := 415 - sh/2
	sr := 32.0
	if sw < 100 || sh < 100 {
		sr = math.Min(float64(sw), float64(sh)) * 0.2
	}
	// 8px bezel, 2px ring.
	return stageLayout{
		screenX: sx,
		screenY: sy,
		screenW: sw,
		screenH: sh,
		screenR: sr,
		bezelX:  sx - 8,
		bezelY:  sy - 8,
		bezelW:  sw + 16,
		bezelH:  sh + 16,
		bezelR:  sr + 8,
		ringX:   sx - 10,
		ringY:   sy - 10,
		ringW:   sw + 20,
		ringH:   sh + 20,
		ringR:   sr + 10,
	}
}

// mobileStage holds a pre-rendered stage backdrop and rounded-screen alpha mask
// so per-frame compositing only downscales and blits the screen pixels.
type mobileStage struct {
	backdrop *image.RGBA
	layout   stageLayout
	mask     []float32 // screenW * screenH coverage [0..1]
	srcW     int
	srcH     int
}

// newMobileStage renders Artboard 2 backdrop once per flow.
func newMobileStage(seg Segment, idx, total int, statuses []bool) *mobileStage {
	img := image.NewRGBA(image.Rect(0, 0, SuiteMP4Width, SuiteMP4Height))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: tokCanvas}, image.Point{}, draw.Src)

	// Grid lines: x = 64, 352, 928, 1214; 2px wide, y 58..800.
	for _, gx := range []int{64, 352, 928, 1214} {
		fillRect(img, gx, 58, 2, SuiteMP4Height-58, tokGrid)
	}

	// HUD: y 0..56 on canvas; rule at y=56, 1280x2, line.
	fillRect(img, 0, 0, SuiteMP4Width, 56, tokCanvas)
	fillRect(img, 0, 56, SuiteMP4Width, 2, tokLine)

	f20m := fonts.Get(fonts.WeightMedium, 20)
	f20r := fonts.Get(fonts.WeightRegular, 20)

	// HUD left: 10px dot at (80, 23); PASS/FAIL at x=100; flow ID at x=172; baseline 35.
	statusColor := tokPass
	statusLabel := "PASS"
	if !seg.Passed {
		statusColor = tokFail
		statusLabel = "FAIL"
	}
	fillCircleAA(img, 80, 23, 10, statusColor)
	f20m.Draw(img, 100, 35, statusLabel, statusColor)

	// HUD right: right-aligned to x=1200, 36px gaps between actor, dims, index.
	curStr, totStr := formatIndex(idx, total)
	idxW := f20m.Measure(curStr) + f20m.Measure(totStr)
	idxX := 1200 - idxW
	nx := f20m.Draw(img, idxX, 35, curStr, tokText)
	f20m.Draw(img, nx, 35, totStr, tokText3)

	dimsStr, kindStr := viewportLabel(seg.Width, seg.Height)
	vpFull := dimsStr + kindStr
	vpW := f20r.Measure(vpFull)
	vpX := idxX - 36 - vpW
	f20r.Draw(img, vpX, 35, vpFull, tokText2)

	actorStr := strings.TrimSpace(seg.Actor)
	if actorStr == "" {
		actorStr = "default"
	}
	actorStr = truncateEnd(actorStr, 18)
	actorW := f20m.Measure(actorStr)
	actorX := vpX - 36 - actorW
	f20m.Draw(img, actorX, 35, actorStr, tokText)

	maxFlowW := actorX - 36 - 172
	if maxFlowW > 40 {
		flowText := truncateMiddleToWidth(seg.Flow, f20m, maxFlowW)
		f20m.Draw(img, 172, 35, flowText, tokText)
	}

	layout := computeStageLayout(seg.Width, seg.Height)

	// Drop shadow behind bezel: black 60%, y offset +16, separable 1D Gaussian sigma=24.
	drawDropShadow(img, layout.ringX, layout.ringY+16, layout.ringW, layout.ringH, layout.ringR, 0.60, 24.0)

	// Progress bar: y=776, h=8, drawn AFTER the shadow.
	drawProgressBar(img, 776, idx, total, statuses)

	// Bezel ring & bezel body.
	fillRoundedRectAA(img, layout.ringX, layout.ringY, layout.ringW, layout.ringH, layout.ringR, tokLineStrong)
	fillRoundedRectAA(img, layout.bezelX, layout.bezelY, layout.bezelW, layout.bezelH, layout.bezelR, tokRaised)

	// Precompute rounded-corner mask for screen blit.
	mask := buildRoundedMask(layout.screenW, layout.screenH, layout.screenR)
	return &mobileStage{
		backdrop: img,
		layout:   layout,
		mask:     mask,
		srcW:     seg.Width,
		srcH:     seg.Height,
	}
}

// compose returns a 1280x800 frame with src area-averaged into the rounded screen.
func (ms *mobileStage) compose(src image.Image) *image.RGBA {
	out := image.NewRGBA(ms.backdrop.Bounds())
	copy(out.Pix, ms.backdrop.Pix)

	scaled := downscaleArea(src, ms.layout.screenW, ms.layout.screenH)
	sx0, sy0 := ms.layout.screenX, ms.layout.screenY
	sw, sh := ms.layout.screenW, ms.layout.screenH

	for y := 0; y < sh; y++ {
		maskRow := y * sw
		dstY := sy0 + y
		for x := 0; x < sw; x++ {
			a := ms.mask[maskRow+x]
			if a <= 0 {
				continue
			}
			sIdx := scaled.PixOffset(x, y)
			dIdx := out.PixOffset(sx0+x, dstY)
			if a >= 0.999 {
				out.Pix[dIdx] = scaled.Pix[sIdx]
				out.Pix[dIdx+1] = scaled.Pix[sIdx+1]
				out.Pix[dIdx+2] = scaled.Pix[sIdx+2]
				out.Pix[dIdx+3] = 0xFF
				continue
			}
			inv := 1.0 - a
			out.Pix[dIdx] = clampByte(float32(scaled.Pix[sIdx])*a + float32(out.Pix[dIdx])*inv)
			out.Pix[dIdx+1] = clampByte(float32(scaled.Pix[sIdx+1])*a + float32(out.Pix[dIdx+1])*inv)
			out.Pix[dIdx+2] = clampByte(float32(scaled.Pix[sIdx+2])*a + float32(out.Pix[dIdx+2])*inv)
			out.Pix[dIdx+3] = 0xFF
		}
	}
	return out
}

// drawProgressBar draws the shared Artboard 1 / Artboard 2 segmented progress bar.
func drawProgressBar(img *image.RGBA, y, curIdx, total int, statuses []bool) {
	if total <= 0 {
		return
	}
	if total > 96 {
		fillRect(img, 64, y, 1152, 8, tokLine)
		doneW := (curIdx + 1) * 1152 / total
		if doneW > 0 {
			fillRect(img, 64, y, doneW, 8, tokSegDone)
		}
		return
	}
	edge := func(i int) int { return 64 + i*1156/total }
	for i := 0; i < total; i++ {
		x := edge(i)
		w := edge(i+1) - x - 4
		if w < 1 {
			w = 1
		}
		passed := true
		if i < len(statuses) {
			passed = statuses[i]
		}
		var col color.RGBA
		switch {
		case i == curIdx:
			col = tokText
		case i < curIdx:
			if passed {
				col = tokSegDone
			} else {
				col = tokFail
			}
		default:
			if passed {
				col = tokLine
			} else {
				col = tokFailDim
			}
		}
		fillRect(img, x, y, w, 8, col)
	}
}

func fillRect(dst *image.RGBA, x, y, w, h int, col color.RGBA) {
	r := image.Rect(x, y, x+w, y+h).Intersect(dst.Bounds())
	if r.Empty() {
		return
	}
	draw.Draw(dst, r, &image.Uniform{C: col}, image.Point{}, draw.Src)
}

func roundedRectCoverage(px, py float64, x0, y0, w, h, r float64) float32 {
	cx := x0 + w*0.5
	cy := y0 + h*0.5
	dx := math.Abs(px-cx) - (w*0.5 - r)
	dy := math.Abs(py-cy) - (h*0.5 - r)
	outside := math.Hypot(math.Max(dx, 0), math.Max(dy, 0))
	inside := math.Min(math.Max(dx, dy), 0)
	dist := outside + inside - r
	cov := 0.5 - dist
	if cov <= 0 {
		return 0
	}
	if cov >= 1 {
		return 1
	}
	return float32(cov)
}

func fillRoundedRectAA(dst *image.RGBA, x, y, w, h int, r float64, col color.RGBA) {
	bounds := dst.Bounds()
	x0 := max(bounds.Min.X, x-1)
	y0 := max(bounds.Min.Y, y-1)
	x1 := min(bounds.Max.X, x+w+1)
	y1 := min(bounds.Max.Y, y+h+1)
	fx, fy, fw, fh := float64(x), float64(y), float64(w), float64(h)

	for py := y0; py < y1; py++ {
		for px := x0; px < x1; px++ {
			a := roundedRectCoverage(float64(px)+0.5, float64(py)+0.5, fx, fy, fw, fh, r)
			if a <= 0 {
				continue
			}
			blendPixel(dst, px, py, col, a)
		}
	}
}

func fillCircleAA(dst *image.RGBA, x, y, diameter int, col color.RGBA) {
	r := float64(diameter) * 0.5
	cx := float64(x) + r
	cy := float64(y) + r
	bounds := dst.Bounds()
	x0 := max(bounds.Min.X, x-1)
	y0 := max(bounds.Min.Y, y-1)
	x1 := min(bounds.Max.X, x+diameter+1)
	y1 := min(bounds.Max.Y, y+diameter+1)

	for py := y0; py < y1; py++ {
		for px := x0; px < x1; px++ {
			dist := math.Hypot(float64(px)+0.5-cx, float64(py)+0.5-cy) - r
			a := float32(0.5 - dist)
			if a <= 0 {
				continue
			}
			if a > 1 {
				a = 1
			}
			blendPixel(dst, px, py, col, a)
		}
	}
}

func buildRoundedMask(w, h int, r float64) []float32 {
	mask := make([]float32, w*h)
	fw, fh := float64(w), float64(h)
	for y := 0; y < h; y++ {
		row := y * w
		fy := float64(y) + 0.5
		for x := 0; x < w; x++ {
			mask[row+x] = roundedRectCoverage(float64(x)+0.5, fy, 0, 0, fw, fh, r)
		}
	}
	return mask
}

// drawDropShadow renders a black rounded-rect shadow using a separable 1D
// Gaussian blur (horizontal + vertical passes) over only the padded shadow region.
func drawDropShadow(dst *image.RGBA, x, y, w, h int, r float64, opacity float32, sigma float64) {
	radius := int(math.Ceil(sigma * 3.0))
	kernel := make([]float32, radius*2+1)
	var ksum float64
	denom := 2.0 * sigma * sigma
	for i := -radius; i <= radius; i++ {
		v := math.Exp(-float64(i*i) / denom)
		kernel[i+radius] = float32(v)
		ksum += v
	}
	invSum := float32(1.0 / ksum)
	for i := range kernel {
		kernel[i] *= invSum
	}

	bounds := dst.Bounds()
	rx0 := max(bounds.Min.X, x-radius)
	ry0 := max(bounds.Min.Y, y-radius)
	rx1 := min(bounds.Max.X, x+w+radius)
	ry1 := min(bounds.Max.Y, y+h+radius)
	rw := rx1 - rx0
	rh := ry1 - ry0
	if rw <= 0 || rh <= 0 {
		return
	}

	buf := make([]float32, rw*rh)
	fx, fy, fw, fh := float64(x), float64(y), float64(w), float64(h)
	for row := 0; row < rh; row++ {
		py := float64(ry0+row) + 0.5
		off := row * rw
		for col := 0; col < rw; col++ {
			buf[off+col] = roundedRectCoverage(float64(rx0+col)+0.5, py, fx, fy, fw, fh, r)
		}
	}

	// Horizontal pass
	tmp := make([]float32, rw*rh)
	for row := 0; row < rh; row++ {
		off := row * rw
		for col := 0; col < rw; col++ {
			var acc float32
			kStart := max(0, radius-col)
			kEnd := min(len(kernel), radius+(rw-col))
			for k := kStart; k < kEnd; k++ {
				acc += buf[off+col+k-radius] * kernel[k]
			}
			tmp[off+col] = acc
		}
	}

	// Vertical pass + composite black shadow onto dst.
	for row := 0; row < rh; row++ {
		py := ry0 + row
		kStart := max(0, radius-row)
		kEnd := min(len(kernel), radius+(rh-row))
		for col := 0; col < rw; col++ {
			var acc float32
			for k := kStart; k < kEnd; k++ {
				acc += tmp[(row+k-radius)*rw+col] * kernel[k]
			}
			a := acc * opacity
			if a <= 0.002 {
				continue
			}
			inv := 1.0 - a
			idx := dst.PixOffset(rx0+col, py)
			dst.Pix[idx] = clampByte(float32(dst.Pix[idx]) * inv)
			dst.Pix[idx+1] = clampByte(float32(dst.Pix[idx+1]) * inv)
			dst.Pix[idx+2] = clampByte(float32(dst.Pix[idx+2]) * inv)
			dst.Pix[idx+3] = 0xFF
		}
	}
}

func blendPixel(dst *image.RGBA, x, y int, col color.RGBA, a float32) {
	idx := dst.PixOffset(x, y)
	if a >= 0.999 {
		dst.Pix[idx] = col.R
		dst.Pix[idx+1] = col.G
		dst.Pix[idx+2] = col.B
		dst.Pix[idx+3] = 0xFF
		return
	}
	inv := 1.0 - a
	dst.Pix[idx] = clampByte(float32(col.R)*a + float32(dst.Pix[idx])*inv)
	dst.Pix[idx+1] = clampByte(float32(col.G)*a + float32(dst.Pix[idx+1])*inv)
	dst.Pix[idx+2] = clampByte(float32(col.B)*a + float32(dst.Pix[idx+2])*inv)
	dst.Pix[idx+3] = 0xFF
}

func clampByte(v float32) byte {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return byte(v + 0.5)
}

// downscaleArea resamples src to dstW x dstH using clean box-filter area averaging
// so text and UI icons stay sharp on downscaled mobile frames and GIFs.
func downscaleArea(src image.Image, dstW, dstH int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	if sw <= 0 || sh <= 0 || dstW <= 0 || dstH <= 0 {
		return dst
	}
	if sw == dstW && sh == dstH {
		draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
		return dst
	}

	// Fast path to direct RGBA pixel array.
	var rgba *image.RGBA
	if r, ok := src.(*image.RGBA); ok {
		rgba = r
	} else {
		rgba = image.NewRGBA(image.Rect(0, 0, sw, sh))
		draw.Draw(rgba, rgba.Bounds(), src, b.Min, draw.Src)
	}
	sb := rgba.Bounds()

	scaleX := float64(sw) / float64(dstW)
	scaleY := float64(sh) / float64(dstH)

	for dy := 0; dy < dstH; dy++ {
		sy0 := float64(dy) * scaleY
		sy1 := float64(dy+1) * scaleY
		iy0 := int(math.Floor(sy0))
		iy1 := int(math.Ceil(sy1))
		if iy1 > sh {
			iy1 = sh
		}
		for dx := 0; dx < dstW; dx++ {
			sx0 := float64(dx) * scaleX
			sx1 := float64(dx+1) * scaleX
			ix0 := int(math.Floor(sx0))
			ix1 := int(math.Ceil(sx1))
			if ix1 > sw {
				ix1 = sw
			}

			var rSum, gSum, bSum, wSum float64
			for iy := iy0; iy < iy1; iy++ {
				wy := math.Min(float64(iy+1), sy1) - math.Max(float64(iy), sy0)
				if wy <= 0 {
					continue
				}
				py := sb.Min.Y + iy
				for ix := ix0; ix < ix1; ix++ {
					wx := math.Min(float64(ix+1), sx1) - math.Max(float64(ix), sx0)
					if wx <= 0 {
						continue
					}
					w := wx * wy
					idx := rgba.PixOffset(sb.Min.X+ix, py)
					rSum += float64(rgba.Pix[idx]) * w
					gSum += float64(rgba.Pix[idx+1]) * w
					bSum += float64(rgba.Pix[idx+2]) * w
					wSum += w
				}
			}
			dIdx := dst.PixOffset(dx, dy)
			if wSum > 0 {
				dst.Pix[dIdx] = clampByte(float32(rSum / wSum))
				dst.Pix[dIdx+1] = clampByte(float32(gSum / wSum))
				dst.Pix[dIdx+2] = clampByte(float32(bSum / wSum))
			}
			dst.Pix[dIdx+3] = 0xFF
		}
	}
	return dst
}

// downscale2x2 averages each 2x2 pixel block of a 1280x800 frame down to 640x400.
func downscale2x2(src *image.RGBA) *image.RGBA {
	sb := src.Bounds()
	dw := sb.Dx() / 2
	dh := sb.Dy() / 2
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	stride := src.Stride
	for y := 0; y < dh; y++ {
		sy := (y * 2) * stride
		dyOff := y * dst.Stride
		for x := 0; x < dw; x++ {
			sx := x * 8
			i00 := sy + sx
			i10 := i00 + 4
			i01 := i00 + stride
			i11 := i01 + 4
			d := dyOff + x*4
			dst.Pix[d] = byte((uint32(src.Pix[i00]) + uint32(src.Pix[i10]) + uint32(src.Pix[i01]) + uint32(src.Pix[i11]) + 2) >> 2)
			dst.Pix[d+1] = byte((uint32(src.Pix[i00+1]) + uint32(src.Pix[i10+1]) + uint32(src.Pix[i01+1]) + uint32(src.Pix[i11+1]) + 2) >> 2)
			dst.Pix[d+2] = byte((uint32(src.Pix[i00+2]) + uint32(src.Pix[i10+2]) + uint32(src.Pix[i01+2]) + uint32(src.Pix[i11+2]) + 2) >> 2)
			dst.Pix[d+3] = 0xFF
		}
	}
	return dst
}
