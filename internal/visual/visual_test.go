package visual

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/butttons/rig/internal/driver"
)

func makeSolidPNG(t *testing.T, w, h int, c color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func makeRectPNG(t *testing.T, w, h int, bg, fg color.NRGBA, rx, ry, rw, rh int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if x >= rx && x < rx+rw && y >= ry && y < ry+rh {
				img.SetNRGBA(x, y, fg)
			} else {
				img.SetNRGBA(x, y, bg)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestComparePNGIdentical(t *testing.T) {
	a := makeSolidPNG(t, 20, 20, color.NRGBA{R: 40, G: 80, B: 120, A: 255})
	res, err := ComparePNG(a, a, DiffOptions{})
	if err != nil {
		t.Fatalf("ComparePNG: %v", err)
	}
	if !res.Identical || res.ChangedPixels != 0 || res.ChangedPercent != 0 {
		t.Fatalf("expected identical, got %+v", res)
	}
}

func TestComparePNGDiffAndTolerance(t *testing.T) {
	base := makeSolidPNG(t, 10, 10, color.NRGBA{R: 100, G: 100, B: 100, A: 255})
	// Change a 2x5 block (10 pixels out of 100 = 10%).
	act := makeRectPNG(t, 10, 10,
		color.NRGBA{R: 100, G: 100, B: 100, A: 255},
		color.NRGBA{R: 105, G: 100, B: 100, A: 255},
		0, 0, 2, 5,
	)

	res, err := ComparePNG(base, act, DiffOptions{})
	if err != nil {
		t.Fatalf("ComparePNG: %v", err)
	}
	if res.Identical || res.ChangedPixels != 10 || res.ChangedPercent != 10.0 {
		t.Fatalf("expected 10 changed px (10%%), got %+v", res)
	}

	diffImg, err := png.Decode(bytes.NewReader(res.DiffPNG))
	if err != nil {
		t.Fatalf("decode diff png: %v", err)
	}
	c := color.NRGBAModel.Convert(diffImg.At(0, 0)).(color.NRGBA)
	if c.R != 255 || c.G != 0 || c.B != 180 {
		t.Fatalf("expected magenta highlight at (0,0), got %+v", c)
	}

	// Tolerance of 5 should ignore the delta=5 block.
	resTol, err := ComparePNG(base, act, DiffOptions{Tolerance: 5})
	if err != nil {
		t.Fatalf("ComparePNG tolerance: %v", err)
	}
	if !resTol.Identical {
		t.Fatalf("expected identical with tolerance=5, got %+v", resTol)
	}
}

func TestComparePNGMaskedRegion(t *testing.T) {
	base := makeSolidPNG(t, 20, 20, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
	act := makeRectPNG(t, 20, 20,
		color.NRGBA{R: 255, G: 255, B: 255, A: 255},
		color.NRGBA{R: 0, G: 0, B: 0, A: 255},
		4, 4, 6, 6,
	)

	res, err := ComparePNG(base, act, DiffOptions{
		Masks: []MaskRegion{{X: 4, Y: 4, Width: 6, Height: 6}},
	})
	if err != nil {
		t.Fatalf("ComparePNG masked: %v", err)
	}
	if !res.Identical || res.ChangedPixels != 0 {
		t.Fatalf("expected masked diff to be identical, got %+v", res)
	}
}

func TestStoreFilmstripAndBless(t *testing.T) {
	tmp := t.TempDir()
	baseDir := filepath.Join(tmp, "baselines")
	outDir := filepath.Join(tmp, "out")
	store := NewStore(baseDir, outDir)

	white := makeSolidPNG(t, 12, 12, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
	black := makeSolidPNG(t, 12, 12, color.NRGBA{R: 0, G: 0, B: 0, A: 255})

	// Seed baseline for match and changed frames.
	if err := os.MkdirAll(filepath.Join(baseDir, "checkout"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(baseDir, "checkout", "unchanged.png"), white, 0o644)
	_ = os.WriteFile(filepath.Join(baseDir, "checkout", "changed.png"), white, 0o644)

	frMatch, err := store.Record("checkout", "unchanged", "pro", white, nil, DiffOptions{})
	if err != nil || frMatch.Status != "match" {
		t.Fatalf("expected match, got %+v err=%v", frMatch, err)
	}
	frChanged, err := store.Record("checkout", "changed", "pro", black, []driver.InvariantFailure{
		{Rule: "no-horizontal-overflow", Message: "scrollWidth > clientWidth"},
	}, DiffOptions{})
	if err != nil || frChanged.Status != "changed" {
		t.Fatalf("expected changed, got %+v err=%v", frChanged, err)
	}
	frNew, err := store.Record("checkout", "brand-new", "free", white, nil, DiffOptions{})
	if err != nil || frNew.Status != "new" {
		t.Fatalf("expected new, got %+v err=%v", frNew, err)
	}

	rep := store.BuildReport()
	if err := store.SaveReport(rep); err != nil {
		t.Fatalf("SaveReport: %v", err)
	}

	htmlBytes, err := os.ReadFile(filepath.Join(outDir, "diff.html"))
	if err != nil {
		t.Fatalf("read diff.html: %v", err)
	}
	htmlStr := string(htmlBytes)
	if strings.Contains(htmlStr, "checkout / unchanged") {
		t.Fatalf("filmstrip should omit matching frames without invariants")
	}
	if !strings.Contains(htmlStr, "checkout / changed") || !strings.Contains(htmlStr, "no-horizontal-overflow") {
		t.Fatalf("filmstrip missing changed frame or invariant failure")
	}
	if !strings.Contains(htmlStr, "data:image/png;base64,") {
		t.Fatalf("filmstrip should inline base64 PNG data URIs")
	}

	loaded, err := LoadReport(outDir)
	if err != nil || loaded.TotalFrames != 3 || loaded.Changed != 1 || loaded.NewFrames != 1 {
		t.Fatalf("LoadReport mismatch: %+v err=%v", loaded, err)
	}

	blessed, err := Bless(outDir, baseDir, "checkout/changed")
	if err != nil || len(blessed) != 1 {
		t.Fatalf("Bless mismatch: %v err=%v", blessed, err)
	}
}

func TestFilmstripVideos(t *testing.T) {
	tmp := t.TempDir()
	baseDir := filepath.Join(tmp, "baselines")
	outDir := filepath.Join(tmp, "out")
	store := NewStore(baseDir, outDir)

	mp4Path := filepath.Join(outDir, "videos", "login--admin.mp4")
	gifPath := filepath.Join(outDir, "videos", "signup--guest.gif")
	store.RecordVideo(VideoResult{
		Flow:       "login",
		Actor:      "admin",
		Format:     "mp4",
		Path:       mp4Path,
		Frames:     12,
		DurationMS: 850,
		Bytes:      24576,
		Passed:     true,
		Width:      1280,
		Height:     800,
		StartMS:    0,
	})
	store.RecordVideo(VideoResult{
		Flow:       "signup",
		Actor:      "guest",
		Format:     "gif",
		Path:       gifPath,
		Frames:     8,
		DurationMS: 620,
		Bytes:      18432,
		Passed:     false,
		Width:      390,
		Height:     844,
		StartMS:    1350,
	})
	suitePath := filepath.Join(outDir, "videos", "suite.mp4")
	store.SetSuiteVideo(VideoResult{
		Flow:       "suite",
		Format:     "mp4",
		Path:       suitePath,
		Frames:     28,
		DurationMS: 2470,
		Bytes:      65536,
		Passed:     true,
	})

	rep := store.BuildReport()
	if err := store.SaveReport(rep); err != nil {
		t.Fatalf("SaveReport: %v", err)
	}

	htmlBytes, err := os.ReadFile(filepath.Join(outDir, "diff.html"))
	if err != nil {
		t.Fatalf("read diff.html: %v", err)
	}
	htmlStr := string(htmlBytes)
	suiteIdx := strings.Index(htmlStr, "<h1>Full suite reel</h1>")
	flaggedIdx := strings.Index(htmlStr, "<h2>Flagged frames</h2>")
	flowsIdx := strings.Index(htmlStr, "<h2>Recorded flows</h2>")
	if suiteIdx == -1 || flaggedIdx == -1 || flowsIdx == -1 || !(suiteIdx < flaggedIdx && flaggedIdx < flowsIdx) {
		t.Fatalf("expected Full suite reel -> Flagged frames -> Recorded flows order in diff.html")
	}
	if !strings.Contains(htmlStr, `<video id="suite" controls muted playsinline preload="metadata" src="videos/suite.mp4"></video>`) {
		t.Fatalf("expected embedded <video id=\"suite\"> tag for suite.mp4, got:\n%s", htmlStr)
	}
	if !strings.Contains(htmlStr, `data-start="0.000"`) || !strings.Contains(htmlStr, `data-start="1.350"`) {
		t.Fatalf("expected seekable chapter data-start attributes in diff.html")
	}
	if !strings.Contains(htmlStr, `id="clip-1"`) || !strings.Contains(htmlStr, `id="clip-2"`) {
		t.Fatalf("expected #clip-1 and #clip-2 anchors on recorded flow cards")
	}
	if !strings.Contains(htmlStr, `<video controls muted playsinline preload="metadata" src="videos/login--admin.mp4"></video>`) {
		t.Fatalf("expected embedded <video> tag for mp4, got:\n%s", htmlStr)
	}
	if !strings.Contains(htmlStr, `<img src="videos/signup--guest.gif" alt="signup (guest)">`) {
		t.Fatalf("expected embedded <img> tag for gif, got:\n%s", htmlStr)
	}

	loaded, err := LoadReport(outDir)
	if err != nil {
		t.Fatalf("LoadReport: %v", err)
	}
	if loaded.SuiteVideo == nil || loaded.SuiteVideo.Flow != "suite" || loaded.SuiteVideo.Frames != 28 {
		t.Fatalf("expected suite_video in report.json, got %+v", loaded.SuiteVideo)
	}
	if len(loaded.Videos) != 2 {
		t.Fatalf("expected 2 videos in report.json, got %+v", loaded.Videos)
	}
	if loaded.Videos[0].Flow != "login" || loaded.Videos[1].Flow != "signup" {
		t.Fatalf("expected sorted videos in report.json, got %+v", loaded.Videos)
	}
}

func TestFilmstripSuiteOnlyWithoutPerFlowClips(t *testing.T) {
	tmp := t.TempDir()
	baseDir := filepath.Join(tmp, "baselines")
	outDir := filepath.Join(tmp, "out")
	store := NewStore(baseDir, outDir)

	// Chapter metadata without per-flow clip paths (default suite-only mode).
	store.RecordVideo(VideoResult{
		Flow:       "login",
		Actor:      "admin",
		Format:     "mp4",
		Frames:     12,
		DurationMS: 850,
		Passed:     true,
		Width:      1280,
		Height:     800,
		StartMS:    0,
	})
	store.RecordVideo(VideoResult{
		Flow:       "signup",
		Actor:      "guest",
		Format:     "mp4",
		Frames:     8,
		DurationMS: 620,
		Passed:     false,
		Width:      390,
		Height:     844,
		StartMS:    1350,
	})
	store.SetSuiteVideo(VideoResult{
		Flow:       "suite",
		Format:     "mp4",
		Path:       filepath.Join(outDir, "videos", "suite.mp4"),
		Frames:     28,
		DurationMS: 2470,
		Bytes:      65536,
		Passed:     true,
	})

	rep := store.BuildReport()
	if err := store.SaveReport(rep); err != nil {
		t.Fatalf("SaveReport: %v", err)
	}

	htmlBytes, err := os.ReadFile(filepath.Join(outDir, "diff.html"))
	if err != nil {
		t.Fatalf("read diff.html: %v", err)
	}
	htmlStr := string(htmlBytes)
	if !strings.Contains(htmlStr, `<video id="suite" controls muted playsinline preload="metadata" src="videos/suite.mp4"></video>`) {
		t.Fatalf("expected embedded suite.mp4 player in diff.html")
	}
	if !strings.Contains(htmlStr, `data-start="0.000"`) || !strings.Contains(htmlStr, `data-start="1.350"`) {
		t.Fatalf("expected seekable chapter buttons in suite-only mode")
	}
	if !strings.Contains(htmlStr, `<li class="no-clip">`) {
		t.Fatalf("expected full-width .no-clip chapter rows when per-flow path is empty")
	}
	if strings.Contains(htmlStr, `href="#clip-`) {
		t.Fatalf("expected no #clip-N jump anchors when per-flow path is empty")
	}
	if strings.Contains(htmlStr, `<h2>Recorded flows</h2>`) {
		t.Fatalf("expected Recorded flows section to be omitted when no per-flow clips exist")
	}

	loaded, err := LoadReport(outDir)
	if err != nil {
		t.Fatalf("LoadReport: %v", err)
	}
	if len(loaded.Videos) != 2 || loaded.Videos[0].Path != "" || loaded.Videos[1].Path != "" {
		t.Fatalf("expected chapter metadata with empty paths in report.json, got %+v", loaded.Videos)
	}
}

func TestStoreActorIsolatedActualAndDiffPaths(t *testing.T) {
	tmp := t.TempDir()
	baseDir := filepath.Join(tmp, "baselines")
	outDir := filepath.Join(tmp, "out")
	store := NewStore(baseDir, outDir)

	white := makeSolidPNG(t, 8, 8, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
	black := makeSolidPNG(t, 8, 8, color.NRGBA{R: 0, G: 0, B: 0, A: 255})
	red := makeSolidPNG(t, 8, 8, color.NRGBA{R: 255, G: 0, B: 0, A: 255})

	if err := os.MkdirAll(filepath.Join(baseDir, "home"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "home", "hero.png"), white, 0o644); err != nil {
		t.Fatal(err)
	}

	frAdmin, err := store.Record("home", "hero", "admin", black, nil, DiffOptions{})
	if err != nil || frAdmin.Status != "changed" {
		t.Fatalf("admin record failed: %+v err=%v", frAdmin, err)
	}
	frGuest, err := store.Record("home", "hero", "guest", red, nil, DiffOptions{})
	if err != nil || frGuest.Status != "changed" {
		t.Fatalf("guest record failed: %+v err=%v", frGuest, err)
	}
	if frAdmin.ActualPath == frGuest.ActualPath {
		t.Fatalf("expected distinct actual paths for admin and guest, both got %s", frAdmin.ActualPath)
	}
	if frAdmin.DiffPath == frGuest.DiffPath {
		t.Fatalf("expected distinct diff paths for admin and guest, both got %s", frAdmin.DiffPath)
	}
	if frAdmin.BaselinePath != frGuest.BaselinePath {
		t.Fatalf("expected shared baseline lookup, got %s vs %s", frAdmin.BaselinePath, frGuest.BaselinePath)
	}
}

func TestStoreActorBlessAndRematch(t *testing.T) {
	tmp := t.TempDir()
	baseDir := filepath.Join(tmp, "baselines")
	outDir := filepath.Join(tmp, "out")
	store := NewStore(baseDir, outDir)

	img := makeSolidPNG(t, 8, 8, color.NRGBA{R: 20, G: 120, B: 220, A: 255})

	// First run: no baseline yet -> status is "new".
	fr1, err := store.Record("checkout", "cart", "pro", img, nil, DiffOptions{})
	if err != nil {
		t.Fatalf("first Record: %v", err)
	}
	if fr1.Status != "new" {
		t.Fatalf("expected status=new before bless, got %q", fr1.Status)
	}

	// Bless copies actual (<flow>/<state>--<actor>.png) to baselines.
	blessed, err := Bless(outDir, baseDir, "")
	if err != nil || len(blessed) != 1 {
		t.Fatalf("Bless failed: blessed=%v err=%v", blessed, err)
	}

	// Second run: same actor MUST match the blessed actor-specific baseline!
	fr2, err := store.Record("checkout", "cart", "pro", img, nil, DiffOptions{})
	if err != nil {
		t.Fatalf("second Record: %v", err)
	}
	if fr2.Status != "match" {
		t.Fatalf("expected status=match after bless for actor=pro, got %q (baseline=%q)", fr2.Status, fr2.BaselinePath)
	}
}

func TestFilmstripEmbedByteCapFallsBackToRelativeSrc(t *testing.T) {
	orig := maxFilmstripEmbedBytes
	maxFilmstripEmbedBytes = 10 // smaller than any PNG
	t.Cleanup(func() { maxFilmstripEmbedBytes = orig })

	tmp := t.TempDir()
	baseDir := filepath.Join(tmp, "baselines")
	outDir := filepath.Join(tmp, "out")
	store := NewStore(baseDir, outDir)

	img := makeSolidPNG(t, 12, 12, color.NRGBA{R: 255, G: 0, B: 180, A: 255})
	if _, err := store.Record("home", "banner", "admin", img, nil, DiffOptions{}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	rep := store.BuildReport()
	if err := store.SaveReport(rep); err != nil {
		t.Fatalf("SaveReport: %v", err)
	}
	htmlBytes, err := os.ReadFile(filepath.Join(outDir, "diff.html"))
	if err != nil {
		t.Fatalf("read diff.html: %v", err)
	}
	htmlStr := string(htmlBytes)
	if strings.Contains(htmlStr, "data:image/png;base64,") {
		t.Fatalf("expected relative src fallback when embed cap is exceeded")
	}
	if !strings.Contains(htmlStr, `src="actual/home/banner--admin.png"`) {
		t.Fatalf("expected relative actual PNG path in diff.html, got:\n%s", htmlStr)
	}
}
