package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBoundText(t *testing.T) {
	var lines []string
	for i := 1; i <= 100; i++ {
		lines = append(lines, fmt.Sprintf("line-%d", i))
	}
	big := strings.Join(lines, "\n") + "\n"

	bounded := BoundText(big, false)
	if !strings.Contains(bounded, "lines omitted; re-run with --full") {
		t.Fatalf("expected omission marker in bounded output")
	}
	if !strings.Contains(bounded, "line-1\n") || !strings.Contains(bounded, "line-100\n") {
		t.Fatalf("expected both head and tail preserved")
	}
	if BoundText(big, true) != big {
		t.Fatalf("expected --full to return unbounded output")
	}
}

func TestCLISubcommands(t *testing.T) {
	if code := runCLI([]string{"version", "--json"}); code != 0 {
		t.Fatalf("version exited %d", code)
	}
	if code := runCLI([]string{"guide", "packs"}); code != 0 {
		t.Fatalf("guide packs exited %d", code)
	}
	if code := runCLI([]string{"guide", "mote"}); code != 0 {
		t.Fatalf("guide mote exited %d", code)
	}
	if code := runCLI([]string{"schema", "pack"}); code != 0 {
		t.Fatalf("schema pack exited %d", code)
	}
	if code := runCLI([]string{"validate"}); code != 0 {
		t.Fatalf("validate exited %d", code)
	}
	if code := runCLI([]string{"doctor"}); code != 0 {
		t.Fatalf("doctor exited %d", code)
	}
	if code := runCLI([]string{"sim", "probe", "meta-graph", "GET", "/v25.0/me/accounts"}); code != 0 {
		t.Fatalf("sim probe exited %d", code)
	}
	if code := runCLI([]string{"probe", "--offline", "--json"}); code != 0 {
		t.Fatalf("probe --offline exited %d", code)
	}
	if code := runCLI([]string{"guide", "probe"}); code != 0 {
		t.Fatalf("guide probe exited %d", code)
	}
}

func TestCLIPackSyncValidateAndProbeSpec(t *testing.T) {
	tmp := t.TempDir()
	specPath := filepath.Join(tmp, "openapi.json")
	specJSON := `{
		"openapi": "3.1.0",
		"info": {"title": "CLI Demo", "version": "1.0.0"},
		"paths": {
			"/v1/items": {
				"get": {
					"responses": {
						"200": {
							"description": "ok",
							"content": {
								"application/json": {
									"schema": {
										"type": "object",
										"required": ["ok"],
										"properties": {"ok": {"type": "boolean"}}
									}
								}
							}
						}
					}
				}
			}
		}
	}`
	if err := os.WriteFile(specPath, []byte(specJSON), 0o644); err != nil {
		t.Fatalf("write spec: %v", err)
	}
	packsDir := filepath.Join(tmp, "packs")
	outPath := filepath.Join(packsDir, "cli-demo.jsonc")
	cfgPath := filepath.Join(tmp, "rig.jsonc")
	cfgJSON := fmt.Sprintf(`{"name":"cli-demo","sim":{"packs_dir":%q}}`, packsDir)
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	if code := runCLI([]string{"pack", "sync", "--from-openapi", specPath, "--name", "cli-demo", "--out", outPath, "--json"}); code != 0 {
		t.Fatalf("pack sync exited %d", code)
	}
	if code := runCLI([]string{"validate", "--config", cfgPath, "--json"}); code != 0 {
		t.Fatalf("validate exited %d", code)
	}
	if code := runCLI([]string{"probe", "--spec", "--config", cfgPath, "--json"}); code != 0 {
		t.Fatalf("probe --spec exited %d", code)
	}
}

func TestCLIHelpAndUnmatchedFilters(t *testing.T) {
	if code := runCLI([]string{"run", "--help"}); code != 0 {
		t.Fatalf("run --help exited %d, want 0", code)
	}
	if code := runCLI([]string{"probe", "--help"}); code != 0 {
		t.Fatalf("probe --help exited %d, want 0", code)
	}
	if code := runCLI([]string{"report", "--help"}); code != 0 {
		t.Fatalf("report --help exited %d, want 0", code)
	}
	if code := runCLI([]string{"run", "--flow", "does-not-exist"}); code == 0 {
		t.Fatalf("expected non-zero exit when --flow matches 0 cases")
	}
	if code := runCLI([]string{"run", "--config", "/tmp/rig-definitely-missing-config-xyz.jsonc"}); code == 0 {
		t.Fatalf("expected non-zero exit when explicit --config does not exist")
	}
}

