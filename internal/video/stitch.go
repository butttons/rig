package video

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/color/palette"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	// SuiteMP4Width and SuiteMP4Height define the uniform stitched MP4 canvas.
	SuiteMP4Width  = 1280
	SuiteMP4Height = 800

	// SuiteGIFWidth and SuiteGIFHeight define the uniform stitched GIF canvas.
	SuiteGIFWidth  = 640
	SuiteGIFHeight = 400

	slateDelayCS = 50 // 500ms title slate hold in GIF
)

var (
	slateBG      = color.RGBA{R: 0x0b, G: 0x10, B: 0x20, A: 0xff} // #0b1020
	slateBorder  = color.RGBA{R: 0x1e, G: 0x29, B: 0x3b, A: 0xff} // #1e293b
	slateTitle   = color.RGBA{R: 0xf1, G: 0xf5, B: 0xf9, A: 0xff} // #f1f5f9
	slateMuted   = color.RGBA{R: 0x94, G: 0xa3, B: 0xb8, A: 0xff} // #94a3b8
	slatePassBG  = color.RGBA{R: 0x15, G: 0x80, B: 0x3d, A: 0xff} // #15803d
	slateFailBG  = color.RGBA{R: 0xdc, G: 0x26, B: 0x26, A: 0xff} // #dc2626
	slateBadgeFG = color.RGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
)

// Segment holds a single recorded flow/actor clip for stitched suite reels.
type Segment struct {
	Flow   string
	Actor  string
	Passed bool
	Frames []Frame
}

// StitchStats reports frame and duration totals written to a stitched suite reel.
type StitchStats struct {
	Frames     int
	DurationMS int64
}

// StitchMP4 concatenates recorded flow segments in deterministic sorted order
// (flow, then actor) onto a uniform 1280x800 dark-slate canvas with centered
// aspect-preserving letterboxing and a ~500ms pure-Go title slate before each flow.
// Frames are piped directly to ffmpeg stdin with zero temporary files.
func StitchMP4(segments []Segment, outPath string) (StitchStats, error) {
	sorted := prepareSegments(segments)
	if len(sorted) == 0 {
		return StitchStats{}, fmt.Errorf("stitch mp4: no recorded frames")
	}
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		return StitchStats{}, fmt.Errorf("stitch mp4: ffmpeg not found on PATH: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return StitchStats{}, err
	}

	fps := 8
	slateCount := 4 // 4 frames @ 8fps = 500ms

	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-f", "image2pipe",
		"-vcodec", "mjpeg",
		"-framerate", strconv.Itoa(fps),
		"-i", "-",
		"-c:v", "libx264",
		"-preset", "ultrafast",
		"-pix_fmt", "yuv420p",
		"-movflags", "+faststart",
		"-y", outPath,
	}

	cmd := exec.Command(ffmpegBin, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return StitchStats{}, fmt.Errorf("stitch mp4: stdin pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return StitchStats{}, fmt.Errorf("stitch mp4: start ffmpeg: %w", err)
	}

	var stats StitchStats
	var writeErr error
	var encBuf bytes.Buffer

	writeFrame := func(jpegBytes []byte) bool {
		if _, err := stdin.Write(jpegBytes); err != nil {
			writeErr = err
			return false
		}
		stats.Frames++
		return true
	}

	for _, seg := range sorted {
		// Title slate (~500ms)
		slate := renderTitleSlate(SuiteMP4Width, SuiteMP4Height, seg.Flow, seg.Actor, seg.Passed)
		encBuf.Reset()
		if err := jpeg.Encode(&encBuf, slate, &jpeg.Options{Quality: 85}); err != nil {
			writeErr = fmt.Errorf("encode slate: %w", err)
			break
		}
		slateBytes := encBuf.Bytes()
		for i := 0; i < slateCount; i++ {
			if !writeFrame(slateBytes) {
				break
			}
		}
		if writeErr != nil {
			break
		}
		stats.DurationMS += 500

		for idx, f := range seg.Frames {
			cfg, cfgErr := jpeg.DecodeConfig(bytes.NewReader(f.Data))
			if cfgErr == nil && cfg.Width == SuiteMP4Width && cfg.Height == SuiteMP4Height {
				// Fast path: frame already matches canvas dimensions.
				if !writeFrame(f.Data) {
					break
				}
				continue
			}
			src, err := jpeg.Decode(bytes.NewReader(f.Data))
			if err != nil {
				writeErr = fmt.Errorf("decode %s/%s frame %d: %w", seg.Flow, seg.Actor, idx, err)
				break
			}
			fitted := fitToCanvas(src, SuiteMP4Width, SuiteMP4Height)
			encBuf.Reset()
			if err := jpeg.Encode(&encBuf, fitted, &jpeg.Options{Quality: 80}); err != nil {
				writeErr = fmt.Errorf("re-encode %s/%s frame %d: %w", seg.Flow, seg.Actor, idx, err)
				break
			}
			if !writeFrame(encBuf.Bytes()) {
				break
			}
		}
		if writeErr != nil {
			break
		}
		stats.DurationMS += DurationMS(seg.Frames)
	}
	_ = stdin.Close()

	if err := cmd.Wait(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return StitchStats{}, fmt.Errorf("stitch mp4: ffmpeg failed: %s", msg)
		}
		return StitchStats{}, fmt.Errorf("stitch mp4: ffmpeg failed: %w", err)
	}
	if writeErr != nil {
		return StitchStats{}, fmt.Errorf("stitch mp4: write frames: %w", writeErr)
	}
	return stats, nil
}

