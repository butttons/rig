package ext

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/butttons/rig/internal/config"
)

func TestManagerLifecycleAndStepInvocation(t *testing.T) {
	tmp := t.TempDir()
	extDir := filepath.Join(tmp, "rig", "extensions")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatalf("mkdir extensions: %v", err)
	}
	binPath := filepath.Join(extDir, "rig-ext-pgproxy")

	// Build the real reference extension binary.
	build := exec.Command("go", "build", "-o", binPath, "../../cmd/rig-ext-pgproxy")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build rig-ext-pgproxy: %v\n%s", err, out)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr, err := StartAll(ctx, tmp, map[string]config.ExtensionConfig{
		"pgproxy": {
			Command: "rig-ext-pgproxy",
			Config: map[string]any{
				"listen":   "127.0.0.1:0",
				"upstream": "127.0.0.1:59999",
			},
		},
	})
	if err != nil {
		t.Fatalf("StartAll: %v", err)
	}
	defer mgr.Close()

	vars := mgr.Vars()
	if vars["ext.pgproxy.listen"] == "" || vars["ext.pgproxy.control_url"] == "" {
		t.Fatalf("expected ext.pgproxy.listen and control_url vars, got %+v", vars)
	}

	sr, err := mgr.InvokeStep(ctx, "pgproxy", "stats", nil)
	if err != nil {
		t.Fatalf("InvokeStep stats: %v", err)
	}
	if !sr.OK || sr.Extract["hits"] != "0" {
		t.Fatalf("unexpected stats response: %+v", sr)
	}

	if _, err := mgr.InvokeStep(ctx, "pgproxy", "clear_cache", nil); err != nil {
		t.Fatalf("InvokeStep clear_cache: %v", err)
	}

	if _, err := mgr.InvokeStep(ctx, "pgproxy", "unknown_verb", nil); err == nil {
		t.Fatalf("expected error for unknown extension verb")
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestDiscoverBinarySecurity(t *testing.T) {
	tmp := t.TempDir()
	extDir := filepath.Join(tmp, "rig", "extensions")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, err := discoverBinary(tmp, "bad", "../evil"); err == nil {
		t.Fatalf("expected traversal error")
	}
	if _, err := discoverBinary(tmp, "bad", "/bin/sh"); err == nil {
		t.Fatalf("expected absolute path error")
	}
	linkPath := filepath.Join(extDir, "rig-ext-sym")
	if err := os.Symlink("/bin/sh", linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := discoverBinary(tmp, "sym", "rig-ext-sym"); err == nil {
		t.Fatalf("expected symlink error")
	}
}
