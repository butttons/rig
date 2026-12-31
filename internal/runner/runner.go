package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/butttons/rig/internal/cdp"
	"github.com/butttons/rig/internal/config"
	"github.com/butttons/rig/internal/driver"
	"github.com/butttons/rig/internal/ext"
	"github.com/butttons/rig/internal/mote"
	"github.com/butttons/rig/internal/sim"
	"github.com/butttons/rig/internal/timeexpr"
	"github.com/butttons/rig/internal/video"
	"github.com/butttons/rig/internal/visual"
)

// Options configures a matrix flow run.
type Options struct {
	Config      *config.Config
	Flows       []*config.Flow
	Sim         *sim.Engine   // optional in-process simulator (cloned per worker for <1ms isolation)
	SimBaseURL  string        // optional external running simulator URL (routes sim.* via /_sim/* HTTP)
	Extensions  *ext.Manager  // optional running rig-ext-* extensions (for ext.<name>.<verb> steps)
	Browser     *cdp.Browser  // optional pre-launched Chromium instance (auto-launched if nil and any flow uses cdp.*)
	Mote        *mote.Options // optional mote driver options override (used when cfg.Driver == "mote")
	Visual      *visual.Store // optional visual diff store (defaults to rig/baselines & .rig/out)
	OutDir      string        // optional output directory for trace.json (defaults to Visual.OutDir when set)
	FlowFilter   string
	ActorFilter  string
	Concurrency  int
	BaseDir      string // optional config directory for resolving relative paths (e.g. cdp.upload_file)
	RecordFormat  string // "", "auto", "mp4", or "gif"
	NoStitch      bool   // disable automatic stitched suite.<ext> reel when recording
	PerFlowVideos bool   // also encode individual per-flow <flow>--<actor>.<ext> clips (default false when stitching)
	SlowMoMS      int    // optional per-UI-step delay in milliseconds (default 0)
	Client       *http.Client
}

// CaseResult is the outcome of running one (flow, actor) pair.
type CaseResult struct {
	FlowID    string        `json:"flow_id"`
	Actor     string        `json:"actor"`
	Plan      string        `json:"plan,omitempty"`
	Role      string        `json:"role,omitempty"`
	Tenant    string        `json:"tenant,omitempty"`
	Passed    bool          `json:"passed"`
	Duration  time.Duration `json:"duration_ns"`
	StepsRun  int           `json:"steps_run"`
	FailedAt  string        `json:"failed_at,omitempty"`
	RootCause string        `json:"root_cause,omitempty"`
	Repro     string        `json:"repro,omitempty"`
}

// FailureCluster groups failed matrix cases by identical root-cause signature.
type FailureCluster struct {
	Signature string       `json:"signature"`
	Count     int          `json:"count"`
	Cases     []CaseResult `json:"cases"`
	Repro     string       `json:"repro"`
}

// Report summarizes the full matrix execution.
type Report struct {
	Total      int               `json:"total"`
	Passed     int               `json:"passed"`
	Failed     int               `json:"failed"`
	DurationMS int64             `json:"duration_ms"`
	Results    []CaseResult      `json:"results"`
	Clusters   []FailureCluster  `json:"clusters,omitempty"`
	Visual     *visual.RunReport `json:"visual,omitempty"`
	TracePath  string            `json:"trace_path,omitempty"`
}

type workItem struct {
	flow      *config.Flow
	actorName string
	actor     config.ActorConfig
}

