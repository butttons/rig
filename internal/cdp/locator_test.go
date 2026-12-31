package cdp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/butttons/rig/internal/driver"
)

func TestParseLocator(t *testing.T) {
	tests := []struct {
		raw       string
		wantKind  LocatorKind
		wantValue string
		wantName  string
		wantExact bool
		wantErr   bool
	}{
		// Raw CSS (backwards compatibility)
		{raw: "#submit", wantKind: LocatorCSS, wantValue: "#submit"},
		{raw: "button.primary[type=\"submit\"]", wantKind: LocatorCSS, wantValue: "button.primary[type=\"submit\"]"},
		{raw: "[data-testid=\"card\"]", wantKind: LocatorCSS, wantValue: "[data-testid=\"card\"]"},
		{raw: "css=div > span.title", wantKind: LocatorCSS, wantValue: "div > span.title"},

		// testid=
		{raw: "testid=save-btn", wantKind: LocatorTestID, wantValue: "save-btn"},
		{raw: `testid="save-btn"`, wantKind: LocatorTestID, wantValue: "save-btn"},
		{raw: `testid='a"b'`, wantKind: LocatorTestID, wantValue: `a"b`},

		// text=
		{raw: "text=Sign in", wantKind: LocatorText, wantValue: "Sign in", wantExact: false},
		{raw: `text="Sign in"`, wantKind: LocatorText, wantValue: "Sign in", wantExact: true},
		{raw: `text='Sign in'`, wantKind: LocatorText, wantValue: "Sign in", wantExact: true},

		// label=
		{raw: "label=Email", wantKind: LocatorLabel, wantValue: "Email", wantExact: false},
		{raw: `label="Email Address"`, wantKind: LocatorLabel, wantValue: "Email Address", wantExact: true},
		{raw: `label='First Name'`, wantKind: LocatorLabel, wantValue: "First Name", wantExact: true},

		// role=
		{raw: "role=button", wantKind: LocatorRole, wantValue: "button"},
		{raw: "role=DIALOG", wantKind: LocatorRole, wantValue: "dialog"},
		{raw: `role=button[name="Submit"]`, wantKind: LocatorRole, wantValue: "button", wantName: "Submit", wantExact: false},
		{raw: `role=button[name='Save changes']`, wantKind: LocatorRole, wantValue: "button", wantName: "Save changes", wantExact: false},
		{raw: `role=button[name=Save]`, wantKind: LocatorRole, wantValue: "button", wantName: "Save", wantExact: false},
		{raw: `role=button[name="Save" exact=true]`, wantKind: LocatorRole, wantValue: "button", wantName: "Save", wantExact: true},
		{raw: `role=button[name="Save", exact]`, wantKind: LocatorRole, wantValue: "button", wantName: "Save", wantExact: true},
		{raw: `role=button[name="Save"][exact=true]`, wantKind: LocatorRole, wantValue: "button", wantName: "Save", wantExact: true},
		{raw: `role=button[name="Save" exact=false]`, wantKind: LocatorRole, wantValue: "button", wantName: "Save", wantExact: false},
		{raw: `role=button[name="Say \"Hi\""]`, wantKind: LocatorRole, wantValue: "button", wantName: `Say "Hi"`, wantExact: false},

		// Invalid locators
		{raw: "", wantErr: true},
		{raw: "   ", wantErr: true},
		{raw: "css=", wantErr: true},
		{raw: "testid=", wantErr: true},
		{raw: "text=", wantErr: true},
		{raw: "label=", wantErr: true},
		{raw: "role=", wantErr: true},
		{raw: `role=[name="x"]`, wantErr: true},
		{raw: `role=button[name="unterminated]`, wantErr: true},
		{raw: `role=button[unknown="x"]`, wantErr: true},
		{raw: `role=button[name="x" exact=maybe]`, wantErr: true},
		{raw: `role=button[name]`, wantErr: true},
		{raw: `role=button trailing`, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := ParseLocator(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseLocator(%q) expected error, got %+v", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseLocator(%q) unexpected error: %v", tc.raw, err)
			}
			if got.Kind != tc.wantKind || got.Value != tc.wantValue || got.Name != tc.wantName || got.Exact != tc.wantExact {
				t.Fatalf("ParseLocator(%q) = %+v, want {Kind:%q Value:%q Name:%q Exact:%v}",
					tc.raw, got, tc.wantKind, tc.wantValue, tc.wantName, tc.wantExact)
			}
		})
	}
}

