package cdp

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// DiscoverChrome locates a local Chrome or Chromium binary with zero external
// downloads. Precedence:
//  1. RIG_CHROME_BIN environment variable
//  2. Well-known macOS application bundles
//  3. Playwright-cached Chromium binaries (macOS & Linux)
//  4. PATH executables (chromium, chromium-browser, google-chrome, google-chrome-stable)
func DiscoverChrome() (string, error) {
	if env := strings.TrimSpace(os.Getenv("RIG_CHROME_BIN")); env != "" {
		if isExecutableFile(env) {
			return env, nil
		}
		return "", fmt.Errorf("RIG_CHROME_BIN=%q is not an executable file", env)
	}

	candidates := []string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
		"/Applications/Google Chrome Canary.app/Contents/MacOS/Google Chrome Canary",
		"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
		"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
	}

	if home, err := os.UserHomeDir(); err == nil && home != "" {
		playwrightGlobs := []string{
			filepath.Join(home, "Library/Caches/ms-playwright/chromium-*/chrome-mac*/Chromium.app/Contents/MacOS/Chromium"),
			filepath.Join(home, "Library/Caches/ms-playwright/chromium-*/chrome-mac*/Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing"),
			filepath.Join(home, "Library/Caches/ms-playwright/chromium_headless_shell-*/chrome-*/chrome-headless-shell"),
			filepath.Join(home, ".cache/ms-playwright/chromium-*/chrome-linux*/chrome"),
			filepath.Join(home, ".cache/ms-playwright/chromium_headless_shell-*/chrome-linux*/chrome-headless-shell"),
		}
		for _, g := range playwrightGlobs {
			if matches, err := filepath.Glob(g); err == nil && len(matches) > 0 {
				sort.Sort(sort.Reverse(sort.StringSlice(matches)))
				candidates = append(candidates, matches...)
			}
		}
	}

	for _, p := range candidates {
		if isExecutableFile(p) {
			return p, nil
		}
	}

	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable"} {
		if p, err := exec.LookPath(name); err == nil && isExecutableFile(p) {
			return p, nil
		}
	}

	return "", fmt.Errorf("no local Chrome/Chromium binary found (set RIG_CHROME_BIN=/path/to/chrome or install Chrome/Chromium)")
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0111 != 0
}
