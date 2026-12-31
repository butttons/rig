package cdp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/butttons/rig/internal/driver"
	"github.com/butttons/rig/internal/video"
)

// Compile-time checks that *Page implements driver.UIDriver and driver.BrowserDriver.
var (
	_ driver.UIDriver      = (*Page)(nil)
	_ driver.BrowserDriver = (*Page)(nil)
)

const (
	maxRecentResponses  = 500
	maxPageEventEntries = 2000
	maxRecordBytes      = 64 << 20 // 64 MiB total screencast buffer cap

	freezeAnimationsJS = `(() => {
		const id = "__rig_freeze";
		if (document.getElementById(id)) return true;
		const style = document.createElement("style");
		style.id = id;
		style.textContent = "*,*::before,*::after{animation-duration:0s!important;transition-duration:0s!important;}";
		(document.head || document.documentElement).appendChild(style);
		return true;
	})()`
)

func appendBounded(dst []string, val string) []string {
	if len(dst) >= maxPageEventEntries {
		return dst
	}
	return append(dst, val)
}

type netRequest struct {
	Method string
	URL    string
}

type netResponse struct {
	Seq       uint64
	RequestID string
	Method    string
	URL       string
	Status    int
	Finished  bool
	Failed    bool
	ErrorText string
}

// Page represents a single isolated incognito BrowserContext tab.
type Page struct {
	browser          *Browser
	browserContextID string
	targetID         string
	sessionID        string
	releaseSem       func()

	mu              sync.Mutex
	closed          bool
	allowExternal   bool
	lastStatus      int
	lastViewport    *driver.Viewport
	lastColorScheme string
	consoleErrors   []string
	serverErrors    []string
	externalReqs    []string
	networkErrors   []string
	requests        map[string]netRequest
	responses       []netResponse
	inFlight        map[string]*netResponse
	respSeq         uint64
	actionSeq       uint64
	respNotify      chan struct{}
	loadCh          chan struct{}
	domCh           chan struct{}

	recording       atomic.Bool
	recordMu        sync.Mutex
	recordFrames    []video.Frame
	recordBytes     int
	maxRecordFrames int
}

