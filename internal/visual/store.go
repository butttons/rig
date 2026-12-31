package visual

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/butttons/rig/internal/driver"
)

const (
	DefaultBaselinesDir = "rig/baselines"
	DefaultOutDir       = ".rig/out"
)

// FrameResult captures the diff and invariant outcome for a single screenshot state.
type FrameResult struct {
	Flow           string                    `json:"flow"`
	State          string                    `json:"state"`
	Actor          string                    `json:"actor,omitempty"`
	Status         string                    `json:"status"` // match | changed | new | error
	ChangedPixels  int                       `json:"changed_pixels,omitempty"`
	TotalPixels    int                       `json:"total_pixels,omitempty"`
	ChangedPercent float64                   `json:"changed_percent,omitempty"`
	SizeMismatch   bool                      `json:"size_mismatch,omitempty"`
	BaselinePath   string                    `json:"baseline_path,omitempty"`
	ActualPath     string                    `json:"actual_path,omitempty"`
	DiffPath       string                    `json:"diff_path,omitempty"`
	Invariants     []driver.InvariantFailure `json:"invariants,omitempty"`
	Error          string                    `json:"error,omitempty"`
}

// VideoResult captures metadata for a recorded flow video or GIF.
type VideoResult struct {
	Flow       string `json:"flow"`
	Actor      string `json:"actor,omitempty"`
	Format     string `json:"format"`
	Path       string `json:"path"`
	Frames     int    `json:"frames"`
	DurationMS int64  `json:"duration_ms"`
	Bytes      int64  `json:"bytes"`
	Passed     bool   `json:"passed"`
	Width      int    `json:"width,omitempty"`
	Height     int    `json:"height,omitempty"`
	StartMS    int64  `json:"start_ms,omitempty"`
}

// RunReport summarizes all visual frames and recordings in a run.
type RunReport struct {
	GeneratedAt   string        `json:"generated_at"`
	BaselinesDir  string        `json:"baselines_dir"`
	OutDir        string        `json:"out_dir"`
	TotalFrames   int           `json:"total_frames"`
	Matched       int           `json:"matched"`
	Changed       int           `json:"changed"`
	NewFrames     int           `json:"new_frames"`
	InvariantErrs int           `json:"invariant_errors"`
	FilmstripPath string        `json:"filmstrip_path,omitempty"`
	Frames        []FrameResult `json:"frames"`
	SuiteVideo    *VideoResult  `json:"suite_video,omitempty"`
	Videos        []VideoResult `json:"videos,omitempty"`
}

// Store manages baseline PNGs, actual run outputs, diffs, reports, and blessing.
type Store struct {
	BaselinesDir string
	OutDir       string

	mu         sync.Mutex
	frames     []FrameResult
	videos     []VideoResult
	suiteVideo *VideoResult
}

// NewStore creates a Store with default directories when empty.
func NewStore(baselinesDir, outDir string) *Store {
	if strings.TrimSpace(baselinesDir) == "" {
		baselinesDir = DefaultBaselinesDir
	}
	if strings.TrimSpace(outDir) == "" {
		outDir = DefaultOutDir
	}
	return &Store{
		BaselinesDir: baselinesDir,
		OutDir:       outDir,
	}
}

// Record saves actualPNG to .rig/out/actual/<flow>/<state>[--<actor>].png, compares against
// rig/baselines/<flow>/<state>--<actor>.png (when actor is set) falling back to
// rig/baselines/<flow>/<state>.png, and records the FrameResult.
func (s *Store) Record(flow, state, actor string, actualPNG []byte, invariants []driver.InvariantFailure, opts DiffOptions) (FrameResult, error) {
	safeFlow := sanitizeSegment(flow)
	safeState := sanitizeSegment(state)
	baseRel := filepath.Join(safeFlow, safeState+".png")
	outRel := baseRel
	hasActor := strings.TrimSpace(actor) != ""
	if hasActor {
		outRel = filepath.Join(safeFlow, safeState+"--"+sanitizeSegment(actor)+".png")
	}

	actualPath := filepath.Join(s.OutDir, "actual", outRel)
	if err := os.MkdirAll(filepath.Dir(actualPath), 0o755); err != nil {
		return FrameResult{}, err
	}
	if err := os.WriteFile(actualPath, actualPNG, 0o644); err != nil {
		return FrameResult{}, err
	}

	baselinePath := filepath.Join(s.BaselinesDir, baseRel)
	var baseBytes []byte
	var err error
	if hasActor {
		actorBaselinePath := filepath.Join(s.BaselinesDir, outRel)
		baseBytes, err = os.ReadFile(actorBaselinePath)
		if err == nil {
			baselinePath = actorBaselinePath
		} else if os.IsNotExist(err) {
			baseBytes, err = os.ReadFile(baselinePath)
		} else {
			baselinePath = actorBaselinePath
		}
	} else {
		baseBytes, err = os.ReadFile(baselinePath)
	}

	fr := FrameResult{
		Flow:         flow,
		State:        state,
		Actor:        actor,
		BaselinePath: baselinePath,
		ActualPath:   actualPath,
		Invariants:   invariants,
	}

	if err != nil {
		if os.IsNotExist(err) {
			fr.Status = "new"
			fr.BaselinePath = ""
		} else {
			fr.Status = "error"
			fr.Error = err.Error()
		}
	} else {
		diffRes, err := ComparePNG(baseBytes, actualPNG, opts)
		if err != nil {
			fr.Status = "error"
			fr.Error = err.Error()
		} else {
			fr.ChangedPixels = diffRes.ChangedPixels
			fr.TotalPixels = diffRes.TotalPixels
			fr.ChangedPercent = diffRes.ChangedPercent
			fr.SizeMismatch = diffRes.SizeMismatch
			if diffRes.Identical {
				fr.Status = "match"
			} else {
				fr.Status = "changed"
				diffPath := filepath.Join(s.OutDir, "diff", outRel)
				if err := os.MkdirAll(filepath.Dir(diffPath), 0o755); err != nil {
					return fr, err
				}
				if err := os.WriteFile(diffPath, diffRes.DiffPNG, 0o644); err != nil {
					return fr, err
				}
				fr.DiffPath = diffPath
			}
		}
	}

	s.mu.Lock()
	s.frames = append(s.frames, fr)
	s.mu.Unlock()
	return fr, nil
}

