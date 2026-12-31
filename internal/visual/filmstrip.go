package visual

import (
	"encoding/base64"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
)

// maxFilmstripEmbedBytes caps total base64-inlined PNG bytes in diff.html.
// Once reached, remaining panes fall back to relative <img src="..."> links.
// Variable so unit tests can verify fallback behavior without writing 32 MiB.
var maxFilmstripEmbedBytes int64 = 32 << 20

// GenerateFilmstrip writes a self-contained single-file HTML Diff Filmstrip
// (.rig/out/diff.html) displaying the Artboard 3 Full Suite Reel hero with
// interactive chapter seeking, followed by flagged visual diffs and per-flow clips.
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

	var passedCount, failedCount int
	for _, v := range rep.Videos {
		if v.Passed {
			passedCount++
		} else {
			failedCount++
		}
	}
	visualDiffs := rep.Changed

	var b strings.Builder
	b.WriteString(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>rig diff filmstrip</title>
<style>
  :root {
    --canvas: #0E0F12;
    --surface: #16181C;
    --raised: #1E2126;
    --line: #24272D;
    --line-strong: #3A3E46;
    --text: #F4F5F6;
    --text-2: #A3A7AF;
    --text-3: #858A94;
    --pass: #34D399;
    --pass-bg: #10291F;
    --fail: #FB7185;
    --fail-bg: #34181F;
    --warn: #F0C050;
    --accent: #FF00B4;
    --mono: "Geist Mono", ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
    --sans: "Geist", ui-sans-serif, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
  }
  * { box-sizing: border-box; }
  html { scroll-behavior: smooth; }
  body {
    margin: 0;
    padding: 28px 32px 48px;
    background: var(--canvas);
    color: var(--text);
    font-family: var(--sans);
    line-height: 1.45;
    -webkit-font-smoothing: antialiased;
  }
  .wrap { max-width: 1400px; margin: 0 auto; }
  h2 {
    margin: 36px 0 14px;
    font-size: 16px;
    font-weight: 600;
    letter-spacing: -0.015em;
    color: var(--text);
  }

  /* Artboard 3: Full Suite Reel Hero */
  .reel-section { margin-bottom: 12px; }
  .reel-head {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 16px;
    margin-bottom: 16px;
  }
  .reel-head h1 {
    margin: 0;
    font-size: 24px;
    font-weight: 650;
    letter-spacing: -0.025em;
    color: var(--text);
  }
  .reel-meta {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 14px;
    font-size: 13px;
    color: var(--text-2);
    font-variant-numeric: tabular-nums;
  }
  .reel-meta b { color: var(--text); font-weight: 600; }
  .result {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    height: 30px;
    padding: 0 12px;
    border-radius: 999px;
    font-size: 12px;
    font-weight: 600;
    background: var(--pass-bg);
    color: var(--pass);
    white-space: nowrap;
  }
  .result::before {
    content: "";
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--pass);
  }
  .result.fail {
    background: var(--fail-bg);
    color: var(--fail);
  }
  .result.fail::before { background: var(--fail); }

  .reel {
    display: grid;
    grid-template-columns: minmax(0, 1fr) 392px;
    gap: 20px;
    align-items: start;
  }
  @media (max-width: 1024px) {
    .reel { grid-template-columns: 1fr; }
  }
  .player {
    background: #000;
    border: 1px solid var(--line);
    border-radius: 14px;
    overflow: hidden;
  }
  .player video, .player img {
    display: block;
    width: 100%;
    height: auto;
    max-height: 640px;
    object-fit: contain;
    background: var(--canvas);
  }
  .chapters {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 8px;
    max-height: 640px;
    overflow-y: auto;
  }
  .chapters li {
    display: grid;
    grid-template-columns: minmax(0, 1fr) 36px;
    gap: 8px;
    align-items: stretch;
  }
  .chapters li.no-clip {
    grid-template-columns: minmax(0, 1fr);
  }
  .chapter {
    appearance: none;
    border: 1px solid transparent;
    background: var(--surface);
    color: var(--text);
    border-radius: 18px;
    min-height: 38px;
    padding: 8px 14px;
    display: flex;
    align-items: center;
    gap: 10px;
    font-family: var(--mono);
    font-size: 12px;
    line-height: 1.2;
    cursor: pointer;
    text-align: left;
    text-decoration: none;
    transition: background 120ms ease, color 120ms ease, border-color 120ms ease;
    font-variant-numeric: tabular-nums;
  }
  .chapter:hover {
    background: var(--raised);
    border-color: var(--line);
  }
  .chapter.is-fail {
    background: var(--fail-bg);
  }
  .chapter.is-fail:hover {
    background: #3F1E26;
  }
  .chapter[aria-current="true"] {
    background: var(--text);
    color: var(--canvas);
    font-weight: 600;
  }
  .chapter .dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    flex-shrink: 0;
    background: var(--pass);
  }
  .chapter.is-fail .dot { background: var(--fail); }
  .chapter .ts {
    color: var(--text-3);
    flex-shrink: 0;
  }
  .chapter[aria-current="true"] .ts { color: #525760; }
  .chapter .name {
    flex: 1 1 auto;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .chapter .tag-fail {
    color: var(--fail);
    font-size: 11px;
    font-weight: 600;
    letter-spacing: 0.04em;
    flex-shrink: 0;
  }
  .chapter .dur {
    color: var(--text-3);
    flex-shrink: 0;
  }
  .chapter[aria-current="true"] .dur { color: #525760; }
  .clip {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    border-radius: 18px;
    background: var(--surface);
    color: var(--text-2);
    text-decoration: none;
    font-size: 14px;
    border: 1px solid transparent;
    transition: background 120ms ease, color 120ms ease, border-color 120ms ease;
  }
  .clip:hover {
    background: var(--raised);
    color: var(--text);
    border-color: var(--line);
  }

  /* Fallback header when no suite reel exists */
  header.simple {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    justify-content: space-between;
    gap: 12px;
    padding-bottom: 16px;
    margin-bottom: 20px;
    border-bottom: 1px solid var(--line);
  }
  header.simple h1 { margin: 0; font-size: 20px; font-weight: 650; letter-spacing: -0.02em; }
  .stats { display: flex; gap: 14px; font-size: 13px; color: var(--text-2); font-variant-numeric: tabular-nums; }
  .stats b { color: var(--text); }

  /* Flagged frames */
  .empty {
    background: var(--surface);
    border: 1px solid var(--line);
    border-radius: 12px;
    padding: 28px 24px;
    text-align: center;
    color: var(--pass);
    font-size: 14px;
    font-weight: 500;
  }
  .frame {
    background: var(--surface);
    border: 1px solid var(--line);
    border-radius: 12px;
    margin-bottom: 16px;
    overflow: hidden;
  }
  .frame-head {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 12px 16px;
    border-bottom: 1px solid var(--line);
  }
  .frame-title {
    font-family: var(--mono);
    font-size: 13px;
    font-weight: 500;
    color: var(--text);
  }
  .frame-actor {
    color: var(--text-3);
    font-weight: 400;
    margin-left: 6px;
  }
  .badges { display: flex; gap: 8px; align-items: center; }
  .badge {
    font-size: 11px;
    font-weight: 600;
    padding: 2px 9px;
    border-radius: 999px;
    font-variant-numeric: tabular-nums;
  }
  .b-changed { background: rgba(255,0,180,0.16); color: #FF6AD5; }
  .b-new { background: rgba(240,192,80,0.16); color: #F0C050; }
  .b-error, .b-inv { background: var(--fail-bg); color: var(--fail); }
  .b-match { background: var(--pass-bg); color: var(--pass); }
  .grid {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 12px;
    padding: 14px 16px;
  }
  @media (max-width: 900px) { .grid { grid-template-columns: 1fr; } }
  .pane {
    background: var(--canvas);
    border: 1px solid var(--line);
    border-radius: 8px;
    padding: 10px;
  }
  .pane-label {
    font-size: 11px;
    color: var(--text-3);
    margin-bottom: 8px;
  }
  .pane img { width: 100%; height: auto; display: block; border-radius: 4px; }
  .placeholder {
    padding: 40px 12px;
    text-align: center;
    color: var(--text-3);
    font-size: 12px;
  }
  .invariants {
    padding: 10px 16px 14px;
    border-top: 1px solid var(--line);
    background: rgba(251,113,133,0.06);
  }
  .inv-item {
    font-family: var(--mono);
    font-size: 12px;
    color: #FFB4AE;
    margin: 4px 0;
  }
  .inv-rule { color: var(--fail); font-weight: 700; }

  /* Recorded flows grid */
  .video-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(360px, 1fr));
    gap: 16px;
  }
  .video-card {
    background: var(--surface);
    border: 1px solid var(--line);
    border-radius: 12px;
    overflow: hidden;
    scroll-margin-top: 20px;
  }
  .video-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    padding: 10px 14px;
    border-bottom: 1px solid var(--line);
  }
  .video-media { padding: 10px; background: var(--canvas); }
  .video-media video, .video-media img { width: 100%; height: auto; display: block; border-radius: 6px; }
  .video-meta { font-size: 11px; color: var(--text-3); font-variant-numeric: tabular-nums; white-space: nowrap; }
</style>
</head>
<body>
<div class="wrap">
`)

	hasSuite := rep.SuiteVideo != nil && rep.SuiteVideo.Path != ""
	if hasSuite {
		sv := rep.SuiteVideo
		isMP4 := strings.EqualFold(filepath.Ext(sv.Path), ".mp4") || strings.EqualFold(sv.Format, "mp4")
		relPath := videoRelPath(outDir, sv.Path)
		escapedSrc := html.EscapeString(relPath)

		flowCount := len(rep.Videos)
		durText := fmtDuration(sv.DurationMS)
		resultClass := "result"
		resultLabel := fmt.Sprintf("%d passed", passedCount)
		if failedCount > 0 {
			resultClass = "result fail"
			resultLabel = fmt.Sprintf("%d failed, %d passed", failedCount, passedCount)
		} else if flowCount == 0 {
			resultLabel = fmt.Sprintf("%d frames", sv.Frames)
		}

		b.WriteString(`<section class="reel-section">`)
		b.WriteString(`<div class="reel-head"><h1>Full suite reel</h1><div class="reel-meta">`)
		fmt.Fprintf(&b, `<span><b>%d UI flows</b> &middot; %s &middot; %d visual diffs</span>`, flowCount, durText, visualDiffs)
		fmt.Fprintf(&b, `<span class="%s">%s</span>`, resultClass, html.EscapeString(resultLabel))
		b.WriteString(`</div></div>`)

		b.WriteString(`<div class="reel"><div class="player">`)
		if isMP4 {
			fmt.Fprintf(&b, `<video id="suite" controls muted playsinline preload="metadata" src="%s"></video>`, escapedSrc)
		} else {
			fmt.Fprintf(&b, `<img src="%s" alt="Full suite reel">`, escapedSrc)
		}
		b.WriteString(`</div>`)

		if len(rep.Videos) > 0 {
			b.WriteString(`<ol class="chapters">`)
			for i, v := range rep.Videos {
				clipID := fmt.Sprintf("clip-%d", i+1)
				cls := "chapter"
				if !v.Passed {
					cls += " is-fail"
				}
				ts := fmtTimestamp(v.StartMS)
				dur := fmtDuration(v.DurationMS)
				failTag := ""
				if !v.Passed {
					failTag = `<span class="tag-fail">FAIL</span>`
				}
				escapedFlow := html.EscapeString(v.Flow)
				hasClip := v.Path != ""
				liClass := ""
				if !hasClip {
					liClass = ` class="no-clip"`
				}
				clipAnchor := ""
				if hasClip {
					clipAnchor = fmt.Sprintf(`<a class="clip" href="#%s" title="Jump to clip">&#8595;</a>`, clipID)
				}
				if isMP4 {
					startSec := float64(v.StartMS) / 1000.0
					fmt.Fprintf(&b, `<li%s><button type="button" class="%s" data-start="%.3f"%s><span class="dot"></span><span class="ts">%s</span><span class="name">%s</span>%s<span class="dur">%s</span></button>%s</li>`,
						liClass, cls, startSec, ariaCurrentAttr(i == 0), ts, escapedFlow, failTag, dur, clipAnchor)
				} else if hasClip {
					fmt.Fprintf(&b, `<li><a class="%s" href="#%s"><span class="dot"></span><span class="ts">%s</span><span class="name">%s</span>%s<span class="dur">%s</span></a>%s</li>`,
						cls, clipID, ts, escapedFlow, failTag, dur, clipAnchor)
				} else {
					fmt.Fprintf(&b, `<li class="no-clip"><div class="%s"><span class="dot"></span><span class="ts">%s</span><span class="name">%s</span>%s<span class="dur">%s</span></div></li>`,
						cls, ts, escapedFlow, failTag, dur)
				}
			}
			b.WriteString(`</ol>`)
		}
		b.WriteString(`</div></section>`)
	} else {
		fmt.Fprintf(&b, `<header class="simple"><h1>rig diff filmstrip</h1><div class="stats"><span>total: <b>%d</b></span><span>matched: <b>%d</b></span><span>changed: <b>%d</b></span><span>new: <b>%d</b></span><span>invariants: <b>%d</b></span></div></header>`,
			rep.TotalFrames, rep.Matched, rep.Changed, rep.NewFrames, rep.InvariantErrs)
	}

	// Section 2: Flagged frames
	var embeddedBytes int64
	b.WriteString(`<h2>Flagged frames</h2>`)
	if len(flagged) == 0 {
		b.WriteString(`<div class="empty">All frames match baselines — 0 visual diffs, 0 invariant failures.</div>`)
	} else {
		for _, f := range flagged {
			title := html.EscapeString(f.Flow + " / " + f.State)
			actorHTML := ""
			if f.Actor != "" {
				actorHTML = `<span class="frame-actor">` + html.EscapeString(f.Actor) + `</span>`
			}
			b.WriteString(`<section class="frame">`)
			b.WriteString(`<div class="frame-head"><span class="frame-title">` + title + actorHTML + `</span><div class="badges">`)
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
			writeImgPane(&b, outDir, "Baseline", f.BaselinePath, "No baseline yet (run rig bless)", &embeddedBytes)
			writeImgPane(&b, outDir, "Actual", f.ActualPath, "Missing actual PNG", &embeddedBytes)
			writeImgPane(&b, outDir, "Diff", f.DiffPath, "No pixel diff", &embeddedBytes)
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

	// Section 3: Recorded flows (only when per-flow clip files were written)
	hasPerFlowClips := false
	for _, v := range rep.Videos {
		if v.Path != "" {
			hasPerFlowClips = true
			break
		}
	}
	if hasPerFlowClips {
		b.WriteString(`<h2>Recorded flows</h2><div class="video-grid">`)
		for i, v := range rep.Videos {
			if v.Path == "" {
				continue
			}
			clipID := fmt.Sprintf("clip-%d", i+1)
			title := html.EscapeString(v.Flow)
			if v.Actor != "" {
				title += " (" + html.EscapeString(v.Actor) + ")"
			}
			relPath := videoRelPath(outDir, v.Path)
			escapedSrc := html.EscapeString(relPath)
			fmt.Fprintf(&b, `<div class="video-card" id="%s">`, clipID)
			fmt.Fprintf(&b, `<div class="video-head"><span class="frame-title">%s</span><span class="video-meta">%s &middot; %d frames &middot; %s &middot; %.1f KB</span></div>`,
				title, html.EscapeString(strings.ToUpper(v.Format)), v.Frames, fmtDuration(v.DurationMS), float64(v.Bytes)/1024.0)
			b.WriteString(`<div class="video-media">`)
			if strings.EqualFold(filepath.Ext(v.Path), ".mp4") || strings.EqualFold(v.Format, "mp4") {
				fmt.Fprintf(&b, `<video controls muted playsinline preload="metadata" src="%s"></video>`, escapedSrc)
			} else {
				fmt.Fprintf(&b, `<img src="%s" alt="%s">`, escapedSrc, title)
			}
			b.WriteString(`</div></div>`)
		}
		b.WriteString(`</div>`)
	}

	if hasSuite && (strings.EqualFold(filepath.Ext(rep.SuiteVideo.Path), ".mp4") || strings.EqualFold(rep.SuiteVideo.Format, "mp4")) {
		b.WriteString(`
<script>
(function(){
  var v = document.getElementById('suite');
  if (!v) return;
  var buttons = Array.prototype.slice.call(document.querySelectorAll('.chapters button.chapter'));
  if (!buttons.length) return;
  buttons.forEach(function(c){
    c.addEventListener('click', function(){
      v.currentTime = +c.dataset.start + 0.01;
      var p = v.play();
      if (p && p.catch) p.catch(function(){});
    });
  });
  function syncActive(){
    var t = v.currentTime;
    var active = 0;
    for (var i = 0; i < buttons.length; i++) {
      if (t + 0.02 >= +buttons[i].dataset.start) active = i;
    }
    buttons.forEach(function(c, i){
      if (i === active) c.setAttribute('aria-current', 'true');
      else c.removeAttribute('aria-current');
    });
  }
  v.addEventListener('timeupdate', syncActive);
  v.addEventListener('seeked', syncActive);
})();
</script>`)
	}

	b.WriteString("\n</div>\n</body>\n</html>\n")
	if err := os.WriteFile(outPath, []byte(b.String()), 0o644); err != nil {
		return "", err
	}
	return outPath, nil
}

func ariaCurrentAttr(active bool) string {
	if active {
		return ` aria-current="true"`
	}
	return ""
}

func fmtDuration(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000.0)
}

