package video

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMaxFrames caps in-memory screencast frames to prevent runaway memory usage.
	DefaultMaxFrames = 600

	// maxGIFWidth keeps generated GIFs compact and fast to encode for PR attachments.
	maxGIFWidth = 640

	minMP4FPS = 4
	maxMP4FPS = 15

	minGIFDelayCS = 8  // 80ms
	maxGIFDelayCS = 80 // 800ms

	ffmpegEncodeTimeout = 60 * time.Second
	ffmpegProbeTimeout  = 5 * time.Second
)

// Frame holds a single raw JPEG screencast frame and its capture timestamp.
type Frame struct {
	Data      []byte
	Timestamp time.Time
}

// ResolveFormat normalizes a requested recording format ("", "auto", "mp4", "gif").
// Returns "" when recording is disabled.
func ResolveFormat(requested string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(requested))
	switch v {
	case "", "off", "none", "false", "0":
		return "", nil
	case "auto", "true", "1":
		if _, err := exec.LookPath("ffmpeg"); err == nil {
			return "mp4", nil
		}
		return "gif", nil
	case "mp4":
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			return "", fmt.Errorf("recording format \"mp4\" requires ffmpeg on PATH (use --record gif or --record auto)")
		}
		return "mp4", nil
	case "gif":
		return "gif", nil
	default:
		return "", fmt.Errorf("invalid recording format %q (expected auto, mp4, or gif)", requested)
	}
}

// Deduplicate removes identical consecutive frames using bytes.Equal.
func Deduplicate(frames []Frame) []Frame {
	if len(frames) == 0 {
		return nil
	}
	out := make([]Frame, 0, len(frames))
	out = append(out, frames[0])
	for i := 1; i < len(frames); i++ {
		if !bytes.Equal(frames[i].Data, out[len(out)-1].Data) {
			out = append(out, frames[i])
		}
	}
	return out
}

// DurationMS computes the total span in milliseconds across frames.
// For single-frame or zero-delta sequences it returns a readable default (500ms).
func DurationMS(frames []Frame) int64 {
	if len(frames) == 0 {
		return 0
	}
	if len(frames) == 1 {
		return 500
	}
	first, last := frames[0].Timestamp, frames[len(frames)-1].Timestamp
	if first.IsZero() || last.IsZero() || !last.After(first) {
		return int64(len(frames)) * 200
	}
	return last.Sub(first).Milliseconds()
}

var (
	vtOnce      sync.Once
	vtAvailable bool
)

// hasVideoToolbox reports whether ffmpeg exposes Apple Silicon hardware H.264
// encoding (h264_videotoolbox) on macOS. Result is cached via sync.Once.
func hasVideoToolbox(ffmpegBin string) bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	vtOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), ffmpegProbeTimeout)
		defer cancel()
		out, err := exec.CommandContext(ctx, ffmpegBin, "-hide_banner", "-encoders").Output()
		if err != nil {
			return
		}
		vtAvailable = strings.Contains(string(out), "h264_videotoolbox")
	})
	return vtAvailable
}

// videoCodecArgs returns the H.264 encoder flags for ffmpeg.
// When useVT is true, Apple VideoToolbox hardware encoding is used; otherwise
// software libx264 tuned for ultrafast encoding and fast decode is used.
func videoCodecArgs(useVT bool) []string {
	if useVT {
		return []string{
			"-c:v", "h264_videotoolbox",
			"-b:v", "4M",
			"-pix_fmt", "yuv420p",
			"-movflags", "+faststart",
		}
	}
	return []string{
		"-c:v", "libx264",
		"-preset", "ultrafast",
		"-tune", "fastdecode",
		"-threads", "0",
		"-pix_fmt", "yuv420p",
		"-movflags", "+faststart",
	}
}

// runFFmpegPipe invokes ffmpeg with MJPEG image2pipe stdin, trying
// h264_videotoolbox first on macOS and automatically falling back to libx264
// if hardware encoding fails.
func runFFmpegPipe(ffmpegBin string, fps int, vf string, outPath string, writeFrames func(write func([]byte) error) error, opName string) error {
	runOnce := func(useVT bool) error {
		args := []string{
			"-hide_banner",
			"-loglevel", "error",
			"-f", "image2pipe",
			"-vcodec", "mjpeg",
			"-framerate", strconv.Itoa(fps),
			"-i", "-",
		}
		if vf != "" {
			args = append(args, "-vf", vf)
		}
		args = append(args, videoCodecArgs(useVT)...)
		args = append(args, "-y", outPath)

		ctx, cancel := context.WithTimeout(context.Background(), ffmpegEncodeTimeout)
		defer cancel()

		cmd := exec.CommandContext(ctx, ffmpegBin, args...)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return fmt.Errorf("%s: stdin pipe: %w", opName, err)
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr

		if err := cmd.Start(); err != nil {
			_ = stdin.Close()
			return fmt.Errorf("%s: start ffmpeg: %w", opName, err)
		}

		stdinClosed := false
		waited := false
		defer func() {
			if !stdinClosed {
				_ = stdin.Close()
			}
			if !waited {
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				_ = cmd.Wait()
			}
		}()

		writeErr := writeFrames(func(b []byte) error {
			_, err := stdin.Write(b)
			return err
		})
		stdinClosed = true
		_ = stdin.Close()

		waited = true
		if err := cmd.Wait(); err != nil {
			if ctx.Err() == context.DeadlineExceeded {
				return fmt.Errorf("%s: ffmpeg timed out after %s", opName, ffmpegEncodeTimeout)
			}
			msg := strings.TrimSpace(stderr.String())
			if msg != "" {
				return fmt.Errorf("%s: ffmpeg failed: %s", opName, msg)
			}
			return fmt.Errorf("%s: ffmpeg failed: %w", opName, err)
		}
		if writeErr != nil {
			return fmt.Errorf("%s: write frames: %w", opName, writeErr)
		}
		return nil
	}

	if hasVideoToolbox(ffmpegBin) {
		if err := runOnce(true); err == nil {
			return nil
		}
		// Automatic fallback to software libx264 on VideoToolbox failure.
	}
	return runOnce(false)
}

