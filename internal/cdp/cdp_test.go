package cdp

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/butttons/rig/internal/driver"
	"github.com/butttons/rig/internal/visual"
)

func TestIsLoopbackURL(t *testing.T) {
	cases := []struct {
		url  string
		want bool
	}{
		{"http://127.0.0.1:8080/foo", true},
		{"http://localhost:3000/", true},
		{"http://[::1]:9000/api", true},
		{"http://app.localhost:5173", true},
		{"about:blank", true},
		{"data:text/html,hi", true},
		{"https://api.stripe.com/v1/customers", false},
		{"https://example.com/script.js", false},
	}
	for _, tc := range cases {
		if got := IsLoopbackURL(tc.url); got != tc.want {
			t.Errorf("IsLoopbackURL(%q) = %v, want %v", tc.url, got, tc.want)
		}
	}
}

func TestDiscoverChromeEnvError(t *testing.T) {
	t.Setenv("RIG_CHROME_BIN", "/nonexistent/path/to/chrome-binary")
	if _, err := DiscoverChrome(); err == nil {
		t.Fatal("expected error for invalid RIG_CHROME_BIN")
	}
}

func TestHeadlessChromiumIntegration(t *testing.T) {
	if _, err := DiscoverChrome(); err != nil {
		t.Skipf("no local Chrome/Chromium installed: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/clean", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Clean</title>
<style>
  body { margin: 0; background: #ffffff; color: #111111; font-family: sans-serif; }
  @media (prefers-color-scheme: dark) {
    body { background: #111111; color: #f5f5f5; }
  }
</style></head><body>
  <h1 id="heading">Hello Rig</h1>
  <input id="name" type="text" placeholder="name" />
  <button id="go" onclick="document.getElementById('out').textContent = document.getElementById('name').value">Go</button>
  <div id="out"></div>
</body></html>`))
	})
	mux.HandleFunc("/overflow", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0"><div style="width:2400px;height:50px">wide</div></body></html>`))
	})
	mux.HandleFunc("/popover", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;overflow:hidden">
<div role="dialog" style="position:fixed;top:10px;left:1100px;width:400px;height:120px">Clipped</div>
</body></html>`))
	})
	mux.HandleFunc("/console-err", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body><script>console.error("boom-test");</script></body></html>`))
	})
	mux.HandleFunc("/status-500", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`<html><body>server error</body></html>`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	browser, err := Launch(ctx, Options{MaxTabs: 4})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer browser.Close()

	// 1. Clean page, Fill, Click, AssertVisible, light vs dark screenshot diff.
	page, err := browser.NewPage(ctx)
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	defer page.Close()

	vRes, err := page.Visit(ctx, srv.URL+"/clean", driver.VisitOptions{
		Viewport:    &driver.Viewport{Width: 1280, Height: 800},
		ColorScheme: "light",
	})
	if err != nil {
		t.Fatalf("Visit /clean light: %v", err)
	}
	if len(vRes.Failures) != 0 {
		t.Fatalf("expected 0 invariant failures on /clean, got %+v", vRes.Failures)
	}
	if vRes.Title != "Clean" {
		t.Fatalf("expected title Clean, got %q", vRes.Title)
	}
	if err := page.AssertVisible(ctx, "#heading"); err != nil {
		t.Fatalf("AssertVisible #heading: %v", err)
	}
	if err := page.Fill(ctx, "#name", "Alice"); err != nil {
		t.Fatalf("Fill #name: %v", err)
	}
	if err := page.Click(ctx, "#go"); err != nil {
		t.Fatalf("Click #go: %v", err)
	}
	if err := page.AssertVisible(ctx, "#out"); err != nil {
		t.Fatalf("AssertVisible #out: %v", err)
	}
	lightPNG, err := page.Screenshot(ctx, driver.ScreenshotOptions{})
	if err != nil {
		t.Fatalf("Screenshot light: %v", err)
	}

	if _, err := page.Visit(ctx, srv.URL+"/clean", driver.VisitOptions{
		Viewport:    &driver.Viewport{Width: 1280, Height: 800},
		ColorScheme: "dark",
	}); err != nil {
		t.Fatalf("Visit /clean dark: %v", err)
	}
	darkPNG, err := page.Screenshot(ctx, driver.ScreenshotOptions{})
	if err != nil {
		t.Fatalf("Screenshot dark: %v", err)
	}
	diffRes, err := visual.ComparePNG(lightPNG, darkPNG, visual.DiffOptions{})
	if err != nil {
		t.Fatalf("ComparePNG light vs dark: %v", err)
	}
	if diffRes.Identical || diffRes.ChangedPercent < 50 {
		t.Fatalf("expected dark mode screenshot to differ markedly from light mode, got %.2f%%", diffRes.ChangedPercent)
	}

	// 2. Universal invariants.
	invCases := []struct {
		path string
		rule string
	}{
		{"/overflow", "no-horizontal-overflow"},
		{"/popover", "popovers-in-viewport"},
		{"/console-err", "no-console-error"},
		{"/status-500", "no-5xx"},
	}
	for _, tc := range invCases {
		res, err := page.Visit(ctx, srv.URL+tc.path, driver.VisitOptions{
			Viewport: &driver.Viewport{Width: 1280, Height: 800},
		})
		if err != nil {
			t.Fatalf("Visit %s: %v", tc.path, err)
		}
		found := false
		for _, f := range res.Failures {
			if f.Rule == tc.rule {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected invariant %q on %s, got %+v", tc.rule, tc.path, res.Failures)
		}
	}

	// 3. Parallel isolated incognito BrowserContexts do not share localStorage.
	var wg sync.WaitGroup
	vals := make([]string, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			p, err := browser.NewPage(ctx)
			if err != nil {
				errs[idx] = err
				return
			}
			defer p.Close()
			if _, err := p.Visit(ctx, srv.URL+"/clean", driver.VisitOptions{}); err != nil {
				errs[idx] = err
				return
			}
			var got string
			key := "rig-iso-key"
			token := "actor-" + string(rune('A'+idx))
			if err := p.evalJSON(ctx, `(() => { localStorage.setItem("`+key+`", "`+token+`"); return localStorage.getItem("`+key+`"); })()`, &got); err != nil {
				errs[idx] = err
				return
			}
			vals[idx] = got
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("parallel page %d error: %v", i, err)
		}
	}
	if vals[0] == vals[1] || !strings.HasPrefix(vals[0], "actor-") || !strings.HasPrefix(vals[1], "actor-") {
		t.Fatalf("expected isolated localStorage values, got %q and %q", vals[0], vals[1])
	}
}