// Run executes the (flows x actors) matrix in parallel with per-case simulator snapshot isolation.
func Run(ctx context.Context, opts Options) (*Report, error) {
	start := time.Now()
	cfg := opts.Config
	if cfg == nil {
		cfg = config.DefaultConfig()
	}
	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = cfg.Concurrency
	}
	if concurrency <= 0 {
		concurrency = 8
	}
	client := opts.Client
	if client == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConns = concurrency * 4
		tr.MaxIdleConnsPerHost = concurrency * 2
		client = &http.Client{Timeout: 10 * time.Second, Transport: tr}
	}

	items := buildMatrix(cfg, opts.Flows, opts.FlowFilter, opts.ActorFilter)
	results := make([]CaseResult, len(items))
	traces := make([]FlowTrace, len(items))

	if len(items) == 0 {
		return &Report{DurationMS: time.Since(start).Milliseconds()}, nil
	}

	itemNeedsUI := make([]bool, len(items))
	itemNeedsMote := make([]bool, len(items))
	needsUI := false
	for i, it := range items {
		for _, st := range it.flow.Steps {
			if isUIStep(st.Kind) {
				itemNeedsUI[i] = true
				needsUI = true
			}
			if strings.HasPrefix(st.Kind, "mote.") {
				itemNeedsMote[i] = true
			}
		}
	}

	useMote := cfg.Driver == "mote"
	needsCDP := false
	for i := range items {
		if itemNeedsUI[i] && !useMote && !itemNeedsMote[i] {
			needsCDP = true
			break
		}
	}

	// Launch headless Chromium asynchronously so non-CDP flows (http, mcp, parity, sim.*)
	// run immediately at t=0 in parallel with browser startup.
	browser := opts.Browser
	var browserLaunchErr error
	var browserReady chan struct{}
	if needsCDP && browser == nil {
		browserReady = make(chan struct{})
		go func() {
			defer close(browserReady)
			b, err := cdp.Launch(ctx, cdp.Options{MaxTabs: concurrency})
			if err != nil {
				browserLaunchErr = err
			} else {
				browser = b
			}
		}()
		defer func() {
			<-browserReady
			if browser != nil {
				_ = browser.Close()
			}
		}()
	}
	getBrowser := func() (*cdp.Browser, error) {
		if browserReady != nil {
			<-browserReady
		}
		return browser, browserLaunchErr
	}

	var moteOpts *mote.Options
	anyMote := useMote
	if !anyMote {
		for _, nm := range itemNeedsMote {
			if nm {
				anyMote = true
				break
			}
		}
	}
	if anyMote {
		mo := moteOptsFromConfig(cfg.Mote)
		if opts.Mote != nil {
			mo = *opts.Mote
		}
		moteOpts = &mo
	}

	recordFormat, err := video.ResolveFormat(opts.RecordFormat)
	if err != nil {
		return nil, err
	}

	visStore := opts.Visual
	if visStore == nil && needsUI {
		outDir := opts.OutDir
		if outDir == "" {
			outDir = visual.DefaultOutDir
		}
		visStore = visual.NewStore("", outDir)
	}

	writePerFlow := opts.PerFlowVideos || opts.NoStitch
	var encodeWG sync.WaitGroup
	var segMu sync.Mutex
	var recordedSegments []video.Segment
	var onSegment func(video.Segment)
	if !opts.NoStitch {
		onSegment = func(seg video.Segment) {
			segMu.Lock()
			recordedSegments = append(recordedSegments, seg)
			segMu.Unlock()
		}
	}

	workerCount := concurrency
	if workerCount > len(items) {
		workerCount = len(items)
	}

	type workerSim struct {
		eng      *sim.Engine
		srv      *httptest.Server
		baseSnap string
		cfg      *config.Config
	}

	var simPool chan *workerSim
	if opts.Sim != nil {
		simPool = make(chan *workerSim, workerCount)
		var created []*workerSim
		for w := 0; w < workerCount; w++ {
			ws := &workerSim{cfg: cfg}
			if localSim, err := opts.Sim.Clone(); err == nil {
				localSimSrv := httptest.NewServer(localSim)
				baseSnap, _ := localSim.Snapshot()
				ws.eng = localSim
				ws.srv = localSimSrv
				ws.baseSnap = baseSnap
				ws.cfg = cloneConfigWithSimSurface(cfg, localSimSrv.URL, "")
			}
			created = append(created, ws)
			simPool <- ws
		}
		defer func() {
			for _, ws := range created {
				if ws.srv != nil {
					ws.srv.Close()
				}
				if ws.eng != nil {
					_ = ws.eng.Close()
				}
			}
		}()
	}

	baseCfg := cfg
	if opts.Sim == nil && opts.SimBaseURL != "" {
		baseCfg = cloneConfigWithSimSurface(cfg, opts.SimBaseURL, "")
	}

	sem := make(chan struct{}, workerCount)
	execIdx := func(idx int) {
		if err := ctx.Err(); err != nil {
			it := items[idx]
			results[idx] = CaseResult{
				FlowID:    it.flow.ID,
				Actor:     it.actorName,
				Plan:      it.actor.Plan,
				Role:      it.actor.Role,
				Tenant:    it.actor.Tenant,
				Passed:    false,
				FailedAt:  "cancelled",
				RootCause: err.Error(),
				Repro:     fmt.Sprintf("rig run --flow %s --actor %s", it.flow.ID, it.actorName),
			}
			traces[idx] = FlowTrace{
				FlowID: it.flow.ID,
				Actor:  it.actorName,
				Plan:   it.actor.Plan,
				Role:   it.actor.Role,
				Tenant: it.actor.Tenant,
				Status: "fail",
				Error:  err.Error(),
			}
			return
		}
		var curBrowser *cdp.Browser
		var curBrowserErr error
		if itemNeedsUI[idx] && needsCDP && !itemNeedsMote[idx] {
			// Wait for browser startup before occupying a worker slot so non-CDP flows
			// can drain concurrently while Chromium is booting.
			curBrowser, curBrowserErr = getBrowser()
		}

		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			it := items[idx]
			results[idx] = CaseResult{
				FlowID:    it.flow.ID,
				Actor:     it.actorName,
				Plan:      it.actor.Plan,
				Role:      it.actor.Role,
				Tenant:    it.actor.Tenant,
				Passed:    false,
				FailedAt:  "cancelled",
				RootCause: ctx.Err().Error(),
				Repro:     fmt.Sprintf("rig run --flow %s --actor %s", it.flow.ID, it.actorName),
			}
			traces[idx] = FlowTrace{
				FlowID: it.flow.ID,
				Actor:  it.actorName,
				Plan:   it.actor.Plan,
				Role:   it.actor.Role,
				Tenant: it.actor.Tenant,
				Status: "fail",
				Error:  ctx.Err().Error(),
			}
			return
		}
		defer func() { <-sem }()

		var localSim *sim.Engine
		runCfg := baseCfg
		if simPool != nil {
			ws := <-simPool
			defer func() { simPool <- ws }()
			if ws.eng != nil && ws.baseSnap != "" {
				_ = ws.eng.Restore(ws.baseSnap)
			}
			localSim = ws.eng
			runCfg = ws.cfg
		}
		results[idx], traces[idx] = runOne(ctx, runCfg, client, localSim, opts.SimBaseURL, opts.Extensions, curBrowser, curBrowserErr, moteOpts, visStore, opts.BaseDir, recordFormat, writePerFlow, opts.SlowMoMS, &encodeWG, onSegment, items[idx])
	}

	var parallelIndices []int
	serialGroups := make(map[string][]int)
	var serialOrder []string
	for i, it := range items {
		if it.flow.Serial {
			if _, exists := serialGroups[it.flow.ID]; !exists {
				serialOrder = append(serialOrder, it.flow.ID)
			}
			serialGroups[it.flow.ID] = append(serialGroups[it.flow.ID], i)
		} else {
			parallelIndices = append(parallelIndices, i)
		}
	}

	// Longest-processing-time-first ordering for parallel flows: launch non-UI flows
	// immediately while Chrome boots, and dispatch heaviest UI flows first once ready
	// to minimize multi-wave tail latency.
	sort.SliceStable(parallelIndices, func(a, b int) bool {
		ia, ib := parallelIndices[a], parallelIndices[b]
		if itemNeedsUI[ia] != itemNeedsUI[ib] {
			return !itemNeedsUI[ia]
		}
		return len(items[ia].flow.Steps) > len(items[ib].flow.Steps)
	})

	var wg sync.WaitGroup
	for _, idx := range parallelIndices {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			execIdx(i)
		}(idx)
	}
	for _, flowID := range serialOrder {
		indices := serialGroups[flowID]
		wg.Add(1)
		go func(group []int) {
			defer wg.Done()
			for _, i := range group {
				execIdx(i)
			}
		}(indices)
	}
	wg.Wait()
	encodeWG.Wait()

	if recordFormat != "" && !opts.NoStitch && len(recordedSegments) > 0 {
		outDir := visual.DefaultOutDir
		if visStore != nil && visStore.OutDir != "" {
			outDir = visStore.OutDir
		}
		suitePath := filepath.Join(outDir, "videos", "suite."+recordFormat)
		var stats video.StitchStats
		var stitchErr error
		if recordFormat == "mp4" {
			stats, stitchErr = video.StitchMP4(recordedSegments, suitePath)
		} else {
			stats, stitchErr = video.StitchGIF(recordedSegments, suitePath)
		}
		if stitchErr == nil && visStore != nil {
			for _, tm := range stats.Timings {
				tCopy := tm
				visStore.UpdateVideo(tCopy.Flow, tCopy.Actor, func(v *visual.VideoResult) {
					v.StartMS = tCopy.StartMS
					if v.Width == 0 {
						v.Width = tCopy.Width
					}
					if v.Height == 0 {
						v.Height = tCopy.Height
					}
				})
			}
			var size int64
			if info, statErr := os.Stat(suitePath); statErr == nil {
				size = info.Size()
			}
			visStore.SetSuiteVideo(visual.VideoResult{
				Flow:       "suite",
				Format:     recordFormat,
				Path:       suitePath,
				Frames:     stats.Frames,
				DurationMS: stats.DurationMS,
				Bytes:      size,
				Passed:     true,
			})
		}
	}

	rep := &Report{
		Total:      len(results),
		DurationMS: time.Since(start).Milliseconds(),
		Results:    results,
	}
	if visStore != nil {
		vr := visStore.BuildReport()
		if vr.TotalFrames > 0 || len(vr.Videos) > 0 || vr.SuiteVideo != nil {
			_ = visStore.SaveReport(vr)
			rep.Visual = vr
		}
	}
	secrets := collectSecrets(cfg)
	for i := range results {
		if results[i].RootCause != "" {
			results[i].RootCause = redactSecrets(results[i].RootCause, secrets)
		}
	}

	traceDir := strings.TrimSpace(opts.OutDir)
	if traceDir == "" && visStore != nil && strings.TrimSpace(visStore.OutDir) != "" {
		traceDir = visStore.OutDir
	}
	if traceDir != "" {
		tr := buildTrace(traceDir, rep.DurationMS, traces, secrets)
		if tp, err := SaveTrace(traceDir, tr); err == nil {
			rep.TracePath = tp
		}
	}

	clusterMap := map[string]*FailureCluster{}
	for _, r := range results {
		if r.Passed {
			rep.Passed++
			continue
		}
		rep.Failed++
		sig := redactSecrets(r.FailedAt+": "+r.RootCause, secrets)
		cl, ok := clusterMap[sig]
		if !ok {
			cl = &FailureCluster{Signature: sig, Repro: r.Repro}
			clusterMap[sig] = cl
		}
		cl.Count++
		cl.Cases = append(cl.Cases, r)
	}
	for _, cl := range clusterMap {
		rep.Clusters = append(rep.Clusters, *cl)
	}
	sort.Slice(rep.Clusters, func(i, j int) bool {
		if rep.Clusters[i].Count != rep.Clusters[j].Count {
			return rep.Clusters[i].Count > rep.Clusters[j].Count
		}
		return rep.Clusters[i].Signature < rep.Clusters[j].Signature
	})
	return rep, nil
}

func buildMatrix(cfg *config.Config, flows []*config.Flow, flowFilter, actorFilter string) []workItem {
	actorNames := make([]string, 0, len(cfg.Actors))
	for name := range cfg.Actors {
		actorNames = append(actorNames, name)
	}
	sort.Strings(actorNames)
	if len(actorNames) == 0 {
		actorNames = []string{"default"}
	}

	var items []workItem
	for _, fl := range flows {
		if flowFilter != "" && fl.ID != flowFilter {
			continue
		}
		selected := actorNames
		if len(fl.Actors) > 0 && !(len(fl.Actors) == 1 && fl.Actors[0] == "*") {
			selected = fl.Actors
		}
		for _, an := range selected {
			if actorFilter != "" && an != actorFilter {
				continue
			}
			ac := cfg.Actors[an]
			items = append(items, workItem{flow: fl, actorName: an, actor: ac})
		}
	}
	return items
}

