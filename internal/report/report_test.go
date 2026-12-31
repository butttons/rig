package report

import (
	"archive/zip"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/butttons/rig/internal/config"
	"github.com/butttons/rig/internal/driver"
	"github.com/butttons/rig/internal/runner"
)

func writeTinyPNG(t *testing.T, path string, c color.RGBA) []byte {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			img.Set(x, y, c)
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create png: %v", err)
	}
	if err := png.Encode(f, img); err != nil {
		_ = f.Close()
		t.Fatalf("encode png: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close png: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read png: %v", err)
	}
	return b
}

func TestGenerateAndXSSEscaping(t *testing.T) {
	tmp := t.TempDir()
	basePNG := filepath.Join(tmp, "baseline.png")
	actualPNG := filepath.Join(tmp, "actual.png")
	writeTinyPNG(t, basePNG, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	actualBytes := writeTinyPNG(t, actualPNG, color.RGBA{R: 200, G: 30, B: 40, A: 255})

	xss := `</script><script>alert(1)</script><img src=x onerror=alert(2)>`
	tr := &runner.Trace{
		TotalFlows:      1,
		Failed:          1,
		TotalInvariants: 1,
		DurationMS:      123,
		Flows: []runner.FlowTrace{
			{
				FlowID:     "checkout",
				Actor:      "guest",
				Status:     "fail",
				DurationMS: 123,
				Error:      xss,
				Steps: []runner.StepTrace{
					{
						Index:      0,
						Name:       "fetch item " + xss,
						Verb:       "http",
						Target:     "http://127.0.0.1:8080/items",
						Status:     "fail",
						DurationMS: 45,
						Error:      "boom " + xss,
						HTTP: &runner.HTTPTrace{
							Method:      "GET",
							URL:         "http://127.0.0.1:8080/items",
							Status:      500,
							ReqHeaders:  map[string]string{"Authorization": "[REDACTED]", "Accept": "application/json"},
							RespHeaders: map[string]string{"Content-Type": "application/json"},
							RespBody:    `{"msg":"` + xss + `"}`,
						},
						Assertions: []runner.AssertionTrace{
							{Label: "expect", Passed: false, Detail: "status=500, want 200"},
						},
						Invariants: []driver.InvariantFailure{
							{Rule: "no-5xx", Message: "HTTP 500 returned", Detail: "/items"},
						},
					},
					{
						Index:  1,
						Name:   "capture",
						Verb:   "cdp.screenshot",
						Target: "checkout/cart",
						Status: "skip",
						Visual: &runner.VisualTrace{
							State:          "cart",
							Status:         "changed",
							ChangedPixels:  4,
							TotalPixels:    4,
							ChangedPercent: 100,
							BaselinePath:   basePNG,
							ActualPath:     actualPNG,
							DiffPath:       filepath.Join(tmp, "missing-diff.png"),
						},
					},
				},
			},
		},
	}

	tracePath, err := runner.SaveTrace(tmp, tr)
	if err != nil {
		t.Fatalf("SaveTrace: %v", err)
	}

	outHTML := filepath.Join(tmp, "report.html")
	if err := Generate(tracePath, outHTML); err != nil {
		t.Fatalf("Generate(file): %v", err)
	}

	htmlBytes, err := os.ReadFile(outHTML)
	if err != nil {
		t.Fatalf("read html: %v", err)
	}
	html := string(htmlBytes)

	// Zero raw </script><script> breakout allowed anywhere in output.
	if strings.Contains(html, "</script><script>") {
		t.Fatalf("unescaped </script><script> found in generated HTML")
	}
	if strings.Contains(html, "<img src=x onerror=alert(2)>") {
		t.Fatalf("unescaped raw HTML payload found in generated HTML")
	}
	// Ensure zero external CDN references.
	if strings.Contains(html, "https://") || strings.Contains(html, "http://cdn") {
		t.Fatalf("generated HTML must be offline and zero-CDN")
	}
	// Verify small PNG was embedded as data URI.
	wantDataURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(actualBytes)
	if !strings.Contains(html, wantDataURI) {
		t.Fatalf("expected embedded base64 PNG data URI in HTML")
	}
	// Verify directory input form also works.
	outFromDir := filepath.Join(tmp, "from-dir.html")
	if err := Generate(tmp, outFromDir); err != nil {
		t.Fatalf("Generate(dir): %v", err)
	}
}

func TestImageFallbackAndMissingOrEmpty(t *testing.T) {
	tmp := t.TempDir()
	actualPNG := filepath.Join(tmp, "actual", "home.png")
	emptyPNG := filepath.Join(tmp, "actual", "empty.png")
	writeTinyPNG(t, actualPNG, color.RGBA{R: 1, G: 2, B: 3, A: 255})
	if err := os.WriteFile(emptyPNG, nil, 0o644); err != nil {
		t.Fatalf("write empty png: %v", err)
	}

	tr := &runner.Trace{
		TotalFlows: 1,
		Passed:     1,
		Flows: []runner.FlowTrace{
			{
				FlowID: "home",
				Actor:  "default",
				Status: "pass",
				Steps: []runner.StepTrace{
					{
						Index:  0,
						Verb:   "cdp.screenshot",
						Status: "pass",
						Visual: &runner.VisualTrace{
							State:        "home",
							Status:       "new",
							ActualPath:   actualPNG,
							BaselinePath: emptyPNG,
							DiffPath:     filepath.Join(tmp, "does-not-exist.png"),
						},
					},
				},
			},
		},
	}
	if _, err := runner.SaveTrace(tmp, tr); err != nil {
		t.Fatalf("SaveTrace: %v", err)
	}

	// EmbedImages=false should emit a relative path, not base64 data URI.
	outRel := filepath.Join(tmp, "rel.html")
	if err := GenerateWithOptions(tmp, outRel, Options{EmbedImages: false}); err != nil {
		t.Fatalf("GenerateWithOptions(embed=false): %v", err)
	}
	relBytes, err := os.ReadFile(outRel)
	if err != nil {
		t.Fatalf("read rel.html: %v", err)
	}
	relHTML := string(relBytes)
	if strings.Contains(relHTML, "data:image/png;base64,") {
		t.Fatalf("expected no base64 data URI when EmbedImages=false")
	}
	if !strings.Contains(relHTML, "actual/home.png") {
		t.Fatalf("expected relative path actual/home.png in HTML")
	}
	if strings.Contains(relHTML, "empty.png") || strings.Contains(relHTML, "does-not-exist.png") {
		t.Fatalf("expected empty and missing image paths to be omitted")
	}

	// Single-image cap of 1 byte should also fall back to relative path.
	outCap := filepath.Join(tmp, "cap.html")
	if err := GenerateWithOptions(tmp, outCap, Options{EmbedImages: true, MaxSingleImageBytes: 1}); err != nil {
		t.Fatalf("GenerateWithOptions(cap=1): %v", err)
	}
	capBytes, err := os.ReadFile(outCap)
	if err != nil {
		t.Fatalf("read cap.html: %v", err)
	}
	if strings.Contains(string(capBytes), "data:image/png;base64,") {
		t.Fatalf("expected cap fallback to avoid embedding image")
	}
}

func TestRunnerTracePersistenceAndSecretRedaction(t *testing.T) {
	secretToken := "tok_example_secret_value_9988"
	apiKey := "key_example_api_value_7766"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "session=cookie_secret_value_5544")
		w.Header().Set("X-Trace-ID", "trace-123")
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"bad","api_key":"` + apiKey + `"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"access_token":"` + secretToken + `"}`))
	}))
	defer srv.Close()

	outDir := t.TempDir()
	cfg := &config.Config{
		Name: "trace-test",
		Surfaces: map[string]config.SurfaceConfig{
			"api": {BaseURL: srv.URL, Kind: "http"},
		},
		Actors: map[string]config.ActorConfig{
			"alice": {
				Token: secretToken,
				Headers: map[string]string{
					"X-API-Key": apiKey,
				},
			},
		},
	}
	want200 := 200
	flows := []*config.Flow{
		{
			ID: "auth-flow",
			Steps: []config.StepSpec{
				{Name: "get-ok", Kind: "http", Surface: "api", Method: "GET", Path: "/ok", Expect: &config.ExpectSpec{Status: &want200}},
				{Name: "get-fail", Kind: "http", Surface: "api", Method: "GET", Path: "/fail", Expect: &config.ExpectSpec{Status: &want200}},
				{Name: "never-run", Kind: "http", Surface: "api", Method: "GET", Path: "/after"},
			},
		},
	}

	rep, err := runner.Run(context.Background(), runner.Options{
		Config: cfg,
		Flows:  flows,
		OutDir: outDir,
	})
	if err != nil {
		t.Fatalf("runner.Run: %v", err)
	}
	if rep.TracePath == "" {
		t.Fatalf("expected TracePath to be populated")
	}

	raw, err := os.ReadFile(rep.TracePath)
	if err != nil {
		t.Fatalf("read trace.json: %v", err)
	}
	rawStr := string(raw)
	for _, leak := range []string{secretToken, apiKey, "cookie_secret_value_5544"} {
		if strings.Contains(rawStr, leak) {
			t.Fatalf("secret %q leaked into trace.json", leak)
		}
	}

	tr, _, err := runner.LoadTrace(outDir)
	if err != nil {
		t.Fatalf("LoadTrace: %v", err)
	}
	if tr.TotalFlows != 1 || tr.Failed != 1 {
		t.Fatalf("unexpected trace counts: %+v", tr)
	}
	steps := tr.Flows[0].Steps
	if len(steps) != 3 {
		t.Fatalf("expected 3 steps in trace, got %d", len(steps))
	}
	if steps[0].Status != "pass" || steps[1].Status != "fail" || steps[2].Status != "skip" {
		t.Fatalf("unexpected step statuses: %s, %s, %s", steps[0].Status, steps[1].Status, steps[2].Status)
	}
	if steps[0].HTTP == nil || steps[0].HTTP.RespHeaders["X-Trace-Id"] != "trace-123" {
		t.Fatalf("expected non-sensitive response header preserved, got %+v", steps[0].HTTP)
	}
	if steps[0].HTTP.ReqHeaders["Authorization"] != "[REDACTED]" {
		t.Fatalf("expected Authorization header redacted, got %q", steps[0].HTTP.ReqHeaders["Authorization"])
	}
	if steps[0].HTTP.RespHeaders["Set-Cookie"] != "[REDACTED]" {
		t.Fatalf("expected Set-Cookie header redacted, got %q", steps[0].HTTP.RespHeaders["Set-Cookie"])
	}
}

func TestPathTraversalAndPNGMagicRejected(t *testing.T) {
	outer := t.TempDir()
	traceDir := filepath.Join(outer, "sub", "trace")
	if err := os.MkdirAll(traceDir, 0o755); err != nil {
		t.Fatalf("mkdir traceDir: %v", err)
	}
	outsidePNG := filepath.Join(outer, "secret.png")
	outsideBytes := writeTinyPNG(t, outsidePNG, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	outsideB64 := base64.StdEncoding.EncodeToString(outsideBytes)

	fakePNG := filepath.Join(traceDir, "fake.png")
	if err := os.WriteFile(fakePNG, []byte("not a real png file at all"), 0o644); err != nil {
		t.Fatalf("write fake.png: %v", err)
	}

	escapeLink := filepath.Join(traceDir, "escape.png")
	_ = os.Symlink(outsidePNG, escapeLink)

	validPNG := filepath.Join(traceDir, "valid.png")
	validBytes := writeTinyPNG(t, validPNG, color.RGBA{R: 0, G: 255, B: 0, A: 255})
	validB64 := base64.StdEncoding.EncodeToString(validBytes)

	tr := &runner.Trace{
		TotalFlows: 1,
		Failed:     1,
		Flows: []runner.FlowTrace{
			{
				FlowID: "security",
				Actor:  "guest",
				Status: "fail",
				Steps: []runner.StepTrace{
					{
						Index:  0,
						Verb:   "cdp.screenshot",
						Status: "fail",
						Visual: &runner.VisualTrace{
							State:        "etc-passwd",
							Status:       "changed",
							BaselinePath: "/etc/passwd",
							ActualPath:   "../../secret.png",
							DiffPath:     fakePNG,
						},
					},
					{
						Index:  1,
						Verb:   "cdp.screenshot",
						Status: "pass",
						Visual: &runner.VisualTrace{
							State:        "symlink-and-valid",
							Status:       "changed",
							BaselinePath: escapeLink,
							ActualPath:   validPNG,
						},
					},
				},
			},
		},
	}
	if _, err := runner.SaveTrace(traceDir, tr); err != nil {
		t.Fatalf("SaveTrace: %v", err)
	}

	outHTML := filepath.Join(traceDir, "report.html")
	if err := Generate(traceDir, outHTML); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	htmlBytes, err := os.ReadFile(outHTML)
	if err != nil {
		t.Fatalf("read report.html: %v", err)
	}
	html := string(htmlBytes)

	if strings.Contains(html, outsideB64) {
		t.Fatalf("outside secret.png must NOT be embedded")
	}
	if strings.Contains(html, "not a real png") || strings.Contains(html, "bm90IGEgcmVhbCBwbmc") {
		t.Fatalf("non-PNG fake.png must NOT be embedded")
	}
	if strings.Contains(html, "/etc/passwd") {
		t.Fatalf("/etc/passwd must NOT appear in report output")
	}
	if !strings.Contains(html, validB64) {
		t.Fatalf("valid confined PNG should be embedded")
	}

	// Playwright trace.zip must enforce the exact same confinement & PNG magic check.
	outZip := filepath.Join(traceDir, "trace.zip")
	if err := GeneratePlaywrightTrace(traceDir, outZip); err != nil {
		t.Fatalf("GeneratePlaywrightTrace: %v", err)
	}
	zr, err := zip.OpenReader(outZip)
	if err != nil {
		t.Fatalf("open trace.zip: %v", err)
	}
	defer zr.Close()
	pngCount := 0
	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, "resources/") && strings.HasSuffix(f.Name, ".png") {
			pngCount++
		}
	}
	if pngCount != 1 {
		t.Fatalf("expected exactly 1 valid confined PNG in trace.zip resources, got %d", pngCount)
	}
}

func TestGeneratePlaywrightTraceFormat(t *testing.T) {
	projRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(projRoot, "rig.jsonc"), []byte(`{"name":"pw-test"}`), 0o644); err != nil {
		t.Fatalf("write rig.jsonc: %v", err)
	}
	outDir := filepath.Join(projRoot, ".rig", "out")
	basePNG := filepath.Join(projRoot, "rig", "baselines", "checkout", "pay.png")
	actualPNG := filepath.Join(outDir, "actual", "pay.png")
	diffPNG := filepath.Join(outDir, "diff", "pay.png")
	writeTinyPNG(t, basePNG, color.RGBA{R: 1, G: 2, B: 3, A: 255})
	writeTinyPNG(t, actualPNG, color.RGBA{R: 4, G: 5, B: 6, A: 255})
	writeTinyPNG(t, diffPNG, color.RGBA{R: 255, G: 0, B: 255, A: 255})

	tr := &runner.Trace{
		GeneratedAt: "2026-01-02T03:04:05Z",
		TotalFlows:  1,
		Failed:      1,
		DurationMS:  250,
		Flows: []runner.FlowTrace{
			{
				FlowID:     "checkout",
				Actor:      "pro_user",
				Status:     "fail",
				DurationMS: 250,
				Steps: []runner.StepTrace{
					{
						Index:      0,
						Name:       "create-order",
						Verb:       "http",
						Target:     "http://127.0.0.1:8080/v1/orders",
						Status:     "pass",
						DurationMS: 40,
						HTTP: &runner.HTTPTrace{
							Method:      "POST",
							URL:         "http://127.0.0.1:8080/v1/orders",
							Status:      201,
							ReqHeaders:  map[string]string{"Content-Type": "application/json"},
							ReqBody:     `{"amount":100}`,
							RespHeaders: map[string]string{"Content-Type": "application/json"},
							RespBody:    `{"id":"ord_1"}`,
						},
					},
					{
						Index:      1,
						Name:       "pay",
						Verb:       "cdp.screenshot",
						Target:     "checkout/pay",
						Status:     "fail",
						DurationMS: 210,
						Error:      "visual diff changed",
						Visual: &runner.VisualTrace{
							State:        "pay",
							Status:       "changed",
							BaselinePath: basePNG,
							ActualPath:   actualPNG,
							DiffPath:     diffPNG,
						},
						Invariants: []driver.InvariantFailure{
							{Rule: "no-console-error", Message: "uncaught exception", Detail: "app.js:10"},
						},
					},
				},
			},
		},
	}
	if _, err := runner.SaveTrace(outDir, tr); err != nil {
		t.Fatalf("SaveTrace: %v", err)
	}

	zipPath := filepath.Join(outDir, "trace.zip")
	if err := GeneratePlaywrightTrace(outDir, zipPath); err != nil {
		t.Fatalf("GeneratePlaywrightTrace: %v", err)
	}

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatalf("open trace.zip: %v", err)
	}
	defer zr.Close()

	files := make(map[string][]byte)
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open %s: %v", f.Name, err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read %s: %v", f.Name, err)
		}
		files[f.Name] = b
	}

	traceNDJSON := strings.TrimSpace(string(files["trace.trace"]))
	if traceNDJSON == "" {
		t.Fatalf("expected non-empty trace.trace")
	}
	seenTypes := map[string]int{}
	for _, line := range strings.Split(traceNDJSON, "\n") {
		var evt map[string]any
		if err := json.Unmarshal([]byte(line), &evt); err != nil {
			t.Fatalf("invalid NDJSON line in trace.trace: %v", err)
		}
		if typ, ok := evt["type"].(string); ok {
			seenTypes[typ]++
		}
	}
	for _, want := range []string{"context-options", "before", "after", "screencast-frame", "error"} {
		if seenTypes[want] == 0 {
			t.Fatalf("expected event type %q in trace.trace, got %+v", want, seenTypes)
		}
	}

	netNDJSON := strings.TrimSpace(string(files["trace.network"]))
	if netNDJSON == "" {
		t.Fatalf("expected non-empty trace.network for HTTP step")
	}
	var netEvt map[string]any
	if err := json.Unmarshal([]byte(netNDJSON), &netEvt); err != nil {
		t.Fatalf("invalid trace.network JSON: %v", err)
	}
	if netEvt["type"] != "resource-snapshot" {
		t.Fatalf("expected resource-snapshot, got %v", netEvt["type"])
	}
	if len(files) < 4 {
		t.Fatalf("expected trace.trace, trace.network, and PNG resources, got %d files", len(files))
	}
}
