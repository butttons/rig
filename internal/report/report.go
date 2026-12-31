package report

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"strings"

	"github.com/butttons/rig/internal/runner"
)

const (
	// DefaultReportFileName is the default output HTML filename.
	DefaultReportFileName = "report.html"

	// DefaultMaxEmbedBytes caps total base64-inlined PNG bytes in a single report.
	DefaultMaxEmbedBytes int64 = 24 << 20

	// DefaultMaxSingleImageBytes caps any single PNG before falling back to a relative path.
	DefaultMaxSingleImageBytes int64 = 4 << 20
)

var pngMagic = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// Options controls HTML trace report generation.
type Options struct {
	EmbedImages bool
	// MaxEmbedBytes overrides DefaultMaxEmbedBytes when > 0.
	MaxEmbedBytes int64
	// MaxSingleImageBytes overrides DefaultMaxSingleImageBytes when > 0.
	MaxSingleImageBytes int64
}

// Generate reads trace.json from tracePathOrDir and writes a self-contained,
// zero-CDN HTML visual diff & run summary viewer to outHTMLPath.
func Generate(tracePathOrDir string, outHTMLPath string) error {
	return GenerateWithOptions(tracePathOrDir, outHTMLPath, Options{EmbedImages: true})
}

// GenerateWithOptions reads trace.json and writes the HTML viewer using opts.
func GenerateWithOptions(tracePathOrDir string, outHTMLPath string, opts Options) error {
	tr, baseDir, err := runner.LoadTrace(tracePathOrDir)
	if err != nil {
		return err
	}
	if strings.TrimSpace(outHTMLPath) == "" {
		outHTMLPath = filepath.Join(baseDir, DefaultReportFileName)
	}
	if err := os.MkdirAll(filepath.Dir(outHTMLPath), 0o755); err != nil {
		return fmt.Errorf("create report dir: %w", err)
	}

	maxTotal := opts.MaxEmbedBytes
	if maxTotal <= 0 {
		maxTotal = DefaultMaxEmbedBytes
	}
	maxSingle := opts.MaxSingleImageBytes
	if maxSingle <= 0 {
		maxSingle = DefaultMaxSingleImageBytes
	}

	roots := allowedImageRoots(baseDir)
	htmlDir := filepath.Dir(outHTMLPath)
	var embeddedBytes int64
	payload := buildViewTrace(tr, baseDir, roots, htmlDir, opts.EmbedImages, maxTotal, maxSingle, &embeddedBytes)

	jsonBytes, err := marshalSafeJSON(payload)
	if err != nil {
		return fmt.Errorf("marshal trace payload: %w", err)
	}

	var buf bytes.Buffer
	data := struct {
		Title     string
		TraceJSON template.JS
	}{
		Title:     "rig report",
		TraceJSON: template.JS(jsonBytes),
	}
	if err := reportTmpl.Execute(&buf, data); err != nil {
		return fmt.Errorf("render report template: %w", err)
	}
	if err := os.WriteFile(outHTMLPath, buf.Bytes(), 0o644); err != nil {
		return fmt.Errorf("write report %s: %w", outHTMLPath, err)
	}
	return nil
}

// marshalSafeJSON serializes v to JSON safe for embedding inside a <script> tag.
// It escapes <, >, &, </, U+2028, and U+2029 so untrusted strings cannot break out of script context.
func marshalSafeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(true)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	b = bytes.ReplaceAll(b, []byte("</"), []byte(`<\/`))
	b = bytes.ReplaceAll(b, []byte("\u2028"), []byte(`\u2028`))
	b = bytes.ReplaceAll(b, []byte("\u2029"), []byte(`\u2029`))
	return b, nil
}

// canonicalizePath resolves abs + symlinks when possible, falling back to abs.
func canonicalizePath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		return eval, nil
	}
	return abs, nil
}

// allowedImageRoots returns the canonical trace directory and, if found,
// its nearest ancestor project root containing rig.jsonc, rig/rig.jsonc, or rig/baselines.
func allowedImageRoots(baseDir string) []string {
	canonBase, err := canonicalizePath(baseDir)
	if err != nil {
		return nil
	}
	roots := []string{canonBase}
	cur := canonBase
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		if hasProjectMarker(parent) {
			if canonParent, err := canonicalizePath(parent); err == nil && canonParent != canonBase {
				roots = append(roots, canonParent)
			}
			break
		}
		cur = parent
	}
	return roots
}

func hasProjectMarker(dir string) bool {
	markers := []string{
		filepath.Join(dir, "rig.jsonc"),
		filepath.Join(dir, "rig", "rig.jsonc"),
		filepath.Join(dir, "rig", "baselines"),
	}
	for _, m := range markers {
		if _, err := os.Stat(m); err == nil {
			return true
		}
	}
	return false
}

func isPathWithin(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func isValidPNGFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [8]byte
	n, err := f.Read(hdr[:])
	if err != nil || n != len(pngMagic) {
		return false
	}
	return bytes.Equal(hdr[:], pngMagic)
}

// resolveConfinedPNG canonicalizes imgPath, confines it strictly within roots,
// resolves relative paths only against baseDir/roots (never arbitrary CWD),
// and validates the 8-byte PNG header.
func resolveConfinedPNG(imgPath, baseDir string, roots []string) (string, bool) {
	p := strings.TrimSpace(imgPath)
	if p == "" || len(roots) == 0 {
		return "", false
	}

	var candidates []string
	if filepath.IsAbs(p) {
		candidates = []string{p}
	} else {
		if baseDir != "" {
			candidates = append(candidates, filepath.Join(baseDir, p))
		}
		for _, r := range roots {
			candidates = append(candidates, filepath.Join(r, p))
		}
	}

	for _, cand := range candidates {
		abs, err := filepath.Abs(cand)
		if err != nil {
			continue
		}
		canon, err := filepath.EvalSymlinks(abs)
		if err != nil {
			continue
		}
		confined := false
		for _, r := range roots {
			if isPathWithin(canon, r) {
				confined = true
				break
			}
		}
		if !confined {
			continue
		}
		info, err := os.Stat(canon)
		if err != nil || info.IsDir() || info.Size() < int64(len(pngMagic)) {
			continue
		}
		if !isValidPNGFile(canon) {
			continue
		}
		return canon, true
	}
	return "", false
}

type viewTrace struct {
	Version         string     `json:"version"`
	GeneratedAt     string     `json:"generated_at"`
	TotalFlows      int        `json:"total_flows"`
	Passed          int        `json:"passed"`
	Failed          int        `json:"failed"`
	Skipped         int        `json:"skipped"`
	TotalInvariants int        `json:"total_invariants"`
	DurationMS      int64      `json:"duration_ms"`
	Flows           []viewFlow `json:"flows"`
}

type viewFlow struct {
	FlowID     string     `json:"flow_id"`
	Actor      string     `json:"actor"`
	Plan       string     `json:"plan,omitempty"`
	Role       string     `json:"role,omitempty"`
	Tenant     string     `json:"tenant,omitempty"`
	Status     string     `json:"status"`
	DurationMS int64      `json:"duration_ms"`
	Error      string     `json:"error,omitempty"`
	Steps      []viewStep `json:"steps"`
}

type viewStep struct {
	Index      int                     `json:"index"`
	Name       string                  `json:"name,omitempty"`
	Verb       string                  `json:"verb"`
	Target     string                  `json:"target,omitempty"`
	Status     string                  `json:"status"`
	DurationMS int64                   `json:"duration_ms"`
	Error      string                  `json:"error,omitempty"`
	HTTPMethod string                  `json:"http_method,omitempty"`
	HTTPURL    string                  `json:"http_url,omitempty"`
	HTTPStatus int                     `json:"http_status,omitempty"`
	Visual     *viewVisual             `json:"visual,omitempty"`
	Assertions []runner.AssertionTrace `json:"assertions,omitempty"`
	Invariants []viewInvariant         `json:"invariants,omitempty"`
}

type viewVisual struct {
	State          string  `json:"state,omitempty"`
	Status         string  `json:"status,omitempty"`
	ChangedPixels  int     `json:"changed_pixels,omitempty"`
	TotalPixels    int     `json:"total_pixels,omitempty"`
	ChangedPercent float64 `json:"changed_percent,omitempty"`
	BaselineSrc    string  `json:"baseline_src,omitempty"`
	ActualSrc      string  `json:"actual_src,omitempty"`
	DiffSrc        string  `json:"diff_src,omitempty"`
}

type viewInvariant struct {
	Rule    string `json:"rule"`
	Message string `json:"message"`
	Detail  string `json:"detail,omitempty"`
}