func runOne(ctx context.Context, cfg *config.Config, client *http.Client, localSim *sim.Engine, simBaseURL string, extMgr *ext.Manager, browser *cdp.Browser, browserLaunchErr error, moteOpts *mote.Options, visStore *visual.Store, baseDir, recordFormat string, writePerFlow bool, slowMoMS int, encodeWG *sync.WaitGroup, onSegment func(video.Segment), item workItem) (CaseResult, FlowTrace) {
	start := time.Now()
	res := CaseResult{
		FlowID: item.flow.ID,
		Actor:  item.actorName,
		Plan:   item.actor.Plan,
		Role:   item.actor.Role,
		Tenant: item.actor.Tenant,
		Passed: true,
	}
	ft := FlowTrace{
		FlowID: item.flow.ID,
		Actor:  item.actorName,
		Plan:   item.actor.Plan,
		Role:   item.actor.Role,
		Tenant: item.actor.Tenant,
		Status: "pass",
		Steps:  make([]StepTrace, 0, len(item.flow.Steps)),
	}

	simNamespace := ""
	if localSim == nil && simBaseURL != "" && !item.flow.Serial {
		simNamespace = item.flow.ID + "/" + item.actorName
		cfg = cloneConfigWithSimSurface(cfg, simBaseURL, simNamespace)
	}

	actorCopy := item.actor
	vars := make(map[string]string, len(item.actor.Vars)+4)
	for k, v := range item.actor.Vars {
		vars[k] = v
	}
	if simSurf, ok := cfg.Surfaces["sim"]; ok && simSurf.BaseURL != "" {
		vars["__rig_sim_url"] = strings.TrimRight(simSurf.BaseURL, "/")
	}
	for k, v := range extMgr.Vars() {
		vars[k] = v
	}
	actorCopy.Vars = vars

	var ui driver.UIDriver
	var cdpPage *cdp.Page
	canRecord := recordFormat != "" && flowHasBrowserStep(item.flow)
	ranBrowserStep := false
	defer func() {
		if cdpPage != nil && canRecord {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			frames, _ := cdpPage.StopRecording(stopCtx)
			cancel()
			if ranBrowserStep && len(frames) > 0 {
				dedup := video.Deduplicate(frames)
				durMS := video.DurationMS(frames)
				passed := res.Passed
				if onSegment != nil && len(dedup) > 0 {
					onSegment(video.Segment{
						Flow:       item.flow.ID,
						Actor:      item.actorName,
						Passed:     passed,
						DurationMS: durMS,
						Frames:     dedup,
					})
				}
				if !writePerFlow {
					if visStore != nil {
						visStore.RecordVideo(visual.VideoResult{
							Flow:       item.flow.ID,
							Actor:      item.actorName,
							Format:     recordFormat,
							Frames:     len(dedup),
							DurationMS: durMS,
							Passed:     passed,
						})
					}
				} else if encodeWG != nil {
					outDir := visual.DefaultOutDir
					if visStore != nil && visStore.OutDir != "" {
						outDir = visStore.OutDir
					}
					safeFlow := visual.SanitizeSegment(item.flow.ID)
					safeActor := visual.SanitizeSegment(item.actorName)
					fileName := fmt.Sprintf("%s--%s.%s", safeFlow, safeActor, recordFormat)
					outPath := filepath.Join(outDir, "videos", fileName)
					flowID := item.flow.ID
					actorName := item.actorName
					fmtName := recordFormat
					store := visStore
					encodeWG.Add(1)
					go func() {
						defer encodeWG.Done()
						var encErr error
						if fmtName == "mp4" {
							encErr = video.EncodeMP4(frames, outPath)
						} else {
							encErr = video.EncodeGIF(frames, outPath)
						}
						if encErr != nil {
							return
						}
						var size int64
						if info, err := os.Stat(outPath); err == nil {
							size = info.Size()
						}
						if store != nil {
							store.RecordVideo(visual.VideoResult{
								Flow:       flowID,
								Actor:      actorName,
								Format:     fmtName,
								Path:       outPath,
								Frames:     len(dedup),
								DurationMS: durMS,
								Bytes:      size,
								Passed:     passed,
							})
						}
					}()
				}
			}
		}
		if ui != nil {
			_ = ui.Close()
		}
	}()

	failed := false
	for i, step := range item.flow.Steps {
		stepStart := time.Now()
		stepLabel := step.Name
		if stepLabel == "" {
			stepLabel = fmt.Sprintf("step[%d](%s)", i, step.Kind)
		}
		st := StepTrace{
			Index:  i,
			Name:   step.Name,
			Verb:   step.Kind,
			Target: stepTargetPreview(step, item.actorName, actorCopy),
			Status: "pass",
		}
		if failed {
			st.Status = "skip"
			ft.Steps = append(ft.Steps, st)
			continue
		}
		if err := ctx.Err(); err != nil {
			res.Passed = false
			res.FailedAt = stepLabel
			res.RootCause = err.Error()
			res.Repro = fmt.Sprintf("rig run --flow %s --actor %s", item.flow.ID, item.actorName)
			st.Status = "fail"
			st.Error = err.Error()
			st.DurationMS = time.Since(stepStart).Milliseconds()
			ft.Steps = append(ft.Steps, st)
			ft.Status = "fail"
			ft.Error = err.Error()
			failed = true
			continue
		}
		res.StepsRun = i + 1
		if isUIStep(step.Kind) && ui == nil {
			if moteOpts != nil && (cfg.Driver == "mote" || strings.HasPrefix(step.Kind, "mote.")) {
				md, err := mote.New(*moteOpts)
				if err != nil {
					res.Passed = false
					res.FailedAt = stepLabel
					res.RootCause = err.Error()
					res.Repro = fmt.Sprintf("rig run --flow %s --actor %s", item.flow.ID, item.actorName)
					st.Status = "fail"
					st.Error = err.Error()
					st.DurationMS = time.Since(stepStart).Milliseconds()
					ft.Steps = append(ft.Steps, st)
					ft.Status = "fail"
					ft.Error = err.Error()
					failed = true
					continue
				}
				ui = md
			} else {
				if browserLaunchErr != nil {
					res.Passed = false
					res.FailedAt = stepLabel
					res.RootCause = browserLaunchErr.Error()
					res.Repro = fmt.Sprintf("rig run --flow %s --actor %s", item.flow.ID, item.actorName)
					st.Status = "fail"
					st.Error = browserLaunchErr.Error()
					st.DurationMS = time.Since(stepStart).Milliseconds()
					ft.Steps = append(ft.Steps, st)
					ft.Status = "fail"
					ft.Error = browserLaunchErr.Error()
					failed = true
					continue
				}
				if browser == nil {
					res.Passed = false
					res.FailedAt = stepLabel
					res.RootCause = "no CDP browser available"
					res.Repro = fmt.Sprintf("rig run --flow %s --actor %s", item.flow.ID, item.actorName)
					st.Status = "fail"
					st.Error = res.RootCause
					st.DurationMS = time.Since(stepStart).Milliseconds()
					ft.Steps = append(ft.Steps, st)
					ft.Status = "fail"
					ft.Error = res.RootCause
					failed = true
					continue
				}
				pg, err := browser.NewPage(ctx)
				if err != nil {
					res.Passed = false
					res.FailedAt = stepLabel
					res.RootCause = err.Error()
					res.Repro = fmt.Sprintf("rig run --flow %s --actor %s", item.flow.ID, item.actorName)
					st.Status = "fail"
					st.Error = err.Error()
					st.DurationMS = time.Since(stepStart).Milliseconds()
					ft.Steps = append(ft.Steps, st)
					ft.Status = "fail"
					ft.Error = err.Error()
					failed = true
					continue
				}
				if canRecord {
					_ = pg.StartRecording(ctx)
				}
				cdpPage = pg
				ui = pg
			}
		}
		if cdpPage != nil && isBrowserStep(step.Kind) {
			ranBrowserStep = true
		}
		if err := execStep(ctx, cfg, client, localSim, simBaseURL, simNamespace, extMgr, ui, visStore, item.flow.ID, item.flow.SourceDir, baseDir, item.actorName, &actorCopy, step, &st); err != nil {
			res.Passed = false
			res.FailedAt = stepLabel
			res.RootCause = err.Error()
			res.Repro = fmt.Sprintf("rig run --flow %s --actor %s", item.flow.ID, item.actorName)
			st.Status = "fail"
			st.Error = err.Error()
			st.DurationMS = time.Since(stepStart).Milliseconds()
			ft.Steps = append(ft.Steps, st)
			ft.Status = "fail"
			ft.Error = err.Error()
			failed = true
			continue
		}
		st.DurationMS = time.Since(stepStart).Milliseconds()
		ft.Steps = append(ft.Steps, st)
		if slowMoMS > 0 && isUIStep(step.Kind) {
			select {
			case <-time.After(time.Duration(slowMoMS) * time.Millisecond):
			case <-ctx.Done():
			}
		}
	}
	res.Duration = time.Since(start)
	ft.DurationMS = res.Duration.Milliseconds()
	return res, ft
}

