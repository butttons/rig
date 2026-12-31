package driver

import "context"

// Viewport specifies logical CSS pixel dimensions and optional device scale factor.
type Viewport struct {
	Width             int     `json:"width"`
	Height            int     `json:"height"`
	DeviceScaleFactor float64 `json:"device_scale_factor,omitempty"`
	Mobile            bool    `json:"mobile,omitempty"`
}

// Rect describes an axis-aligned rectangle in CSS pixels.
type Rect struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

// VisitOptions configures a navigation call.
type VisitOptions struct {
	Viewport         *Viewport `json:"viewport,omitempty"`
	ColorScheme      string    `json:"color_scheme,omitempty"` // "light" or "dark"
	AllowExternal    bool      `json:"allow_external,omitempty"`
	IgnoreInvariants []string  `json:"ignore_invariants,omitempty"`
	FreezeAnimations bool      `json:"freeze_animations,omitempty"`
}

// ScreenshotOptions configures screenshot capture.
type ScreenshotOptions struct {
	FullPage         bool  `json:"full_page,omitempty"`
	Clip             *Rect `json:"clip,omitempty"`
	FreezeAnimations bool  `json:"freeze_animations,omitempty"`
}

// InvariantFailure represents a single layout or runtime invariant violation.
type InvariantFailure struct {
	Rule    string `json:"rule"`
	Message string `json:"message"`
	Detail  string `json:"detail,omitempty"`
}

// VisitResult summarizes the outcome of Visit including automatic invariant checks.
type VisitResult struct {
	URL      string             `json:"url"`
	Title    string             `json:"title,omitempty"`
	Status   int                `json:"status,omitempty"`
	Failures []InvariantFailure `json:"failures,omitempty"`
}

// CookieSpec describes a browser cookie for BrowserDriver.SetStorage.
type CookieSpec struct {
	Name     string `json:"name"`
	Value    string `json:"value"`
	URL      string `json:"url,omitempty"`
	Domain   string `json:"domain,omitempty"`
	Path     string `json:"path,omitempty"`
	HTTPOnly bool   `json:"http_only,omitempty"`
	Secure   bool   `json:"secure,omitempty"`
}

// MediaOptions configures CSS media feature emulation.
type MediaOptions struct {
	ReducedMotion string `json:"reduced_motion,omitempty"` // "reduce" | "no-preference"
	ColorScheme   string `json:"color_scheme,omitempty"`   // "light" | "dark" | "no-preference"
	Media         string `json:"media,omitempty"`          // "screen" | "print"
}

// WaitForOptions configures polling for an element or text condition.
type WaitForOptions struct {
	Selector  string `json:"selector,omitempty"`
	Text      string `json:"text,omitempty"`
	State     string `json:"state,omitempty"`      // "visible" (default) | "hidden" | "attached"
	TimeoutMS int    `json:"timeout_ms,omitempty"` // default 5000
}

// WaitForResponseOptions configures waiting for a matching CDP network response.
type WaitForResponseOptions struct {
	URLPattern       string `json:"url_pattern"`
	Method           string `json:"method,omitempty"`
	Status           int    `json:"status,omitempty"`
	AllowErrorStatus bool   `json:"allow_error_status,omitempty"`
	TimeoutMS        int    `json:"timeout_ms,omitempty"` // default 5000
	Since            string `json:"since,omitempty"`      // "step" (default) | "action" | "navigation" | "any"
}

// StorageSpec defines browser storage entries and cookies to seed.
type StorageSpec struct {
	LocalStorage   map[string]string `json:"local_storage,omitempty"`
	SessionStorage map[string]string `json:"session_storage,omitempty"`
	Cookies        []CookieSpec      `json:"cookies,omitempty"`
}

// SwipeOptions configures a directional or coordinate swipe gesture.
type SwipeOptions struct {
	Direction  string  `json:"direction,omitempty"` // "up" | "down" | "left" | "right"
	Selector   string  `json:"selector,omitempty"`
	X1         float64 `json:"x1,omitempty"`
	Y1         float64 `json:"y1,omitempty"`
	X2         float64 `json:"x2,omitempty"`
	Y2         float64 `json:"y2,omitempty"`
	DurationMS int     `json:"duration_ms,omitempty"`
	HasCoords  bool    `json:"has_coords,omitempty"`
}

// ScrollOptions configures a semantic scroll gesture.
type ScrollOptions struct {
	Direction string  `json:"direction,omitempty"` // "up" | "down" | "left" | "right" | "top" | "bottom" | "refresh"
	Amount    float64 `json:"amount,omitempty"`    // 0.1..1.0 (mote default 0.6)
	Selector  string  `json:"selector,omitempty"`  // optional target element to scroll until visible
}

// StatusBarOptions configures simulator status bar overrides for deterministic baselines.
type StatusBarOptions struct {
	Action       string `json:"action,omitempty"`        // "override" (default) | "clear" | "list"
	Time         string `json:"time,omitempty"`          // e.g. "9:41"
	BatteryLevel *int   `json:"battery_level,omitempty"` // 0..100
	WifiBars     *int   `json:"wifi_bars,omitempty"`     // 0..3
	CellularBars *int   `json:"cellular_bars,omitempty"` // 0..4
}

// UIDriver abstracts UI automation across Web CDP (Phase 2) and mobile simulators
// like mote for iOS/Android (Phase 3).
type UIDriver interface {
	Visit(ctx context.Context, url string, opts VisitOptions) (*VisitResult, error)
	Click(ctx context.Context, selector string) error
	Fill(ctx context.Context, selector, value string) error
	AssertVisible(ctx context.Context, selector string) error
	CheckInvariants(ctx context.Context) ([]InvariantFailure, error)
	Screenshot(ctx context.Context, opts ScreenshotOptions) ([]byte, error)
	Close() error
}

// BrowserDriver extends UIDriver with full browser-automation verbs.
// Non-browser drivers (such as mote) implement only UIDriver; callers
// type-assert to BrowserDriver and return a clear error if unsupported.
type BrowserDriver interface {
	UIDriver
	PressKey(ctx context.Context, selector, key string, modifiers []string) error
	UploadFile(ctx context.Context, selector string, files []string) error
	EmulateMedia(ctx context.Context, opts MediaOptions) error
	Hover(ctx context.Context, selector string) error
	Drag(ctx context.Context, selector string, dx, dy float64, steps, durationMs int) error
	SelectOption(ctx context.Context, selector, value string) error
	WaitFor(ctx context.Context, opts WaitForOptions) error
	WaitForResponse(ctx context.Context, opts WaitForResponseOptions) error
	AssertText(ctx context.Context, selector, contains, equals string) error
	AssertURL(ctx context.Context, contains, equals string) error
	Eval(ctx context.Context, script string) (any, error)
	SetStorage(ctx context.Context, spec StorageSpec) error
}

// MobileDriver extends UIDriver with mobile simulator gestures and system verbs.
type MobileDriver interface {
	UIDriver
	Swipe(ctx context.Context, opts SwipeOptions) error
	Scroll(ctx context.Context, opts ScrollOptions) error
	WaitFor(ctx context.Context, opts WaitForOptions) error
	DismissAlert(ctx context.Context) error
	Button(ctx context.Context, name string) error
	StatusBar(ctx context.Context, opts StatusBarOptions) error
}
