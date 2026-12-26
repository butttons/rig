package mote

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// DiscoverMote locates the local mote CLI binary.
// Precedence:
//  1. RIG_MOTE_BIN environment variable
//  2. mote executable on PATH
func DiscoverMote() (string, error) {
	if env := strings.TrimSpace(os.Getenv("RIG_MOTE_BIN")); env != "" {
		if isExecutableFile(env) {
			return env, nil
		}
		return "", fmt.Errorf("RIG_MOTE_BIN=%q is not an executable file", env)
	}
	if p, err := exec.LookPath("mote"); err == nil && isExecutableFile(p) {
		return p, nil
	}
	return "", fmt.Errorf("no local mote binary found (set RIG_MOTE_BIN=/path/to/mote or install mote on PATH)")
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0111 != 0
}
