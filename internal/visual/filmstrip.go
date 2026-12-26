package visual

import (
	"encoding/base64"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
)

// GenerateFilmstrip writes a self-contained single-file HTML Diff Filmstrip
// (.rig/out/diff.html) displaying only changed/new frames or frames with invariant
// failures side-by-side (baseline | actual | diff) using inlined base64 PNGs.
func GenerateFilmstrip(rep *RunReport) (string, error) {
	outDir := rep.OutDir
	if outDir == "" {
		outDir = DefaultOutDir
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", err
	}
	outPath := filepath.Join(outDir, "diff.html")

	var flagged []FrameResult
	for _, f := range rep.Frames {
		if f.Status != "match" || len(f.Invariants) > 0 {
			flagged = append(flagged, f)
		}
	}

	var b strings.Builder
	b.WriteString(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>rig diff filmstrip</title>
<style>
  :root {
    --bg: #0f1115;
    --surface: #171a21;
    --border: #2a2f3a;
    --text: #e6e9ef;
    --muted: #9aa3b2;
    --ok: #3fb950;
    --warn: #d29922;
    --fail: #f85149;
    --accent: #ff00b4;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    padding: 24px;
    background: var(--bg);
    color: var(--text);
    font-family: ui-sans-serif, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
    line-height: 1.45;
  }
  header {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    justify-content: space-between;
    gap: 12px;
    padding-bottom: 16px;
    margin-bottom: 24px;
    border-bottom: 1px solid var(--border);
  }
  h1 { margin: 0; font-size: 20px; font-weight: 650; letter-spacing: -0.02em; }
  .stats { display: flex; gap: 14px; font-size: 13px; color: var(--muted); font-variant-numeric: tabular-nums; }
  .stats b { color: var(--text); }
  .empty {
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: 10px;
    padding: 40px 24px;
    text-align: center;
    color: var(--ok);
    font-size: 15px;
    font-weight: 500;
  }
  .frame {
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: 10px;
    margin-bottom: 20px;
    overflow: hidden;
  }
  .frame-head {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 12px 16px;
    border-bottom: 1px solid var(--border);
  }
  .frame-title { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 13px; font-weight: 600; }
  .badges { display: flex; gap: 8px; align-items: center; }
  .badge {
    font-size: 11px;
    font-weight: 600;
    padding: 2px 8px;
    border-radius: 999px;
    text-transform: uppercase;
    letter-spacing: 0.04em;
    font-variant-numeric: tabular-nums;
  }
  .b-changed { background: rgba(255,0,180,0.18); color: #ff6ad5; border: 1px solid rgba(255,0,180,0.45); }
  .b-new { background: rgba(210,153,34,0.18); color: #f0c050; border: 1px solid rgba(210,153,34,0.45); }
  .b-error, .b-inv { background: rgba(248,81,73,0.18); color: #ff8b85; border: 1px solid rgba(248,81,73,0.45); }
  .b-match { background: rgba(63,185,80,0.18); color: #7ee787; border: 1px solid rgba(63,185,80,0.45); }
  .grid {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 12px;
    padding: 14px 16px;
  }
  @media (max-width: 900px) { .grid { grid-template-columns: 1fr; } }
  .pane {
    background: #0b0d11;
    border: 1px solid var(--border);
    border-radius: 6px;
    padding: 8px;
  }
  .pane-label { font-size: 11px; color: var(--muted); text-transform: uppercase; letter-spacing: 0.05em; margin-bottom: 6px; }
  .pane img { width: 100%; height: auto; display: block; border-radius: 4px; }
  .placeholder {
    padding: 36px 12px;
    text-align: center;
    color: var(--muted);
    font-size: 12px;
  }
  .invariants {
    padding: 10px 16px 14px;
    border-top: 1px solid var(--border);
    background: rgba(248,81,73,0.06);
  }
  .inv-item {
    font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
    font-size: 12px;
    color: #ffb4ae;
    margin: 4px 0;
  }
  .inv-rule { color: #ff6b63; font-weight: 700; }
  .suite-reel { margin-bottom: 24px; }
  .suite-reel h2 { margin: 0 0 12px; font-size: 16px; font-weight: 650; color: var(--text); }
  .suite-reel .video-card { border-color: #3b4457; }
  .suite-reel .video-media video, .suite-reel .video-media img { max-height: 640px; object-fit: contain; margin: 0 auto; }
  .videos { margin-bottom: 24px; }
  .videos h2 { margin: 0 0 12px; font-size: 15px; font-weight: 600; color: var(--text); }
  .video-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(360px, 1fr));
    gap: 16px;
  }
  .video-card {
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: 10px;
    overflow: hidden;
  }
  .video-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    padding: 10px 14px;
    border-bottom: 1px solid var(--border);
  }
  .video-media { padding: 10px; background: #0b0d11; }
  .video-media video, .video-media img { width: 100%; height: auto; display: block; border-radius: 4px; }
  .video-meta { font-size: 11px; color: var(--muted); font-variant-numeric: tabular-nums; }
</style>
</head>
<body>
<header>
  <h1>rig diff filmstrip</h1>
  <div class="stats">
    <span>total: <b>` + fmt.Sprintf("%d", rep.TotalFrames) + `</b></span>
    <span>matched: <b>` + fmt.Sprintf("%d", rep.Matched) + `</b></span>
    <span>changed: <b>` + fmt.Sprintf("%d", rep.Changed) + `</b></span>
    <span>new: <b>` + fmt.Sprintf("%d", rep.NewFrames) + `</b></span>
    <span>invariants: <b>` + fmt.Sprintf("%d", rep.InvariantErrs) + `</b></span>
  </div>
</header>
`)

	if rep.SuiteVideo != nil && rep.SuiteVideo.Path != "" {
		sv := rep.SuiteVideo
		relPath := videoRelPath(outDir, sv.Path)
		escapedSrc := html.EscapeString(relPath)
		b.WriteString(`<section class="suite-reel"><h2>Full Suite Reel</h2><div class="video-card">`)
		fmt.Fprintf(&b, `<div class="video-head"><span class="frame-title">suite</span><span class="video-meta">%s &middot; %d frames &middot; %dms &middot; %.1f KB</span></div>`,
			html.EscapeString(strings.ToUpper(sv.Format)), sv.Frames, sv.DurationMS, float64(sv.Bytes)/1024.0)
		b.WriteString(`<div class="video-media">`)
		if strings.EqualFold(filepath.Ext(sv.Path), ".mp4") || strings.EqualFold(sv.Format, "mp4") {
			fmt.Fprintf(&b, `<video controls autoplay loop muted playsinline src="%s"></video>`, escapedSrc)
		} else {
			fmt.Fprintf(&b, `<img src="%s" alt="Full Suite Reel">`, escapedSrc)
		}
		b.WriteString(`</div></div></section>`)
	}

	if len(rep.Videos) > 0 {
		b.WriteString(`<section class="videos"><h2>Recorded Flows</h2><div class="video-grid">`)
		for _, v := range rep.Videos {
			title := html.EscapeString(v.Flow)
			if v.Actor != "" {
				title += " (" + html.EscapeString(v.Actor) + ")"
			}
			relPath := videoRelPath(outDir, v.Path)
			escapedSrc := html.EscapeString(relPath)
			b.WriteString(`<div class="video-card">`)
			fmt.Fprintf(&b, `<div class="video-head"><span class="frame-title">%s</span><span class="video-meta">%s &middot; %d frames &middot; %dms &middot; %.1f KB</span></div>`,
				title, html.EscapeString(strings.ToUpper(v.Format)), v.Frames, v.DurationMS, float64(v.Bytes)/1024.0)
			b.WriteString(`<div class="video-media">`)
			if strings.EqualFold(filepath.Ext(v.Path), ".mp4") || strings.EqualFold(v.Format, "mp4") {
				fmt.Fprintf(&b, `<video controls autoplay loop muted playsinline src="%s"></video>`, escapedSrc)
			} else {
				fmt.Fprintf(&b, `<img src="%s" alt="%s">`, escapedSrc, title)
			}
			b.WriteString(`</div></div>`)
		}
		b.WriteString(`</div></section>`)
	}

	if len(flagged) == 0 {
		b.WriteString(`<div class="empty">All frames match baselines — 0 visual diffs, 0 invariant failures.</div>`)
	} else {
		for _, f := range flagged {
			title := html.EscapeString(f.Flow + " / " + f.State)
			if f.Actor != "" {
				title += " (" + html.EscapeString(f.Actor) + ")"
			}
			b.WriteString(`<section class="frame">`)
			b.WriteString(`<div class="frame-head"><span class="frame-title">` + title + `</span><div class="badges">`)
			switch f.Status {
			case "changed":
				fmt.Fprintf(&b, `<span class="badge b-changed">changed %.2f%% (%d px)</span>`, f.ChangedPercent, f.ChangedPixels)
			case "new":
				b.WriteString(`<span class="badge b-new">new baseline</span>`)
			case "error":
				b.WriteString(`<span class="badge b-error">error</span>`)
			case "match":
				b.WriteString(`<span class="badge b-match">pixels match</span>`)
			}
			if len(f.Invariants) > 0 {
				fmt.Fprintf(&b, `<span class="badge b-inv">%d invariant(s)</span>`, len(f.Invariants))
			}
			b.WriteString(`</div></div>`)

			b.WriteString(`<div class="grid">`)
			writeImgPane(&b, "Baseline", f.BaselinePath, "No baseline yet (run rig bless)")
			writeImgPane(&b, "Actual", f.ActualPath, "Missing actual PNG")
			writeImgPane(&b, "Diff (magenta = changed)", f.DiffPath, "No pixel diff")
			b.WriteString(`</div>`)

			if f.Error != "" {
				fmt.Fprintf(&b, `<div class="invariants"><div class="inv-item"><span class="inv-rule">error</span>: %s</div></div>`, html.EscapeString(f.Error))
			}
			if len(f.Invariants) > 0 {
				b.WriteString(`<div class="invariants">`)
				for _, inv := range f.Invariants {
					detail := ""
					if inv.Detail != "" {
						detail = " — " + html.EscapeString(inv.Detail)
					}
					fmt.Fprintf(&b, `<div class="inv-item"><span class="inv-rule">%s</span>: %s%s</div>`,
						html.EscapeString(inv.Rule), html.EscapeString(inv.Message), detail)
				}
				b.WriteString(`</div>`)
			}
			b.WriteString(`</section>`)
		}
	}

	b.WriteString("\n</body>\n</html>\n")
	if err := os.WriteFile(outPath, []byte(b.String()), 0o644); err != nil {
		return "", err
	}
	return outPath, nil
}

func videoRelPath(outDir, videoPath string) string {
	if videoPath == "" {
		return ""
	}
	if rel, err := filepath.Rel(outDir, videoPath); err == nil {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(videoPath)
}

func writeImgPane(b *strings.Builder, label, imgPath, emptyMsg string) {
	b.WriteString(`<div class="pane"><div class="pane-label">` + html.EscapeString(label) + `</div>`)
	if imgPath != "" {
		if data, err := os.ReadFile(imgPath); err == nil {
			uri := "data:image/png;base64," + base64.StdEncoding.EncodeToString(data)
			fmt.Fprintf(b, `<img src="%s" alt="%s">`, uri, html.EscapeString(label))
			b.WriteString(`</div>`)
			return
		}
	}
	b.WriteString(`<div class="placeholder">` + html.EscapeString(emptyMsg) + `</div></div>`)
}
