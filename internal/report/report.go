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

// Options controls HTML trace report generation.
type Options struct {
	EmbedImages bool
	// MaxEmbedBytes overrides DefaultMaxEmbedBytes when > 0.
	MaxEmbedBytes int64
	// MaxSingleImageBytes overrides DefaultMaxSingleImageBytes when > 0.
	MaxSingleImageBytes int64
}

// Generate reads trace.json from tracePathOrDir and writes a self-contained,
// zero-CDN HTML trace viewer to outHTMLPath with small PNG screenshots embedded.
func Generate(tracePathOrDir string, outHTMLPath string) error {
	return GenerateWithOptions(tracePathOrDir, outHTMLPath, Options{EmbedImages: true})
}

// GenerateWithOptions reads trace.json and writes the HTML trace viewer using opts.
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

	htmlDir := filepath.Dir(outHTMLPath)
	var embeddedBytes int64
	payload := buildViewTrace(tr, baseDir, htmlDir, opts.EmbedImages, maxTotal, maxSingle, &embeddedBytes)

	jsonBytes, err := marshalSafeJSON(payload)
	if err != nil {
		return fmt.Errorf("marshal trace payload: %w", err)
	}

	var buf bytes.Buffer
	data := struct {
		Title     string
		TraceJSON template.JS
	}{
		Title:     "rig trace report",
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
	HTTP       *runner.HTTPTrace       `json:"http,omitempty"`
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

func buildViewTrace(tr *runner.Trace, baseDir, htmlDir string, embedImages bool, maxTotal, maxSingle int64, embeddedBytes *int64) viewTrace {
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
				HTTP:       st.HTTP,
				Assertions: st.Assertions,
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
					BaselineSrc:    resolveImageSrc(st.Visual.BaselinePath, baseDir, htmlDir, embedImages, maxTotal, maxSingle, embeddedBytes),
					ActualSrc:      resolveImageSrc(st.Visual.ActualPath, baseDir, htmlDir, embedImages, maxTotal, maxSingle, embeddedBytes),
					DiffSrc:        resolveImageSrc(st.Visual.DiffPath, baseDir, htmlDir, embedImages, maxTotal, maxSingle, embeddedBytes),
				}
				vs.Visual = vv
			}
			vf.Steps = append(vf.Steps, vs)
		}
		vt.Flows = append(vt.Flows, vf)
	}
	return vt
}

