package video

import (
	"bytes"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func makeJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestResolveFormat(t *testing.T) {
	for _, off := range []string{"", "off", "none", "false", "0"} {
		got, err := ResolveFormat(off)
		if err != nil || got != "" {
			t.Fatalf("ResolveFormat(%q) = (%q, %v), want (\"\", nil)", off, got, err)
		}
	}

	got, err := ResolveFormat("gif")
	if err != nil || got != "gif" {
		t.Fatalf("ResolveFormat(\"gif\") = (%q, %v), want (\"gif\", nil)", got, err)
	}

	got, err = ResolveFormat("auto")
	if err != nil {
		t.Fatalf("ResolveFormat(\"auto\") error: %v", err)
	}
	if _, lookErr := exec.LookPath("ffmpeg"); lookErr == nil {
		if got != "mp4" {
			t.Fatalf("expected auto->mp4 with ffmpeg present, got %q", got)
		}
	} else {
		if got != "gif" {
			t.Fatalf("expected auto->gif without ffmpeg, got %q", got)
		}
	}

	if _, err := ResolveFormat("avi"); err == nil {
		t.Fatalf("expected error for unsupported format")
	}
}

func TestDeduplicate(t *testing.T) {
	a := Frame{Data: []byte("aaa"), Timestamp: time.Unix(1, 0)}
	b := Frame{Data: []byte("bbb"), Timestamp: time.Unix(2, 0)}
	a2 := Frame{Data: []byte("aaa"), Timestamp: time.Unix(3, 0)}

	if got := Deduplicate(nil); got != nil {
		t.Fatalf("expected nil for empty input, got %v", got)
	}
	got := Deduplicate([]Frame{a, a, b, b, b, a2})
	if len(got) != 3 {
		t.Fatalf("expected 3 deduplicated frames, got %d", len(got))
	}
	if !bytes.Equal(got[0].Data, a.Data) || !bytes.Equal(got[1].Data, b.Data) || !bytes.Equal(got[2].Data, a2.Data) {
		t.Fatalf("unexpected dedup sequence: %+v", got)
	}
}

func TestDurationMS(t *testing.T) {
	if d := DurationMS(nil); d != 0 {
		t.Fatalf("expected 0, got %d", d)
	}
	if d := DurationMS([]Frame{{Data: []byte("x")}}); d != 500 {
		t.Fatalf("expected 500 for single frame, got %d", d)
	}
	t0 := time.Unix(100, 0)
	frames := []Frame{
		{Data: []byte("1"), Timestamp: t0},
		{Data: []byte("2"), Timestamp: t0.Add(350 * time.Millisecond)},
	}
	if d := DurationMS(frames); d != 350 {
		t.Fatalf("expected 350, got %d", d)
	}
}

func TestEncodeGIFMultiAndSingleFrame(t *testing.T) {
	tmp := t.TempDir()
	t0 := time.Now()
	f1 := makeJPEG(t, 800, 400, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	f2 := makeJPEG(t, 800, 400, color.RGBA{R: 0, G: 128, B: 255, A: 255})

	outPath := filepath.Join(tmp, "videos", "multi.gif")
	err := EncodeGIF([]Frame{
		{Data: f1, Timestamp: t0},
		{Data: f1, Timestamp: t0.Add(20 * time.Millisecond)}, // duplicate
		{Data: f2, Timestamp: t0.Add(120 * time.Millisecond)},
	}, outPath)
	if err != nil {
		t.Fatalf("EncodeGIF multi: %v", err)
	}

	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read gif: %v", err)
	}
	anim, err := gif.DecodeAll(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("decode gif: %v", err)
	}
	if len(anim.Image) != 2 {
		t.Fatalf("expected 2 deduplicated GIF frames, got %d", len(anim.Image))
	}
	if anim.Config.Width != maxGIFWidth || anim.Config.Height != 320 {
		t.Fatalf("expected downscaled 640x320, got %dx%d", anim.Config.Width, anim.Config.Height)
	}
	if anim.Delay[0] < minGIFDelayCS || anim.Delay[0] > maxGIFDelayCS {
		t.Fatalf("expected clamped delay [%d..%d], got %d", minGIFDelayCS, maxGIFDelayCS, anim.Delay[0])
	}

	// Single-frame fast flow
	singleOut := filepath.Join(tmp, "single.gif")
	if err := EncodeGIF([]Frame{{Data: f1, Timestamp: t0}}, singleOut); err != nil {
		t.Fatalf("EncodeGIF single: %v", err)
	}
	if info, err := os.Stat(singleOut); err != nil || info.Size() == 0 {
		t.Fatalf("expected non-empty single.gif, err=%v", err)
	}

	// Empty input error
	if err := EncodeGIF(nil, filepath.Join(tmp, "empty.gif")); err == nil {
		t.Fatalf("expected error for empty frames")
	}
}

func TestEncodeMP4(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed on PATH")
	}
	tmp := t.TempDir()
	t0 := time.Now()
	// Odd dimensions verify scale=trunc(iw/2)*2:trunc(ih/2)*2 filter works.
	f1 := makeJPEG(t, 121, 81, color.RGBA{R: 20, G: 200, B: 60, A: 255})
	f2 := makeJPEG(t, 121, 81, color.RGBA{R: 200, G: 40, B: 20, A: 255})

	outPath := filepath.Join(tmp, "videos", "multi.mp4")
	err := EncodeMP4([]Frame{
		{Data: f1, Timestamp: t0},
		{Data: f1, Timestamp: t0.Add(50 * time.Millisecond)}, // duplicate
		{Data: f2, Timestamp: t0.Add(250 * time.Millisecond)},
	}, outPath)
	if err != nil {
		t.Fatalf("EncodeMP4 multi: %v", err)
	}
	info, err := os.Stat(outPath)
	if err != nil || info.Size() == 0 {
		t.Fatalf("expected non-empty mp4, err=%v", err)
	}

	// Single-frame fast flow
	singleOut := filepath.Join(tmp, "single.mp4")
	if err := EncodeMP4([]Frame{{Data: f1, Timestamp: t0}}, singleOut); err != nil {
		t.Fatalf("EncodeMP4 single: %v", err)
	}
	if info, err := os.Stat(singleOut); err != nil || info.Size() == 0 {
		t.Fatalf("expected non-empty single.mp4, err=%v", err)
	}

	// Empty input error
	if err := EncodeMP4(nil, filepath.Join(tmp, "empty.mp4")); err == nil {
		t.Fatalf("expected error for empty frames")
	}
}
