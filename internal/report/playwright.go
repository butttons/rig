package report

import (
	"archive/zip"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/butttons/rig/internal/runner"
)

// DefaultPlaywrightTraceFileName is the default output filename for --format playwright.
const DefaultPlaywrightTraceFileName = "trace.zip"

// GeneratePlaywrightTrace converts a rig trace.json into a Playwright Trace Viewer
// compatible archive containing trace.trace (NDJSON), trace.network (HAR-style NDJSON),
// and resources/<sha1>.png for valid confined PNG screenshots.
func GeneratePlaywrightTrace(tracePathOrDir string, outZipPath string) error {
	tr, baseDir, err := runner.LoadTrace(tracePathOrDir)
	if err != nil {
		return err
	}
	if strings.TrimSpace(outZipPath) == "" {
		outZipPath = filepath.Join(baseDir, DefaultPlaywrightTraceFileName)
	}
	if err := os.MkdirAll(filepath.Dir(outZipPath), 0o755); err != nil {
		return fmt.Errorf("create trace archive dir: %w", err)
	}

	roots := allowedImageRoots(baseDir)

	baseTime := time.Now().UTC()
	if tr.GeneratedAt != "" {
		if parsed, err := time.Parse(time.RFC3339, tr.GeneratedAt); err == nil {
			baseTime = parsed
		}
	}
	wallStart := float64(baseTime.UnixMilli())

	var traceLines []string
	var networkLines []string
	resources := make(map[string][]byte) // sha1 -> png bytes

	appendNDJSON := func(dst *[]string, v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		*dst = append(*dst, string(b))
		return nil
	}

	// Emit context-options header event.
	if err := appendNDJSON(&traceLines, map[string]any{
		"type":            "context-options",
		"version":         7,
		"origin":          "http://127.0.0.1",
		"browserName":     "chromium",
		"channel":         "rig",
		"platform":        "local",
		"wallTime":        wallStart,
		"monotonicTime":   0,
		"sdkLanguage":     "go",
		"title":           "rig trace",
		"options":         map[string]any{"viewport": map[string]int{"width": 1280, "height": 800}},
		"testIdAttribute": "data-testid",
	}); err != nil {
		return err
	}

	addPNGResource := func(imgPath string) (sha string, width int, height int, ok bool) {
		canon, valid := resolveConfinedPNG(imgPath, baseDir, roots)
		if !valid {
			return "", 0, 0, false
		}
		data, err := os.ReadFile(canon)
		if err != nil || len(data) < len(pngMagic) {
			return "", 0, 0, false
		}
		sum := sha1.Sum(data)
		sha = hex.EncodeToString(sum[:])
		if _, exists := resources[sha]; !exists {
			resources[sha] = data
		}
		f, err := os.Open(canon)
		if err == nil {
			if cfg, err := png.DecodeConfig(f); err == nil {
				width = cfg.Width
				height = cfg.Height
			}
			_ = f.Close()
		}
		return sha, width, height, true
	}

	var cursorMS float64
	callSeq := 0

	for _, fl := range tr.Flows {
		pageID := fl.FlowID
		if fl.Actor != "" {
			pageID = fl.FlowID + "@" + fl.Actor
		}

		for _, st := range fl.Steps {
			callSeq++
			callID := fmt.Sprintf("call@%d", callSeq)
			startMS := cursorMS
			durMS := float64(st.DurationMS)
			if durMS < 0 {
				durMS = 0
			}
			endMS := startMS + durMS
			cursorMS = endMS + 1

			params := map[string]any{
				"flow":  fl.FlowID,
				"actor": fl.Actor,
			}
			if st.Target != "" {
				params["target"] = st.Target
			}
			if st.Name != "" {
				params["name"] = st.Name
			}

			beforeEvt := map[string]any{
				"type":      "before",
				"callId":    callID,
				"startTime": startMS,
				"apiName":   st.Verb,
				"class":     "Rig",
				"method":    st.Verb,
				"params":    params,
				"pageId":    pageID,
			}
			if st.Name != "" {
				beforeEvt["title"] = st.Name
			} else if st.Target != "" {
				beforeEvt["title"] = st.Verb + " " + st.Target
			} else {
				beforeEvt["title"] = st.Verb
			}
			if err := appendNDJSON(&traceLines, beforeEvt); err != nil {
				return err
			}

			// Emit screencast-frame for valid confined PNG screenshots.
			if st.Visual != nil {
				if sha, w, h, ok := addPNGResource(st.Visual.ActualPath); ok {
					if err := appendNDJSON(&traceLines, map[string]any{
						"type":      "screencast-frame",
						"pageId":    pageID,
						"sha1":      sha,
						"width":     w,
						"height":    h,
						"timestamp": endMS,
					}); err != nil {
						return err
					}
				}
				if sha, w, h, ok := addPNGResource(st.Visual.DiffPath); ok {
					if err := appendNDJSON(&traceLines, map[string]any{
						"type":      "screencast-frame",
						"pageId":    pageID,
						"sha1":      sha,
						"width":     w,
						"height":    h,
						"timestamp": endMS + 0.1,
					}); err != nil {
						return err
					}
				}
			}

			// Emit HAR-style resource-snapshot for HTTP steps.
			if st.HTTP != nil {
				reqHeaders := mapToHARHeaders(st.HTTP.ReqHeaders)
				respHeaders := mapToHARHeaders(st.HTTP.RespHeaders)
				mimeType := st.HTTP.RespHeaders["Content-Type"]
				if mimeType == "" {
					mimeType = st.HTTP.RespHeaders["content-type"]
				}
				if mimeType == "" {
					mimeType = "application/octet-stream"
				}
				snapshot := map[string]any{
					"pageref":         pageID,
					"startedDateTime": baseTime.Add(time.Duration(startMS) * time.Millisecond).Format(time.RFC3339Nano),
					"time":            durMS,
					"request": map[string]any{
						"method":      st.HTTP.Method,
						"url":         st.HTTP.URL,
						"httpVersion": "HTTP/1.1",
						"headers":     reqHeaders,
						"queryString": []any{},
						"headersSize": -1,
						"bodySize":    len(st.HTTP.ReqBody),
						"postData": map[string]any{
							"mimeType": "text/plain",
							"text":     st.HTTP.ReqBody,
						},
					},
					"response": map[string]any{
						"status":      st.HTTP.Status,
						"statusText":  "",
						"httpVersion": "HTTP/1.1",
						"headers":     respHeaders,
						"content": map[string]any{
							"size":     len(st.HTTP.RespBody),
							"mimeType": mimeType,
							"text":     st.HTTP.RespBody,
						},
						"headersSize": -1,
						"bodySize":    len(st.HTTP.RespBody),
					},
					"timings": map[string]any{
						"send":    0,
						"wait":    durMS,
						"receive": 0,
					},
				}
				if err := appendNDJSON(&networkLines, map[string]any{
					"type":     "resource-snapshot",
					"snapshot": snapshot,
				}); err != nil {
					return err
				}
			}

			// Emit error events for failed steps and invariant violations.
			if st.Error != "" {
				if err := appendNDJSON(&traceLines, map[string]any{
					"type":    "error",
					"message": st.Error,
					"stack":   []any{},
				}); err != nil {
					return err
				}
			}
			for _, inv := range st.Invariants {
				msg := inv.Rule
				if inv.Message != "" {
					msg = inv.Rule + ": " + inv.Message
				}
				if inv.Detail != "" {
					msg += " (" + inv.Detail + ")"
				}
				if err := appendNDJSON(&traceLines, map[string]any{
					"type":    "error",
					"message": msg,
					"stack":   []any{},
				}); err != nil {
					return err
				}
			}

			afterEvt := map[string]any{
				"type":    "after",
				"callId":  callID,
				"endTime": endMS,
			}
			if st.Error != "" {
				afterEvt["error"] = map[string]string{"message": st.Error}
			}
			if err := appendNDJSON(&traceLines, afterEvt); err != nil {
				return err
			}
		}
	}

	zf, err := os.Create(outZipPath)
	if err != nil {
		return fmt.Errorf("create trace zip %s: %w", outZipPath, err)
	}
	zw := zip.NewWriter(zf)

	writeEntry := func(name string, data []byte) error {
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}

	if err := writeEntry("trace.trace", []byte(strings.Join(traceLines, "\n")+"\n")); err != nil {
		_ = zw.Close()
		_ = zf.Close()
		return err
	}
	netContent := ""
	if len(networkLines) > 0 {
		netContent = strings.Join(networkLines, "\n") + "\n"
	}
	if err := writeEntry("trace.network", []byte(netContent)); err != nil {
		_ = zw.Close()
		_ = zf.Close()
		return err
	}

	shas := make([]string, 0, len(resources))
	for sha := range resources {
		shas = append(shas, sha)
	}
	sort.Strings(shas)
	for _, sha := range shas {
		if err := writeEntry("resources/"+sha+".png", resources[sha]); err != nil {
			_ = zw.Close()
			_ = zf.Close()
			return err
		}
	}

	if err := zw.Close(); err != nil {
		_ = zf.Close()
		return err
	}
	if err := zf.Close(); err != nil {
		return err
	}
	return nil
}

func mapToHARHeaders(m map[string]string) []map[string]string {
	if len(m) == 0 {
		return []map[string]string{}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]map[string]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]string{"name": k, "value": m[k]})
	}
	return out
}