// StitchGIF concatenates recorded flow segments in deterministic sorted order
// (flow, then actor) into a pure-Go animated GIF on a uniform 640x400 dark-slate
// canvas with centered aspect-preserving letterboxing and a 500ms title slate.
func StitchGIF(segments []Segment, outPath string) (StitchStats, error) {
	sorted := prepareSegments(segments)
	if len(sorted) == 0 {
		return StitchStats{}, fmt.Errorf("stitch gif: no recorded frames")
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return StitchStats{}, err
	}

	anim := &gif.GIF{}
	var stats StitchStats

	appendPaletted := func(img image.Image, delayCS int) {
		pal := image.NewPaletted(image.Rect(0, 0, SuiteGIFWidth, SuiteGIFHeight), palette.Plan9)
		draw.Draw(pal, pal.Bounds(), img, img.Bounds().Min, draw.Src)
		anim.Image = append(anim.Image, pal)
		anim.Delay = append(anim.Delay, delayCS)
		stats.Frames++
		stats.DurationMS += int64(delayCS) * 10
	}

	for _, seg := range sorted {
		slate := renderTitleSlate(SuiteGIFWidth, SuiteGIFHeight, seg.Flow, seg.Actor, seg.Passed)
		appendPaletted(slate, slateDelayCS)

		for i, f := range seg.Frames {
			src, err := jpeg.Decode(bytes.NewReader(f.Data))
			if err != nil {
				return StitchStats{}, fmt.Errorf("stitch gif: decode %s/%s frame %d: %w", seg.Flow, seg.Actor, i, err)
			}
			fitted := fitToCanvas(src, SuiteGIFWidth, SuiteGIFHeight)
			appendPaletted(fitted, frameDelayCS(seg.Frames, i))
		}
	}

	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, anim); err != nil {
		return StitchStats{}, fmt.Errorf("stitch gif: %w", err)
	}
	if err := os.WriteFile(outPath, buf.Bytes(), 0o644); err != nil {
		return StitchStats{}, err
	}
	return stats, nil
}

