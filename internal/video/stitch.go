package video

import (
	"bytes"
	"fmt"
	"image"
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

	suiteMP4FPS  = 8
	slateFrames  = 4  // 4 frames @ 8fps = 500ms
	slateDelayCS = 50 // 500ms title slate hold in GIF
)

// Segment holds a single recorded flow/actor clip for stitched suite reels.
type Segment struct {
	Flow       string
	Actor      string
	Passed     bool
	Width      int
	Height     int
	DurationMS int64
	Frames     []Frame
}

// SegmentTiming records the exact seekable start timestamp and dimensions of a
// segment inside a stitched suite reel.
type SegmentTiming struct {
	Flow       string
	Actor      string
	Passed     bool
	Width      int
	Height     int
	StartMS    int64
	DurationMS int64
}

// StitchStats reports frame/duration totals and exact per-segment chapter timings.
type StitchStats struct {
	Frames     int
	DurationMS int64
	Timings    []SegmentTiming
}

// StitchMP4 concatenates recorded flow segments in deterministic sorted order
// (flow, then actor) onto a uniform 1280x800 canvas with Artboard 1 title slates,
// Artboard 2 mobile stage framing (rendered once per flow), and exact 8fps chapter
// start timestamps. Desktop 1280x800 frames use the zero-reencode fast path.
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

	statuses := segmentStatuses(sorted)

	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-f", "image2pipe",
		"-vcodec", "mjpeg",
		"-framerate", strconv.Itoa(suiteMP4FPS),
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
	stats.Timings = make([]SegmentTiming, 0, len(sorted))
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

	for segIdx, seg := range sorted {
		// Exact seekable chapter start time based on fixed 8fps output frame count.
		startMS := int64(math.Round(float64(stats.Frames) / float64(suiteMP4FPS) * 1000.0))
		stats.Timings = append(stats.Timings, SegmentTiming{
			Flow:       seg.Flow,
			Actor:      seg.Actor,
			Passed:     seg.Passed,
			Width:      seg.Width,
			Height:     seg.Height,
			StartMS:    startMS,
			DurationMS: seg.DurationMS,
		})

		// Title slate (4 frames @ 8fps = 500ms).
		slate := renderTitleSlate(seg, segIdx, len(sorted), statuses)
		encBuf.Reset()
		if err := jpeg.Encode(&encBuf, slate, &jpeg.Options{Quality: 90}); err != nil {
			writeErr = fmt.Errorf("encode slate: %w", err)
			break
		}
		slateBytes := encBuf.Bytes()
		for i := 0; i < slateFrames; i++ {
			if !writeFrame(slateBytes) {
				break
			}
		}
		if writeErr != nil {
			break
		}

		var stage *mobileStage
		for idx, f := range seg.Frames {
			cfg, cfgErr := jpeg.DecodeConfig(bytes.NewReader(f.Data))
			if cfgErr == nil && cfg.Width == SuiteMP4Width && cfg.Height == SuiteMP4Height {
				// Fast path: full-bleed 1280x800 desktop frame with zero re-encoding.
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
			b := src.Bounds()
			if stage == nil || b.Dx() != stage.srcW || b.Dy() != stage.srcH {
				frameSeg := seg
				frameSeg.Width = b.Dx()
				frameSeg.Height = b.Dy()
				stage = newMobileStage(frameSeg, segIdx, len(sorted), statuses)
			}
			composed := stage.compose(src)
			encBuf.Reset()
			if err := jpeg.Encode(&encBuf, composed, &jpeg.Options{Quality: 85}); err != nil {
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
	}
	_ = stdin.Close()
	stats.DurationMS = int64(math.Round(float64(stats.Frames) / float64(suiteMP4FPS) * 1000.0))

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
// (flow, then actor) by rendering at 1280x800, averaging each 2x2 block down to
// 640x400, and quantizing against the token-seeded 256-color palette.
func StitchGIF(segments []Segment, outPath string) (StitchStats, error) {
	sorted := prepareSegments(segments)
	if len(sorted) == 0 {
		return StitchStats{}, fmt.Errorf("stitch gif: no recorded frames")
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return StitchStats{}, err
	}

	statuses := segmentStatuses(sorted)
	anim := &gif.GIF{}
	stats := StitchStats{
		Timings: make([]SegmentTiming, 0, len(sorted)),
	}

	appendFrame1280 := func(img *image.RGBA, delayCS int) {
		small := downscale2x2(img)
		pal := image.NewPaletted(image.Rect(0, 0, SuiteGIFWidth, SuiteGIFHeight), suitePalette)
		draw.Draw(pal, pal.Bounds(), small, small.Bounds().Min, draw.Src)
		anim.Image = append(anim.Image, pal)
		anim.Delay = append(anim.Delay, delayCS)
		stats.Frames++
		stats.DurationMS += int64(delayCS) * 10
	}

	for segIdx, seg := range sorted {
		stats.Timings = append(stats.Timings, SegmentTiming{
			Flow:       seg.Flow,
			Actor:      seg.Actor,
			Passed:     seg.Passed,
			Width:      seg.Width,
			Height:     seg.Height,
			StartMS:    stats.DurationMS,
			DurationMS: seg.DurationMS,
		})

		slate := renderTitleSlate(seg, segIdx, len(sorted), statuses)
		appendFrame1280(slate, slateDelayCS)

		var stage *mobileStage
		for i, f := range seg.Frames {
			src, err := jpeg.Decode(bytes.NewReader(f.Data))
			if err != nil {
				return StitchStats{}, fmt.Errorf("stitch gif: decode %s/%s frame %d: %w", seg.Flow, seg.Actor, i, err)
			}
			b := src.Bounds()
			var full *image.RGBA
			if b.Dx() == SuiteMP4Width && b.Dy() == SuiteMP4Height {
				if r, ok := src.(*image.RGBA); ok {
					full = r
				} else {
					full = image.NewRGBA(image.Rect(0, 0, SuiteMP4Width, SuiteMP4Height))
					draw.Draw(full, full.Bounds(), src, b.Min, draw.Src)
				}
			} else {
				if stage == nil || b.Dx() != stage.srcW || b.Dy() != stage.srcH {
					frameSeg := seg
					frameSeg.Width = b.Dx()
					frameSeg.Height = b.Dy()
					stage = newMobileStage(frameSeg, segIdx, len(sorted), statuses)
				}
				full = stage.compose(src)
			}
			appendFrame1280(full, frameDelayCS(seg.Frames, i))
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

func segmentStatuses(sorted []Segment) []bool {
	statuses := make([]bool, len(sorted))
	for i, s := range sorted {
		statuses[i] = s.Passed
	}
	return statuses
}

func prepareSegments(segments []Segment) []Segment {
	var out []Segment
	for _, seg := range segments {
		dedup := Deduplicate(seg.Frames)
		if len(dedup) == 0 {
			continue
		}
		w, h := seg.Width, seg.Height
		if (w <= 0 || h <= 0) && len(dedup) > 0 {
			if cfg, err := jpeg.DecodeConfig(bytes.NewReader(dedup[0].Data)); err == nil {
				w, h = cfg.Width, cfg.Height
			}
		}
		durMS := seg.DurationMS
		if durMS <= 0 {
			durMS = DurationMS(dedup)
		}
		out = append(out, Segment{
			Flow:       seg.Flow,
			Actor:      seg.Actor,
			Passed:     seg.Passed,
			Width:      w,
			Height:     h,
			DurationMS: durMS,
			Frames:     dedup,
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