func buildViewTrace(tr *runner.Trace, baseDir string, roots []string, htmlDir string, embedImages bool, maxTotal, maxSingle int64, embeddedBytes *int64) viewTrace {
	vt := viewTrace{
		Version:         tr.Version,
		GeneratedAt:     tr.GeneratedAt,
		TotalFlows:      tr.TotalFlows,
		Passed:          tr.Passed,
		Failed:          tr.Failed,
		Skipped:         tr.Skipped,
		TotalInvariants: tr.TotalInvariants,
		DurationMS:      tr.DurationMS,
		Flows:           make([]viewFlow, 0, len(tr.Flows)),
	}
	for _, fl := range tr.Flows {
		vf := viewFlow{
			FlowID:     fl.FlowID,
			Actor:      fl.Actor,
			Plan:       fl.Plan,
			Role:       fl.Role,
			Tenant:     fl.Tenant,
			Status:     fl.Status,
			DurationMS: fl.DurationMS,
			Error:      fl.Error,
			Steps:      make([]viewStep, 0, len(fl.Steps)),
		}
		for _, st := range fl.Steps {
			vs := viewStep{
				Index:      st.Index,
				Name:       st.Name,
				Verb:       st.Verb,
				Target:     st.Target,
				Status:     st.Status,
				DurationMS: st.DurationMS,
				Error:      st.Error,
				Assertions: st.Assertions,
			}
			if st.HTTP != nil {
				vs.HTTPMethod = st.HTTP.Method
				vs.HTTPURL = st.HTTP.URL
				vs.HTTPStatus = st.HTTP.Status
			}
			if len(st.Invariants) > 0 {
				vs.Invariants = make([]viewInvariant, 0, len(st.Invariants))
				for _, inv := range st.Invariants {
					vs.Invariants = append(vs.Invariants, viewInvariant{
						Rule:    inv.Rule,
						Message: inv.Message,
						Detail:  inv.Detail,
					})
				}
			}
			if st.Visual != nil {
				vv := &viewVisual{
					State:          st.Visual.State,
					Status:         st.Visual.Status,
					ChangedPixels:  st.Visual.ChangedPixels,
					TotalPixels:    st.Visual.TotalPixels,
					ChangedPercent: st.Visual.ChangedPercent,
					BaselineSrc:    resolveImageSrc(st.Visual.BaselinePath, baseDir, roots, htmlDir, embedImages, maxTotal, maxSingle, embeddedBytes),
					ActualSrc:      resolveImageSrc(st.Visual.ActualPath, baseDir, roots, htmlDir, embedImages, maxTotal, maxSingle, embeddedBytes),
					DiffSrc:        resolveImageSrc(st.Visual.DiffPath, baseDir, roots, htmlDir, embedImages, maxTotal, maxSingle, embeddedBytes),
				}
				vs.Visual = vv
			}
			vf.Steps = append(vf.Steps, vs)
		}
		vt.Flows = append(vt.Flows, vf)
	}
	return vt
}