func stepTargetPreview(step config.StepSpec, actorName string, actor config.ActorConfig) string {
	switch {
	case step.URL != "":
		return renderActorString(step.URL, actorName, actor)
	case step.Target != "":
		return renderActorString(step.Target, actorName, actor)
	case step.Selector != "":
		return renderActorString(step.Selector, actorName, actor)
	case step.Path != "":
		if step.Surface != "" {
			return step.Surface + " " + renderActorString(step.Path, actorName, actor)
		}
		return renderActorString(step.Path, actorName, actor)
	case step.Tool != "":
		if step.Surface != "" {
			return step.Surface + ":" + step.Tool
		}
		return step.Tool
	case step.State != "":
		return renderActorString(step.State, actorName, actor)
	case step.Pack != "" && step.Table != "":
		return step.Pack + "." + step.Table
	case step.Pack != "" && step.Fault != "":
		return step.Pack + "/" + step.Fault
	case step.Left != nil && step.Right != nil:
		return step.Left.Surface + " vs " + step.Right.Surface
	case step.URLPattern != "":
		return renderActorString(step.URLPattern, actorName, actor)
	case step.Button != "":
		return renderActorString(step.Button, actorName, actor)
	case step.Direction != "":
		return renderActorString(step.Direction, actorName, actor)
	case step.Script != "":
		return truncate(renderActorString(step.Script, actorName, actor), 120)
	case step.Text != "":
		return renderActorString(step.Text, actorName, actor)
	case step.Contains != "":
		return renderActorString(step.Contains, actorName, actor)
	case step.Equals != "":
		return renderActorString(step.Equals, actorName, actor)
	default:
		return ""
	}
}