func fmtTimestamp(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	mins := ms / 60000
	rem := ms % 60000
	secs := rem / 1000
	tenths := (rem % 1000) / 100
	return fmt.Sprintf("%d:%02d.%d", mins, secs, tenths)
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

func writeImgPane(b *strings.Builder, outDir, label, imgPath, emptyMsg string, embeddedBytes *int64) {
	b.WriteString(`<div class="pane"><div class="pane-label">` + html.EscapeString(label) + `</div>`)
	if imgPath != "" {
		if info, err := os.Stat(imgPath); err == nil {
			if embeddedBytes != nil && *embeddedBytes+info.Size() <= maxFilmstripEmbedBytes {
				if data, err := os.ReadFile(imgPath); err == nil {
					*embeddedBytes += int64(len(data))
					uri := "data:image/png;base64," + base64.StdEncoding.EncodeToString(data)
					fmt.Fprintf(b, `<img src="%s" alt="%s">`, uri, html.EscapeString(label))
					b.WriteString(`</div>`)
					return
				}
			} else {
				rel := html.EscapeString(videoRelPath(outDir, imgPath))
				fmt.Fprintf(b, `<img src="%s" alt="%s">`, rel, html.EscapeString(label))
				b.WriteString(`</div>`)
				return
			}
		}
	}
	b.WriteString(`<div class="placeholder">` + html.EscapeString(emptyMsg) + `</div></div>`)
}