func resolveImageSrc(imgPath, baseDir string, roots []string, htmlDir string, embed bool, maxTotal, maxSingle int64, embeddedBytes *int64) string {
	canon, ok := resolveConfinedPNG(imgPath, baseDir, roots)
	if !ok {
		return ""
	}
	info, err := os.Stat(canon)
	if err != nil {
		return ""
	}
	if embed && info.Size() <= maxSingle && embeddedBytes != nil && *embeddedBytes+info.Size() <= maxTotal {
		data, err := os.ReadFile(canon)
		if err == nil && len(data) >= len(pngMagic) && bytes.Equal(data[:8], pngMagic) {
			*embeddedBytes += int64(len(data))
			return "data:image/png;base64," + base64.StdEncoding.EncodeToString(data)
		}
	}
	absHTML, err1 := canonicalizePath(htmlDir)
	if err1 == nil {
		if rel, err := filepath.Rel(absHTML, canon); err == nil {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(canon)
}

var reportTmpl = template.Must(template.New("report").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}}</title>
<script>
(function(){
  try {
    var t = localStorage.getItem('rig-report-theme');
    if (t === 'light' || t === 'dark') {
      document.documentElement.setAttribute('data-theme', t);
    } else if (window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches) {
      document.documentElement.setAttribute('data-theme', 'dark');
    }
  } catch (_) {}
})();
</script>
<style>
:root {
  color-scheme: light;
  --bg:#FFFFFF; --panel:#F7F8F8; --raised:#EEF0F0; --selected:#E4E8E9;
  --line:#E1E4E5; --line-strong:#C3C9CB; --control:#757D81;
  --text:#121516; --text-2:#4A5256; --text-3:#5C6569;
  --pass:#0A7045; --pass-bg:#E3F5EC;
  --fail:#C4183C; --fail-bg:#FDEBEE;
  --warn:#8A5A00; --warn-bg:#FBF1DA;
  --verb-http:#0B6B82; --verb-ui:#6340C2;
  --stage:var(--raised);

  --sans:system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;
  --mono:ui-monospace,SFMono-Regular,Menlo,Consolas,"Liberation Mono",monospace;
  --r-badge:3px; --r-control:4px;
  --bar-h:48px; --head-h:56px; --tools-h:44px; --foot-h:28px; --side-w:320px;
}
[data-theme="dark"] {
  color-scheme: dark;
  --bg:#0B0C0D; --panel:#111314; --raised:#1A1D1F; --selected:#22272A;
  --line:#24282A; --line-strong:#3A4043; --control:#697176;
  --text:#EDEFF0; --text-2:#A9B0B4; --text-3:#8B9398;
  --pass:#3DD68C; --pass-bg:#0F2A1E;
  --fail:#FF6B7A; --fail-bg:#33151B;
  --warn:#F2B84B; --warn-bg:#2E230D;
  --verb-http:#5CC8E0; --verb-ui:#B7A3F5;
  --stage:var(--panel);
}
* { box-sizing:border-box; }
html, body { height:100%; margin:0; }
body {
  background:var(--bg);
  color:var(--text);
  font-family:var(--sans);
  font-size:12px;
  line-height:16px;
  font-variant-numeric:tabular-nums;
  -webkit-font-smoothing:antialiased;
  display:grid;
  grid-template:var(--bar-h) minmax(0,1fr) / var(--side-w) minmax(0,1fr);
  height:100dvh;
  overflow:hidden;
}
button, input { font:inherit; color:inherit; }
:focus-visible { outline:2px solid var(--text); outline-offset:2px; }

/* Run bar */
.runbar {
  grid-column:1 / -1;
  display:flex;
  align-items:center;
  gap:16px;
  padding:0 12px 0 16px;
  background:var(--panel);
  border-bottom:1px solid var(--line);
  min-width:0;
}
.brand {
  display:flex;
  align-items:baseline;
  gap:4px;
  font-size:14px;
  line-height:20px;
  flex-shrink:0;
}
.brand strong { font-weight:700; letter-spacing:-0.02em; }
.brand span { font-weight:400; color:var(--text-2); letter-spacing:-0.01em; }
.bar-div { width:1px; height:16px; background:var(--line-strong); flex-shrink:0; }
.bar-stats {
  display:flex;
  align-items:center;
  gap:12px;
  min-width:0;
  overflow:hidden;
  white-space:nowrap;
}
.stat {
  display:inline-flex;
  align-items:center;
  gap:4px;
  color:var(--text-2);
  font-size:12px;
  line-height:16px;
  flex-shrink:0;
}
.stat b { font-weight:600; color:var(--text); }
.stat.pass b, .stat.pass .ico { color:var(--pass); }
.stat.fail b, .stat.fail .ico { color:var(--fail); }
.stat.warn b, .stat.warn .ico { color:var(--warn); }
.bar-right {
  margin-left:auto;
  display:flex;
  align-items:center;
  gap:8px;
  flex-shrink:0;
}
.pw-pill {
  display:inline-flex;
  align-items:center;
  gap:6px;
  height:26px;
  padding:0 8px;
  border:1px solid var(--line-strong);
  border-radius:var(--r-control);
  background:var(--bg);
  color:var(--text-2);
  font-family:var(--mono);
  font-size:11px;
  line-height:16px;
  cursor:pointer;
  transition:border-color 100ms, color 100ms, background 100ms;
}
.pw-pill:hover { border-color:var(--control); color:var(--text); background:var(--raised); }
.theme-btn {
  display:inline-flex;
  align-items:center;
  justify-content:center;
  height:26px;
  min-width:52px;
  padding:0 8px;
  border:1px solid var(--control);
  border-radius:var(--r-control);
  background:var(--bg);
  color:var(--text);
  font-size:12px;
  cursor:pointer;
  transition:background 100ms;
}
.theme-btn:hover { background:var(--raised); }

/* Badges & status glyphs */
.badge {
  display:inline-flex;
  align-items:center;
  gap:4px;
  height:20px;
  padding:0 6px;
  border-radius:var(--r-badge);
  font-size:11px;
  line-height:16px;
  font-weight:600;
  text-transform:uppercase;
  letter-spacing:0.03em;
  flex-shrink:0;
}
.badge.pass, .badge.match { background:var(--pass-bg); color:var(--pass); }
.badge.fail, .badge.changed { background:var(--fail-bg); color:var(--fail); }
.badge.new, .badge.warn { background:var(--warn-bg); color:var(--warn); }
.badge.skip { background:var(--raised); color:var(--text-3); }
.actor-pill {
  display:inline-flex;
  align-items:center;
  height:18px;
  padding:0 5px;
  border:1px solid var(--line-strong);
  border-radius:var(--r-badge);
  color:var(--text-2);
  font-family:var(--mono);
  font-size:11px;
  line-height:16px;
  flex-shrink:0;
}
.ico {
  width:12px;
  height:12px;
  display:inline-flex;
  align-items:center;
  justify-content:center;
  flex-shrink:0;
}
.ico.pass, .ico.match { color:var(--pass); }
.ico.fail, .ico.changed { color:var(--fail); }
.ico.new { color:var(--warn); }
.ico.skip { color:var(--text-3); }

/* Sidebar */
.sidebar {
  display:flex;
  flex-direction:column;
  min-height:0;
  background:var(--panel);
  border-right:1px solid var(--line);
}
.side-tools {
  padding:8px;
  display:flex;
  flex-direction:column;
  gap:8px;
  border-bottom:1px solid var(--line);
  flex-shrink:0;
}
.search-wrap { position:relative; }
.search-input {
  width:100%;
  height:30px;
  padding:0 28px 0 8px;
  border:1px solid var(--control);
  border-radius:var(--r-control);
  background:var(--bg);
  color:var(--text);
  font-size:12px;
}
.search-input::placeholder { color:var(--text-3); }
.search-kbd {
  position:absolute;
  right:6px;
  top:6px;
  width:18px;
  height:18px;
  display:flex;
  align-items:center;
  justify-content:center;
  border:1px solid var(--line-strong);
  border-radius:var(--r-badge);
  color:var(--text-3);
  font-family:var(--mono);
  font-size:10px;
  pointer-events:none;
}
.seg-filter {
  display:grid;
  grid-template-columns:repeat(4, minmax(0, 1fr));
  border:1px solid var(--control);
  border-radius:var(--r-control);
  overflow:hidden;
  background:var(--bg);
  height:26px;
}
.seg-filter button {
  border:0;
  border-right:1px solid var(--line);
  background:transparent;
  color:var(--text-2);
  font-size:11px;
  padding:0 2px;
  cursor:pointer;
  white-space:nowrap;
  overflow:hidden;
  text-overflow:ellipsis;
  transition:background 100ms, color 100ms;
}
.seg-filter button:last-child { border-right:0; }
.seg-filter button:hover { background:var(--raised); color:var(--text); }
.seg-filter button.active { background:var(--selected); color:var(--text); font-weight:600; }

.list {
  flex:1 1 auto;
  min-height:0;
  overflow-y:auto;
}
.flow-row {
  display:flex;
  align-items:center;
  gap:8px;
  height:34px;
  padding:0 12px;
  border-top:1px solid var(--line);
  background:var(--panel);
}
.flow-row:first-child { border-top:0; }
.flow-name {
  font-family:var(--mono);
  font-size:12px;
  font-weight:600;
  color:var(--text);
  flex:1 1 auto;
  min-width:0;
  overflow:hidden;
  text-overflow:ellipsis;
  white-space:nowrap;
}
.flow-dur {
  font-family:var(--mono);
  font-size:11px;
  color:var(--text-3);
  width:44px;
  text-align:right;
  flex-shrink:0;
}
.item-row {
  width:100%;
  height:28px;
  padding:0 12px 0 32px;
  border:0;
  background:transparent;
  display:flex;
  align-items:center;
  gap:8px;
  text-align:left;
  cursor:pointer;
  transition:background 100ms;
}
.item-row:hover { background:var(--raised); }
.item-row.selected { background:var(--selected); }
.item-name {
  font-family:var(--mono);
  font-size:12px;
  color:var(--text-2);
  flex:1 1 auto;
  min-width:0;
  overflow:hidden;
  text-overflow:ellipsis;
  white-space:nowrap;
}
.item-row.selected .item-name { font-weight:600; color:var(--text); }
.pct-badge {
  font-family:var(--mono);
  font-size:11px;
  line-height:16px;
  padding:0 4px;
  border-radius:var(--r-badge);
  flex-shrink:0;
}
.pct-badge.changed { background:var(--fail-bg); color:var(--fail); font-weight:600; }
.pct-badge.new { background:var(--warn-bg); color:var(--warn); font-weight:600; }
.item-dur {
  font-family:var(--mono);
  font-size:11px;
  color:var(--text-3);
  width:44px;
  text-align:right;
  flex-shrink:0;
}
.side-foot {
  height:var(--foot-h);
  padding:0 12px;
  border-top:1px solid var(--line);
  display:flex;
  align-items:center;
  justify-content:space-between;
  font-family:var(--mono);
  font-size:11px;
  color:var(--text-3);
  flex-shrink:0;
}

/* Main Viewer */
.viewer {
  display:flex;
  flex-direction:column;
  min-width:0;
  min-height:0;
  background:var(--bg);
}
.v-head {
  height:var(--head-h);
  padding:0 16px;
  border-bottom:1px solid var(--line);
  display:flex;
  align-items:center;
  justify-content:space-between;
  gap:12px;
  flex-shrink:0;
  min-width:0;
}
.v-head-left {
  display:flex;
  align-items:center;
  gap:8px;
  min-width:0;
}
.frame-title {
  margin:0;
  font-family:var(--mono);
  font-size:15px;
  line-height:20px;
  letter-spacing:-0.01em;
  white-space:nowrap;
  overflow:hidden;
  text-overflow:ellipsis;
}
.frame-title .flow-part { font-weight:400; color:var(--text-2); }
.frame-title .state-part { font-weight:600; color:var(--text); }
.step-title {
  margin:0;
  font-family:var(--mono);
  font-size:20px;
  line-height:28px;
  letter-spacing:-0.02em;
  white-space:nowrap;
  overflow:hidden;
  text-overflow:ellipsis;
}
.step-title .verb-http { font-weight:600; color:var(--verb-http); }
.step-title .verb-ui { font-weight:600; color:var(--verb-ui); }
.step-title .target-part { font-weight:500; color:var(--text); }
.v-head-right {
  display:flex;
  align-items:center;
  gap:8px;
  flex-shrink:0;
}
.step-pos {
  font-family:var(--mono);
  font-size:11px;
  color:var(--text-3);
}
.bless-btn {
  display:inline-flex;
  align-items:center;
  gap:8px;
  height:28px;
  padding:0 10px;
  border:1px solid var(--control);
  border-radius:var(--r-control);
  background:var(--panel);
  color:var(--text);
  font-family:var(--mono);
  font-size:12px;
  cursor:pointer;
  transition:background 100ms;
}
.bless-btn:hover { background:var(--raised); }
.bless-btn .copy-state {
  font-family:var(--sans);
  font-size:11px;
  color:var(--text-3);
}
.bless-btn.copied .copy-state { color:var(--pass); font-weight:600; }

/* Invariants strip above stage */
.inv-strip {
  padding:8px 16px;
  background:var(--fail-bg);
  border-bottom:1px solid var(--line);
  display:flex;
  flex-direction:column;
  gap:4px;
  flex-shrink:0;
}
.inv-row {
  display:flex;
  align-items:center;
  gap:8px;
  font-family:var(--mono);
  font-size:12px;
  color:var(--text);
}
.inv-rule {
  color:var(--fail);
  font-weight:600;
  flex-shrink:0;
}
.inv-detail { color:var(--text-2); }

/* Visual Toolbar */
.v-tools {
  height:var(--tools-h);
  padding:0 16px;
  border-bottom:1px solid var(--line);
  background:var(--panel);
  display:flex;
  align-items:center;
  gap:12px;
  flex-shrink:0;
}
.mode-seg {
  display:inline-flex;
  border:1px solid var(--control);
  border-radius:var(--r-control);
  overflow:hidden;
  background:var(--bg);
  height:28px;
}
.mode-seg button {
  display:inline-flex;
  align-items:center;
  gap:6px;
  border:0;
  border-right:1px solid var(--line);
  background:transparent;
  color:var(--text-2);
  padding:0 10px;
  font-size:12px;
  cursor:pointer;
  transition:background 100ms, color 100ms;
}
.mode-seg button:last-child { border-right:0; }
.mode-seg button:hover:not(:disabled) { background:var(--raised); color:var(--text); }
.mode-seg button.active { background:var(--selected); color:var(--text); font-weight:600; }
.mode-seg button:disabled { opacity:0.4; cursor:not-allowed; }
.kbd {
  display:inline-flex;
  align-items:center;
  justify-content:center;
  min-width:16px;
  height:16px;
  padding:0 3px;
  border:1px solid var(--line-strong);
  border-radius:var(--r-badge);
  font-family:var(--mono);
  font-size:10px;
  color:var(--text-3);
}
.onion-ctl {
  display:inline-flex;
  align-items:center;
  gap:8px;
  color:var(--text-2);
  font-size:12px;
}
.onion-ctl input[type="range"] {
  width:160px;
  accent-color:var(--text);
}
.onion-pct {
  font-family:var(--mono);
  font-size:11px;
  width:34px;
  color:var(--text);
}
.zoom-ctl {
  margin-left:auto;
  display:inline-flex;
  align-items:center;
  gap:4px;
}
.tool-btn {
  height:26px;
  padding:0 8px;
  border:1px solid var(--line-strong);
  border-radius:var(--r-control);
  background:var(--bg);
  color:var(--text-2);
  font-family:var(--mono);
  font-size:11px;
  cursor:pointer;
  transition:background 100ms, color 100ms;
}
.tool-btn:hover { background:var(--raised); color:var(--text); }
.tool-btn.active { background:var(--selected); color:var(--text); border-color:var(--control); font-weight:600; }

/* Stage */
.stage {
  flex:1 1 auto;
  min-height:0;
  overflow:auto;
  background:var(--stage);
  padding:16px;
  display:flex;
  align-items:flex-start;
  justify-content:center;
}
.stage.failed-stage {
  background:var(--bg);
  justify-content:flex-start;
}
.sbs-grid {
  display:flex;
  gap:32px;
  align-items:flex-start;
  max-width:100%;
}
.sbs-pane {
  display:flex;
  flex-direction:column;
  gap:8px;
  min-width:0;
  overflow:auto;
}
.pane-label {
  font-family:var(--mono);
  font-size:11px;
  color:var(--text-2);
  text-transform:uppercase;
  letter-spacing:0.04em;
}
.img-frame {
  border:1px solid var(--line-strong);
  background:var(--bg);
  display:block;
}
.img-frame.pixelated, .img-layer.pixelated { image-rendering:pixelated; }

/* Swipe compare */
.swipe-box {
  position:relative;
  border:1px solid var(--line-strong);
  background:var(--bg);
  user-select:none;
  touch-action:none;
  cursor:ew-resize;
  overflow:hidden;
}
.swipe-box img {
  display:block;
  position:absolute;
  top:0;
  left:0;
  pointer-events:none;
  max-width:none;
}
.swipe-actual {
  clip-path:inset(0 0 0 var(--split, 50%));
}
.swipe-divider {
  position:absolute;
  top:0;
  bottom:0;
  left:var(--split, 50%);
  width:44px;
  transform:translateX(-50%);
  display:flex;
  align-items:center;
  justify-content:center;
  cursor:ew-resize;
}
.swipe-line {
  position:absolute;
  top:0;
  bottom:0;
  width:4px;
  background:#0B0C0D;
  display:flex;
  justify-content:center;
}
.swipe-line::after {
  content:'';
  width:2px;
  height:100%;
  background:#EDEFF0;
}
.swipe-handle {
  position:relative;
  width:28px;
  height:40px;
  border-radius:var(--r-control);
  background:#EDEFF0;
  border:1px solid #0B0C0D;
  display:flex;
  align-items:center;
  justify-content:center;
  color:#0B0C0D;
  font-family:var(--mono);
  font-size:12px;
  font-weight:700;
}
.swipe-chip {
  position:absolute;
  bottom:12px;
  padding:2px 6px;
  border-radius:var(--r-badge);
  background:rgba(11,12,13,0.82);
  color:#EDEFF0;
  border:1px solid rgba(237,239,240,0.2);
  font-family:var(--mono);
  font-size:11px;
  pointer-events:none;
}
.swipe-chip.left { left:12px; }
.swipe-chip.right { right:12px; }

/* Onion skin */
.onion-box {
  position:relative;
  border:1px solid var(--line-strong);
  background:var(--bg);
  overflow:hidden;
}
.onion-box img {
  display:block;
  position:absolute;
  top:0;
  left:0;
  max-width:none;
}
.onion-actual { opacity:var(--onion, 0.5); }

.stage-msg {
  margin:auto;
  padding:40px 16px;
  color:var(--text-2);
  font-size:13px;
  text-align:center;
}

/* Status line footer */
.v-foot {
  height:var(--foot-h);
  padding:0 16px;
  border-top:1px solid var(--line);
  background:var(--panel);
  display:flex;
  align-items:center;
  justify-content:space-between;
  gap:16px;
  font-family:var(--mono);
  font-size:11px;
  color:var(--text-3);
  flex-shrink:0;
}

/* Failed step card */
.fail-card {
  width:100%;
  max-width:840px;
  padding:24px 0;
  display:flex;
  flex-direction:column;
  gap:32px;
}
.fail-callout {
  padding:12px 16px;
  background:var(--fail-bg);
  border:1px solid var(--fail);
  border-radius:var(--r-control);
  color:var(--text);
  font-family:var(--mono);
  font-size:13px;
  line-height:20px;
  white-space:pre-wrap;
  word-break:break-word;
}
.fail-sec-title {
  margin:0 0 8px;
  font-size:12px;
  font-weight:600;
  color:var(--text-2);
  text-transform:uppercase;
  letter-spacing:0.04em;
}
.assert-table {
  display:flex;
  flex-direction:column;
  border-top:1px solid var(--line);
}
.assert-row {
  display:grid;
  grid-template-columns:12px minmax(0,240px) minmax(0,240px) minmax(0,240px);
  gap:12px;
  align-items:start;
  padding:8px 0;
  border-bottom:1px solid var(--line);
  font-family:var(--mono);
  font-size:13px;
  line-height:20px;
}
.assert-row.head {
  font-family:var(--sans);
  font-size:11px;
  font-weight:600;
  color:var(--text-3);
  text-transform:uppercase;
  letter-spacing:0.04em;
}
.assert-cell { word-break:break-word; }
.assert-cell.exp { color:var(--pass); }
.assert-cell.act { color:var(--fail); }
.pw-note {
  padding:12px 16px;
  border:1px solid var(--line-strong);
  border-radius:var(--r-control);
  background:var(--panel);
  color:var(--text-2);
  font-size:13px;
  line-height:20px;
  display:flex;
  align-items:center;
  justify-content:space-between;
  gap:16px;
  flex-wrap:wrap;
}
.pw-note code {
  font-family:var(--mono);
  font-size:12px;
  color:var(--text);
}

.empty-state {
  padding:40px 16px;
  color:var(--text-3);
  text-align:center;
  font-size:12px;
}

@media (max-width: 900px) {
  body {
    grid-template:auto minmax(0,40dvh) minmax(0,1fr) / 1fr;
    overflow:auto;
    height:auto;
    min-height:100dvh;
  }
  .runbar { flex-wrap:wrap; padding:8px 12px; height:auto; gap:8px; }
  .bar-right { margin-left:0; }
  .sidebar { max-height:40dvh; border-right:0; border-bottom:1px solid var(--line); }
  .v-tools { flex-wrap:wrap; height:auto; padding:8px 12px; }
  .assert-row { grid-template-columns:12px 1fr; }
}
</style>
</head>
<body>
  <header class="runbar" id="runbar"></header>
  <aside class="sidebar" aria-label="Flows and visual frames">
    <div class="side-tools">
      <div class="search-wrap">
        <input type="search" id="search-input" class="search-input" placeholder="Search flows, frames, errors">
        <span class="search-kbd" aria-hidden="true">/</span>
      </div>
      <div class="seg-filter" role="group" aria-label="Filter flows">
        <button type="button" data-filter="all" class="active">All</button>
        <button type="button" data-filter="changed">Changed</button>
        <button type="button" data-filter="fail">Failed</button>
        <button type="button" data-filter="pass">Passed</button>
      </div>
    </div>
    <div class="list" id="sidebar-list"></div>
    <div class="side-foot" id="side-foot"></div>
  </aside>
  <main class="viewer" id="viewer"></main>

<script>
(function(){
  const TRACE = {{.TraceJSON}};
  const root = document.documentElement;
  const flows = Array.isArray(TRACE.flows) ? TRACE.flows : [];
  const ZOOM_STEPS = [25, 50, 67, 100, 150, 200];

  function el(tag, cls, text) {
    const n = document.createElement(tag);
    if (cls) n.className = cls;
    if (text !== undefined && text !== null) n.textContent = String(text);
    return n;
  }
  function fmtDur(ms) {
    if (!ms || ms < 0) return '0ms';
    if (ms < 1000) return ms + 'ms';
    return (ms / 1000).toFixed(2) + 's';
  }
  function makeStatusIcon(kind) {
    const span = el('span', 'ico ' + (kind || 'skip'));
    span.setAttribute('aria-hidden', 'true');
    const NS = 'http://www.w3.org/2000/svg';
    const svg = document.createElementNS(NS, 'svg');
    svg.setAttribute('width', '12');
    svg.setAttribute('height', '12');
    svg.setAttribute('viewBox', '0 0 12 12');
    svg.setAttribute('fill', 'none');
    if (kind === 'pass' || kind === 'match') {
      const c = document.createElementNS(NS, 'circle');
      c.setAttribute('cx', '6'); c.setAttribute('cy', '6'); c.setAttribute('r', '3.5');
      c.setAttribute('fill', 'currentColor');
      svg.appendChild(c);
    } else if (kind === 'fail' || kind === 'changed') {
      const p1 = document.createElementNS(NS, 'path');
      p1.setAttribute('d', 'M3 3l6 6M9 3l-6 6');
      p1.setAttribute('stroke', 'currentColor'); p1.setAttribute('stroke-width', '1.6');
      p1.setAttribute('stroke-linecap', 'round');
      svg.appendChild(p1);
    } else if (kind === 'new') {
      const p1 = document.createElementNS(NS, 'path');
      p1.setAttribute('d', 'M6 2.5v7M2.5 6h7');
      p1.setAttribute('stroke', 'currentColor'); p1.setAttribute('stroke-width', '1.6');
      p1.setAttribute('stroke-linecap', 'round');
      svg.appendChild(p1);
    } else {
      const c = document.createElementNS(NS, 'circle');
      c.setAttribute('cx', '6'); c.setAttribute('cy', '6'); c.setAttribute('r', '3.5');
      c.setAttribute('stroke', 'currentColor'); c.setAttribute('stroke-width', '1.4');
      svg.appendChild(c);
    }
    span.appendChild(svg);
    return span;
  }
  function copyText(text, btn, onDone) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(function(){ onDone(true); }).catch(function(){ fallbackSelect(btn, text); onDone(false); });
    } else {
      fallbackSelect(btn, text);
      onDone(false);
    }
  }
  function fallbackSelect(btn, text) {
    try {
      const ta = document.createElement('textarea');
      ta.value = text;
      ta.style.position = 'fixed';
      ta.style.opacity = '0';
      document.body.appendChild(ta);
      ta.focus();
      ta.select();
      document.execCommand('copy');
      document.body.removeChild(ta);
    } catch (_) {}
  }

  // Compute visual frame counts client-side.
  let matchedFrames = 0, changedFrames = 0, newFrames = 0;
  flows.forEach(fl => {
    (fl.steps || []).forEach(st => {
      if (!st.visual) return;
      if (st.visual.status === 'changed') changedFrames++;
      else if (st.visual.status === 'new') newFrames++;
      else if (st.visual.status === 'match') matchedFrames++;
    });
  });

  // Render Top Run Bar.
  const runbar = document.getElementById('runbar');
  const brand = el('div', 'brand');
  brand.appendChild(el('strong', '', 'rig'));
  brand.appendChild(el('span', '', 'report'));
  runbar.appendChild(brand);

  const runFailed = (TRACE.failed || 0) > 0 || changedFrames > 0;
  runbar.appendChild(el('span', 'badge ' + (runFailed ? 'fail' : 'pass'), runFailed ? 'FAIL' : 'PASS'));
  runbar.appendChild(el('div', 'bar-div'));

  const stats = el('div', 'bar-stats');
  function addStat(label, value, cls) {
    const s = el('span', 'stat' + (cls ? ' ' + cls : ''));
    s.appendChild(el('b', '', value));
    s.appendChild(document.createTextNode(' ' + label));
    stats.appendChild(s);
  }
  addStat('passed', (TRACE.passed || 0) + '/' + (TRACE.total_flows || 0) + ' flows', (TRACE.failed || 0) === 0 ? 'pass' : '');
  if ((TRACE.failed || 0) > 0) addStat('failed', TRACE.failed, 'fail');
  if (matchedFrames + changedFrames + newFrames > 0) {
    stats.appendChild(el('div', 'bar-div'));
    addStat('matched', matchedFrames, '');
    if (changedFrames > 0) addStat('changed', changedFrames, 'fail');
    if (newFrames > 0) addStat('new', newFrames, 'warn');
  }
  stats.appendChild(el('div', 'bar-div'));
  const invCount = TRACE.total_invariants || 0;
  addStat(invCount === 1 ? 'invariant violation' : 'invariant violations', invCount, invCount > 0 ? 'fail' : '');
  stats.appendChild(el('div', 'bar-div'));
  addStat('', fmtDur(TRACE.duration_ms || 0), '');
  runbar.appendChild(stats);

  const barRight = el('div', 'bar-right');
  const pwCmd = 'rig report --format playwright';
  const pwBtn = el('button', 'pw-pill', pwCmd);
  pwBtn.type = 'button';
  pwBtn.title = 'Copy command to export Playwright Trace Viewer zip';
  pwBtn.addEventListener('click', function(){
    copyText(pwCmd, pwBtn, function(ok){
      pwBtn.textContent = ok ? 'Copied' : pwCmd;
      setTimeout(function(){ pwBtn.textContent = pwCmd; }, 1500);
    });
  });
  barRight.appendChild(pwBtn);

  const themeBtn = el('button', 'theme-btn');
  themeBtn.type = 'button';
  themeBtn.title = 'Toggle light/dark theme';
  function updateThemeBtn() {
    themeBtn.textContent = root.getAttribute('data-theme') === 'dark' ? 'Light' : 'Dark';
  }
  updateThemeBtn();
  themeBtn.addEventListener('click', function(){
    const next = root.getAttribute('data-theme') === 'dark' ? 'light' : 'dark';
    root.setAttribute('data-theme', next);
    try { localStorage.setItem('rig-report-theme', next); } catch (_) {}
    updateThemeBtn();
  });
  barRight.appendChild(themeBtn);
  runbar.appendChild(barRight);

  // Sidebar footer timestamp.
  const sideFoot = document.getElementById('side-foot');
  sideFoot.appendChild(el('span', '', TRACE.generated_at || ''));
  sideFoot.appendChild(el('span', '', 'j/k · 1-4 · z'));

  // State.
  let filterMode = 'all';
  let searchQuery = '';
  let selectedKey = null;
  let flatVisible = [];
  const visState = { mode: 'side', split: 50, opacity: 50, zoom: 'fit' };

  const filterBtns = Array.from(document.querySelectorAll('.seg-filter button[data-filter]'));
  const searchInput = document.getElementById('search-input');
  const listEl = document.getElementById('sidebar-list');
  const viewerEl = document.getElementById('viewer');

  // Filter counts (flows).
  function flowHasChangedFrame(fl) {
    return (fl.steps || []).some(st => st.visual && st.visual.status === 'changed');
  }
  function flowItems(fl) {
    return (fl.steps || []).filter(st => st.visual || st.status === 'fail');
  }
  const counts = {
    all: flows.length,
    changed: flows.filter(flowHasChangedFrame).length,
    fail: flows.filter(fl => fl.status === 'fail').length,
    pass: flows.filter(fl => fl.status === 'pass').length
  };
  const labels = { all: 'All', changed: 'Chg', fail: 'Fail', pass: 'Pass' };
  filterBtns.forEach(b => {
    const f = b.dataset.filter;
    b.textContent = labels[f] + ' ' + counts[f];
    b.addEventListener('click', () => {
      filterMode = f;
      filterBtns.forEach(x => x.classList.toggle('active', x.dataset.filter === f));
      renderList();
    });
  });
  searchInput.addEventListener('input', () => {
    searchQuery = searchInput.value.trim().toLowerCase();
    renderList();
  });

  function flowMatches(fl) {
    if (filterMode === 'changed' && !flowHasChangedFrame(fl)) return false;
    if (filterMode === 'fail' && fl.status !== 'fail') return false;
    if (filterMode === 'pass' && fl.status !== 'pass') return false;
    if (!searchQuery) return true;
    const hay = [fl.flow_id, fl.actor, fl.error].concat(
      flowItems(fl).map(st => [st.name, st.verb, st.target, st.error, st.visual && st.visual.state].filter(Boolean).join(' '))
    ).filter(Boolean).join(' ').toLowerCase();
    return hay.includes(searchQuery);
  }

  function pickInitialItem(items) {
    return items.find(x => x.step.visual && x.step.visual.status === 'changed')
      || items.find(x => !x.step.visual && x.step.status === 'fail')
      || items.find(x => x.step.visual)
      || items[0];
  }

  function renderList() {
    listEl.textContent = '';
    flatVisible = [];
    flows.forEach((fl, fi) => {
      if (!flowMatches(fl)) return;
      const items = flowItems(fl);
      const row = el('div', 'flow-row');
      row.appendChild(makeStatusIcon(fl.status || 'skip'));
      row.appendChild(el('span', 'flow-name', fl.flow_id));
      if (fl.actor) row.appendChild(el('span', 'actor-pill', fl.actor));
      row.appendChild(el('span', 'flow-dur', fmtDur(fl.duration_ms)));
      listEl.appendChild(row);

      items.forEach(st => {
        const key = fi + ':' + st.index;
        flatVisible.push({ key, flow: fl, step: st });
        const btn = el('button', 'item-row');
        btn.type = 'button';
        btn.dataset.key = key;
        const kind = st.visual ? (st.visual.status || st.status) : (st.status || 'fail');
        btn.appendChild(makeStatusIcon(kind));
        const name = st.visual ? (st.visual.state || st.name || st.verb) : (st.verb + (st.target ? ' ' + st.target : ''));
        btn.appendChild(el('span', 'item-name', name));
        if (st.visual && st.visual.status === 'changed') {
          btn.appendChild(el('span', 'pct-badge changed', (st.visual.changed_percent || 0).toFixed(2) + '%'));
        } else if (st.visual && st.visual.status === 'new') {
          btn.appendChild(el('span', 'pct-badge new', 'NEW'));
        }
        btn.appendChild(el('span', 'item-dur', fmtDur(st.duration_ms)));
        btn.addEventListener('click', () => {
          selectItem(key, fl, st, true);
        });
        listEl.appendChild(btn);
      });
    });

    if (flatVisible.length === 0) {
      listEl.appendChild(el('div', 'empty-state', 'No matching flows or frames.'));
      viewerEl.textContent = '';
      viewerEl.appendChild(el('div', 'stage-msg', 'No matching visual frames or failed steps.'));
      return;
    }

    const found = flatVisible.find(x => x.key === selectedKey);
    const chosen = found || pickInitialItem(flatVisible);
    selectItem(chosen.key, chosen.flow, chosen.step, !found);
  }

  function selectItem(key, fl, st, resetView) {
    selectedKey = key;
    if (resetView) {
      visState.split = 50;
      visState.zoom = 'fit';
    }
    listEl.querySelectorAll('.item-row').forEach(btn => {
      const active = btn.dataset.key === selectedKey;
      btn.classList.toggle('selected', active);
      if (active && btn.scrollIntoView) btn.scrollIntoView({ block: 'nearest' });
    });
    if (st.visual) renderVisualViewer(fl, st);
    else renderFailedStep(fl, st);
  }

  function parseExpectedActual(errText) {
    const s = String(errText || '');
    let m = s.match(/status=([^,\s]+),\s*want\s+([^\s;,)]+)/i);
    if (m) return { label: 'status', expected: m[2], actual: m[1] };
    m = s.match(/json path "([^"]+)"=([^,]+),\s*want\s+(.+)$/i);
    if (m) return { label: 'json ' + m[1], expected: m[3].trim(), actual: m[2].trim() };
    return null;
  }

  function renderFailedStep(fl, st) {
    viewerEl.textContent = '';

    const head = el('div', 'v-head');
    const hl = el('div', 'v-head-left');
    const h1 = el('h1', 'step-title');
    const verb = st.http_method ? st.http_method : st.verb;
    const isUI = st.verb.startsWith('cdp.') || st.verb.startsWith('ui.') || st.verb.startsWith('mote.');
    h1.appendChild(el('span', isUI ? 'verb-ui' : 'verb-http', verb));
    if (st.target) {
      h1.appendChild(document.createTextNode(' '));
      h1.appendChild(el('span', 'target-part', st.target));
    }
    hl.appendChild(h1);
    head.appendChild(hl);

    const hr = el('div', 'v-head-right');
    hr.appendChild(el('span', 'badge fail', 'Failed'));
    if (fl.actor) hr.appendChild(el('span', 'actor-pill', fl.actor));
    const totalSteps = (fl.steps || []).length || (st.index + 1);
    hr.appendChild(el('span', 'step-pos', 'step ' + (st.index + 1) + ' of ' + totalSteps));
    head.appendChild(hr);
    viewerEl.appendChild(head);

    const stage = el('div', 'stage failed-stage');
    const card = el('div', 'fail-card');

    if (st.error) {
      const errSec = el('div');
      errSec.appendChild(el('h2', 'fail-sec-title', 'Error'));
      errSec.appendChild(el('div', 'fail-callout', st.error));
      card.appendChild(errSec);
    }

    const parsed = parseExpectedActual(st.error);
    if (parsed || (st.assertions && st.assertions.length > 0)) {
      const sec = el('div');
      sec.appendChild(el('h2', 'fail-sec-title', 'Assertions'));
      const tbl = el('div', 'assert-table');
      const hdr = el('div', 'assert-row head');
      hdr.appendChild(el('span', '', ''));
      hdr.appendChild(el('span', '', 'Check'));
      hdr.appendChild(el('span', '', 'Expected'));
      hdr.appendChild(el('span', '', 'Actual'));
      tbl.appendChild(hdr);

      if (parsed) {
        const r = el('div', 'assert-row');
        r.appendChild(makeStatusIcon('fail'));
        r.appendChild(el('span', 'assert-cell', parsed.label));
        r.appendChild(el('span', 'assert-cell exp', parsed.expected));
        r.appendChild(el('span', 'assert-cell act', parsed.actual));
        tbl.appendChild(r);
      }
      (st.assertions || []).forEach(a => {
        const ap = !a.passed ? parseExpectedActual(a.detail) : null;
        if (ap && parsed && ap.label === parsed.label) return;
        const r = el('div', 'assert-row');
        r.appendChild(makeStatusIcon(a.passed ? 'pass' : 'fail'));
        r.appendChild(el('span', 'assert-cell', ap ? ap.label : a.label));
        r.appendChild(el('span', 'assert-cell exp', ap ? ap.expected : (a.passed ? 'pass' : '—')));
        r.appendChild(el('span', 'assert-cell act', ap ? ap.actual : (a.detail || (a.passed ? 'pass' : 'fail'))));
        tbl.appendChild(r);
      });
      sec.appendChild(tbl);
      card.appendChild(sec);
    }

    if (st.invariants && st.invariants.length > 0) {
      const sec = el('div');
      sec.appendChild(el('h2', 'fail-sec-title', 'Invariant violations'));
      const tbl = el('div', 'assert-table');
      st.invariants.forEach(inv => {
        const r = el('div', 'assert-row');
        r.appendChild(makeStatusIcon('fail'));
        r.appendChild(el('span', 'assert-cell', inv.rule || 'invariant'));
        r.appendChild(el('span', 'assert-cell', inv.message || ''));
        r.appendChild(el('span', 'assert-cell act', inv.detail || ''));
        tbl.appendChild(r);
      });
      sec.appendChild(tbl);
      card.appendChild(sec);
    }

    const note = el('div', 'pw-note');
    const txt = el('span', '', 'Need full HTTP headers, bodies, and step timeline? Export a Playwright Trace Viewer archive:');
    note.appendChild(txt);
    const code = el('code', '', 'rig report --format playwright');
    note.appendChild(code);
    card.appendChild(note);

    stage.appendChild(card);
    viewerEl.appendChild(stage);

    const foot = el('div', 'v-foot');
    foot.appendChild(el('span', '', fl.flow_id + ' · ' + st.verb));
    foot.appendChild(el('span', '', fmtDur(st.duration_ms)));
    viewerEl.appendChild(foot);
  }

  function renderVisualViewer(fl, st) {
    viewerEl.textContent = '';
    const v = st.visual || {};
    const hasBase = !!v.baseline_src;
    const hasAct = !!v.actual_src;
    const hasDiff = !!v.diff_src;
    const isNew = v.status === 'new' || (!hasBase && hasAct);
    const isMatched = v.status === 'match';

    // Header.
    const head = el('div', 'v-head');
    const hl = el('div', 'v-head-left');
    const h1 = el('h1', 'frame-title');
    h1.appendChild(el('span', 'flow-part', fl.flow_id + ' / '));
    h1.appendChild(el('span', 'state-part', v.state || st.name || 'frame'));
    hl.appendChild(h1);
    if (fl.actor) hl.appendChild(el('span', 'actor-pill', fl.actor));
    if (v.status) {
      let badgeTxt = v.status;
      if (v.status === 'changed') {
        badgeTxt = (v.changed_percent || 0).toFixed(2) + '% changed';
        if (v.changed_pixels) badgeTxt += ' (' + v.changed_pixels.toLocaleString() + ' px)';
      } else if (v.status === 'match') {
        badgeTxt = '0 px changed';
      } else if (v.status === 'new') {
        badgeTxt = 'New';
      }
      hl.appendChild(el('span', 'badge ' + v.status, badgeTxt));
    }
    head.appendChild(hl);

    const hr = el('div', 'v-head-right');
    if (v.status === 'changed') {
      const cmd = 'rig bless ' + fl.flow_id + '/' + (v.state || '');
      const blessBtn = el('button', 'bless-btn');
      blessBtn.type = 'button';
      blessBtn.appendChild(el('span', '', cmd));
      const cState = el('span', 'copy-state', 'Copy');
      blessBtn.appendChild(cState);
      blessBtn.addEventListener('click', () => {
        copyText(cmd, blessBtn, function(ok){
          if (ok) {
            blessBtn.classList.add('copied');
            cState.textContent = 'Copied';
            setTimeout(() => {
              blessBtn.classList.remove('copied');
              cState.textContent = 'Copy';
            }, 1500);
          } else {
            cState.textContent = 'Select';
          }
        });
      });
      hr.appendChild(blessBtn);
    }
    head.appendChild(hr);
    viewerEl.appendChild(head);

    // Invariants strip.
    if (st.invariants && st.invariants.length > 0) {
      const strip = el('div', 'inv-strip');
      st.invariants.forEach(inv => {
        const r = el('div', 'inv-row');
        r.appendChild(el('span', 'inv-rule', inv.rule || 'invariant'));
        r.appendChild(el('span', '', inv.message || ''));
        if (inv.detail) r.appendChild(el('span', 'inv-detail', inv.detail));
        strip.appendChild(r);
      });
      viewerEl.appendChild(strip);
    }

    // Toolbar.
    const tools = el('div', 'v-tools');
    const modeSeg = el('div', 'mode-seg');
    const modes = [
      { id: 'side', key: '1', label: 'Side by side', enabled: hasBase || hasAct },
      { id: 'swipe', key: '2', label: 'Swipe', enabled: hasBase && hasAct },
      { id: 'diff', key: '3', label: 'Diff highlight', enabled: hasDiff || isMatched },
      { id: 'onion', key: '4', label: 'Onion skin', enabled: hasBase && hasAct }
    ];
    if (!modes.some(m => m.id === visState.mode && m.enabled)) {
      const firstEnabled = modes.find(m => m.enabled);
      if (firstEnabled) visState.mode = firstEnabled.id;
    }

    const stage = el('div', 'stage');
    const foot = el('div', 'v-foot');
    let dims = { w: 0, h: 0 };

    function computeScale() {
      if (!dims.w || !dims.h) return 1;
      if (visState.zoom !== 'fit') return visState.zoom / 100;
      const availW = Math.max(200, stage.clientWidth - 32);
      const availH = Math.max(160, stage.clientHeight - 32);
      return Math.min(availW / dims.w, availH / dims.h, 1);
    }

    const onionWrap = el('label', 'onion-ctl');
    onionWrap.appendChild(document.createTextNode('Opacity'));
    const onionInput = document.createElement('input');
    onionInput.type = 'range';
    onionInput.min = '0';
    onionInput.max = '100';
    onionInput.value = String(visState.opacity);
    const onionPct = el('span', 'onion-pct', visState.opacity + '%');
    onionWrap.appendChild(onionInput);
    onionWrap.appendChild(onionPct);
    onionInput.addEventListener('input', () => {
      visState.opacity = Number(onionInput.value);
      onionPct.textContent = visState.opacity + '%';
      const box = stage.querySelector('.onion-box');
      if (box) box.style.setProperty('--onion', String(visState.opacity / 100));
    });

    const zoomCtl = el('div', 'zoom-ctl');
    const fitBtn = el('button', 'tool-btn', 'Fit');
    fitBtn.type = 'button';
    fitBtn.addEventListener('click', () => { visState.zoom = 'fit'; paintStage(); });
    const outBtn = el('button', 'tool-btn', '-');
    outBtn.type = 'button';
    outBtn.title = 'Zoom out';
    outBtn.addEventListener('click', () => stepZoom(-1));
    const zoomReadout = el('button', 'tool-btn', '100%');
    zoomReadout.type = 'button';
    zoomReadout.title = 'Toggle Fit / 100% (z)';
    zoomReadout.addEventListener('click', () => {
      visState.zoom = visState.zoom === 'fit' ? 100 : 'fit';
      paintStage();
    });
    const inBtn = el('button', 'tool-btn', '+');
    inBtn.type = 'button';
    inBtn.title = 'Zoom in';
    inBtn.addEventListener('click', () => stepZoom(1));
    zoomCtl.appendChild(fitBtn);
    zoomCtl.appendChild(outBtn);
    zoomCtl.appendChild(zoomReadout);
    zoomCtl.appendChild(inBtn);

    function stepZoom(dir) {
      const cur = visState.zoom === 'fit' ? Math.round(computeScale() * 100) : visState.zoom;
      let idx = ZOOM_STEPS.findIndex(z => z >= cur);
      if (idx < 0) idx = ZOOM_STEPS.length - 1;
      idx = Math.max(0, Math.min(ZOOM_STEPS.length - 1, idx + dir));
      visState.zoom = ZOOM_STEPS[idx];
      paintStage();
    }

    modes.forEach(m => {
      const b = el('button');
      b.type = 'button';
      b.dataset.mode = m.id;
      b.disabled = !m.enabled;
      b.appendChild(el('span', 'kbd', m.key));
      b.appendChild(document.createTextNode(m.label));
      b.addEventListener('click', () => {
        if (!m.enabled) return;
        visState.mode = m.id;
        paintStage();
      });
      modeSeg.appendChild(b);
    });

    tools.appendChild(modeSeg);
    tools.appendChild(onionWrap);
    tools.appendChild(zoomCtl);
    viewerEl.appendChild(tools);
    viewerEl.appendChild(stage);
    viewerEl.appendChild(foot);

    function loadDims(cb) {
      const srcs = [v.baseline_src, v.actual_src, v.diff_src].filter(Boolean);
      if (srcs.length === 0) { cb(); return; }
      let done = 0;
      let maxW = 0, maxH = 0;
      srcs.forEach(src => {
        const im = new Image();
        im.onload = () => {
          if (im.naturalWidth > maxW) maxW = im.naturalWidth;
          if (im.naturalHeight > maxH) maxH = im.naturalHeight;
          if (++done === srcs.length) { dims = { w: maxW, h: maxH }; cb(); }
        };
        im.onerror = () => {
          if (++done === srcs.length) { dims = { w: maxW, h: maxH }; cb(); }
        };
        im.src = src;
      });
    }

    function paintStage() {
      modeSeg.querySelectorAll('button').forEach(b => b.classList.toggle('active', b.dataset.mode === visState.mode));
      onionWrap.style.display = visState.mode === 'onion' ? 'inline-flex' : 'none';
      const scale = computeScale();
      const pct = Math.round(scale * 100);
      const pix = pct > 100;
      fitBtn.classList.toggle('active', visState.zoom === 'fit');
      zoomReadout.textContent = pct + '%';

      stage.textContent = '';
      if (!hasBase && !hasAct && !hasDiff) {
        stage.appendChild(el('div', 'stage-msg', 'No images available for this frame.'));
        updateFoot(pct);
        return;
      }

      const w = dims.w ? Math.round(dims.w * scale) : 0;
      const h = dims.h ? Math.round(dims.h * scale) : 0;

      if (isNew && visState.mode === 'side') {
        const pane = el('div', 'sbs-pane');
        pane.appendChild(el('div', 'pane-label', 'Actual (New)'));
        const img = document.createElement('img');
        img.src = v.actual_src;
        img.alt = 'Actual';
        img.className = 'img-frame' + (pix ? ' pixelated' : '');
        if (w) { img.style.width = w + 'px'; img.style.height = h + 'px'; }
        pane.appendChild(img);
        stage.appendChild(pane);
      } else if (visState.mode === 'side') {
        const grid = el('div', 'sbs-grid');
        const panes = [];
        [{ label: 'Baseline', src: v.baseline_src }, { label: 'Actual', src: v.actual_src }].forEach(info => {
          if (!info.src) return;
          const pane = el('div', 'sbs-pane');
          pane.appendChild(el('div', 'pane-label', info.label));
          const img = document.createElement('img');
          img.src = info.src;
          img.alt = info.label;
          img.className = 'img-frame' + (pix ? ' pixelated' : '');
          if (w) {
            const halfScale = visState.zoom === 'fit' ? Math.min(scale, Math.max(160, (stage.clientWidth - 64) / 2) / dims.w) : scale;
            img.style.width = Math.round(dims.w * halfScale) + 'px';
            img.style.height = Math.round(dims.h * halfScale) + 'px';
          }
          pane.appendChild(img);
          grid.appendChild(pane);
          panes.push(pane);
        });
        if (panes.length === 2) {
          let syncing = false;
          panes.forEach((p, idx) => p.addEventListener('scroll', () => {
            if (syncing) return;
            syncing = true;
            panes[1 - idx].scrollLeft = p.scrollLeft;
            panes[1 - idx].scrollTop = p.scrollTop;
            syncing = false;
          }));
        }
        stage.appendChild(grid);
      } else if (visState.mode === 'swipe' && hasBase && hasAct) {
        const box = el('div', 'swipe-box');
        if (w && h) { box.style.width = w + 'px'; box.style.height = h + 'px'; }
        box.style.setProperty('--split', visState.split + '%');

        const baseImg = document.createElement('img');
        baseImg.src = v.baseline_src;
        baseImg.alt = 'Baseline';
        baseImg.className = 'img-layer' + (pix ? ' pixelated' : '');
        if (w) { baseImg.style.width = w + 'px'; baseImg.style.height = h + 'px'; }
        const actImg = document.createElement('img');
        actImg.src = v.actual_src;
        actImg.alt = 'Actual';
        actImg.className = 'img-layer swipe-actual' + (pix ? ' pixelated' : '');
        if (w) { actImg.style.width = w + 'px'; actImg.style.height = h + 'px'; }

        const leftChip = el('span', 'swipe-chip left', 'Baseline');
        const rightChip = el('span', 'swipe-chip right', 'Actual');

        const divider = el('div', 'swipe-divider');
        divider.setAttribute('role', 'slider');
        divider.setAttribute('tabindex', '0');
        divider.setAttribute('aria-label', 'Swipe comparison divider');
        divider.setAttribute('aria-valuemin', '0');
        divider.setAttribute('aria-valuemax', '100');
        divider.setAttribute('aria-valuenow', String(Math.round(visState.split)));
        divider.appendChild(el('div', 'swipe-line'));
        divider.appendChild(el('div', 'swipe-handle', '‹›'));

        function applySplit(pctVal) {
          visState.split = Math.max(0, Math.min(100, pctVal));
          box.style.setProperty('--split', visState.split + '%');
          divider.setAttribute('aria-valuenow', String(Math.round(visState.split)));
          const boxW = box.clientWidth || w;
          leftChip.style.display = (boxW * visState.split / 100) < 90 ? 'none' : '';
          rightChip.style.display = (boxW * (100 - visState.split) / 100) < 90 ? 'none' : '';
          updateFoot(pct);
        }

        function setFromEvent(ev) {
          const rect = box.getBoundingClientRect();
          if (rect.width <= 0) return;
          applySplit(((ev.clientX - rect.left) / rect.width) * 100);
        }

        box.addEventListener('pointerdown', (ev) => {
          box.setPointerCapture(ev.pointerId);
          setFromEvent(ev);
        });
        box.addEventListener('pointermove', (ev) => {
          if (ev.buttons === 1 || box.hasPointerCapture(ev.pointerId)) setFromEvent(ev);
        });
        divider.addEventListener('keydown', (ev) => {
          const step = ev.shiftKey ? 10 : 1;
          if (ev.key === 'ArrowLeft') { ev.preventDefault(); applySplit(visState.split - step); }
          else if (ev.key === 'ArrowRight') { ev.preventDefault(); applySplit(visState.split + step); }
          else if (ev.key === 'Home') { ev.preventDefault(); applySplit(0); }
          else if (ev.key === 'End') { ev.preventDefault(); applySplit(100); }
        });

        box.appendChild(baseImg);
        box.appendChild(actImg);
        box.appendChild(leftChip);
        box.appendChild(rightChip);
        box.appendChild(divider);
        stage.appendChild(box);
        applySplit(visState.split);
      } else if (visState.mode === 'diff') {
        if (hasDiff) {
          const img = document.createElement('img');
          img.src = v.diff_src;
          img.alt = 'Diff highlight';
          img.className = 'img-frame' + (pix ? ' pixelated' : '');
          if (w) { img.style.width = w + 'px'; img.style.height = h + 'px'; }
          stage.appendChild(img);
        } else {
          stage.appendChild(el('div', 'stage-msg', isMatched ? 'No pixel differences.' : 'No diff image available.'));
        }
      } else if (visState.mode === 'onion' && hasBase && hasAct) {
        const box = el('div', 'onion-box');
        if (w && h) { box.style.width = w + 'px'; box.style.height = h + 'px'; }
        box.style.setProperty('--onion', String(visState.opacity / 100));
        const baseImg = document.createElement('img');
        baseImg.src = v.baseline_src;
        baseImg.alt = 'Baseline';
        baseImg.className = 'img-layer' + (pix ? ' pixelated' : '');
        if (w) { baseImg.style.width = w + 'px'; baseImg.style.height = h + 'px'; }
        const actImg = document.createElement('img');
        actImg.src = v.actual_src;
        actImg.alt = 'Actual';
        actImg.className = 'img-layer onion-actual' + (pix ? ' pixelated' : '');
        if (w) { actImg.style.width = w + 'px'; actImg.style.height = h + 'px'; }
        box.appendChild(baseImg);
        box.appendChild(actImg);
        stage.appendChild(box);
      }

      updateFoot(pct);
    }

    function updateFoot(pct) {
      foot.textContent = '';
      const left = [];
      if (dims.w && dims.h) left.push(dims.w + '×' + dims.h + 'px');
      left.push('zoom ' + pct + '%');
      if (visState.mode === 'swipe') left.push('split ' + Math.round(visState.split) + '%');
      if (visState.mode === 'onion') left.push('opacity ' + visState.opacity + '%');
      foot.appendChild(el('span', '', left.join(' · ')));
      foot.appendChild(el('span', '', fmtDur(st.duration_ms)));
    }

    // Expose live mode switch hook for keyboard shortcuts.
    window.__rigSwitchMode = function(id) {
      const m = modes.find(x => x.id === id);
      if (m && m.enabled) { visState.mode = id; paintStage(); }
    };
    window.__rigToggleZoom = function() {
      visState.zoom = visState.zoom === 'fit' ? 100 : 'fit';
      paintStage();
    };

    loadDims(paintStage);
  }

  document.addEventListener('keydown', function(e){
    const tag = (e.target && e.target.tagName) ? e.target.tagName.toLowerCase() : '';
    if (e.key === 'Escape' && tag === 'input') {
      searchInput.blur();
      return;
    }
    if (tag === 'input' || tag === 'textarea' || tag === 'select' || e.metaKey || e.ctrlKey || e.altKey) {
      return;
    }
    if (e.key === '/') {
      e.preventDefault();
      searchInput.focus();
      return;
    }
    if (e.key === 'j' || e.key === 'k') {
      if (!flatVisible.length) return;
      e.preventDefault();
      const idx = flatVisible.findIndex(x => x.key === selectedKey);
      let next = idx < 0 ? 0 : idx + (e.key === 'j' ? 1 : -1);
      if (next < 0) next = 0;
      if (next >= flatVisible.length) next = flatVisible.length - 1;
      const chosen = flatVisible[next];
      selectItem(chosen.key, chosen.flow, chosen.step, true);
      return;
    }
    if (e.key === '1' && window.__rigSwitchMode) { window.__rigSwitchMode('side'); }
    else if (e.key === '2' && window.__rigSwitchMode) { window.__rigSwitchMode('swipe'); }
    else if (e.key === '3' && window.__rigSwitchMode) { window.__rigSwitchMode('diff'); }
    else if (e.key === '4' && window.__rigSwitchMode) { window.__rigSwitchMode('onion'); }
    else if (e.key === 'z' && window.__rigToggleZoom) { window.__rigToggleZoom(); }
  });

  renderList();
})();
</script>
</body>
</html>
`))