func execStep(ctx context.Context, cfg *config.Config, client *http.Client, localSim *sim.Engine, simBaseURL, simNamespace string, extMgr *ext.Manager, ui driver.UIDriver, visStore *visual.Store, flowID, flowDir, baseDir, actorName string, actorPtr *config.ActorConfig, step config.StepSpec, trace *StepTrace) error {
	actor := *actorPtr
	if strings.HasPrefix(step.Kind, "ext.") {
		parts := strings.SplitN(strings.TrimPrefix(step.Kind, "ext."), ".", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return fmt.Errorf("invalid extension step kind %q (expected ext.<name>.<verb>)", step.Kind)
		}
		sr, err := extMgr.InvokeStep(ctx, parts[0], parts[1], map[string]any{
			"step":  step,
			"actor": actorName,
			"vars":  actor.Vars,
		})
		if err != nil {
			return err
		}
		if sr != nil && len(sr.Extract) > 0 {
			if actorPtr.Vars == nil {
				actorPtr.Vars = map[string]string{}
			}
			for k, v := range sr.Extract {
				actorPtr.Vars[k] = v
			}
		}
		return nil
	}
	switch step.Kind {
	case "sim.seed":
		rows := make([]map[string]any, len(step.Rows))
		for i, r := range step.Rows {
			rows[i] = renderActorMap(r, actorName, actor)
		}
		if localSim != nil {
			return localSim.Seed(step.Pack, step.Table, rows)
		}
		if simBaseURL != "" {
			return postSimControl(ctx, client, simBaseURL, simNamespace, "/_sim/seed", map[string]any{
				"pack":  step.Pack,
				"table": step.Table,
				"rows":  rows,
			}, nil)
		}
		return fmt.Errorf("sim.seed requires an active simulator (start `rig sim` or `rig up`)")

	case "sim.fault":
		if localSim != nil {
			return localSim.SetFault(step.Pack, step.Fault, step.Clear, 0)
		}
		if simBaseURL != "" {
			return postSimControl(ctx, client, simBaseURL, simNamespace, "/_sim/fault", map[string]any{
				"pack":  step.Pack,
				"fault": step.Fault,
				"clear": step.Clear,
				"count": 0,
			}, nil)
		}
		return fmt.Errorf("sim.fault requires an active simulator (start `rig sim` or `rig up`)")

	case "sim.webhook":
		target := renderActorString(step.Target, actorName, actor)
		payload := renderActorAny(step.Payload, actorName, actor)
		hdrs := renderActorHeaders(step.Headers, actorName, actor)
		if localSim != nil {
			status, body, _, _, err := localSim.TriggerWebhook(ctx, step.Pack, step.Signer, target, payload, hdrs)
			if err != nil {
				return err
			}
			return checkExpect(step.Expect, status, nil, body)
		}
		if simBaseURL != "" {
			var res struct {
				Status       int    `json:"status"`
				ResponseBody string `json:"response_body"`
			}
			if err := postSimControl(ctx, client, simBaseURL, simNamespace, "/_sim/webhook", map[string]any{
				"pack":    step.Pack,
				"signer":  step.Signer,
				"target":  target,
				"payload": payload,
				"headers": hdrs,
			}, &res); err != nil {
				return err
			}
			return checkExpect(step.Expect, res.Status, nil, []byte(res.ResponseBody))
		}
		return fmt.Errorf("sim.webhook requires an active simulator (start `rig sim` or `rig up`)")

	case "sim.assert_ledger":
		pathFilter := renderActorString(step.Path, actorName, actor)
		var count int
		if localSim != nil {
			count = len(localSim.Ledger(step.Pack, step.Method, pathFilter))
		} else if simBaseURL != "" {
			var err error
			count, err = getSimLedgerCount(ctx, client, simBaseURL, simNamespace, step.Pack, step.Method, pathFilter)
			if err != nil {
				return err
			}
		} else {
			return fmt.Errorf("sim.assert_ledger requires an active simulator (start `rig sim` or `rig up`)")
		}
		if step.Expect != nil {
			if step.Expect.ExactCount != nil && count != *step.Expect.ExactCount {
				return fmt.Errorf("ledger count=%d, want exact %d (pack=%s method=%s path=%s)", count, *step.Expect.ExactCount, step.Pack, step.Method, step.Path)
			}
			if step.Expect.MinCount != nil && count < *step.Expect.MinCount {
				return fmt.Errorf("ledger count=%d, want >= %d (pack=%s method=%s path=%s)", count, *step.Expect.MinCount, step.Pack, step.Method, step.Path)
			}
		} else if count == 0 {
			return fmt.Errorf("expected at least 1 ledger entry for pack=%s method=%s path=%s", step.Pack, step.Method, step.Path)
		}
		return nil

	case "http":
		status, reqURL, reqHdrs, reqBody, hdrs, body, err := callHTTPFull(ctx, cfg, client, actorName, actor, step.Surface, step.Method, step.Path, step.Headers, step.Body)
		if err != nil {
			return err
		}
		if trace != nil {
			secrets := collectSecrets(cfg)
			method := strings.ToUpper(step.Method)
			if method == "" {
				method = http.MethodGet
			}
			trace.Target = redactURLQueryParams(reqURL)
			trace.HTTP = &HTTPTrace{
				Method:      method,
				URL:         redactURLQueryParams(reqURL),
				Status:      status,
				ReqHeaders:  RedactHeaders(reqHdrs, secrets),
				ReqBody:     redactAndTruncateBody(reqBody, secrets, MaxTraceBodyBytes),
				RespHeaders: RedactHeaders(hdrs, secrets),
				RespBody:    redactAndTruncateBody(body, secrets, MaxTraceBodyBytes),
			}
		}
		expErr := checkExpect(step.Expect, status, hdrs, body)
		if trace != nil && step.Expect != nil {
			trace.Assertions = append(trace.Assertions, AssertionTrace{
				Label:  "expect",
				Passed: expErr == nil,
				Detail: errString(expErr),
			})
		}
		return expErr

	case "mcp":
		allowed, status, body, err := callMCP(ctx, cfg, client, actorName, actor, step.Surface, step.Tool, step.Arguments)
		if err != nil {
			return err
		}
		if trace != nil {
			secrets := collectSecrets(cfg)
			reqBytes, _ := json.Marshal(renderActorMap(step.Arguments, actorName, actor))
			surfURL := ""
			if surf, ok := cfg.Surfaces[step.Surface]; ok {
				surfURL = surf.BaseURL
			}
			trace.HTTP = &HTTPTrace{
				Method:   http.MethodPost,
				URL:      redactURLQueryParams(surfURL),
				Status:   status,
				ReqBody:  redactAndTruncateBody(reqBytes, secrets, MaxTraceBodyBytes),
				RespBody: redactAndTruncateBody(body, secrets, MaxTraceBodyBytes),
			}
		}
		if step.Expect != nil && step.Expect.Allow != nil && allowed != *step.Expect.Allow {
			err := fmt.Errorf("mcp tool %q allow=%v, want %v (body=%s)", step.Tool, allowed, *step.Expect.Allow, truncate(string(body), 200))
			if trace != nil {
				trace.Assertions = append(trace.Assertions, AssertionTrace{Label: "allow", Passed: false, Detail: err.Error()})
			}
			return err
		}
		expErr := checkExpect(step.Expect, status, nil, body)
		if trace != nil && step.Expect != nil {
			trace.Assertions = append(trace.Assertions, AssertionTrace{
				Label:  "expect",
				Passed: expErr == nil,
				Detail: errString(expErr),
			})
		}
		return expErr

	case "parity":
		if step.Left == nil || step.Right == nil {
			return fmt.Errorf("parity step requires left and right")
		}
		leftAllowed, leftDetail, err := evalParitySide(ctx, cfg, client, actorName, actor, step.Left)
		if err != nil {
			return fmt.Errorf("left(%s): %w", step.Left.Surface, err)
		}
		rightAllowed, rightDetail, err := evalParitySide(ctx, cfg, client, actorName, actor, step.Right)
		if err != nil {
			return fmt.Errorf("right(%s): %w", step.Right.Surface, err)
		}
		if leftAllowed != rightAllowed {
			return fmt.Errorf("parity mismatch: %s allow=%v (%s) vs %s allow=%v (%s)",
				step.Left.Surface, leftAllowed, leftDetail,
				step.Right.Surface, rightAllowed, rightDetail)
		}
		if step.Expect != nil && step.Expect.Allow != nil && leftAllowed != *step.Expect.Allow {
			return fmt.Errorf("both surfaces returned allow=%v, want %v", leftAllowed, *step.Expect.Allow)
		}
		return nil

	case "cdp.visit", "mote.visit", "ui.visit":
		targetURL := renderActorString(step.URL, actorName, actor)
		if targetURL == "" {
			surf, ok := cfg.Surfaces[step.Surface]
			if !ok {
				return fmt.Errorf("unknown surface %q", step.Surface)
			}
			targetURL = strings.TrimRight(surf.BaseURL, "/") + "/" + strings.TrimLeft(renderActorString(step.Path, actorName, actor), "/")
		}
		var vp *driver.Viewport
		if step.Viewport != nil {
			vp = &driver.Viewport{
				Width:             step.Viewport.Width,
				Height:            step.Viewport.Height,
				DeviceScaleFactor: step.Viewport.DeviceScaleFactor,
				Mobile:            step.Viewport.Mobile,
			}
		}
		vRes, err := ui.Visit(ctx, targetURL, driver.VisitOptions{
			Viewport:         vp,
			ColorScheme:      step.ColorScheme,
			AllowExternal:    step.AllowExternal,
			IgnoreInvariants: step.IgnoreInvariants,
		})
		if err != nil {
			return err
		}
		failures := filterStepInvariants(vRes.Failures, step.IgnoreInvariants)
		if trace != nil {
			trace.Target = targetURL
			if len(failures) > 0 {
				trace.Invariants = append(trace.Invariants, failures...)
			}
		}
		if len(failures) > 0 {
			return formatInvariantFailures(failures)
		}
		return nil

	case "cdp.click", "mote.click", "ui.click":
		return ui.Click(ctx, renderActorString(step.Selector, actorName, actor))

	case "cdp.fill", "mote.fill", "ui.fill":
		return ui.Fill(ctx, renderActorString(step.Selector, actorName, actor), renderActorString(step.Value, actorName, actor))

	case "cdp.expect_visible", "mote.expect_visible", "ui.expect_visible":
		return ui.AssertVisible(ctx, renderActorString(step.Selector, actorName, actor))

	case "cdp.check_invariants", "mote.check_invariants", "ui.check_invariants":
		failures, err := ui.CheckInvariants(ctx)
		if err != nil {
			return err
		}
		failures = filterStepInvariants(failures, step.IgnoreInvariants)
		if trace != nil && len(failures) > 0 {
			trace.Invariants = append(trace.Invariants, failures...)
		}
		if len(failures) > 0 {
			return formatInvariantFailures(failures)
		}
		return nil

	case "cdp.screenshot", "mote.screenshot", "ui.screenshot":
		invs, err := ui.CheckInvariants(ctx)
		if err != nil {
			return err
		}
		invs = filterStepInvariants(invs, step.IgnoreInvariants)
		pngBytes, err := ui.Screenshot(ctx, driver.ScreenshotOptions{FullPage: step.FullPage})
		if err != nil {
			return err
		}
		if visStore == nil {
			visStore = visual.NewStore("", "")
		}
		var dOpts visual.DiffOptions
		if step.Tolerance != nil {
			dOpts.Tolerance = *step.Tolerance
		}
		for _, m := range step.Masks {
			dOpts.Masks = append(dOpts.Masks, visual.MaskRegion{X: m.X, Y: m.Y, Width: m.Width, Height: m.Height})
		}
		for _, m := range step.MaskRegions {
			dOpts.Masks = append(dOpts.Masks, visual.MaskRegion{X: m.X, Y: m.Y, Width: m.Width, Height: m.Height})
		}
		state := renderActorString(step.State, actorName, actor)
		fr, err := visStore.Record(flowID, state, actorName, pngBytes, invs, dOpts)
		if err != nil {
			return err
		}
		if trace != nil {
			trace.Target = flowID + "/" + state
			trace.Invariants = append(trace.Invariants, invs...)
			trace.Visual = &VisualTrace{
				State:          state,
				Status:         fr.Status,
				ChangedPixels:  fr.ChangedPixels,
				TotalPixels:    fr.TotalPixels,
				ChangedPercent: fr.ChangedPercent,
				BaselinePath:   fr.BaselinePath,
				ActualPath:     fr.ActualPath,
				DiffPath:       fr.DiffPath,
			}
		}
		if len(invs) > 0 {
			return formatInvariantFailures(invs)
		}
		if fr.Status == "changed" {
			return fmt.Errorf("visual diff on %s/%s: %.2f%% changed (%d px); run `rig diff --open` or `rig bless %s/%s`",
				flowID, state, fr.ChangedPercent, fr.ChangedPixels, flowID, state)
		}
		if fr.Status == "error" {
			return fmt.Errorf("visual diff error on %s/%s: %s", flowID, state, fr.Error)
		}
		return nil

	case "cdp.press_key":
		bd, err := requireBrowserDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		return bd.PressKey(ctx, renderActorString(step.Selector, actorName, actor), renderActorString(step.Key, actorName, actor), step.Modifiers)

	case "cdp.upload_file":
		bd, err := requireBrowserDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		resolved := make([]string, len(step.Files))
		for i, f := range step.Files {
			rf, err := resolveUploadFile(renderActorString(f, actorName, actor), flowDir, baseDir)
			if err != nil {
				return err
			}
			resolved[i] = rf
		}
		return bd.UploadFile(ctx, renderActorString(step.Selector, actorName, actor), resolved)

	case "cdp.emulate_media":
		bd, err := requireBrowserDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		return bd.EmulateMedia(ctx, driver.MediaOptions{
			ReducedMotion: step.ReducedMotion,
			ColorScheme:   step.ColorScheme,
			Media:         step.Media,
		})

	case "cdp.hover":
		bd, err := requireBrowserDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		return bd.Hover(ctx, renderActorString(step.Selector, actorName, actor))

	case "cdp.drag":
		bd, err := requireBrowserDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		return bd.Drag(ctx, renderActorString(step.Selector, actorName, actor), step.DX, step.DY, step.Steps, step.DurationMS)

	case "cdp.select_option":
		bd, err := requireBrowserDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		return bd.SelectOption(ctx, renderActorString(step.Selector, actorName, actor), renderActorString(step.Value, actorName, actor))

	case "cdp.wait_for", "mote.wait_for", "ui.wait_for":
		waitOpts := driver.WaitForOptions{
			Selector:  renderActorString(step.Selector, actorName, actor),
			Text:      renderActorString(step.Text, actorName, actor),
			State:     step.State,
			TimeoutMS: step.TimeoutMS,
		}
		if md, ok := ui.(driver.MobileDriver); ok {
			return md.WaitFor(ctx, waitOpts)
		}
		bd, err := requireBrowserDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		return bd.WaitFor(ctx, waitOpts)

	case "cdp.wait_for_response":
		bd, err := requireBrowserDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		return bd.WaitForResponse(ctx, driver.WaitForResponseOptions{
			URLPattern:       renderActorString(step.URLPattern, actorName, actor),
			Method:           renderActorString(step.Method, actorName, actor),
			Status:           step.Status,
			AllowErrorStatus: step.AllowErrorStatus,
			TimeoutMS:        step.TimeoutMS,
			Since:            step.Since,
		})

	case "mote.swipe", "ui.swipe":
		md, err := requireMobileDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		sw := driver.SwipeOptions{
			Direction:  renderActorString(step.Direction, actorName, actor),
			Selector:   renderActorString(step.Selector, actorName, actor),
			DurationMS: step.DurationMS,
		}
		if step.X1 != nil && step.Y1 != nil && step.X2 != nil && step.Y2 != nil {
			sw.X1, sw.Y1, sw.X2, sw.Y2 = *step.X1, *step.Y1, *step.X2, *step.Y2
			sw.HasCoords = true
		}
		return md.Swipe(ctx, sw)

	case "mote.scroll", "ui.scroll":
		md, err := requireMobileDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		return md.Scroll(ctx, driver.ScrollOptions{
			Direction: renderActorString(step.Direction, actorName, actor),
			Amount:    step.Amount,
			Selector:  renderActorString(step.Selector, actorName, actor),
		})

	case "mote.dismiss_alert", "ui.dismiss_alert":
		md, err := requireMobileDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		return md.DismissAlert(ctx)

	case "mote.button", "ui.button":
		md, err := requireMobileDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		return md.Button(ctx, renderActorString(step.Button, actorName, actor))

	case "mote.status_bar", "ui.status_bar":
		md, err := requireMobileDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		return md.StatusBar(ctx, driver.StatusBarOptions{
			Action:       renderActorString(step.Action, actorName, actor),
			Time:         renderActorString(step.Time, actorName, actor),
			BatteryLevel: step.BatteryLevel,
			WifiBars:     step.WifiBars,
			CellularBars: step.CellularBars,
		})

	case "cdp.assert_text":
		bd, err := requireBrowserDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		return bd.AssertText(ctx,
			renderActorString(step.Selector, actorName, actor),
			renderActorString(step.Contains, actorName, actor),
			renderActorString(step.Equals, actorName, actor),
		)

	case "cdp.assert_url":
		bd, err := requireBrowserDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		return bd.AssertURL(ctx,
			renderActorString(step.Contains, actorName, actor),
			renderActorString(step.Equals, actorName, actor),
		)

	case "cdp.eval":
		bd, err := requireBrowserDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		val, err := bd.Eval(ctx, renderActorString(step.Script, actorName, actor))
		if err != nil {
			return err
		}
		got := evalResultString(val)
		if step.Equals != "" {
			want := renderActorString(step.Equals, actorName, actor)
			if got != want {
				return fmt.Errorf("cdp.eval: got %q, want equals %q", got, want)
			}
		}
		if step.Contains != "" {
			want := renderActorString(step.Contains, actorName, actor)
			if !strings.Contains(got, want) {
				return fmt.Errorf("cdp.eval: got %q, want contains %q", got, want)
			}
		}
		return nil

	case "cdp.set_storage":
		bd, err := requireBrowserDriver(ui, step.Kind)
		if err != nil {
			return err
		}
		var cookies []driver.CookieSpec
		for _, c := range step.Cookies {
			cookies = append(cookies, driver.CookieSpec{
				Name:     renderActorString(c.Name, actorName, actor),
				Value:    renderActorString(c.Value, actorName, actor),
				URL:      renderActorString(c.URL, actorName, actor),
				Domain:   renderActorString(c.Domain, actorName, actor),
				Path:     renderActorString(c.Path, actorName, actor),
				HTTPOnly: c.HTTPOnly,
				Secure:   c.Secure,
			})
		}
		return bd.SetStorage(ctx, driver.StorageSpec{
			LocalStorage:   renderActorHeaders(step.LocalStorage, actorName, actor),
			SessionStorage: renderActorHeaders(step.SessionStorage, actorName, actor),
			Cookies:        cookies,
		})

	default:
		return fmt.Errorf("unsupported step kind %q", step.Kind)
	}
}