func TestLocatorResolveJS(t *testing.T) {
	loc, err := ParseLocator(`role=button[name="Save \"Draft\"" exact=true]`)
	if err != nil {
		t.Fatalf("ParseLocator: %v", err)
	}
	js := loc.ResolveJS()
	if !strings.Contains(js, `"kind":"role"`) || !strings.Contains(js, `"value":"button"`) || !strings.Contains(js, `"exact":true`) {
		t.Fatalf("ResolveJS missing expected JSON payload: %s", js)
	}
	if !strings.Contains(js, `data-testid`) || !strings.Contains(js, `aria-labelledby`) {
		t.Fatalf("ResolveJS missing expected resolver helpers")
	}
}

func TestSemanticLocatorsAndActionabilityHeadless(t *testing.T) {
	if _, err := DiscoverChrome(); err != nil {
		t.Skipf("no local Chrome/Chromium installed: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/locators", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Locators</title>
<style>
  body { margin: 20px; font-family: sans-serif; }
  .box { padding: 8px 12px; margin: 6px 0; display: inline-block; }
  #overlay {
    position: fixed;
    left: 20px; top: 340px; width: 220px; height: 48px;
    background: rgba(0, 0, 0, 0.35);
    z-index: 999;
  }
  #covered-btn {
    position: fixed;
    left: 20px; top: 340px; width: 200px; height: 44px;
    z-index: 1;
  }
  #moving-btn {
    position: fixed;
    left: 300px; top: 340px; width: 120px; height: 36px;
  }
  #delayed-vis { display: none; }
