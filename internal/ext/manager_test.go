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
	binPath := filepath.Join(tmp, "rig-ext-pgproxy")

	// Build the real reference extension binary.
	build := exec.Command("go", "build", "-o", binPath, "../../cmd/rig-ext-pgproxy")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build rig-ext-pgproxy: %v\n%s", err, out)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr, err := StartAll(ctx, tmp, map[string]config.ExtensionConfig{
		"pgproxy": {
			Command: binPath,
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

func TestDiscoverBinaryRejectsTraversal(t *testing.T) {
	if _, err := discoverBinary(os.TempDir(), "bad", "../evil"); err == nil {
		t.Fatalf("expected traversal error")
	}
}