func isUIStep(kind string) bool {
	return strings.HasPrefix(kind, "cdp.") || strings.HasPrefix(kind, "mote.") || strings.HasPrefix(kind, "ui.")
}

func isBrowserStep(kind string) bool {
	return strings.HasPrefix(kind, "cdp.") || strings.HasPrefix(kind, "ui.")
}

func flowHasBrowserStep(fl *config.Flow) bool {
	if fl == nil {
		return false
	}
	for _, st := range fl.Steps {
		if isBrowserStep(st.Kind) {
			return true
		}
	}
	return false
}

func requireBrowserDriver(ui driver.UIDriver, kind string) (driver.BrowserDriver, error) {
	bd, ok := ui.(driver.BrowserDriver)
	if !ok {
		return nil, fmt.Errorf("%s requires a browser driver (CDP); current driver does not support browser-only verbs", kind)
	}
	return bd, nil
}

func requireMobileDriver(ui driver.UIDriver, kind string) (driver.MobileDriver, error) {
	md, ok := ui.(driver.MobileDriver)
	if !ok {
		return nil, fmt.Errorf("%s requires a mobile driver (mote); set \"driver\": \"mote\" in rig.jsonc", kind)
	}
	return md, nil
}

func resolveUploadFile(p, flowDir, baseDir string) (string, error) {
	if filepath.IsAbs(p) {
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("cdp.upload_file: %q not found: %w", p, err)
		}
		return p, nil
	}
	var candidates []string
	if flowDir != "" {
		candidates = append(candidates, filepath.Join(flowDir, p))
	}
	if baseDir != "" && baseDir != flowDir {
		candidates = append(candidates, filepath.Join(baseDir, p))
	}
	candidates = append(candidates, p)
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			if abs, err := filepath.Abs(c); err == nil {
				return abs, nil
			}
			return c, nil
		}
	}
	return "", fmt.Errorf("cdp.upload_file: file %q not found (checked: %s)", p, strings.Join(candidates, ", "))
}

