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
	Viewport      *Viewport `json:"viewport,omitempty"`
	ColorScheme   string    `json:"color_scheme,omitempty"` // "light" or "dark"
	AllowExternal bool      `json:"allow_external,omitempty"`
}

// ScreenshotOptions configures screenshot capture.
type ScreenshotOptions struct {
	FullPage bool  `json:"full_page,omitempty"`
	Clip     *Rect `json:"clip,omitempty"`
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
