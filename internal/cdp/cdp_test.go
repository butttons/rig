package cdp

import (
	"context"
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
