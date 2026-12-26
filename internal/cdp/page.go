package cdp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/butttons/rig/internal/driver"
)

// Compile-time check that *Page implements driver.UIDriver.
var _ driver.UIDriver = (*Page)(nil)

// Page represents a single isolated incognito BrowserContext tab.
type Page struct {
	browser          *Browser
	browserContextID string
	targetID         string
	sessionID        string
	releaseSem       func()

	mu            sync.Mutex
	closed        bool
	allowExternal bool
	lastStatus    int
	consoleErrors []string
	serverErrors  []string
	externalReqs  []string
	loadCh        chan struct{}
	domCh         chan struct{}
}

func (p *Page) handleEvent(method string, params json.RawMessage) {
	switch method {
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
			p.consoleErrors = append(p.consoleErrors, msg)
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
			p.consoleErrors = append(p.consoleErrors, msg)
			p.mu.Unlock()
		}

	case "Network.requestWillBeSent":
		var ev struct {
			Request struct {
				URL string `json:"url"`
			} `json:"request"`
		}
		if json.Unmarshal(params, &ev) == nil {
			p.mu.Lock()
			allow := p.allowExternal
			p.mu.Unlock()
			if !allow && !IsLoopbackURL(ev.Request.URL) {
				p.mu.Lock()
				p.externalReqs = append(p.externalReqs, ev.Request.URL)
				p.mu.Unlock()
			}
		}

	case "Network.responseReceived":
		var ev struct {
			Type     string `json:"type"`
			Response struct {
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
				p.serverErrors = append(p.serverErrors, fmt.Sprintf("%d %s", ev.Response.Status, ev.Response.URL))
			}
			p.mu.Unlock()
		}
	}
}

// ResetEvents clears accumulated console, 5xx, and external-request events.
func (p *Page) ResetEvents() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastStatus = 0
	p.consoleErrors = nil
	p.serverErrors = nil
	p.externalReqs = nil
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
	return p.browser.send(ctx, p.sessionID, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width":             vp.Width,
		"height":            vp.Height,
		"deviceScaleFactor": dsf,
		"mobile":            mobile,
	}, nil)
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
	return p.browser.send(ctx, p.sessionID, "Emulation.setEmulatedMedia", map[string]any{
		"features": []map[string]string{
			{"name": "prefers-color-scheme", "value": scheme},
		},
	}, nil)
}

// Visit navigates to url, waits for load, and automatically runs universal invariants.
func (p *Page) Visit(ctx context.Context, rawURL string, opts driver.VisitOptions) (*driver.VisitResult, error) {
	p.ResetEvents()
	p.mu.Lock()
	p.allowExternal = opts.AllowExternal
	p.mu.Unlock()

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

	// Brief settle tick for synchronous layout / microtasks.
	select {
	case <-time.After(50 * time.Millisecond):
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	var title string
	_ = p.evalJSON(ctx, `document.title || ""`, &title)

	failures, err := p.CheckInvariants(ctx)
	if err != nil {
		return nil, err
	}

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

// Click clicks the first element matching CSS selector.
func (p *Page) Click(ctx context.Context, selector string) error {
	selJSON, _ := json.Marshal(selector)
	expr := fmt.Sprintf(`(() => {
		const el = document.querySelector(%s);
		if (!el) return { ok: false, error: "element not found" };
		el.scrollIntoView({ block: "center", inline: "center" });
		el.click();
		return { ok: true };
	})()`, string(selJSON))
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := p.evalJSON(ctx, expr, &res); err != nil {
		return err
	}
	if !res.OK {
		return fmt.Errorf("click %q: %s", selector, res.Error)
	}
	return nil
}

// Fill sets the value of an input/textarea matching selector and dispatches input/change events.
func (p *Page) Fill(ctx context.Context, selector, value string) error {
	selJSON, _ := json.Marshal(selector)
	valJSON, _ := json.Marshal(value)
	expr := fmt.Sprintf(`(() => {
		const el = document.querySelector(%s);
		if (!el) return { ok: false, error: "element not found" };
		el.focus();
		const proto = el.tagName === "TEXTAREA" ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
		const setter = Object.getOwnPropertyDescriptor(proto, "value")?.set;
		if (setter) setter.call(el, %s); else el.value = %s;
		el.dispatchEvent(new Event("input", { bubbles: true }));
		el.dispatchEvent(new Event("change", { bubbles: true }));
		return { ok: true };
	})()`, string(selJSON), string(valJSON), string(valJSON))
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := p.evalJSON(ctx, expr, &res); err != nil {
		return err
	}
	if !res.OK {
		return fmt.Errorf("fill %q: %s", selector, res.Error)
	}
	return nil
}

// AssertVisible verifies that an element matching selector exists and is visibly rendered.
func (p *Page) AssertVisible(ctx context.Context, selector string) error {
	selJSON, _ := json.Marshal(selector)
	expr := fmt.Sprintf(`(() => {
		const el = document.querySelector(%s);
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
	})()`, string(selJSON))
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
//   - no-horizontal-overflow
//   - popovers-in-viewport
func (p *Page) CheckInvariants(ctx context.Context) ([]driver.InvariantFailure, error) {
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
	p.mu.Unlock()

	var domCheck struct {
		ScrollWidth  float64 `json:"scrollWidth"`
		ClientWidth  float64 `json:"clientWidth"`
		InnerWidth   float64 `json:"innerWidth"`
		InnerHeight  float64 `json:"innerHeight"`
		BadPopovers  []struct {
			Selector string  `json:"selector"`
			Left     float64 `json:"left"`
			Top      float64 `json:"top"`
			Right    float64 `json:"right"`
			Bottom   float64 `json:"bottom"`
		} `json:"badPopovers"`
	}
	const js = `(() => {
		const de = document.documentElement;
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
		return {
			scrollWidth: de ? de.scrollWidth : 0,
			clientWidth: de ? de.clientWidth : 0,
			innerWidth: iw,
			innerHeight: ih,
			badPopovers: bad
		};
	})()`
	if err := p.evalJSON(ctx, js, &domCheck); err != nil {
		return failures, fmt.Errorf("check invariants DOM eval: %w", err)
	}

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

	return failures, nil
}

// Screenshot captures a PNG screenshot of the current page.
func (p *Page) Screenshot(ctx context.Context, opts driver.ScreenshotOptions) ([]byte, error) {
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
			Text string `json:"text"`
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
		return fmt.Errorf("js evaluation error: %s", res.ExceptionDetails.Text)
	}
	if out != nil && len(res.Result.Value) > 0 {
		return json.Unmarshal(res.Result.Value, out)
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
	_ = p.browser.send(ctx, "", "Target.closeTarget", map[string]any{"targetId": p.targetID}, nil)
	_ = p.browser.send(ctx, "", "Target.disposeBrowserContext", map[string]any{"browserContextId": p.browserContextID}, nil)
	if p.releaseSem != nil {
		p.releaseSem()
	}
	return nil
}