func prepareSegments(segments []Segment) []Segment {
	var out []Segment
	for _, seg := range segments {
		dedup := Deduplicate(seg.Frames)
		if len(dedup) == 0 {
			continue
		}
		out = append(out, Segment{
			Flow:   seg.Flow,
			Actor:  seg.Actor,
			Passed: seg.Passed,
			Frames: dedup,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Flow != out[j].Flow {
			return out[i].Flow < out[j].Flow
		}
		return out[i].Actor < out[j].Actor
	})
	return out
}

// fitToCanvas scales src to fit inside canvasW x canvasH while preserving aspect
// ratio, centered on a solid dark slate (#0b1020) background.
func fitToCanvas(src image.Image, canvasW, canvasH int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, canvasW, canvasH))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{C: slateBG}, image.Point{}, draw.Src)

	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= 0 || sh <= 0 {
		return dst
	}
	if sw == canvasW && sh == canvasH {
		draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
		return dst
	}

	scaleW := float64(canvasW) / float64(sw)
	scaleH := float64(canvasH) / float64(sh)
	scale := scaleW
	if scaleH < scale {
		scale = scaleH
	}
	dw := int(math.Round(float64(sw) * scale))
	dh := int(math.Round(float64(sh) * scale))
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}
	ox := (canvasW - dw) / 2
	oy := (canvasH - dh) / 2

	for y := 0; y < dh; y++ {
		sy := b.Min.Y + (y*sh)/dh
		for x := 0; x < dw; x++ {
			sx := b.Min.X + (x*sw)/dw
			dst.Set(ox+x, oy+y, src.At(sx, sy))
		}
	}
	return dst
}

// renderTitleSlate draws a crisp dark-slate title card with flow name, actor,
// and PASS/FAIL status badge using the built-in 5x7 pixel font.
func renderTitleSlate(w, h int, flow, actor string, passed bool) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: slateBG}, image.Point{}, draw.Src)

	// Scale typography proportionally to canvas width (4x at 1280px, 2x at 640px).
	titleScale := w / 320
	if titleScale < 1 {
		titleScale = 1
	}
	subScale := titleScale - 1
	if subScale < 1 {
		subScale = 1
	}

	// Draw subtle outer border frame.
	margin := w / 20
	drawRectOutline(img, image.Rect(margin, margin, w-margin, h-margin), slateBorder, max(1, w/640))

	// Status badge pill (PASS / FAIL).
	badgeText := "PASS"
	badgeBG := slatePassBG
	if !passed {
		badgeText = "FAIL"
		badgeBG = slateFailBG
	}
	badgePadX := subScale * 10
	badgePadY := subScale * 5
	bw := textWidth(badgeText, subScale) + badgePadX*2
	bh := 7*subScale + badgePadY*2

	// Flow title.
	maxTextW := w - margin*4
	flowText := truncateForWidth(flow, maxTextW, titleScale)
	tw := textWidth(flowText, titleScale)
	th := 7 * titleScale

	// Optional actor line.
	actorText := ""
	aw, ah := 0, 0
	if strings.TrimSpace(actor) != "" {
		actorText = truncateForWidth("ACTOR: "+actor, maxTextW, subScale)
		aw = textWidth(actorText, subScale)
		ah = 7 * subScale
	}

	gap := h / 24
	totalH := bh + gap + th
	if actorText != "" {
		totalH += gap + ah
	}
	curY := (h - totalH) / 2

	bx := (w - bw) / 2
	draw.Draw(img, image.Rect(bx, curY, bx+bw, curY+bh), &image.Uniform{C: badgeBG}, image.Point{}, draw.Src)
	drawText(img, bx+badgePadX, curY+badgePadY, badgeText, slateBadgeFG, subScale)
	curY += bh + gap

	drawText(img, (w-tw)/2, curY, flowText, slateTitle, titleScale)
	curY += th + gap

	if actorText != "" {
		drawText(img, (w-aw)/2, curY, actorText, slateMuted, subScale)
	}

	return img
}

func drawRectOutline(dst *image.RGBA, r image.Rectangle, col color.RGBA, thickness int) {
	u := &image.Uniform{C: col}
	draw.Draw(dst, image.Rect(r.Min.X, r.Min.Y, r.Max.X, r.Min.Y+thickness), u, image.Point{}, draw.Src)
	draw.Draw(dst, image.Rect(r.Min.X, r.Max.Y-thickness, r.Max.X, r.Max.Y), u, image.Point{}, draw.Src)
	draw.Draw(dst, image.Rect(r.Min.X, r.Min.Y, r.Min.X+thickness, r.Max.Y), u, image.Point{}, draw.Src)
	draw.Draw(dst, image.Rect(r.Max.X-thickness, r.Min.Y, r.Max.X, r.Max.Y), u, image.Point{}, draw.Src)
}
