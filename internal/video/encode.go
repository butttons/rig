package video

import (
	"bytes"
	"fmt"
	"image"
	"image/color/palette"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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
		"-vf", "scale=trunc(iw/2)*2:trunc(ih/2)*2",
		"-movflags", "+faststart",
		"-y", outPath,
	}

	cmd := exec.Command(ffmpegBin, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("encode mp4: stdin pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("encode mp4: start ffmpeg: %w", err)
	}

	var writeErr error
	for _, f := range dedup {
		if _, err := stdin.Write(f.Data); err != nil {
			writeErr = err
			break
		}
	}
	// Duplicate a single frame so video players always report a valid playable duration.
	if writeErr == nil && len(dedup) == 1 {
		if _, err := stdin.Write(dedup[0].Data); err != nil {
			writeErr = err
		}
	}
	_ = stdin.Close()

	if err := cmd.Wait(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("encode mp4: ffmpeg failed: %s", msg)
		}
		return fmt.Errorf("encode mp4: ffmpeg failed: %w", err)
	}
	if writeErr != nil {
		return fmt.Errorf("encode mp4: write frames: %w", writeErr)
	}
	return nil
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
		scaled := downscaleNearest(src, maxGIFWidth)
		bounds := scaled.Bounds()
		pal := image.NewPaletted(image.Rect(0, 0, bounds.Dx(), bounds.Dy()), palette.Plan9)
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

func downscaleNearest(src image.Image, maxW int) image.Image {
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
	dst := image.NewRGBA(image.Rect(0, 0, newW, newH))
	for y := 0; y < newH; y++ {
		sy := b.Min.Y + (y*h)/newH
		for x := 0; x < newW; x++ {
			sx := b.Min.X + (x*w)/newW
			dst.Set(x, y, src.At(sx, sy))
		}
	}
	return dst
}