// RecordVideo appends a recorded video or GIF entry to the store.
func (s *Store) RecordVideo(v VideoResult) {
	s.mu.Lock()
	s.videos = append(s.videos, v)
	s.mu.Unlock()
}

// UpdateVideo updates the matching recorded video entry (by flow and actor) in place.
func (s *Store) UpdateVideo(flow, actor string, fn func(*VideoResult)) {
	s.mu.Lock()
	for i := range s.videos {
		if s.videos[i].Flow == flow && s.videos[i].Actor == actor {
			fn(&s.videos[i])
			break
		}
	}
	s.mu.Unlock()
}

// SetSuiteVideo stores metadata for the stitched full-suite reel.
func (s *Store) SetSuiteVideo(v VideoResult) {
	s.mu.Lock()
	cp := v
	s.suiteVideo = &cp
	s.mu.Unlock()
}

// BuildReport creates a sorted RunReport from all recorded frames and videos.
func (s *Store) BuildReport() *RunReport {
	s.mu.Lock()
	frames := make([]FrameResult, len(s.frames))
	copy(frames, s.frames)
	videos := make([]VideoResult, len(s.videos))
	copy(videos, s.videos)
	var suiteVideo *VideoResult
	if s.suiteVideo != nil {
		cp := *s.suiteVideo
		suiteVideo = &cp
	}
	s.mu.Unlock()

	sort.Slice(frames, func(i, j int) bool {
		if frames[i].Flow != frames[j].Flow {
			return frames[i].Flow < frames[j].Flow
		}
		if frames[i].State != frames[j].State {
			return frames[i].State < frames[j].State
		}
		return frames[i].Actor < frames[j].Actor
	})
	sort.Slice(videos, func(i, j int) bool {
		if videos[i].Flow != videos[j].Flow {
			return videos[i].Flow < videos[j].Flow
		}
		if videos[i].Actor != videos[j].Actor {
			return videos[i].Actor < videos[j].Actor
		}
		return videos[i].Path < videos[j].Path
	})

	rep := &RunReport{
		GeneratedAt:  time.Now().UTC().Format(time.RFC3339),
		BaselinesDir: s.BaselinesDir,
		OutDir:       s.OutDir,
		TotalFrames:  len(frames),
		Frames:       frames,
		SuiteVideo:   suiteVideo,
		Videos:       videos,
	}
	for _, f := range frames {
		switch f.Status {
		case "match":
			rep.Matched++
		case "changed":
			rep.Changed++
		case "new":
			rep.NewFrames++
		}
		rep.InvariantErrs += len(f.Invariants)
	}
	return rep
}

// SaveReport writes report.json and diff.html into OutDir.
func (s *Store) SaveReport(rep *RunReport) error {
	if err := os.MkdirAll(s.OutDir, 0o755); err != nil {
		return err
	}
	filmPath, err := GenerateFilmstrip(rep)
	if err != nil {
		return err
	}
	rep.FilmstripPath = filmPath

	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(s.OutDir, "report.json"), b, 0o644)
}

// LoadReport reads report.json from outDir.
func LoadReport(outDir string) (*RunReport, error) {
	if strings.TrimSpace(outDir) == "" {
		outDir = DefaultOutDir
	}
	path := filepath.Join(outDir, "report.json")
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rep RunReport
	if err := json.Unmarshal(b, &rep); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &rep, nil
}

// Bless copies PNGs from .rig/out/actual/ into rig/baselines/, optionally filtered
// by substring against "<flow>/<state>".
func Bless(outDir, baselinesDir, filter string) ([]string, error) {
	if strings.TrimSpace(outDir) == "" {
		outDir = DefaultOutDir
	}
	if strings.TrimSpace(baselinesDir) == "" {
		baselinesDir = DefaultBaselinesDir
	}
	actualRoot := filepath.Join(outDir, "actual")
	if _, err := os.Stat(actualRoot); err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("no actual screenshots found in %s (run `rig run` first)", actualRoot)
		}
		return nil, err
	}

	filter = strings.TrimSpace(filter)
	var blessed []string
	err := filepath.WalkDir(actualRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(strings.ToLower(d.Name()), ".png") {
			return nil
		}
		rel, err := filepath.Rel(actualRoot, path)
		if err != nil {
			return err
		}
		key := strings.TrimSuffix(filepath.ToSlash(rel), ".png")
		if filter != "" && !strings.Contains(key, filter) {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		dst := filepath.Join(baselinesDir, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return err
		}
		blessed = append(blessed, dst)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(blessed)
	return blessed, nil
}

// SanitizeSegment normalizes a flow, state, or actor identifier for safe filenames.
func SanitizeSegment(s string) string {
	return sanitizeSegment(s)
}

func sanitizeSegment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "default"
	}
	repl := strings.NewReplacer("/", "_", "\\", "_", "..", "_", " ", "_")
	return repl.Replace(s)
}