func resolveImageSrc(imgPath, baseDir, htmlDir string, embed bool, maxTotal, maxSingle int64, embeddedBytes *int64) string {
	p := strings.TrimSpace(imgPath)
	if p == "" {
		return ""
	}
	resolved := p
	if !filepath.IsAbs(resolved) {
		if _, err := os.Stat(resolved); err != nil && baseDir != "" {
			alt := filepath.Join(baseDir, resolved)
			if _, altErr := os.Stat(alt); altErr == nil {
				resolved = alt
			}
		}
	}
	info, err := os.Stat(resolved)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return ""
	}
	if embed && info.Size() <= maxSingle && embeddedBytes != nil && *embeddedBytes+info.Size() <= maxTotal {
		data, err := os.ReadFile(resolved)
		if err == nil && len(data) > 0 {
			*embeddedBytes += int64(len(data))
			return "data:image/png;base64," + base64.StdEncoding.EncodeToString(data)
		}
	}
	absHTML, err1 := filepath.Abs(htmlDir)
	absImg, err2 := filepath.Abs(resolved)
	if err1 == nil && err2 == nil {
		if rel, err := filepath.Rel(absHTML, absImg); err == nil {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(resolved)
}

var reportTmpl = template.Must(template.New("report").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}}</title>
<style>
  :root {
    --bg: #F6F7F9;
    --surface: #FFFFFF;
    --raised: #F0F2F5;
    --border: #E2E5EB;
    --border-strong: #CBD0D9;
    --text: #14171D;
    --text-2: #4B5260;
    --text-3: #6D7585;
    --pass: #0E7A53;
    --pass-bg: #E6F6EF;
    --fail: #C0263F;
    --fail-bg: #FDECEF;
    --skip: #805B00;
    --skip-bg: #FDF4DB;
    --accent: #2563EB;
    --accent-bg: #EAF1FF;
    --mono: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, "Liberation Mono", monospace;
    --sans: ui-sans-serif, -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
  }
  @media (prefers-color-scheme: dark) {
    :root:not([data-theme="light"]) {
      --bg: #0E0F12;
      --surface: #16181D;
      --raised: #1F2229;
      --border: #262A33;
      --border-strong: #3A404D;
      --text: #F3F4F6;
      --text-2: #A6ADBB;
      --text-3: #7E8696;
      --pass: #34D399;
      --pass-bg: #10291F;
      --fail: #FB7185;
      --fail-bg: #351820;
      --skip: #F0C050;
      --skip-bg: #2E2510;
      --accent: #60A5FA;
      --accent-bg: #15253D;
    }
  }
  :root[data-theme="dark"] {
    --bg: #0E0F12;
    --surface: #16181D;
    --raised: #1F2229;
    --border: #262A33;
    --border-strong: #3A404D;
    --text: #F3F4F6;
    --text-2: #A6ADBB;
    --text-3: #7E8696;
    --pass: #34D399;
    --pass-bg: #10291F;
    --fail: #FB7185;
    --fail-bg: #351820;
    --skip: #F0C050;
    --skip-bg: #2E2510;
    --accent: #60A5FA;
    --accent-bg: #15253D;
  }
  * { box-sizing: border-box; }
  html, body { height: 100%; margin: 0; }
  body {
    background: var(--bg);
    color: var(--text);
    font-family: var(--sans);
    font-size: 13px;
    line-height: 1.45;
    display: flex;
    flex-direction: column;
    -webkit-font-smoothing: antialiased;
  }
  button, input, select { font: inherit; color: inherit; }

  /* Summary bar */
  .topbar {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    padding: 12px 18px;
    background: var(--surface);
    border-bottom: 1px solid var(--border);
  }
  .brand {
    display: flex;
    align-items: center;
    gap: 10px;
    font-weight: 650;
    font-size: 15px;
    letter-spacing: -0.02em;
  }
  .brand-tag {
    font-family: var(--mono);
    font-size: 11px;
    font-weight: 500;
    color: var(--text-3);
    background: var(--raised);
    border: 1px solid var(--border);
    border-radius: 6px;
    padding: 1px 6px;
  }
  .summary-stats {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 10px;
    font-variant-numeric: tabular-nums;
  }
  .stat {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    padding: 4px 10px;
    border-radius: 999px;
    background: var(--raised);
    border: 1px solid var(--border);
    font-size: 12px;
    color: var(--text-2);
  }
  .stat b { color: var(--text); font-weight: 600; }
  .stat.pass { background: var(--pass-bg); border-color: transparent; color: var(--pass); }
  .stat.pass b { color: var(--pass); }
  .stat.fail { background: var(--fail-bg); border-color: transparent; color: var(--fail); }
  .stat.fail b { color: var(--fail); }
  .stat.warn { background: var(--skip-bg); border-color: transparent; color: var(--skip); }
  .stat.warn b { color: var(--skip); }
  .theme-btn {
    border: 1px solid var(--border);
    background: var(--surface);
    color: var(--text-2);
    border-radius: 8px;
    padding: 5px 10px;
    cursor: pointer;
    font-size: 12px;
  }
  .theme-btn:hover { background: var(--raised); color: var(--text); }

  /* Filter bar */
  .filterbar {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 10px;
    padding: 9px 18px;
    background: var(--surface);
    border-bottom: 1px solid var(--border);
  }
  .segmented {
    display: inline-flex;
    border: 1px solid var(--border);
    border-radius: 8px;
    overflow: hidden;
    background: var(--raised);
  }
  .segmented button {
    border: 0;
    background: transparent;
    padding: 5px 11px;
    font-size: 12px;
    color: var(--text-2);
    cursor: pointer;
  }
  .segmented button.active {
    background: var(--surface);
    color: var(--text);
    font-weight: 600;
  }
  .search-input, .actor-select {
    background: var(--bg);
    border: 1px solid var(--border);
    border-radius: 8px;
    padding: 5px 10px;
    font-size: 12px;
  }
  .search-input { min-width: 220px; flex: 1 1 220px; max-width: 420px; }
  .kbd-hint {
    margin-left: auto;
    font-size: 11px;
    color: var(--text-3);
    font-family: var(--mono);
  }
  kbd {
    border: 1px solid var(--border-strong);
    border-radius: 4px;
    padding: 1px 5px;
    background: var(--raised);
    font-size: 10px;
  }

  /* Main split layout */
  .layout {
    flex: 1 1 auto;
    min-height: 0;
    display: grid;
    grid-template-columns: 360px minmax(0, 1fr);
  }
  @media (max-width: 900px) {
    .layout { grid-template-columns: 1fr; grid-template-rows: 320px minmax(0, 1fr); }
    .kbd-hint { display: none; }
  }
  .sidebar {
    background: var(--surface);
    border-right: 1px solid var(--border);
    overflow-y: auto;
    padding: 10px;
  }
  .flow-group {
    border: 1px solid var(--border);
    border-radius: 10px;
    margin-bottom: 10px;
    overflow: hidden;
    background: var(--surface);
  }
  .flow-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    padding: 8px 10px;
    background: var(--raised);
    border-bottom: 1px solid var(--border);
    font-size: 12px;
  }
  .flow-title {
    font-family: var(--mono);
    font-weight: 600;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .flow-meta {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-shrink: 0;
    color: var(--text-3);
    font-variant-numeric: tabular-nums;
    font-size: 11px;
  }
  .step-row {
    width: 100%;
    border: 0;
    border-bottom: 1px solid var(--border);
    background: transparent;
    padding: 7px 10px;
    display: flex;
    align-items: center;
    gap: 8px;
    text-align: left;
    cursor: pointer;
    font-size: 12px;
  }
  .step-row:last-child { border-bottom: 0; }
  .step-row:hover { background: var(--raised); }
  .step-row.selected {
    background: var(--accent-bg);
    box-shadow: inset 3px 0 0 var(--accent);
  }
  .step-idx {
    font-family: var(--mono);
    font-size: 11px;
    color: var(--text-3);
    width: 20px;
    flex-shrink: 0;
    font-variant-numeric: tabular-nums;
  }
  .step-verb {
    font-family: var(--mono);
    font-size: 11px;
    color: var(--text-2);
    flex: 1 1 auto;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .step-dur {
    font-family: var(--mono);
    font-size: 11px;
    color: var(--text-3);
    flex-shrink: 0;
    font-variant-numeric: tabular-nums;
  }
  .badge {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    font-size: 10px;
    font-weight: 700;
    text-transform: uppercase;
    letter-spacing: 0.04em;
    border-radius: 999px;
    padding: 2px 7px;
    flex-shrink: 0;
  }
  .badge.pass { background: var(--pass-bg); color: var(--pass); }
  .badge.fail { background: var(--fail-bg); color: var(--fail); }
  .badge.skip { background: var(--skip-bg); color: var(--skip); }
  .badge.changed { background: var(--fail-bg); color: var(--fail); }
  .badge.new { background: var(--skip-bg); color: var(--skip); }
  .badge.match { background: var(--pass-bg); color: var(--pass); }

  /* Detail pane */
  .detail {
    overflow-y: auto;
    padding: 20px 24px 40px;
  }
  .empty-state {
    padding: 48px 24px;
    text-align: center;
    color: var(--text-3);
  }
  .detail-head {
    display: flex;
    flex-wrap: wrap;
    align-items: flex-start;
    justify-content: space-between;
    gap: 12px;
    padding-bottom: 14px;
    margin-bottom: 16px;
    border-bottom: 1px solid var(--border);
  }
  .detail-title {
    margin: 0;
    font-family: var(--mono);
    font-size: 17px;
    font-weight: 650;
  }
  .detail-sub {
    margin-top: 4px;
    font-size: 12px;
    color: var(--text-3);
    font-family: var(--mono);
  }
  .kv-grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(180px, 1fr));
    gap: 10px;
    margin-bottom: 16px;
  }
  .kv {
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: 10px;
    padding: 10px 12px;
  }
  .kv-label { font-size: 11px; color: var(--text-3); margin-bottom: 3px; }
  .kv-value {
    font-family: var(--mono);
    font-size: 12px;
    word-break: break-all;
  }
  .callout-error {
    background: var(--fail-bg);
    border: 1px solid color-mix(in srgb, var(--fail) 35%, transparent);
    color: var(--fail);
    border-radius: 10px;
    padding: 12px 14px;
    margin-bottom: 16px;
    font-family: var(--mono);
    font-size: 12px;
    white-space: pre-wrap;
    word-break: break-word;
  }
  .section {
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: 10px;
    margin-bottom: 14px;
    overflow: hidden;
  }
  .section-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 9px 14px;
    background: var(--raised);
    border-bottom: 1px solid var(--border);
    font-weight: 600;
    font-size: 12px;
  }
  .section-body { padding: 12px 14px; }
  details.block {
    border: 1px solid var(--border);
    border-radius: 8px;
    margin-bottom: 10px;
    overflow: hidden;
  }
  details.block:last-child { margin-bottom: 0; }
  details.block summary {
    padding: 7px 10px;
    background: var(--raised);
    cursor: pointer;
    font-size: 12px;
    font-weight: 600;
    list-style-position: inside;
  }
  pre.code {
    margin: 0;
    padding: 10px 12px;
    font-family: var(--mono);
    font-size: 11.5px;
    line-height: 1.5;
    background: var(--bg);
    color: var(--text);
    overflow-x: auto;
    white-space: pre-wrap;
    word-break: break-word;
  }
  table.hdrs {
    width: 100%;
    border-collapse: collapse;
    font-family: var(--mono);
    font-size: 11.5px;
  }
  table.hdrs td {
    padding: 5px 10px;
    border-bottom: 1px solid var(--border);
    vertical-align: top;
    word-break: break-all;
  }
  table.hdrs tr:last-child td { border-bottom: 0; }
  table.hdrs td.hk { color: var(--text-3); width: 200px; }

  .list-item {
    display: flex;
    align-items: flex-start;
    gap: 8px;
    padding: 6px 0;
    border-bottom: 1px solid var(--border);
    font-family: var(--mono);
    font-size: 12px;
  }
  .list-item:last-child { border-bottom: 0; }

  /* Visual comparison tabs */
  .tabs {
    display: flex;
    gap: 6px;
    padding: 10px 14px 0;
    border-bottom: 1px solid var(--border);
  }
  .tab {
    border: 1px solid transparent;
    border-bottom: 0;
    background: transparent;
    color: var(--text-2);
    padding: 6px 12px;
    border-radius: 8px 8px 0 0;
    cursor: pointer;
    font-size: 12px;
  }
  .tab.active {
    background: var(--bg);
    border-color: var(--border);
    color: var(--text);
    font-weight: 600;
    position: relative;
    top: 1px;
  }
  .vis-stage {
    padding: 14px;
    background: var(--bg);
    text-align: center;
  }
  .vis-stage img {
    max-width: 100%;
    height: auto;
    border: 1px solid var(--border);
    border-radius: 6px;
    background: var(--surface);
  }
  .vis-placeholder {
    padding: 36px 16px;
    color: var(--text-3);
    font-size: 12px;
  }