func TestVisitSettleLatencyLoopback(t *testing.T) {
	if _, err := DiscoverChrome(); err != nil {
		t.Skipf("no local Chrome/Chromium installed: %v", err)
	}

	releaseHang := make(chan struct{})
	defer close(releaseHang)

	mux := http.NewServeMux()
	mux.HandleFunc("/fast", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Fast</title></head><body><h1>Fast</h1></body></html>`))
	})
	mux.HandleFunc("/hanging-subresource", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Hanging</title></head><body><h1>Ready</h1><img src="/hang" width="10" height="10" /></body></html>`))
	})
	mux.HandleFunc("/hang", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-releaseHang:
		case <-r.Context().Done():
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	browser, err := Launch(ctx, Options{MaxTabs: 2})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer browser.Close()

	page, err := browser.NewPage(ctx)
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	defer page.Close()

	// 1. Initial visit + same-URL re-visit with different viewport/color_scheme must settle promptly.
	if _, err := page.Visit(ctx, srv.URL+"/fast", driver.VisitOptions{
		Viewport:    &driver.Viewport{Width: 1280, Height: 800},
		ColorScheme: "light",
	}); err != nil {
		t.Fatalf("Visit /fast #1: %v", err)
	}

	startSame := time.Now()
	if _, err := page.Visit(ctx, srv.URL+"/fast", driver.VisitOptions{
		Viewport:    &driver.Viewport{Width: 390, Height: 844},
		ColorScheme: "dark",
	}); err != nil {
		t.Fatalf("Visit /fast #2: %v", err)
	}
	if elapsed := time.Since(startSame); elapsed > 2*time.Second {
		t.Fatalf("same-URL revisit took %s, want < 2s", elapsed)
	}

	// 2. Page with a hanging subresource (blocking window.load) must still settle via DOMContentLoaded grace cap.
	startHang := time.Now()
	res, err := page.Visit(ctx, srv.URL+"/hanging-subresource", driver.VisitOptions{
		Viewport: &driver.Viewport{Width: 1280, Height: 800},
	})
	if err != nil {
		t.Fatalf("Visit /hanging-subresource: %v", err)
	}
	if res.Title != "Hanging" {
		t.Fatalf("expected title Hanging, got %q", res.Title)
	}
	if elapsed := time.Since(startHang); elapsed > 2500*time.Millisecond {
		t.Fatalf("hanging-subresource visit took %s, want < 2.5s", elapsed)
	}
}