func TestExplicitConfigBypassesSplitBrain(t *testing.T) {
	tmp := t.TempDir()
	subDir := filepath.Join(tmp, "rig")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir rig/: %v", err)
	}
	minimalCfg := `{"name":"split-test"}`
	if err := os.WriteFile(filepath.Join(tmp, "rig.jsonc"), []byte(minimalCfg), 0o644); err != nil {
		t.Fatalf("write ./rig.jsonc: %v", err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "rig.jsonc"), []byte(minimalCfg), 0o644); err != nil {
		t.Fatalf("write ./rig/rig.jsonc: %v", err)
	}

	t.Chdir(tmp)

	// Auto-discovery must still reject split-brain configs.
	if code := runCLI([]string{"validate"}); code == 0 {
		t.Fatalf("expected validate without --config to fail when both ./rig.jsonc and ./rig/rig.jsonc exist")
	}
	// Explicit --config must succeed cleanly.
	if code := runCLI([]string{"validate", "--config", "rig/rig.jsonc"}); code != 0 {
		t.Fatalf("expected validate --config rig/rig.jsonc to succeed, exited %d", code)
	}
	if code := runCLI([]string{"validate", "--config", "rig.jsonc"}); code != 0 {
		t.Fatalf("expected validate --config rig.jsonc to succeed, exited %d", code)
	}
}

func TestCLIReportFlags(t *testing.T) {
	tmp := t.TempDir()
	tracePath := filepath.Join(tmp, "trace.json")
	if err := os.WriteFile(tracePath, []byte(`{"version":"1","generated_at":"2026-01-01T00:00:00Z","total_flows":1,"passed":1,"flows":[{"flow_id":"smoke","actor":"default","status":"pass","duration_ms":5,"steps":[{"index":0,"verb":"http","status":"pass","duration_ms":5}]}]}`), 0o644); err != nil {
		t.Fatalf("write trace.json: %v", err)
	}

	outHTML := filepath.Join(tmp, "custom-report.html")
	if code := runCLI([]string{"report", "--in", tmp, "--out", outHTML, "--embed-images=false"}); code != 0 {
		t.Fatalf("report exited %d, want 0", code)
	}
	data, err := os.ReadFile(outHTML)
	if err != nil {
		t.Fatalf("read generated report: %v", err)
	}
	if !strings.Contains(string(data), "smoke") {
		t.Fatalf("expected flow ID 'smoke' in generated report")
	}

	// Default --out derived from --in file path.
	if code := runCLI([]string{"report", "--in", tracePath}); code != 0 {
		t.Fatalf("report with file --in exited %d, want 0", code)
	}
	if _, err := os.Stat(filepath.Join(tmp, "report.html")); err != nil {
		t.Fatalf("expected default report.html next to trace.json: %v", err)
	}

	// Playwright trace export with default <in>/trace.zip and explicit --out.
	if code := runCLI([]string{"report", "--in", tmp, "--format", "playwright"}); code != 0 {
		t.Fatalf("report --format playwright exited %d, want 0", code)
	}
	if _, err := os.Stat(filepath.Join(tmp, "trace.zip")); err != nil {
		t.Fatalf("expected default trace.zip in --in dir: %v", err)
	}
	customZip := filepath.Join(tmp, "custom.zip")
	if code := runCLI([]string{"report", "--in", tracePath, "--format", "playwright", "--out", customZip}); code != 0 {
		t.Fatalf("report --format playwright --out exited %d, want 0", code)
	}
	if _, err := os.Stat(customZip); err != nil {
		t.Fatalf("expected custom.zip: %v", err)
	}
	if code := runCLI([]string{"report", "--in", tmp, "--format", "invalid"}); code == 0 {
		t.Fatalf("expected non-zero exit for invalid --format")
	}

	// Missing trace must fail cleanly.
	if code := runCLI([]string{"report", "--in", filepath.Join(tmp, "missing-dir")}); code == 0 {
		t.Fatalf("expected non-zero exit for missing trace")
	}
}

func TestCLIValidateRejectsDuplicatePackHosts(t *testing.T) {
	tmp := t.TempDir()
	packsDir := filepath.Join(tmp, "packs")
	if err := os.MkdirAll(packsDir, 0o755); err != nil {
		t.Fatalf("mkdir packs: %v", err)
	}
	packA := `{"name":"dup-a","hosts":["api.dup.example.com"],"routes":[{"method":"GET","path":"/ok","op":"static","response":{"ok":true}}]}`
	packB := `{"name":"dup-b","hosts":["api.dup.example.com"],"routes":[{"method":"GET","path":"/ok","op":"static","response":{"ok":true}}]}`
	if err := os.WriteFile(filepath.Join(packsDir, "dup-a.jsonc"), []byte(packA), 0o644); err != nil {
		t.Fatalf("write dup-a: %v", err)
	}
	if err := os.WriteFile(filepath.Join(packsDir, "dup-b.jsonc"), []byte(packB), 0o644); err != nil {
		t.Fatalf("write dup-b: %v", err)
	}
	cfgPath := filepath.Join(tmp, "rig.jsonc")
	cfgJSON := fmt.Sprintf(`{"name":"dup-test","sim":{"packs_dir":%q}}`, packsDir)
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if code := runCLI([]string{"validate", "--config", cfgPath}); code == 0 {
		t.Fatalf("expected validate to fail on duplicate pack hosts")
	}
}

func TestCLISimGuideAndHelpMentionProxy(t *testing.T) {
	if code := runCLI([]string{"guide", "sim"}); code != 0 {
		t.Fatalf("guide sim exited %d", code)
	}
	if code := runCLI([]string{"sim", "--help"}); code != 0 {
		t.Fatalf("sim --help exited %d", code)
	}
	if code := runCLI([]string{"up", "--help"}); code != 0 {
		t.Fatalf("up --help exited %d", code)
	}
}