</style>
</head>
<body>
  <header class="topbar">
    <div class="brand">
      <span>rig trace report</span>
      <span class="brand-tag" id="generated-at"></span>
    </div>
    <div class="summary-stats" id="summary-stats"></div>
    <button type="button" class="theme-btn" id="theme-toggle" title="Toggle light/dark theme">Theme</button>
  </header>

  <div class="filterbar">
    <div class="segmented" role="group" aria-label="Status filter">
      <button type="button" data-filter="all" class="active">All</button>
      <button type="button" data-filter="fail">Failed</button>
      <button type="button" data-filter="pass">Passed</button>
    </div>
    <input type="search" id="search-input" class="search-input" placeholder="Search flows, verbs, targets, errors...">
    <select id="actor-filter" class="actor-select" aria-label="Actor filter">
      <option value="">All actors</option>
    </select>
    <span class="kbd-hint"><kbd>j</kbd>/<kbd>k</kbd> step &nbsp; <kbd>f</kbd> failed only</span>
  </div>

  <div class="layout">
    <aside class="sidebar" id="sidebar" aria-label="Flows and steps"></aside>
    <main class="detail" id="detail"></main>
  </div>

<script>
(function(){
  const TRACE = {{.TraceJSON}};
  const root = document.documentElement;
  const themeBtn = document.getElementById('theme-toggle');
  const savedTheme = (function(){ try { return localStorage.getItem('rig-report-theme'); } catch (_) { return null; } })();
  if (savedTheme === 'light' || savedTheme === 'dark') {
    root.setAttribute('data-theme', savedTheme);
  }
  function updateThemeLabel() {
    const cur = root.getAttribute('data-theme');
    themeBtn.textContent = cur === 'dark' ? 'Dark' : cur === 'light' ? 'Light' : 'Auto';
  }
  updateThemeLabel();
  themeBtn.addEventListener('click', function(){
    const cur = root.getAttribute('data-theme');
    const prefersDark = window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches;
    const next = cur ? (cur === 'dark' ? 'light' : 'dark') : (prefersDark ? 'light' : 'dark');
    root.setAttribute('data-theme', next);
    try { localStorage.setItem('rig-report-theme', next); } catch (_) {}
    updateThemeLabel();
  });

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
  function makeStat(label, value, cls) {
    const s = el('span', 'stat' + (cls ? ' ' + cls : ''));
    s.appendChild(document.createTextNode(label + ' '));
    s.appendChild(el('b', '', value));
    return s;
  }

  document.getElementById('generated-at').textContent = TRACE.generated_at || '';
  const stats = document.getElementById('summary-stats');
  stats.appendChild(makeStat('flows', TRACE.total_flows || 0, ''));
  stats.appendChild(makeStat('passed', TRACE.passed || 0, 'pass'));
  stats.appendChild(makeStat('failed', TRACE.failed || 0, (TRACE.failed || 0) > 0 ? 'fail' : ''));
  stats.appendChild(makeStat('invariants', TRACE.total_invariants || 0, (TRACE.total_invariants || 0) > 0 ? 'warn' : ''));
  stats.appendChild(makeStat('duration', fmtDur(TRACE.duration_ms || 0), ''));

  const flows = Array.isArray(TRACE.flows) ? TRACE.flows : [];
  const actorSelect = document.getElementById('actor-filter');
  const actors = Array.from(new Set(flows.map(f => f.actor).filter(Boolean))).sort();
  actors.forEach(a => {
    const o = el('option', '', a);
    o.value = a;
    actorSelect.appendChild(o);
  });

  let statusFilter = 'all';
  let searchQuery = '';
  let actorFilter = '';
  let flatVisible = [];
  let selectedKey = null;
  let activeVisTab = 'actual';

  const filterBtns = Array.from(document.querySelectorAll('.segmented button[data-filter]'));
  const searchInput = document.getElementById('search-input');
  const sidebar = document.getElementById('sidebar');
  const detail = document.getElementById('detail');

  function setStatusFilter(f) {
    statusFilter = f;
    filterBtns.forEach(b => b.classList.toggle('active', b.dataset.filter === f));
    render();
  }
  filterBtns.forEach(b => b.addEventListener('click', () => setStatusFilter(b.dataset.filter)));
  searchInput.addEventListener('input', () => {
    searchQuery = searchInput.value.trim().toLowerCase();
    render();
  });
  actorSelect.addEventListener('change', () => {
    actorFilter = actorSelect.value;
    render();
  });

  function stepMatches(fl, st) {
    if (actorFilter && fl.actor !== actorFilter) return false;
    if (statusFilter === 'fail' && st.status !== 'fail') return false;
    if (statusFilter === 'pass' && st.status !== 'pass') return false;
    if (!searchQuery) return true;
    const hay = [
      fl.flow_id, fl.actor, st.name, st.verb, st.target, st.error,
      st.http && st.http.url, st.http && st.http.method
    ].filter(Boolean).join(' ').toLowerCase();
    return hay.includes(searchQuery);
  }

  function render() {
    sidebar.textContent = '';
    flatVisible = [];

    flows.forEach((fl, fi) => {
      if (actorFilter && fl.actor !== actorFilter) return;
      const steps = (fl.steps || []).filter(st => stepMatches(fl, st));
      const flowMatchesQuery = !searchQuery || [fl.flow_id, fl.actor, fl.error].filter(Boolean).join(' ').toLowerCase().includes(searchQuery);
      const flowMatchesStatus = statusFilter === 'all' || fl.status === statusFilter;
      if (steps.length === 0 && !(flowMatchesQuery && flowMatchesStatus && (fl.steps || []).length === 0)) {
        return;
      }

      const group = el('div', 'flow-group');
      const head = el('div', 'flow-head');
      head.appendChild(el('span', 'flow-title', fl.flow_id + (fl.actor ? ' · ' + fl.actor : '')));
      const meta = el('div', 'flow-meta');
      meta.appendChild(el('span', '', fmtDur(fl.duration_ms)));
      meta.appendChild(el('span', 'badge ' + (fl.status || 'skip'), fl.status || 'skip'));
      head.appendChild(meta);
      group.appendChild(head);

      steps.forEach(st => {
        const key = fi + ':' + st.index;
        flatVisible.push({ key, flow: fl, step: st });
        const row = el('button', 'step-row');
        row.type = 'button';
        row.dataset.key = key;
        row.appendChild(el('span', 'step-idx', '#' + st.index));
        const label = st.name ? (st.verb + ' · ' + st.name) : st.verb;
        row.appendChild(el('span', 'step-verb', label));
        row.appendChild(el('span', 'step-dur', fmtDur(st.duration_ms)));
        row.appendChild(el('span', 'badge ' + (st.status || 'skip'), st.status || 'skip'));
        row.addEventListener('click', () => {
          selectedKey = key;
          updateSelectionUI();
          renderDetail(fl, st);
        });
        group.appendChild(row);
      });

      sidebar.appendChild(group);
    });

    if (flatVisible.length === 0) {
      sidebar.appendChild(el('div', 'empty-state', 'No matching steps.'));
      detail.textContent = '';
      detail.appendChild(el('div', 'empty-state', 'Adjust filters or search query to inspect trace steps.'));
      return;
    }

    const found = flatVisible.find(item => item.key === selectedKey);
    const chosen = found || flatVisible.find(item => item.step.status === 'fail') || flatVisible[0];
    selectedKey = chosen.key;
    updateSelectionUI();
    renderDetail(chosen.flow, chosen.step);
  }

  function updateSelectionUI() {
    sidebar.querySelectorAll('.step-row').forEach(btn => {
      const active = btn.dataset.key === selectedKey;
      btn.classList.toggle('selected', active);
      if (active && btn.scrollIntoView) btn.scrollIntoView({ block: 'nearest' });
    });
  }

  function makeKV(label, value) {
    const kv = el('div', 'kv');
    kv.appendChild(el('div', 'kv-label', label));
    kv.appendChild(el('div', 'kv-value', value || '—'));
    return kv;
  }

  function makeHeadersBlock(title, headers) {
    const d = el('details', 'block');
    d.open = false;
    const keys = headers ? Object.keys(headers).sort() : [];
    d.appendChild(el('summary', '', title + ' (' + keys.length + ')'));
    if (keys.length === 0) {
      d.appendChild(el('pre', 'code', '(none)'));
      return d;
    }
    const tbl = el('table', 'hdrs');
    keys.forEach(k => {
      const tr = el('tr');
      tr.appendChild(el('td', 'hk', k));
      tr.appendChild(el('td', '', headers[k]));
      tbl.appendChild(tr);
    });
    d.appendChild(tbl);
    return d;
  }

  function makeBodyBlock(title, body, defaultOpen) {
    const d = el('details', 'block');
    d.open = !!defaultOpen;
    d.appendChild(el('summary', '', title));
    let formatted = body || '';
    if (formatted) {
      try { formatted = JSON.stringify(JSON.parse(formatted), null, 2); } catch (_) {}
    } else {
      formatted = '(empty)';
    }
    d.appendChild(el('pre', 'code', formatted));
    return d;
  }

  function renderDetail(fl, st) {
    detail.textContent = '';

    const head = el('div', 'detail-head');
    const left = el('div');
    left.appendChild(el('h1', 'detail-title', st.verb + (st.name ? ' — ' + st.name : '')));
    left.appendChild(el('div', 'detail-sub', fl.flow_id + ' · actor=' + (fl.actor || 'default') + ' · step #' + st.index));
    head.appendChild(left);
    head.appendChild(el('span', 'badge ' + (st.status || 'skip'), st.status || 'skip'));
    detail.appendChild(head);

    const grid = el('div', 'kv-grid');
    grid.appendChild(makeKV('Verb', st.verb));
    grid.appendChild(makeKV('Target', st.target));
    grid.appendChild(makeKV('Duration', fmtDur(st.duration_ms)));
    grid.appendChild(makeKV('Actor', fl.actor));
    detail.appendChild(grid);

    if (st.error) {
      detail.appendChild(el('div', 'callout-error', st.error));
    }

    if (st.http) {
      const sec = el('section', 'section');
      const sh = el('div', 'section-head');
      sh.appendChild(el('span', '', 'HTTP ' + (st.http.method || '') + ' ' + (st.http.url || '')));
      sh.appendChild(el('span', 'badge ' + ((st.http.status >= 400) ? 'fail' : 'pass'), 'HTTP ' + (st.http.status || 0)));
      sec.appendChild(sh);
      const sb = el('div', 'section-body');
      sb.appendChild(makeHeadersBlock('Request Headers', st.http.req_headers));
      sb.appendChild(makeBodyBlock('Request Body', st.http.req_body, false));
      sb.appendChild(makeHeadersBlock('Response Headers', st.http.resp_headers));
      sb.appendChild(makeBodyBlock('Response Body', st.http.resp_body, true));
      sec.appendChild(sb);
      detail.appendChild(sec);
    }

    if (st.assertions && st.assertions.length > 0) {
      const sec = el('section', 'section');
      sec.appendChild(el('div', 'section-head', 'Assertions (' + st.assertions.length + ')'));
      const sb = el('div', 'section-body');
      st.assertions.forEach(a => {
        const item = el('div', 'list-item');
        item.appendChild(el('span', 'badge ' + (a.passed ? 'pass' : 'fail'), a.passed ? 'pass' : 'fail'));
        item.appendChild(el('span', '', a.label + (a.detail ? ': ' + a.detail : '')));
        sb.appendChild(item);
      });
      sec.appendChild(sb);
      detail.appendChild(sec);
    }

    if (st.invariants && st.invariants.length > 0) {
      const sec = el('section', 'section');
      sec.appendChild(el('div', 'section-head', 'Invariants (' + st.invariants.length + ')'));
      const sb = el('div', 'section-body');
      st.invariants.forEach(inv => {
        const item = el('div', 'list-item');
        item.appendChild(el('span', 'badge fail', inv.rule || 'invariant'));
        item.appendChild(el('span', '', (inv.message || '') + (inv.detail ? ' — ' + inv.detail : '')));
        sb.appendChild(item);
      });
      sec.appendChild(sb);
      detail.appendChild(sec);
    }

    if (st.visual) {
      const v = st.visual;
      const sec = el('section', 'section');
      const sh = el('div', 'section-head');
      sh.appendChild(el('span', '', 'Visual Comparison' + (v.state ? ' — ' + v.state : '')));
      if (v.status) {
        const pct = v.changed_percent ? ' (' + v.changed_percent.toFixed(2) + '%)' : '';
        sh.appendChild(el('span', 'badge ' + v.status, v.status + pct));
      }
      sec.appendChild(sh);

      const tabs = el('div', 'tabs');
      const stage = el('div', 'vis-stage');
      const entries = [
        { id: 'baseline', label: 'Baseline', src: v.baseline_src },
        { id: 'actual', label: 'Actual', src: v.actual_src },
        { id: 'diff', label: 'Diff', src: v.diff_src }
      ];
      if (!entries.some(e => e.id === activeVisTab && e.src)) {
        const firstWithSrc = entries.find(e => e.src);
        if (firstWithSrc) activeVisTab = firstWithSrc.id;
      }

      function renderStage() {
        stage.textContent = '';
        const chosen = entries.find(e => e.id === activeVisTab) || entries[1];
        if (chosen.src) {
          const img = document.createElement('img');
          img.src = chosen.src;
          img.alt = chosen.label;
          stage.appendChild(img);
        } else {
          stage.appendChild(el('div', 'vis-placeholder', 'No ' + chosen.label.toLowerCase() + ' image available.'));
        }
        tabs.querySelectorAll('.tab').forEach(tb => {
          tb.classList.toggle('active', tb.dataset.tab === chosen.id);
        });
      }

      entries.forEach(e => {
        const tb = el('button', 'tab', e.label);
        tb.type = 'button';
        tb.dataset.tab = e.id;
        tb.addEventListener('click', () => {
          activeVisTab = e.id;
          renderStage();
        });
        tabs.appendChild(tb);
      });
      sec.appendChild(tabs);
      sec.appendChild(stage);
      renderStage();
      detail.appendChild(sec);
    }
  }

  document.addEventListener('keydown', function(e){
    const tag = (e.target && e.target.tagName) ? e.target.tagName.toLowerCase() : '';
    if (tag === 'input' || tag === 'textarea' || tag === 'select' || e.metaKey || e.ctrlKey || e.altKey) {
      return;
    }
    if (e.key === 'f') {
      e.preventDefault();
      setStatusFilter(statusFilter === 'fail' ? 'all' : 'fail');
      return;
    }
    if (e.key === 'j' || e.key === 'k') {
      if (!flatVisible.length) return;
      e.preventDefault();
      const idx = flatVisible.findIndex(item => item.key === selectedKey);
      let next = idx < 0 ? 0 : idx + (e.key === 'j' ? 1 : -1);
      if (next < 0) next = 0;
      if (next >= flatVisible.length) next = flatVisible.length - 1;
      const chosen = flatVisible[next];
      selectedKey = chosen.key;
      updateSelectionUI();
      renderDetail(chosen.flow, chosen.step);
    }
  });

  render();
})();
</script>
</body>
</html>
`))