func TestBrowserDriverVerbs(t *testing.T) {
	if _, err := DiscoverChrome(); err != nil {
		t.Skipf("no local Chrome/Chromium installed: %v", err)
	}

	tmpDir := t.TempDir()
	uploadPath := filepath.Join(tmpDir, "hello.txt")
	if err := os.WriteFile(uploadPath, []byte("rig-upload-test"), 0o600); err != nil {
		t.Fatalf("write upload fixture: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/verbs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Verbs</title></head><body>
  <input id="key-input" type="text" />
  <div id="key-log"></div>
  <input id="file-input" type="file" />
  <div id="file-name"></div>
  <button id="hover-btn" style="width:120px;height:40px">Hover me</button>
  <div id="hover-out">idle</div>
  <select id="country">
    <option value="us">United States</option>
    <option value="jp">Japan</option>
  </select>
  <div id="select-out">none</div>
  <div id="delayed" style="display:none">Later Text</div>
  <button id="show-delayed" onclick="setTimeout(() => { const d = document.getElementById('delayed'); d.style.display = 'block'; }, 120)">Show</button>
  <div id="greeting">  Hello World  </div>
  <script>
    const ki = document.getElementById('key-input');
    ki.addEventListener('keydown', (e) => {
      document.getElementById('key-log').textContent = e.key + ':' + (e.metaKey ? 'M' : '') + (e.shiftKey ? 'S' : '') + (e.ctrlKey ? 'C' : '') + (e.altKey ? 'A' : '');
    });
    document.getElementById('file-input').addEventListener('change', (e) => {
      const f = e.target.files[0];
      document.getElementById('file-name').textContent = f ? f.name : '';
    });
    document.getElementById('hover-btn').addEventListener('mousemove', () => {
      document.getElementById('hover-out').textContent = 'hovered';
    });
    document.getElementById('country').addEventListener('change', (e) => {
      document.getElementById('select-out').textContent = e.target.value;
    });
  </script>
</body></html>`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	browser, err := Launch(ctx, Options{MaxTabs: 2})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer browser.Close()

	page, err := browser.NewPage(ctx)
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	defer page.Close()

	if _, err := page.Visit(ctx, srv.URL+"/verbs", driver.VisitOptions{
		Viewport: &driver.Viewport{Width: 1280, Height: 800},
	}); err != nil {
		t.Fatalf("Visit /verbs: %v", err)
	}

	// 1. PressKey with focus selector and modifiers.
	if err := page.PressKey(ctx, "#key-input", "k", []string{"Meta", "Shift"}); err != nil {
		t.Fatalf("PressKey Meta+Shift+k: %v", err)
	}
	if err := page.AssertText(ctx, "#key-log", "k:MS", "k:MS"); err != nil {
		t.Fatalf("AssertText #key-log after Meta+Shift+k: %v", err)
	}
	if err := page.PressKey(ctx, "#key-input", "Enter", nil); err != nil {
		t.Fatalf("PressKey Enter: %v", err)
	}
	if err := page.AssertText(ctx, "#key-log", "Enter", "Enter:"); err != nil {
		t.Fatalf("AssertText #key-log after Enter: %v", err)
	}

	// 2. UploadFile.
	if err := page.UploadFile(ctx, "#file-input", []string{uploadPath}); err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	if err := page.AssertText(ctx, "#file-name", "", "hello.txt"); err != nil {
		t.Fatalf("AssertText #file-name: %v", err)
	}
	if err := page.UploadFile(ctx, "#file-input", []string{filepath.Join(tmpDir, "missing.txt")}); err == nil {
		t.Fatal("expected error for missing upload file")
	}

	// 3. EmulateMedia (reduced_motion, color_scheme, media).
	if err := page.EmulateMedia(ctx, driver.MediaOptions{
		ReducedMotion: "reduce",
		ColorScheme:   "dark",
		Media:         "print",
	}); err != nil {
		t.Fatalf("EmulateMedia: %v", err)
	}
	rmVal, err := page.Eval(ctx, `matchMedia("(prefers-reduced-motion: reduce)").matches`)
	if err != nil || rmVal != true {
		t.Fatalf("expected prefers-reduced-motion: reduce to match, got %v (err=%v)", rmVal, err)
	}
	csVal, err := page.Eval(ctx, `matchMedia("(prefers-color-scheme: dark)").matches`)
	if err != nil || csVal != true {
		t.Fatalf("expected prefers-color-scheme: dark to match, got %v (err=%v)", csVal, err)
	}
	mVal, err := page.Eval(ctx, `matchMedia("print").matches`)
	if err != nil || mVal != true {
		t.Fatalf("expected print media to match, got %v (err=%v)", mVal, err)
	}

	// 4. Hover.
	if err := page.Hover(ctx, "#hover-btn"); err != nil {
		t.Fatalf("Hover: %v", err)
	}
	if err := page.AssertText(ctx, "#hover-out", "", "hovered"); err != nil {
		t.Fatalf("AssertText #hover-out: %v", err)
	}

	// 5. SelectOption (by value and by label text).
	if err := page.SelectOption(ctx, "#country", "jp"); err != nil {
		t.Fatalf("SelectOption by value: %v", err)
	}
	if err := page.AssertText(ctx, "#select-out", "", "jp"); err != nil {
		t.Fatalf("AssertText #select-out (jp): %v", err)
	}
	if err := page.SelectOption(ctx, "#country", "United States"); err != nil {
		t.Fatalf("SelectOption by text: %v", err)
	}
	if err := page.AssertText(ctx, "#select-out", "", "us"); err != nil {
		t.Fatalf("AssertText #select-out (us): %v", err)
	}

	// 6. WaitFor (hidden -> click -> visible -> text).
	if err := page.WaitFor(ctx, driver.WaitForOptions{Selector: "#delayed", State: "hidden", TimeoutMS: 1000}); err != nil {
		t.Fatalf("WaitFor hidden: %v", err)
	}
	if err := page.WaitFor(ctx, driver.WaitForOptions{Selector: "#delayed", State: "attached", TimeoutMS: 1000}); err != nil {
		t.Fatalf("WaitFor attached: %v", err)
	}
	if err := page.Click(ctx, "#show-delayed"); err != nil {
		t.Fatalf("Click #show-delayed: %v", err)
	}
	if err := page.WaitFor(ctx, driver.WaitForOptions{Selector: "#delayed", State: "visible", TimeoutMS: 2000}); err != nil {
		t.Fatalf("WaitFor visible: %v", err)
	}
	if err := page.WaitFor(ctx, driver.WaitForOptions{Text: "Later Text", State: "visible", TimeoutMS: 1000}); err != nil {
		t.Fatalf("WaitFor text: %v", err)
	}
	if err := page.WaitFor(ctx, driver.WaitForOptions{Selector: "#never-exists", TimeoutMS: 150}); err == nil {
		t.Fatal("expected WaitFor timeout error for nonexistent selector")
	}

	// 7. AssertText.
	if err := page.AssertText(ctx, "#greeting", "Hello", "Hello World"); err != nil {
		t.Fatalf("AssertText #greeting: %v", err)
	}
	if err := page.AssertText(ctx, "#greeting", "Goodbye", ""); err == nil {
		t.Fatal("expected AssertText failure for missing substring")
	}

	// 8. AssertURL.
	if err := page.AssertURL(ctx, "/verbs", srv.URL+"/verbs"); err != nil {
		t.Fatalf("AssertURL: %v", err)
	}
	if err := page.AssertURL(ctx, "/nope", ""); err == nil {
		t.Fatal("expected AssertURL failure for wrong path")
	}

	// 9. Eval (including Promise awaiting).
	asyncVal, err := page.Eval(ctx, `Promise.resolve("rig-" + (20 + 22))`)
	if err != nil {
		t.Fatalf("Eval promise: %v", err)
	}
	if asyncVal != "rig-42" {
		t.Fatalf("Eval promise got %#v, want %q", asyncVal, "rig-42")
	}

	// 10. SetStorage (localStorage, sessionStorage, cookies).
	if err := page.SetStorage(ctx, driver.StorageSpec{
		LocalStorage:   map[string]string{"auth_token": "tok_local"},
		SessionStorage: map[string]string{"tab_id": "tab_1"},
		Cookies: []driver.CookieSpec{
			{Name: "rig_sid", Value: "sid_123", URL: srv.URL, Path: "/", HTTPOnly: false},
		},
	}); err != nil {
		t.Fatalf("SetStorage: %v", err)
	}
	gotLS, err := page.Eval(ctx, `localStorage.getItem("auth_token")`)
	if err != nil || gotLS != "tok_local" {
		t.Fatalf("localStorage auth_token = %#v (err=%v), want tok_local", gotLS, err)
	}
	gotSS, err := page.Eval(ctx, `sessionStorage.getItem("tab_id")`)
	if err != nil || gotSS != "tab_1" {
		t.Fatalf("sessionStorage tab_id = %#v (err=%v), want tab_1", gotSS, err)
	}
	gotCookie, err := page.Eval(ctx, `document.cookie`)
	if err != nil || !strings.Contains(gotCookie.(string), "rig_sid=sid_123") {
		t.Fatalf("document.cookie = %#v (err=%v), want rig_sid=sid_123", gotCookie, err)
	}
}

func TestCheckBlankScreen(t *testing.T) {
	cases := []struct {
		name        string
		textLen     int
		mediaCount  int
		bodyHeight  float64
		emptyRoot   string
		wantContain string
	}{
		{
			name:       "real content passes",
			textLen:    42,
			mediaCount: 0,
			bodyHeight: 200,
		},
		{
			name:       "media-only canvas or svg passes",
			textLen:    0,
			mediaCount: 1,
			bodyHeight: 120,
		},
		{
			name:        "empty body fails",
			textLen:     0,
			mediaCount:  0,
			bodyHeight:  0,
			wantContain: "0 visible text chars",
		},
		{
			name:        "empty #app root fails with selector",
			textLen:     0,
			mediaCount:  0,
			bodyHeight:  0,
			emptyRoot:   "#app",
			wantContain: "#app has 0 children",
		},
		{
			name:        "empty #root even with sibling text fails",
			textLen:     12,
			mediaCount:  0,
			bodyHeight:  100,
			emptyRoot:   "#root",
			wantContain: "#root has 0 children",
		},
		{
			name:        "tiny body height fails",
			textLen:     10,
			mediaCount:  0,
			bodyHeight:  18,
			wantContain: "body height 18px < 40px",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := checkBlankScreen(tc.textLen, tc.mediaCount, tc.bodyHeight, tc.emptyRoot)
			if tc.wantContain == "" {
				if got != "" {
					t.Fatalf("checkBlankScreen() = %q, want empty", got)
				}
				return
			}
			if !strings.Contains(got, tc.wantContain) {
				t.Fatalf("checkBlankScreen() = %q, want substring %q", got, tc.wantContain)
			}
		})
	}
}

func TestNetworkLoadingFailedEventHandling(t *testing.T) {
	p := &Page{
		loadCh: make(chan struct{}, 4),
		domCh:  make(chan struct{}, 4),
	}

	sendReq := func(id, method, u string) {
		raw, _ := json.Marshal(map[string]any{
			"requestId": id,
			"request": map[string]any{
				"method": method,
				"url":    u,
			},
		})
		p.handleEvent("Network.requestWillBeSent", raw)
	}
	sendFail := func(id, errText string, canceled bool, blockedReason string) {
		raw, _ := json.Marshal(map[string]any{
			"requestId":     id,
			"errorText":     errText,
			"canceled":      canceled,
			"blockedReason": blockedReason,
		})
		p.handleEvent("Network.loadingFailed", raw)
	}

	// 1. DNS failure -> caught.
	sendReq("r1", "GET", "https://api.example.invalid/v1/auth/me")
	sendFail("r1", "net::ERR_NAME_NOT_RESOLVED", false, "")

	// 2. CORS / generic failure -> caught.
	sendReq("r2", "POST", "http://127.0.0.1:9999/api/data")
	sendFail("r2", "net::ERR_FAILED", false, "")

	// 3. Connection refused -> caught.
	sendReq("r3", "GET", "http://127.0.0.1:1/health")
	sendFail("r3", "net::ERR_CONNECTION_REFUSED", false, "")

	// 4. SSL / timeout -> caught.
	sendReq("r4", "GET", "https://tls.example.invalid/ping")
	sendFail("r4", "net::ERR_SSL_PROTOCOL_ERROR", false, "")
	sendReq("r5", "GET", "https://slow.example.invalid/ping")
	sendFail("r5", "net::ERR_TIMED_OUT", false, "")

	// 5. Benign canceled abort (navigation / AbortController / SSE close) -> ignored.
	sendReq("r6", "GET", "http://127.0.0.1:8080/events")
	sendFail("r6", "net::ERR_ABORTED", true, "")

	// 6. Ad/analytics blocker -> ignored.
	sendReq("r7", "GET", "https://analytics.example.invalid/track.js")
	sendFail("r7", "net::ERR_BLOCKED_BY_CLIENT", false, "")

	// 7. Devtools inspector block -> ignored.
	sendReq("r8", "GET", "http://127.0.0.1:8080/blocked")
	sendFail("r8", "net::ERR_FAILED", false, "inspector")

	p.mu.Lock()
	errs := append([]string(nil), p.networkErrors...)
	p.mu.Unlock()

	if len(errs) != 5 {
		t.Fatalf("got %d networkErrors (%v), want 5", len(errs), errs)
	}
	wantFirst := "GET https://api.example.invalid/v1/auth/me failed (net::ERR_NAME_NOT_RESOLVED)"
	if errs[0] != wantFirst {
		t.Errorf("errs[0] = %q, want %q", errs[0], wantFirst)
	}
	wantSecond := "POST http://127.0.0.1:9999/api/data failed (net::ERR_FAILED)"
	if errs[1] != wantSecond {
		t.Errorf("errs[1] = %q, want %q", errs[1], wantSecond)
	}

	p.ResetEvents()
	p.mu.Lock()
	afterReset := len(p.networkErrors)
	afterReqReset := len(p.requests)
	p.mu.Unlock()
	if afterReset != 0 || afterReqReset != 0 {
		t.Fatalf("ResetEvents did not clear networkErrors (%d) or requests (%d)", afterReset, afterReqReset)
	}
}

func TestFilterInvariantFailures(t *testing.T) {
	in := []driver.InvariantFailure{
		{Rule: "no-blank-screen", Message: "empty"},
		{Rule: "no-network-error", Message: "failed"},
		{Rule: "no-5xx", Message: "500"},
	}
	got := filterInvariantFailures(in, []string{"no-blank-screen", "no-network-error"})
	if len(got) != 1 || got[0].Rule != "no-5xx" {
		t.Fatalf("filterInvariantFailures() = %+v, want only no-5xx", got)
	}
}

func TestBlankScreenAndNetworkErrorInvariants(t *testing.T) {
	if _, err := DiscoverChrome(); err != nil {
		t.Skipf("no local Chrome/Chromium installed: %v", err)
	}

	// Reserve and immediately close a loopback TCP port so fetches to it deterministically fail with ERR_CONNECTION_REFUSED.
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	closedAddr := closedLn.Addr().String()
	_ = closedLn.Close()

	// Second loopback origin without CORS headers so cross-origin fetch() fails with CORS (net::ERR_FAILED).
	corsTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer corsTarget.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/blank-empty", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Blank</title></head><body></body></html>`))
	})
	mux.HandleFunc("/blank-app-root", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Empty SPA</title></head><body><div id="app"></div></body></html>`))
	})
	mux.HandleFunc("/blank-tiny", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Tiny</title></head><body style="margin:0"><div style="height:20px">hi</div></body></html>`))
	})
	mux.HandleFunc("/media-only", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>SVG</title></head><body style="margin:0"><svg width="120" height="80"><rect width="120" height="80" fill="#2563eb"/></svg></body></html>`))
	})
	mux.HandleFunc("/net-conn-refused", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>ConnRefused</title></head><body><h1>App</h1><p>Loading API...</p><script>
fetch("http://%s/api/ping").catch(() => { document.body.dataset.done = "1"; });
</script></body></html>`, closedAddr)
	})
	mux.HandleFunc("/net-cors-failed", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>CORS</title></head><body><h1>App</h1><p>Loading cross-origin API...</p><script>
fetch("%s/api/secret").catch(() => { document.body.dataset.done = "1"; });
</script></body></html>`, corsTarget.URL)
	})
	mux.HandleFunc("/net-aborted", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Aborted</title></head><body><h1>App</h1><p>Intentional abort</p><script>
const ac = new AbortController();
fetch("/slow", { signal: ac.signal }).catch(() => { document.body.dataset.done = "1"; });
setTimeout(() => ac.abort(), 10);
</script></body></html>`))
	})
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(5 * time.Second):
		case <-r.Context().Done():
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	browser, err := Launch(ctx, Options{MaxTabs: 2})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer browser.Close()

	page, err := browser.NewPage(ctx)
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	defer page.Close()

	hasRule := func(failures []driver.InvariantFailure, rule string) (driver.InvariantFailure, bool) {
		for _, f := range failures {
			if f.Rule == rule {
				return f, true
			}
		}
		return driver.InvariantFailure{}, false
	}

	// 1. Blank screens fail no-blank-screen.
	for _, tc := range []struct {
		path    string
		wantSub string
	}{
		{"/blank-empty", "0 visible text chars"},
		{"/blank-app-root", "#app has 0 children"},
		{"/blank-tiny", "body height 20px < 40px"},
	} {
		res, err := page.Visit(ctx, srv.URL+tc.path, driver.VisitOptions{
			Viewport: &driver.Viewport{Width: 1280, Height: 800},
		})
		if err != nil {
			t.Fatalf("Visit %s: %v", tc.path, err)
		}
		f, ok := hasRule(res.Failures, "no-blank-screen")
		if !ok {
			t.Fatalf("expected no-blank-screen on %s, got %+v", tc.path, res.Failures)
		}
		if !strings.Contains(f.Message, tc.wantSub) {
			t.Errorf("%s message = %q, want substring %q", tc.path, f.Message, tc.wantSub)
		}
	}

	// 2. Visible SVG with height >= 40 passes no-blank-screen.
	mediaRes, err := page.Visit(ctx, srv.URL+"/media-only", driver.VisitOptions{
		Viewport: &driver.Viewport{Width: 1280, Height: 800},
	})
	if err != nil {
		t.Fatalf("Visit /media-only: %v", err)
	}
	if len(mediaRes.Failures) != 0 {
		t.Fatalf("expected 0 failures on /media-only, got %+v", mediaRes.Failures)
	}

	// 3. Opt-out via IgnoreInvariants suppresses no-blank-screen.
	optOutRes, err := page.Visit(ctx, srv.URL+"/blank-app-root", driver.VisitOptions{
		Viewport:         &driver.Viewport{Width: 1280, Height: 800},
		IgnoreInvariants: []string{"no-blank-screen"},
	})
	if err != nil {
		t.Fatalf("Visit /blank-app-root opt-out: %v", err)
	}
	if len(optOutRes.Failures) != 0 {
		t.Fatalf("expected 0 failures when ignoring no-blank-screen, got %+v", optOutRes.Failures)
	}

	// 4. Connection refused fetch triggers no-network-error.
	if _, err := page.Visit(ctx, srv.URL+"/net-conn-refused", driver.VisitOptions{
		Viewport: &driver.Viewport{Width: 1280, Height: 800},
	}); err != nil {
		t.Fatalf("Visit /net-conn-refused: %v", err)
	}
	if err := page.WaitFor(ctx, driver.WaitForOptions{Selector: `body[data-done="1"]`, State: "attached", TimeoutMS: 3000}); err != nil {
		t.Fatalf("wait for /net-conn-refused fetch settle: %v", err)
	}
	connFails, err := page.CheckInvariants(ctx)
	if err != nil {
		t.Fatalf("CheckInvariants /net-conn-refused: %v", err)
	}
	if f, ok := hasRule(connFails, "no-network-error"); !ok {
		t.Fatalf("expected no-network-error on /net-conn-refused, got %+v", connFails)
	} else if !strings.Contains(f.Message, "ERR_CONNECTION_REFUSED") || !strings.Contains(f.Message, closedAddr) {
		t.Errorf("unexpected no-network-error message: %q", f.Message)
	}

	// 5. Cross-origin CORS failure triggers no-network-error (net::ERR_FAILED).
	if _, err := page.Visit(ctx, srv.URL+"/net-cors-failed", driver.VisitOptions{
		Viewport: &driver.Viewport{Width: 1280, Height: 800},
	}); err != nil {
		t.Fatalf("Visit /net-cors-failed: %v", err)
	}
	if err := page.WaitFor(ctx, driver.WaitForOptions{Selector: `body[data-done="1"]`, State: "attached", TimeoutMS: 3000}); err != nil {
		t.Fatalf("wait for /net-cors-failed fetch settle: %v", err)
	}
	corsFails, err := page.CheckInvariants(ctx)
	if err != nil {
		t.Fatalf("CheckInvariants /net-cors-failed: %v", err)
	}
	if f, ok := hasRule(corsFails, "no-network-error"); !ok {
		t.Fatalf("expected no-network-error on /net-cors-failed, got %+v", corsFails)
	} else if !strings.Contains(f.Message, "ERR_FAILED") || !strings.Contains(f.Message, corsTarget.URL) {
		t.Errorf("unexpected CORS no-network-error message: %q", f.Message)
	}

	// 6. Benign AbortController cancellation does NOT trigger no-network-error.
	if _, err := page.Visit(ctx, srv.URL+"/net-aborted", driver.VisitOptions{
		Viewport: &driver.Viewport{Width: 1280, Height: 800},
	}); err != nil {
		t.Fatalf("Visit /net-aborted: %v", err)
	}
	if err := page.WaitFor(ctx, driver.WaitForOptions{Selector: `body[data-done="1"]`, State: "attached", TimeoutMS: 3000}); err != nil {
		t.Fatalf("wait for /net-aborted fetch settle: %v", err)
	}
	abortFails, err := page.CheckInvariants(ctx)
	if err != nil {
		t.Fatalf("CheckInvariants /net-aborted: %v", err)
	}
	if f, ok := hasRule(abortFails, "no-network-error"); ok {
		t.Fatalf("did not expect no-network-error for benign AbortController abort, got %+v", f)
	}
}

