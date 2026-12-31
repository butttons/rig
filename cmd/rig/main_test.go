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