func evalResultString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		if b, err := json.Marshal(x); err == nil {
			return string(b)
		}
		return fmt.Sprintf("%v", x)
	}
}

func filterStepInvariants(failures []driver.InvariantFailure, ignore []string) []driver.InvariantFailure {
	if len(failures) == 0 || len(ignore) == 0 {
		return failures
	}
	skip := make(map[string]bool, len(ignore))
	for _, r := range ignore {
		skip[r] = true
	}
	out := make([]driver.InvariantFailure, 0, len(failures))
	for _, f := range failures {
		if !skip[f.Rule] {
			out = append(out, f)
		}
	}
	return out
}

func formatInvariantFailures(failures []driver.InvariantFailure) error {
	parts := make([]string, 0, len(failures))
	for _, f := range failures {
		if f.Detail != "" {
			parts = append(parts, fmt.Sprintf("%s: %s (%s)", f.Rule, f.Message, f.Detail))
		} else {
			parts = append(parts, fmt.Sprintf("%s: %s", f.Rule, f.Message))
		}
	}
	return fmt.Errorf("invariant violation(s): %s", strings.Join(parts, "; "))
}

func evalParitySide(ctx context.Context, cfg *config.Config, client *http.Client, actorName string, actor config.ActorConfig, side *config.ParitySide) (bool, string, error) {
	surf, ok := cfg.Surfaces[side.Surface]
	if !ok {
		return false, "", fmt.Errorf("unknown surface %q", side.Surface)
	}
	kind := side.Kind
	if kind == "" {
		kind = surf.Kind
	}
	if kind == "" {
		kind = "http"
	}
	if kind == "mcp" {
		allowed, status, body, err := callMCP(ctx, cfg, client, actorName, actor, side.Surface, side.Tool, side.Arguments)
		if err != nil {
			return false, "", err
		}
		return allowed, fmt.Sprintf("mcp status=%d body=%s", status, truncate(string(body), 120)), nil
	}
	status, _, body, err := callHTTP(ctx, cfg, client, actorName, actor, side.Surface, side.Method, side.Path, side.Headers, side.Body)
	if err != nil {
		return false, "", err
	}
	allowed := status >= 200 && status < 300
	return allowed, fmt.Sprintf("http status=%d body=%s", status, truncate(string(body), 120)), nil
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func callHTTP(ctx context.Context, cfg *config.Config, client *http.Client, actorName string, actor config.ActorConfig, surfaceName, method, reqPath string, extraHeaders map[string]string, body any) (int, http.Header, []byte, error) {
	status, _, _, _, hdrs, respBody, err := callHTTPFull(ctx, cfg, client, actorName, actor, surfaceName, method, reqPath, extraHeaders, body)
	return status, hdrs, respBody, err
}

func callHTTPFull(ctx context.Context, cfg *config.Config, client *http.Client, actorName string, actor config.ActorConfig, surfaceName, method, reqPath string, extraHeaders map[string]string, body any) (int, string, http.Header, []byte, http.Header, []byte, error) {
	surf, ok := cfg.Surfaces[surfaceName]
	if !ok {
		return 0, "", nil, nil, nil, nil, fmt.Errorf("unknown surface %q", surfaceName)
	}
	if method == "" {
		method = http.MethodGet
	}
	fullURL := strings.TrimRight(surf.BaseURL, "/") + "/" + strings.TrimLeft(renderActorString(reqPath, actorName, actor), "/")

	var reqBytes []byte
	var bodyReader io.Reader
	if body != nil {
		rendered := renderActorAny(body, actorName, actor)
		b, err := json.Marshal(rendered)
		if err != nil {
			return 0, fullURL, nil, nil, nil, nil, err
		}
		reqBytes = b
		bodyReader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, strings.ToUpper(method), fullURL, bodyReader)
	if err != nil {
		return 0, fullURL, nil, reqBytes, nil, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	applyHeaders(req, surf.Headers, actorName, actor)
	applyHeaders(req, actor.Headers, actorName, actor)
	if actor.Token != "" && req.Header.Get("Authorization") == "" {
		req.Header.Set("Authorization", "Bearer "+actor.Token)
	}
	applyHeaders(req, extraHeaders, actorName, actor)
	reqHdrs := req.Header.Clone()

	resp, err := client.Do(req)
	if err != nil {
		return 0, fullURL, reqHdrs, reqBytes, nil, nil, annotateConnRefused(surfaceName, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, fullURL, reqHdrs, reqBytes, resp.Header, respBody, nil
}

func callMCP(ctx context.Context, cfg *config.Config, client *http.Client, actorName string, actor config.ActorConfig, surfaceName, tool string, args map[string]any) (bool, int, []byte, error) {
	surf, ok := cfg.Surfaces[surfaceName]
	if !ok {
		return false, 0, nil, fmt.Errorf("unknown surface %q", surfaceName)
	}
	rpcReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      tool,
			"arguments": renderActorMap(args, actorName, actor),
		},
	}
	b, _ := json.Marshal(rpcReq)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, surf.BaseURL, bytes.NewReader(b))
	if err != nil {
		return false, 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	applyHeaders(req, surf.Headers, actorName, actor)
	applyHeaders(req, actor.Headers, actorName, actor)
	if actor.Token != "" && req.Header.Get("Authorization") == "" {
		req.Header.Set("Authorization", "Bearer "+actor.Token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return false, 0, nil, annotateConnRefused(surfaceName, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, resp.StatusCode, respBody, nil
	}
	var rpcResp struct {
		Error  any `json:"error"`
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(respBody, &rpcResp); err != nil {
		return false, resp.StatusCode, respBody, fmt.Errorf("invalid MCP JSON-RPC response: %w", err)
	}
	if rpcResp.Error != nil || rpcResp.Result.IsError {
		return false, resp.StatusCode, respBody, nil
	}
	return true, resp.StatusCode, respBody, nil
}

func checkExpect(exp *config.ExpectSpec, status int, hdrs http.Header, body []byte) error {
	if exp == nil {
		return nil
	}
	if exp.Status != nil && status != *exp.Status {
		return fmt.Errorf("status=%d, want %d (body=%s)", status, *exp.Status, truncate(string(body), 160))
	}
	if len(exp.StatusIn) > 0 {
		found := false
		for _, s := range exp.StatusIn {
			if s == status {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("status=%d, want one of %v", status, exp.StatusIn)
		}
	}
	if len(exp.Headers) > 0 {
		hKeys := make([]string, 0, len(exp.Headers))
		for k := range exp.Headers {
			hKeys = append(hKeys, k)
		}
		sort.Strings(hKeys)
		for _, k := range hKeys {
			want := timeexpr.Expand(exp.Headers[k])
			if hdrs == nil || !strings.Contains(hdrs.Get(k), want) {
				got := ""
				if hdrs != nil {
					got = hdrs.Get(k)
				}
				return fmt.Errorf("header %q=%q, want substring %q", k, got, want)
			}
		}
	}
	if wantContains := timeexpr.Expand(exp.Contains); wantContains != "" && !strings.Contains(string(body), wantContains) {
		return fmt.Errorf("body does not contain %q (got %s)", wantContains, truncate(string(body), 160))
	}
	if len(exp.JSON) > 0 {
		var parsed map[string]any
		if err := json.Unmarshal(body, &parsed); err != nil {
			return fmt.Errorf("expected JSON object body: %w", err)
		}
		jKeys := make([]string, 0, len(exp.JSON))
		for k := range exp.JSON {
			jKeys = append(jKeys, k)
		}
		sort.Strings(jKeys)
		for _, path := range jKeys {
			want := timeexpr.ExpandAny(exp.JSON[path])
			got, ok := lookupDot(parsed, path)
			if !ok {
				return fmt.Errorf("json path %q missing in response", path)
			}
			if fmt.Sprintf("%v", got) != fmt.Sprintf("%v", want) {
				return fmt.Errorf("json path %q=%v, want %v", path, got, want)
			}
		}
	}
	return nil
}

func lookupDot(m map[string]any, dotted string) (any, bool) {
	parts := strings.Split(dotted, ".")
	var cur any = m
	for _, p := range parts {
		mp, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, exists := mp[p]
		if !exists {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

var reActorTmpl = regexp.MustCompile(`\{\{\s*(?:actor\.([a-zA-Z0-9_.-]+)|(sim\.url))\s*\}\}`)

func renderActorString(s, actorName string, actor config.ActorConfig) string {
	if !strings.Contains(s, "{{") {
		return s
	}
	out := reActorTmpl.ReplaceAllStringFunc(s, func(m string) string {
		sub := reActorTmpl.FindStringSubmatch(m)
		if len(sub) < 3 {
			return m
		}
		if sub[2] == "sim.url" {
			return actor.Vars["__rig_sim_url"]
		}
		key := sub[1]
		switch key {
		case "name":
			return actorName
		case "plan":
			return actor.Plan
		case "role":
			return actor.Role
		case "tenant":
			return actor.Tenant
		case "token":
			return actor.Token
		}
		if strings.HasPrefix(key, "vars.") {
			return actor.Vars[strings.TrimPrefix(key, "vars.")]
		}
		return ""
	})
	return timeexpr.Expand(out)
}

func renderActorHeaders(m map[string]string, actorName string, actor config.ActorConfig) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = renderActorString(v, actorName, actor)
	}
	return out
}

func renderActorMap(m map[string]any, actorName string, actor config.ActorConfig) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = renderActorAny(v, actorName, actor)
	}
	return out
}

func renderActorAny(v any, actorName string, actor config.ActorConfig) any {
	switch x := v.(type) {
	case string:
		return renderActorString(x, actorName, actor)
	case map[string]any:
		return renderActorMap(x, actorName, actor)
	case []any:
		res := make([]any, len(x))
		for i, item := range x {
			res[i] = renderActorAny(item, actorName, actor)
		}
		return res
	default:
		return v
	}
}

func applyHeaders(req *http.Request, hdrs map[string]string, actorName string, actor config.ActorConfig) {
	for k, v := range hdrs {
		req.Header.Set(k, renderActorString(v, actorName, actor))
	}
}

func truncate(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func cloneConfigWithSimSurface(cfg *config.Config, simURL, simNamespace string) *config.Config {
	cp := *cfg
	surfs := make(map[string]config.SurfaceConfig, len(cfg.Surfaces)+1)
	for k, v := range cfg.Surfaces {
		surfs[k] = v
	}
	existing := surfs["sim"]
	existing.BaseURL = strings.TrimRight(simURL, "/")
	if existing.Kind == "" {
		existing.Kind = "http"
	}
	if simNamespace != "" {
		hdrs := make(map[string]string, len(existing.Headers)+1)
		hasNS := false
		for k, v := range existing.Headers {
			hdrs[k] = v
			if strings.EqualFold(k, "X-Rig-Namespace") {
				hasNS = true
			}
		}
		if !hasNS {
			hdrs["X-Rig-Namespace"] = simNamespace
		}
		existing.Headers = hdrs
	}
	surfs["sim"] = existing
	cp.Surfaces = surfs
	return &cp
}

func postSimControl(ctx context.Context, client *http.Client, baseURL, namespace, path string, payload any, out any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if namespace != "" {
		req.Header.Set("X-Rig-Namespace", namespace)
	}
	resp, err := client.Do(req)
	if err != nil {
		return annotateConnRefused("sim", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &errObj) == nil && errObj.Error != "" {
			return fmt.Errorf("%s", errObj.Error)
		}
		return fmt.Errorf("sim %s returned HTTP %d: %s", path, resp.StatusCode, truncate(string(body), 160))
	}
	if out != nil {
		return json.Unmarshal(body, out)
	}
	return nil
}

func getSimLedgerCount(ctx context.Context, client *http.Client, baseURL, namespace, pack, method, pathContains string) (int, error) {
	q := url.Values{}
	if pack != "" {
		q.Set("pack", pack)
	}
	if method != "" {
		q.Set("method", method)
	}
	if pathContains != "" {
		q.Set("path", pathContains)
	}
	u := strings.TrimRight(baseURL, "/") + "/_sim/ledger"
	if enc := q.Encode(); enc != "" {
		u += "?" + enc
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	if namespace != "" {
		req.Header.Set("X-Rig-Namespace", namespace)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, annotateConnRefused("sim", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return 0, fmt.Errorf("sim /_sim/ledger returned HTTP %d: %s", resp.StatusCode, truncate(string(body), 160))
	}
	var res struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return 0, err
	}
	return res.Count, nil
}

func annotateConnRefused(surface string, err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, "connection refused") || strings.Contains(msg, "ECONNREFUSED") {
		return fmt.Errorf("%w (hint: surface %q is unreachable — start local services or run `rig up`)", err, surface)
	}
	return err
}

var reJSONSecretField = regexp.MustCompile(`(?i)"([^"]*(?:token|secret|password|passwd|api[_-]?key|credential|authorization|cookie|jwt|session)[^"]*)"\s*:\s*"([^"]+)"`)

var reURLSecretParam = regexp.MustCompile(`(?i)([?&;](?:access_token|api_key|apikey|token|secret|password|code|sig|signature|key|auth)=)([^&#;\s"']+)`)

func redactURLQueryParams(s string) string {
	if s == "" {
		return s
	}
	return reURLSecretParam.ReplaceAllString(s, "${1}[REDACTED]")
}

func collectSecrets(cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if len(s) >= 4 {
			seen[s] = true
		}
	}
	addHeader := func(k, v string) {
		lk := strings.ToLower(k)
		if lk != "authorization" && lk != "proxy-authorization" && lk != "cookie" && lk != "x-api-key" && lk != "x-auth-token" {
			return
		}
		add(v)
		if lk == "authorization" || lk == "proxy-authorization" {
			if parts := strings.Fields(v); len(parts) >= 2 {
				add(parts[1])
			}
		}
		if lk == "cookie" {
			for _, pair := range strings.Split(v, ";") {
				if _, val, ok := strings.Cut(pair, "="); ok {
					val = strings.TrimSpace(val)
					if len(val) >= 8 {
						add(val)
					}
				}
			}
		}
	}
	sensitiveVar := func(k string) bool {
		lk := strings.ToLower(k)
		return strings.Contains(lk, "token") || strings.Contains(lk, "secret") ||
			strings.Contains(lk, "key") || strings.Contains(lk, "password") ||
			strings.Contains(lk, "cookie") || strings.Contains(lk, "auth") ||
			strings.Contains(lk, "credential") || strings.Contains(lk, "session") ||
			strings.Contains(lk, "jwt")
	}
	if cfg.Sim != nil {
		for _, v := range cfg.Sim.Secrets {
			add(v)
		}
	}
	for _, a := range cfg.Actors {
		add(a.Token)
		for k, v := range a.Headers {
			addHeader(k, v)
		}
		for k, v := range a.Vars {
			if sensitiveVar(k) {
				add(v)
			}
		}
	}
	for _, s := range cfg.Surfaces {
		for k, v := range s.Headers {
			addHeader(k, v)
		}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

func redactSecrets(msg string, secrets []string) string {
	for _, s := range secrets {
		if strings.Contains(msg, s) {
			msg = strings.ReplaceAll(msg, s, "[REDACTED]")
		}
	}
	msg = reURLSecretParam.ReplaceAllString(msg, "${1}[REDACTED]")
	return reJSONSecretField.ReplaceAllString(msg, `"$1":"[REDACTED]"`)
}

func moteOptsFromConfig(mc *config.MoteConfig) mote.Options {
	if mc == nil {
		return mote.Options{}
	}
	return mote.Options{
		Bin:         mc.Bin,
		SessionID:   mc.SessionID,
		Platform:    mc.Platform,
		Device:      mc.Device,
		Runtime:     mc.Runtime,
		Host:        mc.Host,
		Name:        mc.Name,
		Idle:        mc.Idle,
		App:         mc.App,
		AutoDismiss: mc.AutoDismiss,
		Record:      mc.Record,
	}
}