func TestWaitForResponseIntegration(t *testing.T) {
	if _, err := DiscoverChrome(); err != nil {
		t.Skipf("skipping integration test (Chrome not found): %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><body>
			<button id="load-delayed">Load Delayed</button>
			<button id="load-404">Load 404</button>
			<div id="out">initial</div>
			<script>
				document.getElementById('load-delayed').addEventListener('click', () => {
					fetch('/v1/profiles/123').then(r => r.json()).then(d => {
						document.getElementById('out').textContent = d.name;
					});
				});
				document.getElementById('load-404').addEventListener('click', () => {
					fetch('/v1/missing/999');
				});
			</script>
		</body></html>`))
	})
	mux.HandleFunc("/v1/profiles/123", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(120 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"123","name":"Hydrated Profile"}`))
	})
	mux.HandleFunc("/v1/missing/999", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b, err := Launch(ctx, Options{MaxTabs: 1})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer b.Close()

	page, err := b.NewPage(ctx)
	if err != nil {
		t.Fatalf("NewPage: %v", err)
	}
	defer page.Close()

	if _, err := page.Visit(ctx, srv.URL+"/", driver.VisitOptions{
		Viewport: &driver.Viewport{Width: 1280, Height: 800},
	}); err != nil {
		t.Fatalf("Visit: %v", err)
	}

	if err := page.Click(ctx, "#load-delayed"); err != nil {
		t.Fatalf("Click #load-delayed: %v", err)
	}
	if err := page.WaitForResponse(ctx, driver.WaitForResponseOptions{
		URLPattern: "/v1/profiles/*",
		Method:     "GET",
		Status:     200,
		TimeoutMS:  3000,
	}); err != nil {
		t.Fatalf("WaitForResponse delayed: %v", err)
	}
	if err := page.WaitFor(ctx, driver.WaitForOptions{Selector: "#out", Text: "Hydrated Profile", TimeoutMS: 2000}); err != nil {
		t.Fatalf("WaitFor hydrated text: %v", err)
	}

	if err := page.Click(ctx, "#load-404"); err != nil {
		t.Fatalf("Click #load-404: %v", err)
	}
	err = page.WaitForResponse(ctx, driver.WaitForResponseOptions{
		URLPattern: "/v1/missing/*",
		TimeoutMS:  3000,
	})
	if err == nil || !strings.Contains(err.Error(), "unexpected error status 404") {
		t.Fatalf("expected 404 error from WaitForResponse, got %v", err)
	}
}