// EncodeMP4 pipes deduplicated JPEG frames directly into ffmpeg stdin to produce
// a fast-start H.264 MP4 without writing temporary frame files to disk.
func EncodeMP4(frames []Frame, outPath string) error {
	dedup := Deduplicate(frames)
	if len(dedup) == 0 {
		return fmt.Errorf("encode mp4: no frames captured")
	}
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		return fmt.Errorf("encode mp4: ffmpeg not found on PATH: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}

	fps := computeFPS(dedup)
	return runFFmpegPipe(ffmpegBin, fps, "scale=trunc(iw/2)*2:trunc(ih/2)*2", outPath, func(write func([]byte) error) error {
		for _, f := range dedup {
			if err := write(f.Data); err != nil {
				return err
			}
		}
		// Duplicate a single frame so video players always report a valid playable duration.
		if len(dedup) == 1 {
			if err := write(dedup[0].Data); err != nil {
				return err
			}
		}
		return nil
	}, "encode mp4")
}

// EncodeGIF encodes deduplicated JPEG frames into an animated GIF using only the
// Go standard library. Frames wider than 640px are downscaled cleanly and delays
// are clamped to 80ms–800ms so even fast flows remain visually legible.
func EncodeGIF(frames []Frame, outPath string) error {
	dedup := Deduplicate(frames)
	if len(dedup) == 0 {
		return fmt.Errorf("encode gif: no frames captured")
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}

	anim := &gif.GIF{
		Image: make([]*image.Paletted, 0, len(dedup)),
		Delay: make([]int, 0, len(dedup)),
	}

	for i, f := range dedup {
		src, err := jpeg.Decode(bytes.NewReader(f.Data))
		if err != nil {
			return fmt.Errorf("encode gif: decode frame %d: %w", i, err)
		}
		scaled := downscaleToMaxWidth(src, maxGIFWidth)
		bounds := scaled.Bounds()
		pal := image.NewPaletted(image.Rect(0, 0, bounds.Dx(), bounds.Dy()), suitePalette)
		draw.Draw(pal, pal.Bounds(), scaled, bounds.Min, draw.Src)

		delayCS := frameDelayCS(dedup, i)
		anim.Image = append(anim.Image, pal)
		anim.Delay = append(anim.Delay, delayCS)
	}

	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, anim); err != nil {
		return fmt.Errorf("encode gif: %w", err)
	}
	return os.WriteFile(outPath, buf.Bytes(), 0o644)
}

func computeFPS(frames []Frame) int {
	if len(frames) < 2 {
		return minMP4FPS
	}
	first, last := frames[0].Timestamp, frames[len(frames)-1].Timestamp
	if first.IsZero() || last.IsZero() || !last.After(first) {
		return minMP4FPS
	}
	secs := last.Sub(first).Seconds()
	if secs <= 0 {
		return minMP4FPS
	}
	fps := int(math.Round(float64(len(frames)) / secs))
	if fps < minMP4FPS {
		return minMP4FPS
	}
	if fps > maxMP4FPS {
		return maxMP4FPS
	}
	return fps
}

func frameDelayCS(frames []Frame, idx int) int {
	if len(frames) == 1 {
		return 50 // 500ms
	}
	if idx >= len(frames)-1 {
		return 50 // 500ms hold on final frame
	}
	cur, next := frames[idx].Timestamp, frames[idx+1].Timestamp
	if cur.IsZero() || next.IsZero() || !next.After(cur) {
		return 15 // 150ms fallback
	}
	cs := int(math.Round(next.Sub(cur).Seconds() * 100))
	if cs < minGIFDelayCS {
		return minGIFDelayCS
	}
	if cs > maxGIFDelayCS {
		return maxGIFDelayCS
	}
	return cs
}

func downscaleToMaxWidth(src image.Image, maxW int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxW || w <= 0 || h <= 0 {
		return src
	}
	newW := maxW
	newH := int(math.Round(float64(h) * float64(newW) / float64(w)))
	if newH < 1 {
		newH = 1
	}
	return downscaleArea(src, newW, newH)
}
