package packs

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/butttons/rig/internal/config"
)

//go:embed *.jsonc
var EmbeddedFS embed.FS

// LoadedPack pairs a parsed Pack with its source path (embedded or local).
type LoadedPack struct {
	Pack   *config.Pack
	Source string
}

// LoadAll loads all embedded packs and overlays any *.jsonc packs from overrideDir.
// Local packs with the same pack name replace embedded ones.
func LoadAll(overrideDir string) ([]*config.Pack, []LoadedPack, error) {
	byName := map[string]LoadedPack{}

	entries, err := EmbeddedFS.ReadDir(".")
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonc") {
			continue
		}
		b, err := EmbeddedFS.ReadFile(e.Name())
		if err != nil {
			return nil, nil, err
		}
		p, err := config.ParsePack(b, "embedded://packs/"+e.Name())
		if err != nil {
			return nil, nil, err
		}
		byName[p.Name] = LoadedPack{Pack: p, Source: "embedded://packs/" + e.Name()}
	}

	if overrideDir != "" {
		if _, err := os.Stat(overrideDir); err == nil {
			files, err := config.DiscoverJSONC(overrideDir)
			if err != nil {
				return nil, nil, err
			}
			for _, f := range files {
				p, err := config.LoadPack(f)
				if err != nil {
					return nil, nil, fmt.Errorf("load local pack %s: %w", f, err)
				}
				abs, _ := filepath.Abs(f)
				if abs == "" {
					abs = f
				}
				byName[p.Name] = LoadedPack{Pack: p, Source: abs}
			}
		}
	}

	names := make([]string, 0, len(byName))
	for k := range byName {
		names = append(names, k)
	}
	sort.Strings(names)

	packsList := make([]*config.Pack, 0, len(names))
	loadedList := make([]LoadedPack, 0, len(names))
	for _, n := range names {
		lp := byName[n]
		packsList = append(packsList, lp.Pack)
		loadedList = append(loadedList, lp)
	}
	return packsList, loadedList, nil
}