func (p *Page) handleEvent(method string, params json.RawMessage) {
	switch method {
	case "Page.screencastFrame":
		if !p.recording.Load() {
			return
		}
		var ev struct {
			Data      string `json:"data"`
			SessionID int    `json:"sessionId"`
			Metadata  struct {
				Timestamp float64 `json:"timestamp"`
			} `json:"metadata"`
		}
		if json.Unmarshal(params, &ev) != nil {
			return
		}
		// Immediately ack asynchronously so Chrome keeps streaming without
		// deadlocking readLoop on a synchronous WebSocket round-trip.
		ackID := ev.SessionID
		go func() {
			ackCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = p.browser.send(ackCtx, p.sessionID, "Page.screencastFrameAck", map[string]any{
				"sessionId": ackID,
			}, nil)
		}()
		// Check frame-count and byte budget BEFORE base64-decoding incoming frames.
		estBytes := base64.StdEncoding.DecodedLen(len(ev.Data))
		p.recordMu.Lock()
		maxFrames := p.maxRecordFrames
		if maxFrames <= 0 {
			maxFrames = video.DefaultMaxFrames
		}
		overBudget := len(p.recordFrames) >= maxFrames || p.recordBytes+estBytes > maxRecordBytes
		p.recordMu.Unlock()
		if overBudget {
			return
		}
		raw, err := base64.StdEncoding.DecodeString(ev.Data)
		if err != nil || len(raw) == 0 {
			return
		}
		ts := time.Now()
		if ev.Metadata.Timestamp > 0 {
			ts = time.UnixMicro(int64(ev.Metadata.Timestamp * 1e6))
		}
		p.appendRecordFrame(raw, ts)

	case "Page.loadEventFired":
		select {
		case p.loadCh <- struct{}{}:
		default:
		}

	case "Page.domContentEventFired":
		select {
		case p.domCh <- struct{}{}:
		default:
		}

	case "Runtime.exceptionThrown":
		var ev struct {
			ExceptionDetails struct {
				Text      string `json:"text"`
				Exception struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		if json.Unmarshal(params, &ev) == nil {
			msg := strings.TrimSpace(ev.ExceptionDetails.Exception.Description)
			if msg == "" {
				msg = strings.TrimSpace(ev.ExceptionDetails.Text)
			}
			if msg == "" {
				msg = "uncaught exception"
			}
			p.mu.Lock()
			p.consoleErrors = appendBounded(p.consoleErrors, msg)
			p.mu.Unlock()
		}

	case "Runtime.consoleAPICalled":
		var ev struct {
			Type string `json:"type"`
			Args []struct {
				Value       any    `json:"value"`
				Description string `json:"description"`
			} `json:"args"`
		}
		if json.Unmarshal(params, &ev) == nil && ev.Type == "error" {
			parts := make([]string, 0, len(ev.Args))
			for _, a := range ev.Args {
				if a.Description != "" {
					parts = append(parts, a.Description)
				} else if a.Value != nil {
					parts = append(parts, fmt.Sprintf("%v", a.Value))
				}
			}
			msg := strings.Join(parts, " ")
			if msg == "" {
				msg = "console.error"
			}
			p.mu.Lock()
			p.consoleErrors = appendBounded(p.consoleErrors, msg)
			p.mu.Unlock()
		}

	case "Network.requestWillBeSent":
		var ev struct {
			RequestID string `json:"requestId"`
			Request   struct {
				Method string `json:"method"`
				URL    string `json:"url"`
			} `json:"request"`
		}
		if json.Unmarshal(params, &ev) == nil {
			p.mu.Lock()
			if ev.RequestID != "" {
				if p.requests == nil {
					p.requests = make(map[string]netRequest)
				}
				if _, exists := p.requests[ev.RequestID]; !exists && len(p.requests) >= maxPageEventEntries {
					for k := range p.requests {
						delete(p.requests, k)
						break
					}
				}
				p.requests[ev.RequestID] = netRequest{
					Method: ev.Request.Method,
					URL:    ev.Request.URL,
				}
			}
			allow := p.allowExternal
			if !allow && !IsLoopbackURL(ev.Request.URL) {
				p.externalReqs = appendBounded(p.externalReqs, ev.Request.URL)
			}
			p.mu.Unlock()
		}

	case "Network.loadingFailed":
		var ev struct {
			RequestID     string `json:"requestId"`
			ErrorText     string `json:"errorText"`
			Canceled      bool   `json:"canceled"`
			BlockedReason string `json:"blockedReason"`
		}
		if json.Unmarshal(params, &ev) == nil {
			errText := strings.TrimSpace(ev.ErrorText)
			if errText == "" {
				if ev.Canceled {
					errText = "canceled"
				} else {
					errText = "network error"
				}
			}
			p.mu.Lock()
			req := p.requests[ev.RequestID]
			delete(p.requests, ev.RequestID)
			if inf, ok := p.inFlight[ev.RequestID]; ok {
				delete(p.inFlight, ev.RequestID)
				inf.Finished = true
				inf.Failed = true
				inf.ErrorText = errText
				p.appendResponseLocked(*inf)
				p.broadcastRespLocked()
			} else if req.URL != "" {
				p.respSeq++
				p.appendResponseLocked(netResponse{
					Seq:       p.respSeq,
					RequestID: ev.RequestID,
					Method:    req.Method,
					URL:       req.URL,
					Finished:  true,
					Failed:    true,
					ErrorText: errText,
				})
				p.broadcastRespLocked()
			}
			if !ev.Canceled && !isBenignNetworkError(ev.ErrorText, ev.BlockedReason) {
				var msg string
				switch {
				case req.Method != "" && req.URL != "":
					msg = fmt.Sprintf("%s %s failed (%s)", req.Method, req.URL, errText)
				case req.URL != "":
					msg = fmt.Sprintf("%s failed (%s)", req.URL, errText)
				default:
					msg = fmt.Sprintf("request %s failed (%s)", ev.RequestID, errText)
				}
				p.networkErrors = appendBounded(p.networkErrors, msg)
			}
			p.mu.Unlock()
		}

	case "Network.loadingFinished":
		var ev struct {
			RequestID string `json:"requestId"`
		}
		if json.Unmarshal(params, &ev) == nil && ev.RequestID != "" {
			p.mu.Lock()
			delete(p.requests, ev.RequestID)
			if inf, ok := p.inFlight[ev.RequestID]; ok {
				delete(p.inFlight, ev.RequestID)
				inf.Finished = true
				p.appendResponseLocked(*inf)
				p.broadcastRespLocked()
			}
			p.mu.Unlock()
		}

	case "Network.responseReceived":
		var ev struct {
			RequestID string `json:"requestId"`
			Type      string `json:"type"`
			Response  struct {
				URL    string `json:"url"`
				Status int    `json:"status"`
			} `json:"response"`
		}
		if json.Unmarshal(params, &ev) == nil {
			p.mu.Lock()
			if ev.Type == "Document" && ev.Response.Status > 0 {
				p.lastStatus = ev.Response.Status
			}
			if ev.Response.Status >= http.StatusInternalServerError {
				p.serverErrors = appendBounded(p.serverErrors, fmt.Sprintf("%d %s", ev.Response.Status, ev.Response.URL))
			}
			if ev.Response.URL != "" {
				req := p.requests[ev.RequestID]
				p.respSeq++
				nr := &netResponse{
					Seq:       p.respSeq,
					RequestID: ev.RequestID,
					Method:    req.Method,
					URL:       ev.Response.URL,
					Status:    ev.Response.Status,
				}
				if ev.RequestID != "" {
					if p.inFlight == nil {
						p.inFlight = make(map[string]*netResponse)
					}
					p.inFlight[ev.RequestID] = nr
				} else {
					nr.Finished = true
					p.appendResponseLocked(*nr)
				}
				p.broadcastRespLocked()
			}
			p.mu.Unlock()
		}
	}
}

func (p *Page) appendResponseLocked(r netResponse) {
	if len(p.responses) >= maxRecentResponses {
		copy(p.responses, p.responses[1:])
		p.responses[len(p.responses)-1] = r
		return
	}
	p.responses = append(p.responses, r)
}

func (p *Page) ensureRespNotifyLocked() chan struct{} {
	if p.respNotify == nil {
		p.respNotify = make(chan struct{})
	}
	return p.respNotify
}

func (p *Page) broadcastRespLocked() {
	if p.respNotify != nil {
		close(p.respNotify)
	}
	p.respNotify = make(chan struct{})
}

func (p *Page) markAction() {
	p.mu.Lock()
	p.actionSeq = p.respSeq
	p.mu.Unlock()
}

func (p *Page) appendRecordFrame(data []byte, ts time.Time) {
	p.recordMu.Lock()
	defer p.recordMu.Unlock()
	max := p.maxRecordFrames
	if max <= 0 {
		max = video.DefaultMaxFrames
	}
	if len(p.recordFrames) >= max {
		return
	}
	if p.recordBytes+len(data) > maxRecordBytes {
		return
	}
	if n := len(p.recordFrames); n > 0 && bytes.Equal(p.recordFrames[n-1].Data, data) {
		return
	}
	p.recordFrames = append(p.recordFrames, video.Frame{Data: data, Timestamp: ts})
	p.recordBytes += len(data)
}

// StartRecording begins async CDP screencast capture off the critical path.
// It is never called when recording is disabled.
func (p *Page) StartRecording(ctx context.Context) error {
	p.recordMu.Lock()
	p.recordFrames = nil
	p.recordBytes = 0
	p.maxRecordFrames = video.DefaultMaxFrames
	p.recordMu.Unlock()

	p.recording.Store(true)
	if err := p.browser.send(ctx, p.sessionID, "Page.startScreencast", map[string]any{
		"format":        "jpeg",
		"quality":       75,
		"everyNthFrame": 2,
	}, nil); err != nil {
		p.recording.Store(false)
		return fmt.Errorf("startScreencast: %w", err)
	}
	return nil
}

// StopRecording stops CDP screencast capture and returns deduplicated JPEG frames.
// If fewer than 2 screencast frames arrived (e.g. ultra-fast <100ms flows), it
// captures one final JPEG screenshot so every UI flow produces a playable recording.
func (p *Page) StopRecording(ctx context.Context) ([]video.Frame, error) {
	if !p.recording.Swap(false) {
		return nil, nil
	}
	_ = p.browser.send(ctx, p.sessionID, "Page.stopScreencast", nil, nil)

	p.recordMu.Lock()
	frames := p.recordFrames
	p.recordFrames = nil
	p.recordBytes = 0
	p.recordMu.Unlock()

	if len(frames) < 2 {
		var res struct {
			Data string `json:"data"`
		}
		if err := p.browser.send(ctx, p.sessionID, "Page.captureScreenshot", map[string]any{
			"format":  "jpeg",
			"quality": 75,
		}, &res); err == nil && res.Data != "" {
			if raw, decErr := base64.StdEncoding.DecodeString(res.Data); decErr == nil && len(raw) > 0 {
				if len(frames) == 0 || !bytes.Equal(frames[len(frames)-1].Data, raw) {
					frames = append(frames, video.Frame{Data: raw, Timestamp: time.Now()})
				}
			}
		}
	}
	return frames, nil
}

// ResetEvents clears accumulated console, 5xx, network, and external-request events.
func (p *Page) ResetEvents() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastStatus = 0
	p.consoleErrors = nil
	p.serverErrors = nil
	p.externalReqs = nil
	p.networkErrors = nil
	p.requests = nil
	p.responses = nil
	p.inFlight = nil
	p.respSeq = 0
	p.actionSeq = 0
	p.broadcastRespLocked()
	for {
		select {
		case <-p.loadCh:
		case <-p.domCh:
		default:
			return
		}
	}
}

// SetViewport configures viewport dimensions and optional device scale factor.
func (p *Page) SetViewport(ctx context.Context, vp driver.Viewport) error {
	if vp.Width <= 0 || vp.Height <= 0 {
		return nil
	}
	dsf := vp.DeviceScaleFactor
	if dsf <= 0 {
		dsf = 1
	}
	mobile := vp.Mobile || vp.Width <= 500
	norm := driver.Viewport{
		Width:             vp.Width,
		Height:            vp.Height,
		DeviceScaleFactor: dsf,
		Mobile:            mobile,
	}
	p.mu.Lock()
	if p.lastViewport != nil && *p.lastViewport == norm {
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()

	if err := p.browser.send(ctx, p.sessionID, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width":             norm.Width,
		"height":            norm.Height,
		"deviceScaleFactor": norm.DeviceScaleFactor,
		"mobile":            norm.Mobile,
	}, nil); err != nil {
		return err
	}
	p.mu.Lock()
	p.lastViewport = &norm
	p.mu.Unlock()
	return nil
}

// SetColorScheme emulates prefers-color-scheme ("light" or "dark").
func (p *Page) SetColorScheme(ctx context.Context, scheme string) error {
	scheme = strings.ToLower(strings.TrimSpace(scheme))
	if scheme == "" {
		return nil
	}
	if scheme != "light" && scheme != "dark" {
		return fmt.Errorf("invalid color_scheme %q (expected light or dark)", scheme)
	}
	p.mu.Lock()
	if p.lastColorScheme == scheme {
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()

	if err := p.browser.send(ctx, p.sessionID, "Emulation.setEmulatedMedia", map[string]any{
		"features": []map[string]string{
			{"name": "prefers-color-scheme", "value": scheme},
		},
	}, nil); err != nil {
		return err
	}
	p.mu.Lock()
	p.lastColorScheme = scheme
	p.mu.Unlock()
	return nil
}

// Visit navigates to url, waits for load, and automatically runs universal invariants.
func (p *Page) Visit(ctx context.Context, rawURL string, opts driver.VisitOptions) (*driver.VisitResult, error) {
	p.ResetEvents()
	p.mu.Lock()
	p.allowExternal = opts.AllowExternal
	p.mu.Unlock()

	if opts.Viewport != nil && opts.ColorScheme != "" {
		var vpErr, csErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			vpErr = p.SetViewport(ctx, *opts.Viewport)
		}()
		go func() {
			defer wg.Done()
			csErr = p.SetColorScheme(ctx, opts.ColorScheme)
		}()
		wg.Wait()
		if vpErr != nil {
			return nil, fmt.Errorf("set viewport: %w", vpErr)
		}
		if csErr != nil {
			return nil, fmt.Errorf("set color scheme: %w", csErr)
		}
	} else {
		if opts.Viewport != nil {
			if err := p.SetViewport(ctx, *opts.Viewport); err != nil {
				return nil, fmt.Errorf("set viewport: %w", err)
			}
		}
		if opts.ColorScheme != "" {
			if err := p.SetColorScheme(ctx, opts.ColorScheme); err != nil {
				return nil, fmt.Errorf("set color scheme: %w", err)
			}
		}
	}

	var navRes struct {
		FrameID   string `json:"frameId"`
		LoaderID  string `json:"loaderId"`
		ErrorText string `json:"errorText"`
	}
	if err := p.browser.send(ctx, p.sessionID, "Page.navigate", map[string]any{
		"url": rawURL,
	}, &navRes); err != nil {
		return nil, fmt.Errorf("navigate %s: %w", rawURL, err)
	}
	if navRes.ErrorText != "" {
		return nil, fmt.Errorf("navigate %s: %s", rawURL, navRes.ErrorText)
	}

	// Same-document navigations (e.g. re-visiting the current URL with a new viewport/color_scheme
	// or hash-only change) return an empty loaderId and never emit Page.loadEventFired.
	if navRes.LoaderID != "" {
		loadTimeout := 10 * time.Second
		domGrace := 1500 * time.Millisecond
		if IsLoopbackURL(rawURL) {
			loadTimeout = 3 * time.Second
			domGrace = 600 * time.Millisecond
		}

		waitTimer := time.NewTimer(loadTimeout)
		select {
		case <-p.loadCh:
		case <-p.domCh:
			// DOMContentLoaded fired; cap wait for loadEventFired so hanging subresources,
			// SSE streams, or Vite HMR connections cannot stall Visit for seconds.
			graceTimer := time.NewTimer(domGrace)
			select {
			case <-p.loadCh:
			case <-graceTimer.C:
			case <-ctx.Done():
				graceTimer.Stop()
				waitTimer.Stop()
				return nil, ctx.Err()
			}
			graceTimer.Stop()
		case <-waitTimer.C:
		case <-ctx.Done():
			waitTimer.Stop()
			return nil, ctx.Err()
		}
		waitTimer.Stop()
	}

	if opts.FreezeAnimations {
		if err := p.freezeAnimations(ctx); err != nil {
			return nil, fmt.Errorf("freeze animations: %w", err)
		}
	}

	// Flush one animation frame + microtasks and evaluate title + DOM invariants in a single RPC.
	title, failures, err := p.checkInvariants(ctx, true)
	if err != nil {
		return nil, err
	}
	failures = filterInvariantFailures(failures, opts.IgnoreInvariants)

	p.mu.Lock()
	status := p.lastStatus
	p.mu.Unlock()

	return &driver.VisitResult{
		URL:      rawURL,
		Title:    title,
		Status:   status,
		Failures: failures,
	}, nil
}

// Click waits until the element matching selector (CSS or semantic locator)
// is actionable (visible, enabled, stable, unobstructed) and clicks it.
func (p *Page) Click(ctx context.Context, selector string) error {
	p.markAction()
	_, err := p.waitAndAct(ctx, "click", selector, `el.click(); return { ok: true };`)
	return err
}

// Fill waits until the input/textarea matching selector (CSS or semantic locator)
// is actionable, sets its value, and dispatches input/change events.
func (p *Page) Fill(ctx context.Context, selector, value string) error {
	p.markAction()
	valJSON, _ := json.Marshal(value)
	body := fmt.Sprintf(`el.focus();
		const proto = el.tagName === "TEXTAREA" ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
		const setter = Object.getOwnPropertyDescriptor(proto, "value")?.set;
		if (setter) setter.call(el, %s); else el.value = %s;
		el.dispatchEvent(new Event("input", { bubbles: true }));
		el.dispatchEvent(new Event("change", { bubbles: true }));
		return { ok: true };`, string(valJSON), string(valJSON))
	_, err := p.waitAndAct(ctx, "fill", selector, body)
	return err
}

// AssertVisible verifies that an element matching selector (CSS or semantic locator)
// exists and is visibly rendered.
func (p *Page) AssertVisible(ctx context.Context, selector string) error {
	loc, err := ParseLocator(selector)
	if err != nil {
		return fmt.Errorf("expect_visible %q: %w", selector, err)
	}
	expr := fmt.Sprintf(`(() => {
		const el = %s;
		if (!el) return { ok: false, error: "element not found" };
		const cs = getComputedStyle(el);
		const r = el.getBoundingClientRect();
		if (cs.display === "none" || cs.visibility === "hidden" || parseFloat(cs.opacity || "1") === 0) {
			return { ok: false, error: "element is hidden by CSS" };
		}
		if (r.width === 0 || r.height === 0) {
			return { ok: false, error: "element has zero bounding box" };
		}
		return { ok: true };
	})()`, loc.ResolveJS())
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := p.evalJSON(ctx, expr, &res); err != nil {
		return err
	}
	if !res.OK {
		return fmt.Errorf("expect_visible %q: %s", selector, res.Error)
	}
	return nil
}

// CheckInvariants verifies all universal layout and runtime invariants on the current page:
//   - no-console-error
//   - no-5xx
//   - no-external-request (unless AllowExternal was set on Visit)
//   - no-network-error
//   - no-horizontal-overflow
//   - popovers-in-viewport
//   - no-blank-screen
func (p *Page) CheckInvariants(ctx context.Context) ([]driver.InvariantFailure, error) {
	_, failures, err := p.checkInvariants(ctx, false)
	return failures, err
}

func isBenignNetworkError(errorText, blockedReason string) bool {
	if errorText == "net::ERR_BLOCKED_BY_CLIENT" {
		return true
	}
	if blockedReason == "inspector" {
		return true
	}
	return false
}

func filterInvariantFailures(failures []driver.InvariantFailure, ignore []string) []driver.InvariantFailure {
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

func (p *Page) checkInvariants(ctx context.Context, awaitFrame bool) (string, []driver.InvariantFailure, error) {
	var domCheck struct {
		Title             string  `json:"title"`
		ScrollWidth       float64 `json:"scrollWidth"`
		ClientWidth       float64 `json:"clientWidth"`
		InnerWidth        float64 `json:"innerWidth"`
		InnerHeight       float64 `json:"innerHeight"`
		BodyTextLen       int     `json:"bodyTextLen"`
		BodyHeight        float64 `json:"bodyHeight"`
		VisibleMediaCount int     `json:"visibleMediaCount"`
		EmptyRootSelector string  `json:"emptyRootSelector"`
		BadPopovers       []struct {
			Selector string  `json:"selector"`
			Left     float64 `json:"left"`
			Top      float64 `json:"top"`
			Right    float64 `json:"right"`
			Bottom   float64 `json:"bottom"`
		} `json:"badPopovers"`
	}
	const jsSync = `(() => {
		const de = document.documentElement;
		const body = document.body;
		const iw = window.innerWidth;
		const ih = window.innerHeight;
		const bad = [];
		const sel = '[role="dialog"], [role="menu"], [role="listbox"], [data-radix-popper-content-wrapper]';
		for (const el of document.querySelectorAll(sel)) {
			const cs = getComputedStyle(el);
			if (cs.display === "none" || cs.visibility === "hidden" || parseFloat(cs.opacity || "1") === 0) continue;
			const r = el.getBoundingClientRect();
			if (r.width === 0 && r.height === 0) continue;
			if (r.left < -1 || r.top < -1 || r.right > iw + 1 || r.bottom > ih + 1) {
				bad.push({
					selector: el.tagName.toLowerCase() + (el.id ? "#" + el.id : "") + (el.getAttribute("role") ? '[role="' + el.getAttribute("role") + '"]' : ""),
					left: Math.round(r.left * 10) / 10,
					top: Math.round(r.top * 10) / 10,
					right: Math.round(r.right * 10) / 10,
					bottom: Math.round(r.bottom * 10) / 10
				});
			}
		}
		const bodyTextLen = body ? (body.innerText || "").trim().length : 0;
		const bodyHeight = body ? Math.round(body.getBoundingClientRect().height * 10) / 10 : 0;
		let visibleMediaCount = 0;
		if (body) {
			for (const m of body.querySelectorAll("img, svg, canvas, video")) {
				const cs = getComputedStyle(m);
				if (cs.display === "none" || cs.visibility === "hidden" || parseFloat(cs.opacity || "1") === 0) continue;
				const r = m.getBoundingClientRect();
				if (r.width > 0 && r.height > 0) {
					visibleMediaCount++;
					break;
				}
			}
		}
		let emptyRootSelector = "";
		for (const id of ["app", "root"]) {
			const rEl = document.getElementById(id);
			if (rEl && rEl.childElementCount === 0 && (rEl.innerText || "").trim().length === 0) {
				emptyRootSelector = "#" + id;
				break;
			}
		}
		return {
			title: document.title || "",
			scrollWidth: de ? de.scrollWidth : 0,
			clientWidth: de ? de.clientWidth : 0,
			innerWidth: iw,
			innerHeight: ih,
			bodyTextLen: bodyTextLen,
			bodyHeight: bodyHeight,
			visibleMediaCount: visibleMediaCount,
			emptyRootSelector: emptyRootSelector,
			badPopovers: bad
		};
	})()`
	js := jsSync
	if awaitFrame {
		js = `(async () => { await new Promise(r => requestAnimationFrame(() => setTimeout(r, 0))); return ` + jsSync + `; })()`
	}
	if err := p.evalJSON(ctx, js, &domCheck); err != nil {
		return "", nil, fmt.Errorf("check invariants DOM eval: %w", err)
	}

	var failures []driver.InvariantFailure

	p.mu.Lock()
	for _, msg := range p.consoleErrors {
		failures = append(failures, driver.InvariantFailure{
			Rule:    "no-console-error",
			Message: msg,
		})
	}
	for _, msg := range p.serverErrors {
		failures = append(failures, driver.InvariantFailure{
			Rule:    "no-5xx",
			Message: msg,
		})
	}
	for _, u := range p.externalReqs {
		failures = append(failures, driver.InvariantFailure{
			Rule:    "no-external-request",
			Message: "non-loopback external request blocked by Law #1",
			Detail:  u,
		})
	}
	for _, msg := range p.networkErrors {
		failures = append(failures, driver.InvariantFailure{
			Rule:    "no-network-error",
			Message: msg,
		})
	}
	p.mu.Unlock()

	if domCheck.ScrollWidth > domCheck.ClientWidth+1 {
		failures = append(failures, driver.InvariantFailure{
			Rule:    "no-horizontal-overflow",
			Message: fmt.Sprintf("scrollWidth (%.0f) > clientWidth (%.0f)", domCheck.ScrollWidth, domCheck.ClientWidth),
		})
	}
	for _, bp := range domCheck.BadPopovers {
		failures = append(failures, driver.InvariantFailure{
			Rule:    "popovers-in-viewport",
			Message: fmt.Sprintf("%s overflows viewport [%.0fx%.0f]", bp.Selector, domCheck.InnerWidth, domCheck.InnerHeight),
			Detail:  fmt.Sprintf("rect=(left=%.1f, top=%.1f, right=%.1f, bottom=%.1f)", bp.Left, bp.Top, bp.Right, bp.Bottom),
		})
	}
	if blankMsg := checkBlankScreen(domCheck.BodyTextLen, domCheck.VisibleMediaCount, domCheck.BodyHeight, domCheck.EmptyRootSelector); blankMsg != "" {
		failures = append(failures, driver.InvariantFailure{
			Rule:    "no-blank-screen",
			Message: blankMsg,
		})
	}

	return domCheck.Title, failures, nil
}

func checkBlankScreen(bodyTextLen, visibleMediaCount int, bodyHeight float64, emptyRootSelector string) string {
	isEmptyContent := bodyTextLen == 0 && visibleMediaCount == 0
	isTinyBody := bodyHeight < 40
	hasEmptyRoot := emptyRootSelector != ""
	if !isEmptyContent && !isTinyBody && !hasEmptyRoot {
		return ""
	}
	var reasons []string
	if isEmptyContent {
		reasons = append(reasons, "0 visible text chars")
	}
	if hasEmptyRoot {
		reasons = append(reasons, fmt.Sprintf("%s has 0 children", emptyRootSelector))
	}
	if isEmptyContent && !hasEmptyRoot {
		reasons = append(reasons, "0 visible media")
	}
	if isTinyBody {
		reasons = append(reasons, fmt.Sprintf("body height %.0fpx < 40px", bodyHeight))
	}
	return fmt.Sprintf("page rendered empty (%s)", strings.Join(reasons, ", "))
}

func (p *Page) freezeAnimations(ctx context.Context) error {
	return p.evalJSON(ctx, freezeAnimationsJS, nil)
}

// Screenshot captures a PNG screenshot of the current page.
func (p *Page) Screenshot(ctx context.Context, opts driver.ScreenshotOptions) ([]byte, error) {
	if opts.FreezeAnimations {
		if err := p.freezeAnimations(ctx); err != nil {
			return nil, fmt.Errorf("freeze animations: %w", err)
		}
	}
	params := map[string]any{
		"format": "png",
	}
	if opts.FullPage {
		params["captureBeyondViewport"] = true
	}
	if opts.Clip != nil {
		params["clip"] = map[string]any{
			"x":      opts.Clip.X,
			"y":      opts.Clip.Y,
			"width":  opts.Clip.Width,
			"height": opts.Clip.Height,
			"scale":  1,
		}
	}
	var res struct {
		Data string `json:"data"`
	}
	if err := p.browser.send(ctx, p.sessionID, "Page.captureScreenshot", params, &res); err != nil {
		return nil, fmt.Errorf("captureScreenshot: %w", err)
	}
	return base64.StdEncoding.DecodeString(res.Data)
}

func (p *Page) evalJSON(ctx context.Context, expr string, out any) error {
	var res struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := p.browser.send(ctx, p.sessionID, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  true,
	}, &res); err != nil {
		return err
	}
	if res.ExceptionDetails != nil {
		msg := strings.TrimSpace(res.ExceptionDetails.Exception.Description)
		if msg == "" {
			msg = strings.TrimSpace(res.ExceptionDetails.Text)
		}
		return fmt.Errorf("js evaluation error: %s", msg)
	}
	if out != nil && len(res.Result.Value) > 0 {
		return json.Unmarshal(res.Result.Value, out)
	}
	return nil
}

// PressKey optionally focuses selector and dispatches rawKeyDown + keyUp via Input.dispatchKeyEvent.
func (p *Page) PressKey(ctx context.Context, selector, key string, modifiers []string) error {
	p.markAction()
	if key == "" {
		return fmt.Errorf("press_key: key is required")
	}
	modMask, err := keyModifiersMask(modifiers)
	if err != nil {
		return fmt.Errorf("press_key: %w", err)
	}
	code, keyCode, text, err := keyDescriptor(key, modMask)
	if err != nil {
		return fmt.Errorf("press_key: %w", err)
	}

	if selector != "" {
		loc, err := ParseLocator(selector)
		if err != nil {
			return fmt.Errorf("press_key %q on %q: %w", key, selector, err)
		}
		expr := fmt.Sprintf(`(() => {
			const el = %s;
			if (!el) return { ok: false, error: "element not found" };
			el.scrollIntoView({ block: "center", inline: "center" });
			el.focus();
			return { ok: true };
		})()`, loc.ResolveJS())
		var res struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := p.evalJSON(ctx, expr, &res); err != nil {
			return err
		}
		if !res.OK {
			return fmt.Errorf("press_key %q on %q: %s", key, selector, res.Error)
		}
	}

	downParams := map[string]any{
		"type":                  "rawKeyDown",
		"key":                   key,
		"code":                  code,
		"windowsVirtualKeyCode": keyCode,
		"nativeVirtualKeyCode":  keyCode,
		"modifiers":             modMask,
	}
	if text != "" {
		downParams["text"] = text
		downParams["unmodifiedText"] = text
	}
	if err := p.browser.send(ctx, p.sessionID, "Input.dispatchKeyEvent", downParams, nil); err != nil {
		return fmt.Errorf("press_key %q (rawKeyDown): %w", key, err)
	}

	upParams := map[string]any{
		"type":                  "keyUp",
		"key":                   key,
		"code":                  code,
		"windowsVirtualKeyCode": keyCode,
		"nativeVirtualKeyCode":  keyCode,
		"modifiers":             modMask,
	}
	if err := p.browser.send(ctx, p.sessionID, "Input.dispatchKeyEvent", upParams, nil); err != nil {
		return fmt.Errorf("press_key %q (keyUp): %w", key, err)
	}
	return nil
}

func keyModifiersMask(modifiers []string) (int, error) {
	mask := 0
	for _, m := range modifiers {
		switch strings.ToLower(strings.TrimSpace(m)) {
		case "alt":
			mask |= 1
		case "control", "ctrl":
			mask |= 2
		case "meta", "cmd", "command":
			mask |= 4
		case "shift":
			mask |= 8
		default:
			return 0, fmt.Errorf("invalid modifier %q (expected Meta, Control, Shift, or Alt)", m)
		}
	}
	return mask, nil
}

func keyDescriptor(key string, modMask int) (code string, keyCode int, text string, err error) {
	switch key {
	case "Escape":
		return "Escape", 27, "", nil
	case "Enter":
		t := "\r"
		if modMask&(2|4) != 0 {
			t = ""
		}
		return "Enter", 13, t, nil
	case "ArrowRight":
		return "ArrowRight", 39, "", nil
	case "ArrowLeft":
		return "ArrowLeft", 37, "", nil
	case "ArrowUp":
		return "ArrowUp", 38, "", nil
	case "ArrowDown":
		return "ArrowDown", 40, "", nil
	case "Tab":
		return "Tab", 9, "", nil
	case "Backspace":
		return "Backspace", 8, "", nil
	}
	if utf8.RuneCountInString(key) != 1 {
		return "", 0, "", fmt.Errorf("unsupported key %q (expected Escape, Enter, Arrow*, Tab, Backspace, or a single character)", key)
	}
	r, _ := utf8.DecodeRuneInString(key)
	t := key
	if modMask&(2|4) != 0 {
		t = ""
	}
	switch {
	case r == ' ':
		return "Space", 32, t, nil
	case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
		upper := unicode.ToUpper(r)
		return "Key" + string(upper), int(upper), t, nil
	case r >= '0' && r <= '9':
		return "Digit" + string(r), int(r), t, nil
	default:
		return "", int(unicode.ToUpper(r)), t, nil
	}
}

// UploadFile attaches local files to an <input type="file"> element via DOM.setFileInputFiles.
func (p *Page) UploadFile(ctx context.Context, selector string, files []string) error {
	if selector == "" {
		return fmt.Errorf("upload_file: selector is required")
	}
	if len(files) == 0 {
		return fmt.Errorf("upload_file: at least one file is required")
	}
	absFiles := make([]string, len(files))
	for i, f := range files {
		abs, err := filepath.Abs(f)
		if err != nil {
			return fmt.Errorf("upload_file: resolve %q: %w", f, err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return fmt.Errorf("upload_file: file %q not accessible: %w", f, err)
		}
		if info.IsDir() {
			return fmt.Errorf("upload_file: %q is a directory, expected a file", f)
		}
		absFiles[i] = abs
	}

	loc, err := ParseLocator(selector)
	if err != nil {
		return fmt.Errorf("upload_file %q: %w", selector, err)
	}
	if loc.Kind == LocatorCSS {
		var docRes struct {
			Root struct {
				NodeID int `json:"nodeId"`
			} `json:"root"`
		}
		if err := p.browser.send(ctx, p.sessionID, "DOM.getDocument", map[string]any{"depth": 1}, &docRes); err != nil {
			return fmt.Errorf("upload_file: DOM.getDocument: %w", err)
		}
		var qRes struct {
			NodeID int `json:"nodeId"`
		}
		if err := p.browser.send(ctx, p.sessionID, "DOM.querySelector", map[string]any{
			"nodeId":   docRes.Root.NodeID,
			"selector": loc.Value,
		}, &qRes); err != nil {
			return fmt.Errorf("upload_file: DOM.querySelector %q: %w", selector, err)
		}
		if qRes.NodeID == 0 {
			return fmt.Errorf("upload_file %q: element not found", selector)
		}
		if err := p.browser.send(ctx, p.sessionID, "DOM.setFileInputFiles", map[string]any{
			"nodeId": qRes.NodeID,
			"files":  absFiles,
		}, nil); err != nil {
			return fmt.Errorf("upload_file %q: DOM.setFileInputFiles: %w", selector, err)
		}
		return nil
	}

	var evalRes struct {
		Result struct {
			ObjectID string `json:"objectId"`
			Subtype  string `json:"subtype"`
		} `json:"result"`
	}
	if err := p.browser.send(ctx, p.sessionID, "Runtime.evaluate", map[string]any{
		"expression":    loc.ResolveJS(),
		"returnByValue": false,
	}, &evalRes); err != nil {
		return fmt.Errorf("upload_file %q: %w", selector, err)
	}
	if evalRes.Result.ObjectID == "" || evalRes.Result.Subtype == "null" {
		return fmt.Errorf("upload_file %q: element not found", selector)
	}
	if err := p.browser.send(ctx, p.sessionID, "DOM.setFileInputFiles", map[string]any{
		"objectId": evalRes.Result.ObjectID,
		"files":    absFiles,
	}, nil); err != nil {
		return fmt.Errorf("upload_file %q: DOM.setFileInputFiles: %w", selector, err)
	}
	return nil
}

// EmulateMedia configures prefers-reduced-motion, prefers-color-scheme, and/or CSS media type.
func (p *Page) EmulateMedia(ctx context.Context, opts driver.MediaOptions) error {
	params := map[string]any{}
	var features []map[string]string

	if rm := strings.ToLower(strings.TrimSpace(opts.ReducedMotion)); rm != "" {
		if rm != "reduce" && rm != "no-preference" {
			return fmt.Errorf("emulate_media: invalid reduced_motion %q (expected reduce or no-preference)", opts.ReducedMotion)
		}
		features = append(features, map[string]string{"name": "prefers-reduced-motion", "value": rm})
	}
	if cs := strings.ToLower(strings.TrimSpace(opts.ColorScheme)); cs != "" {
		if cs != "light" && cs != "dark" && cs != "no-preference" {
			return fmt.Errorf("emulate_media: invalid color_scheme %q (expected light, dark, or no-preference)", opts.ColorScheme)
		}
		features = append(features, map[string]string{"name": "prefers-color-scheme", "value": cs})
	}
	if m := strings.ToLower(strings.TrimSpace(opts.Media)); m != "" {
		if m != "screen" && m != "print" {
			return fmt.Errorf("emulate_media: invalid media %q (expected screen or print)", opts.Media)
		}
		params["media"] = m
	}
	if len(features) > 0 {
		params["features"] = features
	}
	if len(params) == 0 {
		return nil
	}
	if err := p.browser.send(ctx, p.sessionID, "Emulation.setEmulatedMedia", params, nil); err != nil {
		return err
	}
	// Invalidate cached color scheme because setEmulatedMedia replaces the feature list.
	p.mu.Lock()
	p.lastColorScheme = ""
	p.mu.Unlock()
	return nil
}

// Hover computes the center of selector (CSS or semantic locator) via getBoundingClientRect() and dispatches mouseMoved.
func (p *Page) Hover(ctx context.Context, selector string) error {
	p.markAction()
	loc, err := ParseLocator(selector)
	if err != nil {
		return fmt.Errorf("hover %q: %w", selector, err)
	}
	expr := fmt.Sprintf(`(() => {
		const el = %s;
		if (!el) return { ok: false, error: "element not found" };
		el.scrollIntoView({ block: "center", inline: "center" });
		const r = el.getBoundingClientRect();
		return { ok: true, x: r.left + r.width / 2, y: r.top + r.height / 2 };
	})()`, loc.ResolveJS())
	var res struct {
		OK    bool    `json:"ok"`
		Error string  `json:"error"`
		X     float64 `json:"x"`
		Y     float64 `json:"y"`
	}
	if err := p.evalJSON(ctx, expr, &res); err != nil {
		return err
	}
	if !res.OK {
		return fmt.Errorf("hover %q: %s", selector, res.Error)
	}
	if err := p.browser.send(ctx, p.sessionID, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseMoved",
		"x":    res.X,
		"y":    res.Y,
	}, nil); err != nil {
		return fmt.Errorf("hover %q: %w", selector, err)
	}
	return nil
}

// Drag waits until selector (CSS or semantic locator) is actionable, presses the left mouse button
// at its center, interpolates steps mouseMoved events by (dx, dy) across durationMs, and releases at (x0+dx, y0+dy).
func (p *Page) Drag(ctx context.Context, selector string, dx, dy float64, steps int, durationMs int) error {
	p.markAction()
	if selector == "" {
		return fmt.Errorf("drag: selector is required")
	}
	if steps <= 0 {
		steps = 10
	} else if steps > 60 {
		steps = 60
	}
	if durationMs <= 0 {
		durationMs = 200
	} else if durationMs > 5000 {
		durationMs = 5000
	}

	res, err := p.waitAndAct(ctx, "drag", selector, `return { ok: true, x: cx, y: cy };`)
	if err != nil {
		return err
	}

	x0, y0 := res.X, res.Y
	if err := p.browser.send(ctx, p.sessionID, "Input.dispatchMouseEvent", map[string]any{
		"type":       "mousePressed",
		"button":     "left",
		"clickCount": 1,
		"x":          x0,
		"y":          y0,
	}, nil); err != nil {
		return fmt.Errorf("drag %q (mousePressed): %w", selector, err)
	}

	stepDelay := time.Duration(durationMs) * time.Millisecond / time.Duration(steps)
	for i := 1; i <= steps; i++ {
		if stepDelay > 0 {
			timer := time.NewTimer(stepDelay)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
		}
		frac := float64(i) / float64(steps)
		xi := x0 + dx*frac
		yi := y0 + dy*frac
		if err := p.browser.send(ctx, p.sessionID, "Input.dispatchMouseEvent", map[string]any{
			"type":    "mouseMoved",
			"button":  "left",
			"buttons": 1,
			"x":       xi,
			"y":       yi,
		}, nil); err != nil {
			return fmt.Errorf("drag %q (mouseMoved step %d/%d): %w", selector, i, steps, err)
		}
	}

	if err := p.browser.send(ctx, p.sessionID, "Input.dispatchMouseEvent", map[string]any{
		"type":       "mouseReleased",
		"button":     "left",
		"clickCount": 1,
		"x":          x0 + dx,
		"y":          y0 + dy,
	}, nil); err != nil {
		return fmt.Errorf("drag %q (mouseReleased): %w", selector, err)
	}
	return nil
}

// SelectOption sets a <select> element's value (matching option value or text) and fires input + change.
func (p *Page) SelectOption(ctx context.Context, selector, value string) error {
	p.markAction()
	loc, err := ParseLocator(selector)
	if err != nil {
		return fmt.Errorf("select_option %q: %w", selector, err)
	}
	valJSON, _ := json.Marshal(value)
	expr := fmt.Sprintf(`(() => {
		const el = %s;
		if (!el) return { ok: false, error: "element not found" };
		if (el.tagName !== "SELECT") return { ok: false, error: "element is <" + el.tagName.toLowerCase() + ">, expected <select>" };
		const target = %s;
		let idx = -1;
		for (let i = 0; i < el.options.length; i++) {
			if (el.options[i].value === target) { idx = i; break; }
		}
		if (idx === -1) {
			const trimmed = target.trim();
			for (let i = 0; i < el.options.length; i++) {
				if ((el.options[i].textContent || "").trim() === trimmed) { idx = i; break; }
			}
		}
		if (idx === -1) return { ok: false, error: "option " + JSON.stringify(target) + " not found (" + el.options.length + " options available)" };
		el.selectedIndex = idx;
		const setter = Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")?.set;
		if (setter) setter.call(el, el.options[idx].value); else el.value = el.options[idx].value;
		el.dispatchEvent(new Event("input", { bubbles: true }));
		el.dispatchEvent(new Event("change", { bubbles: true }));
		return { ok: true };
	})()`, loc.ResolveJS(), string(valJSON))
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := p.evalJSON(ctx, expr, &res); err != nil {
		return err
	}
	if !res.OK {
		return fmt.Errorf("select_option %q: %s", selector, res.Error)
	}
	return nil
}

// WaitFor polls until selector (CSS or semantic locator) and/or text reaches the requested state ("visible", "hidden", or "attached").
func (p *Page) WaitFor(ctx context.Context, opts driver.WaitForOptions) error {
	if opts.Selector == "" && opts.Text == "" {
		return fmt.Errorf("wait_for: selector or text is required")
	}
	state := strings.ToLower(strings.TrimSpace(opts.State))
	if state == "" {
		state = "visible"
	}
	if state != "visible" && state != "hidden" && state != "attached" {
		return fmt.Errorf("wait_for: invalid state %q (expected visible, hidden, or attached)", opts.State)
	}
	timeoutMS := opts.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = 5000
	}
	timeout := time.Duration(timeoutMS) * time.Millisecond
	deadline := time.Now().Add(timeout)

	selResolverJS := "null"
	if opts.Selector != "" {
		loc, err := ParseLocator(opts.Selector)
		if err != nil {
			return fmt.Errorf("wait_for %q: %w", opts.Selector, err)
		}
		selResolverJS = loc.ResolveJS()
	}
	hasSelJSON := "false"
	if opts.Selector != "" {
		hasSelJSON = "true"
	}
	txtJSON, _ := json.Marshal(opts.Text)
	stateJSON, _ := json.Marshal(state)
	expr := fmt.Sprintf(`(() => {
		const hasSel = %s;
		const txt = %s;
		const state = %s;
		const isVisible = (el) => {
			if (!el) return false;
			const cs = getComputedStyle(el);
			if (cs.display === "none" || cs.visibility === "hidden" || parseFloat(cs.opacity || "1") === 0) return false;
			const r = el.getBoundingClientRect();
			return r.width > 0 && r.height > 0;
		};
		if (hasSel) {
			const el = %s;
			if (state === "attached") {
				if (!el) return { done: false, reason: "element not attached" };
				if (txt && !(el.textContent || "").includes(txt)) return { done: false, reason: "element text does not include target text" };
				return { done: true };
			}
			if (state === "visible") {
				if (!isVisible(el)) return { done: false, reason: el ? "element is hidden" : "element not found" };
				if (txt && !(el.textContent || "").includes(txt)) return { done: false, reason: "element text does not include target text" };
				return { done: true };
			}
			// hidden
			if (!el || !isVisible(el)) return { done: true };
			if (txt && !(el.textContent || "").includes(txt)) return { done: true };
			return { done: false, reason: "element is still visible" };
		}
		const bodyText = document.body ? (state === "attached" ? (document.body.textContent || "") : (document.body.innerText || "")) : "";
		const hasText = bodyText.includes(txt);
		if (state === "hidden") {
			return hasText ? { done: false, reason: "text is still present" } : { done: true };
		}
		return hasText ? { done: true } : { done: false, reason: "text not found" };
	})()`, hasSelJSON, string(txtJSON), string(stateJSON), selResolverJS)

	var lastReason string
	polls := 0
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			target := opts.Selector
			if target != "" && opts.Text != "" {
				target = fmt.Sprintf("selector=%q text=%q", opts.Selector, opts.Text)
			} else if target != "" {
				target = fmt.Sprintf("selector=%q", opts.Selector)
			} else {
				target = fmt.Sprintf("text=%q", opts.Text)
			}
			return fmt.Errorf("wait_for timed out after %s waiting for %s to be %s (%s)", timeout, target, state, lastReason)
		}

		var res struct {
			Done   bool   `json:"done"`
			Reason string `json:"reason"`
		}
		evalCtx, cancel := context.WithTimeout(ctx, rem)
		err := p.evalJSON(evalCtx, expr, &res)
		cancel()
		if err != nil {
			lastReason = err.Error()
		} else if res.Done {
			return nil
		} else {
			lastReason = res.Reason
		}

		if time.Now().After(deadline) {
			target := opts.Selector
			if target != "" && opts.Text != "" {
				target = fmt.Sprintf("selector=%q text=%q", opts.Selector, opts.Text)
			} else if target != "" {
				target = fmt.Sprintf("selector=%q", opts.Selector)
			} else {
				target = fmt.Sprintf("text=%q", opts.Text)
			}
			return fmt.Errorf("wait_for timed out after %s waiting for %s to be %s (%s)", timeout, target, state, lastReason)
		}

		polls++
		interval := 15 * time.Millisecond
		if polls > 15 {
			interval = 50 * time.Millisecond
		} else if polls > 5 {
			interval = 30 * time.Millisecond
		}

		select {
		case <-time.After(interval):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// WaitForResponse waits for a network response matching opts.URLPattern (and optional
// opts.Method) to complete (Network.responseReceived + Network.loadingFinished).
//
// It inspects buffered completed responses from the requested window (default: "step",
// i.e. since the last interactive action or navigation) AND listens for in-flight or
// upcoming matching responses so there is no race regardless of arrival timing.
func (p *Page) WaitForResponse(ctx context.Context, opts driver.WaitForResponseOptions) error {
	pattern := strings.TrimSpace(opts.URLPattern)
	if pattern == "" {
		return fmt.Errorf("wait_for_response: url_pattern is required")
	}
	wantMethod := strings.ToUpper(strings.TrimSpace(opts.Method))
	since := strings.ToLower(strings.TrimSpace(opts.Since))
	switch since {
	case "", "step", "action", "navigation", "any":
	default:
		return fmt.Errorf("wait_for_response: invalid since %q (expected step, action, navigation, or any)", opts.Since)
	}
	timeoutMS := opts.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = 5000
	}
	timeout := time.Duration(timeoutMS) * time.Millisecond
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		p.mu.Lock()
		var minSeq uint64
		if since == "" || since == "step" || since == "action" {
			minSeq = p.actionSeq
		}
		// Check buffered completed responses from newest to oldest? Oldest first ensures
		// deterministic ordering if multiple responses match in the same window.
		for i := range p.responses {
			r := p.responses[i]
			if r.Seq <= minSeq {
				continue
			}
			if !matchResponse(r, pattern, wantMethod) {
				continue
			}
			p.mu.Unlock()
			return validateMatchedResponse(r, opts)
		}
		ch := p.ensureRespNotifyLocked()
		p.mu.Unlock()

		select {
		case <-ch:
			continue
		case <-timer.C:
			p.mu.Lock()
			recent := formatRecentResponsesLocked(p.responses, p.inFlight, 10)
			p.mu.Unlock()
			return fmt.Errorf("wait_for_response timed out after %s waiting for %s\n%s",
				timeout, describeWaitTarget(pattern, wantMethod, opts.Status), recent)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func matchResponse(r netResponse, pattern, wantMethod string) bool {
	if wantMethod != "" && !strings.EqualFold(r.Method, wantMethod) {
		return false
	}
	return matchURLPattern(pattern, r.URL)
}

func validateMatchedResponse(r netResponse, opts driver.WaitForResponseOptions) error {
	label := strings.TrimSpace(r.Method + " " + r.URL)
	if r.Failed {
		errText := r.ErrorText
		if errText == "" {
			errText = "network error"
		}
		return fmt.Errorf("wait_for_response: %s failed (%s)", label, errText)
	}
	if opts.Status > 0 {
		if r.Status != opts.Status {
			return fmt.Errorf("wait_for_response: %s returned status %d, want %d", label, r.Status, opts.Status)
		}
		return nil
	}
	if !opts.AllowErrorStatus && r.Status >= 400 {
		return fmt.Errorf("wait_for_response: %s returned unexpected error status %d (set allow_error_status: true or explicit status to allow)", label, r.Status)
	}
	return nil
}

func matchURLPattern(pattern, rawURL string) bool {
	if !strings.ContainsAny(pattern, "*?") {
		return strings.Contains(rawURL, pattern)
	}
	if globMatch(pattern, rawURL) {
		return true
	}
	if u, err := url.Parse(rawURL); err == nil {
		if reqURI := u.RequestURI(); reqURI != "" && globMatch(pattern, reqURI) {
			return true
		}
		if u.Path != "" && globMatch(pattern, u.Path) {
			return true
		}
	}
	return false
}

// globMatch matches s against pattern where '*' matches any sequence (including '/')
// and '?' matches any single byte.
func globMatch(pattern, s string) bool {
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(s) {
		if pi < len(pattern) && (pattern[pi] == '?' || pattern[pi] == s[si]) {
			pi++
			si++
		} else if pi < len(pattern) && pattern[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

func describeWaitTarget(pattern, method string, status int) string {
	var b strings.Builder
	if method != "" {
		b.WriteString(method)
		b.WriteByte(' ')
	}
	b.WriteString(pattern)
	if status > 0 {
		fmt.Fprintf(&b, " (status=%d)", status)
	}
	return b.String()
}

func formatRecentResponsesLocked(done []netResponse, inFlight map[string]*netResponse, limit int) string {
	total := len(done) + len(inFlight)
	if total == 0 {
		return "recent responses: none"
	}
	entries := make([]string, 0, min(total, limit))
	// Collect up to limit most recent completed responses.
	start := len(done) - limit
	if start < 0 {
		start = 0
	}
	for i := start; i < len(done); i++ {
		r := done[i]
		if r.Failed {
			entries = append(entries, fmt.Sprintf("  - %s %s (failed: %s)", r.Method, r.URL, r.ErrorText))
		} else {
			entries = append(entries, fmt.Sprintf("  - %s %s (%d)", r.Method, r.URL, r.Status))
		}
	}
	for _, r := range inFlight {
		if len(entries) >= limit {
			break
		}
		entries = append(entries, fmt.Sprintf("  - %s %s (%d, in-flight)", r.Method, r.URL, r.Status))
	}
	return fmt.Sprintf("recent responses (%d shown of %d):\n%s", len(entries), total, strings.Join(entries, "\n"))
}

// AssertText verifies that the textContent of selector (CSS or semantic locator) matches contains and/or equals.
func (p *Page) AssertText(ctx context.Context, selector, contains, equals string) error {
	if selector == "" {
		return fmt.Errorf("assert_text: selector is required")
	}
	loc, err := ParseLocator(selector)
	if err != nil {
		return fmt.Errorf("assert_text %q: %w", selector, err)
	}
	expr := fmt.Sprintf(`(() => {
		const el = %s;
		if (!el) return { ok: false, error: "element not found" };
		return { ok: true, text: el.textContent || "" };
	})()`, loc.ResolveJS())
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		Text  string `json:"text"`
	}
	if err := p.evalJSON(ctx, expr, &res); err != nil {
		return err
	}
	if !res.OK {
		return fmt.Errorf("assert_text %q: %s", selector, res.Error)
	}
	if equals != "" && strings.TrimSpace(res.Text) != strings.TrimSpace(equals) {
		return fmt.Errorf("assert_text %q: got %q, want equals %q", selector, strings.TrimSpace(res.Text), strings.TrimSpace(equals))
	}
	if contains != "" && !strings.Contains(res.Text, contains) {
		return fmt.Errorf("assert_text %q: got %q, want contains %q", selector, res.Text, contains)
	}
	return nil
}

// AssertURL verifies window.location.href against contains and/or equals.
func (p *Page) AssertURL(ctx context.Context, contains, equals string) error {
	var href string
	if err := p.evalJSON(ctx, `window.location.href`, &href); err != nil {
		return fmt.Errorf("assert_url: %w", err)
	}
	if equals != "" && href != equals {
		return fmt.Errorf("assert_url: got %q, want equals %q", href, equals)
	}
	if contains != "" && !strings.Contains(href, contains) {
		return fmt.Errorf("assert_url: got %q, want contains %q", href, contains)
	}
	return nil
}

// Eval evaluates script via Runtime.evaluate with awaitPromise=true and returnByValue=true.
func (p *Page) Eval(ctx context.Context, script string) (any, error) {
	if strings.TrimSpace(script) == "" {
		return nil, fmt.Errorf("eval: script is required")
	}
	var val any
	if err := p.evalJSON(ctx, script, &val); err != nil {
		return nil, err
	}
	return val, nil
}

// SetStorage seeds cookies via Network.setCookie and localStorage/sessionStorage via Runtime.evaluate.
func (p *Page) SetStorage(ctx context.Context, spec driver.StorageSpec) error {
	for _, c := range spec.Cookies {
		params := map[string]any{
			"name":  c.Name,
			"value": c.Value,
		}
		if c.URL != "" {
			params["url"] = c.URL
		}
		if c.Domain != "" {
			params["domain"] = c.Domain
		}
		if c.Path != "" {
			params["path"] = c.Path
		}
		if c.HTTPOnly {
			params["httpOnly"] = true
		}
		if c.Secure {
			params["secure"] = true
		}
		var res struct {
			Success bool `json:"success"`
		}
		if err := p.browser.send(ctx, p.sessionID, "Network.setCookie", params, &res); err != nil {
			return fmt.Errorf("set_storage cookie %q: %w", c.Name, err)
		}
		if !res.Success {
			return fmt.Errorf("set_storage cookie %q: browser rejected cookie", c.Name)
		}
	}

	if len(spec.LocalStorage) > 0 {
		lsJSON, _ := json.Marshal(spec.LocalStorage)
		expr := fmt.Sprintf(`(() => {
			const data = %s;
			for (const [k, v] of Object.entries(data)) localStorage.setItem(k, v);
			return true;
		})()`, string(lsJSON))
		if err := p.evalJSON(ctx, expr, nil); err != nil {
			return fmt.Errorf("set_storage local_storage (ensure cdp.visit ran first for this origin): %w", err)
		}
	}

	if len(spec.SessionStorage) > 0 {
		ssJSON, _ := json.Marshal(spec.SessionStorage)
		expr := fmt.Sprintf(`(() => {
			const data = %s;
			for (const [k, v] of Object.entries(data)) sessionStorage.setItem(k, v);
			return true;
		})()`, string(ssJSON))
		if err := p.evalJSON(ctx, expr, nil); err != nil {
			return fmt.Errorf("set_storage session_storage (ensure cdp.visit ran first for this origin): %w", err)
		}
	}
	return nil
}

// Close closes the tab, disposes its incognito BrowserContext, and releases the pool slot.
func (p *Page) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()

	p.browser.setHandler(p.sessionID, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Target.disposeBrowserContext closes all targets owned by this incognito context in one RPC.
	_ = p.browser.send(ctx, "", "Target.disposeBrowserContext", map[string]any{"browserContextId": p.browserContextID}, nil)
	if p.releaseSem != nil {
		p.releaseSem()
	}
	return nil
}