</style></head><body>
  <h1>Welcome Home</h1>
  <form onsubmit="return false">
    <label for="email-input">Email Address</label>
    <input id="email-input" type="email" />

    <label>Notes <textarea id="notes-area"></textarea></label>

    <input id="aria-input" type="text" aria-label="Search query" />
    <input id="ph-input" type="text" placeholder="Nickname" />

    <label for="color-select">Color</label>
    <select id="color-select">
      <option value="r">Red</option>
      <option value="g">Green</option>
      <option value="b">Blue</option>
    </select>

    <button id="save-btn" type="button" onclick="document.getElementById('status').textContent = [
      document.getElementById('email-input').value,
      document.getElementById('notes-area').value,
      document.getElementById('aria-input').value,
      document.getElementById('ph-input').value,
      document.getElementById('color-select').value
    ].join('|')">Save Draft</button>
    <button id="exact-save" type="button" onclick="document.getElementById('status').textContent = 'EXACT_SAVED'">Save</button>
    <input type="submit" value="Submit Form" onclick="document.getElementById('status').textContent = 'SUBMITTED'" />
  </form>

  <div data-testid="status-output" id="status">idle</div>
  <div id="custom-box" class="box">Exact Item</div>
  <div class="box">Container with exact item substring</div>

  <button id="delayed-vis" type="button" onclick="document.getElementById('status').textContent = 'DELAYED_VIS_OK'">Reveal Me</button>
  <button id="delayed-en" type="button" disabled onclick="document.getElementById('status').textContent = 'DELAYED_EN_OK'">Enable Me</button>
  <button id="always-disabled" type="button" disabled>Always Disabled</button>
  <button id="always-hidden" type="button" style="display:none">Always Hidden</button>
  <div style="opacity:0"><button id="opacity-hidden-btn" type="button">Opacity Hidden</button></div>

  <button id="dup-btn-hidden" type="button" style="display:none">Duplicate Action</button>
  <button id="dup-btn-visible" type="button" onclick="document.getElementById('status').textContent = 'DUP_BTN_OK'">Duplicate Action</button>

  <label for="dup-label-hidden" style="display:none">Dup Field</label>
  <input id="dup-label-hidden" type="text" style="display:none" />
  <label for="dup-label-visible">Dup Field</label>
  <input id="dup-label-visible" type="text" />

  <button id="covered-btn" type="button">Covered Action</button>
  <div id="overlay" class="modal-shield"></div>

  <button id="moving-btn" type="button">Shaky</button>
  <button id="drag-handle" type="button" class="box">Drag handle</button>
  <div id="drag-result">0</div>

  <script>
    setTimeout(() => {
      document.getElementById("delayed-vis").style.display = "inline-block";
    }, 120);
    setTimeout(() => {
      document.getElementById("delayed-en").disabled = false;
    }, 120);
    let dx = 0;
    setInterval(() => {
      dx = (dx + 5) % 200;
      document.getElementById("moving-btn").style.left = (300 + dx) + "px";
    }, 16);
    const dh = document.getElementById("drag-handle");
    let startX = null;
    dh.addEventListener("mousedown", (e) => { startX = e.clientX; });
    window.addEventListener("mouseup", (e) => {
      if (startX !== null) {
        document.getElementById("drag-result").textContent = String(Math.round(e.clientX - startX));
        startX = null;
      }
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

	if _, err := page.Visit(ctx, srv.URL+"/locators", driver.VisitOptions{
		Viewport: &driver.Viewport{Width: 1280, Height: 800},
	}); err != nil {
		t.Fatalf("Visit: %v", err)
	}

	// Heading role & text
	if err := page.AssertText(ctx, `role=heading[name="Welcome"]`, "Welcome Home", ""); err != nil {
		t.Fatalf("role heading AssertText: %v", err)
	}

	// label= via <label for>, wrapping <label>, aria-label, placeholder
	if err := page.Fill(ctx, `label=Email Address`, "alice@example.com"); err != nil {
		t.Fatalf("Fill label for: %v", err)
	}
	if err := page.Fill(ctx, `label="Notes"`, "hello"); err != nil {
		t.Fatalf("Fill wrapping label: %v", err)
	}
	if err := page.Fill(ctx, `label="Search query"`, "widgets"); err != nil {
		t.Fatalf("Fill aria-label: %v", err)
	}
	if err := page.Fill(ctx, `label="Nickname"`, "ali"); err != nil {
		t.Fatalf("Fill placeholder: %v", err)
	}
	if err := page.SelectOption(ctx, `role=combobox[name="Color"]`, "Green"); err != nil {
		t.Fatalf("SelectOption role combobox: %v", err)
	}

	// role=button case-insensitive substring vs exact
	if err := page.Click(ctx, `role=button[name="save draft"]`); err != nil {
		t.Fatalf("Click role=button substring: %v", err)
	}
	if err := page.AssertText(ctx, `testid=status-output`, "", "alice@example.com|hello|widgets|ali|g"); err != nil {
		t.Fatalf("AssertText testid after Save Draft: %v", err)
	}
	if err := page.Click(ctx, `role=button[name="Save" exact=true]`); err != nil {
		t.Fatalf("Click role=button exact: %v", err)
	}
	if err := page.AssertText(ctx, `testid="status-output"`, "", "EXACT_SAVED"); err != nil {
		t.Fatalf("AssertText testid after exact Save: %v", err)
	}

	// Implicit input[type=submit] role=button
	if err := page.Click(ctx, `role=button[name="Submit Form"]`); err != nil {
		t.Fatalf("Click submit input role=button: %v", err)
	}
	if err := page.AssertText(ctx, `testid=status-output`, "", "SUBMITTED"); err != nil {
		t.Fatalf("AssertText after Submit Form: %v", err)
	}

	// text= quoted exact vs unquoted substring, and css= prefix
	if err := page.AssertText(ctx, `text="Exact Item"`, "", "Exact Item"); err != nil {
		t.Fatalf("AssertText exact text=: %v", err)
	}
	if err := page.AssertText(ctx, `text=substring`, "substring", ""); err != nil {
		t.Fatalf("AssertText substring text=: %v", err)
	}
	if err := page.AssertVisible(ctx, `css=#custom-box`); err != nil {
		t.Fatalf("AssertVisible css=: %v", err)
	}

	// Drag using semantic locator
	if err := page.Drag(ctx, `role=button[name="Drag handle"]`, 60, 0, 5, 25); err != nil {
		t.Fatalf("Drag role=button: %v", err)
	}
	if err := page.AssertText(ctx, `#drag-result`, "", "60"); err != nil {
		t.Fatalf("AssertText drag result: %v", err)
	}

	// role= and label= prefer visible candidates over earlier hidden duplicates
	if err := page.Click(ctx, `role=button[name="Duplicate Action"]`); err != nil {
		t.Fatalf("Click role=button preferring visible duplicate: %v", err)
	}
	if err := page.AssertText(ctx, `testid=status-output`, "", "DUP_BTN_OK"); err != nil {
		t.Fatalf("AssertText after Duplicate Action: %v", err)
	}
	if err := page.Fill(ctx, `label="Dup Field"`, "visible-ok"); err != nil {
		t.Fatalf("Fill label= preferring visible duplicate: %v", err)
	}

	// Actionability auto-wait: delayed visible + delayed enabled succeed
	if err := page.Click(ctx, `role=button[name="Reveal Me"]`); err != nil {
		t.Fatalf("Click delayed visible: %v", err)
	}
	if err := page.AssertText(ctx, `testid=status-output`, "", "DELAYED_VIS_OK"); err != nil {
		t.Fatalf("AssertText after delayed visible: %v", err)
	}
	if err := page.Click(ctx, `role=button[name="Enable Me"]`); err != nil {
		t.Fatalf("Click delayed enabled: %v", err)
	}
	if err := page.AssertText(ctx, `testid=status-output`, "", "DELAYED_EN_OK"); err != nil {
		t.Fatalf("AssertText after delayed enabled: %v", err)
	}

	// Actionability failure diagnostics with short timeouts
	failCases := []struct {
		name     string
		selector string
		wantSub  string
	}{
		{name: "not found", selector: `testid=does-not-exist`, wantSub: "element not found"},
		{name: "hidden", selector: `#always-hidden`, wantSub: "element hidden"},
		{name: "opacity hidden", selector: `#opacity-hidden-btn`, wantSub: "element hidden"},
		{name: "disabled", selector: `#always-disabled`, wantSub: "element disabled"},
		{name: "obscured", selector: `#covered-btn`, wantSub: "element obscured by div#overlay"},
		{name: "unstable", selector: `#moving-btn`, wantSub: "element still animating/unstable"},
	}
	for _, fc := range failCases {
		t.Run("timeout_"+fc.name, func(t *testing.T) {
			shortCtx, shortCancel := context.WithTimeout(ctx, 250*time.Millisecond)
			defer shortCancel()
			err := page.Click(shortCtx, fc.selector)
			if err == nil {
				t.Fatalf("expected timeout error containing %q, got nil", fc.wantSub)
			}
			if !strings.Contains(err.Error(), fc.wantSub) {
				t.Fatalf("Click(%q) error = %q, want substring %q", fc.selector, err.Error(), fc.wantSub)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Click(%q) error = %q, want errors.Is(context.DeadlineExceeded)", fc.selector, err.Error())
			}
		})
	}
}
