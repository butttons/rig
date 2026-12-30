package mote

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/butttons/rig/internal/driver"
)

// Compile-time check that *Driver implements driver.UIDriver and driver.MobileDriver.
var (
	_ driver.UIDriver     = (*Driver)(nil)
	_ driver.MobileDriver = (*Driver)(nil)
)

// Options configures a mote mobile simulator driver instance.
type Options struct {
	Bin         string // path to mote executable (defaults to DiscoverMote())
	SessionID   string // existing session ID; when empty a session is leased lazily
	Platform    string // "ios" (default) or "android"
	Device      string // optional simulator/emulator device name or ID
	Runtime     string // optional OS runtime version
	Host        string // optional mote host name or URL
	Name        string // optional session name for mote lease
	Idle        string // optional idle timeout (e.g. "10m", "30m")
	App         string // optional bundle/package ID
	AutoDismiss bool   // pass --auto-dismiss-alerts when leasing/opening
	Record      bool   // pass --record on lease (otherwise --no-record)
}

// Driver implements driver.UIDriver by shelling out to the mote CLI.
type Driver struct {
	bin  string
	opts Options

	mu          sync.Mutex
	sessionID   string
	ownsSession bool
	closed      bool
}

// New constructs a new mote UIDriver. If opts.Bin is empty, DiscoverMote is used.
func New(opts Options) (*Driver, error) {
	bin := strings.TrimSpace(opts.Bin)
	if bin == "" {
		found, err := DiscoverMote()
		if err != nil {
			return nil, err
		}
		bin = found
	} else if !isExecutableFile(bin) {
		return nil, fmt.Errorf("mote binary %q is not an executable file", bin)
	}
	if opts.Platform == "" {
		opts.Platform = "ios"
	}
	sessionID := strings.TrimSpace(opts.SessionID)
	if sessionID == "" {
		sessionID = strings.TrimSpace(os.Getenv("MOTE_SESSION"))
	}
	if env := strings.TrimSpace(os.Getenv("RIG_MOTE_DEVICE")); env != "" {
		opts.Device = env
	}
	return &Driver{
		bin:       bin,
		opts:      opts,
		sessionID: sessionID,
	}, nil
}

// SessionID returns the active or leased mote session ID, if any.
func (d *Driver) SessionID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sessionID
}

// Visit opens a deep-link or URL on the simulator and runs invariant checks.
func (d *Driver) Visit(ctx context.Context, rawURL string, _ driver.VisitOptions) (*driver.VisitResult, error) {
	sid, err := d.ensureSession(ctx)
	if err != nil {
		return nil, err
	}
	args := []string{"open", sid, rawURL}
	if d.opts.AutoDismiss {
		args = append(args, "--auto-dismiss-alerts")
	}
	args = append(args, "--json")
	if _, err := d.run(ctx, args...); err != nil {
		return nil, fmt.Errorf("mote open %s: %w", rawURL, err)
	}
	failures, err := d.CheckInvariants(ctx)
	if err != nil {
		return nil, err
	}
	return &driver.VisitResult{
		URL:      rawURL,
		Failures: failures,
	}, nil
}

// Click taps an element matching the selector/label/ref via mote tap.
func (d *Driver) Click(ctx context.Context, selector string) error {
	sid, err := d.ensureSession(ctx)
	if err != nil {
		return err
	}
	if _, err := d.run(ctx, "tap", sid, selector, "--settle", "--json"); err != nil {
		return fmt.Errorf("mote tap %q: %w", selector, err)
	}
	return nil
}

// Fill fills an input element matching selector with value via mote fill.
func (d *Driver) Fill(ctx context.Context, selector, value string) error {
	sid, err := d.ensureSession(ctx)
	if err != nil {
		return err
	}
	if _, err := d.run(ctx, "fill", sid, selector, value, "--settle", "--json"); err != nil {
		return fmt.Errorf("mote fill %q: %w", selector, err)
	}
	return nil
}

// AssertVisible verifies that selector or text appears in the live accessibility snapshot.
func (d *Driver) AssertVisible(ctx context.Context, selector string) error {
	sid, err := d.ensureSession(ctx)
	if err != nil {
		return err
	}
	out, err := d.run(ctx, "snapshot", sid, "--full", "--json")
	if err != nil {
		return fmt.Errorf("mote snapshot: %w", err)
	}
	snap := parseSnapshot(out)
	if !snapshotContains(snap, selector) {
		return fmt.Errorf("expect_visible %q: not found in mote accessibility snapshot (%d elements)", selector, len(snap.Elements))
	}
	return nil
}

// CheckInvariants inspects the live accessibility snapshot for health issues:
//   - non-empty-screen: snapshot contains at least one element or text
//   - no-error-banner: no visible fatal crash/error banner text
func (d *Driver) CheckInvariants(ctx context.Context) ([]driver.InvariantFailure, error) {
	sid, err := d.ensureSession(ctx)
	if err != nil {
		return nil, err
	}
	out, err := d.run(ctx, "snapshot", sid, "--full", "--json")
	if err != nil {
		return nil, fmt.Errorf("mote snapshot: %w", err)
	}
	snap := parseSnapshot(out)
	var failures []driver.InvariantFailure

	if len(snap.Elements) == 0 && strings.TrimSpace(snap.RawText) == "" {
		failures = append(failures, driver.InvariantFailure{
			Rule:    "non-empty-screen",
			Message: "accessibility snapshot is empty",
		})
		return failures, nil
	}

	bannerPatterns := []string{
		"something went wrong",
		"unhandled error",
		"application error",
		"fatal error",
		"redbox",
	}
	checked := map[string]bool{}
	for _, txt := range snapshotTexts(snap) {
		low := strings.ToLower(txt)
		for _, pat := range bannerPatterns {
			if strings.Contains(low, pat) && !checked[pat] {
				checked[pat] = true
				failures = append(failures, driver.InvariantFailure{
					Rule:    "no-error-banner",
					Message: fmt.Sprintf("error banner detected: %q", truncate(txt, 120)),
					Detail:  pat,
				})
			}
		}
	}
	return failures, nil
}

// Screenshot captures a PNG screenshot via mote screenshot and returns the raw PNG bytes.
func (d *Driver) Screenshot(ctx context.Context, _ driver.ScreenshotOptions) ([]byte, error) {
	sid, err := d.ensureSession(ctx)
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp("", "rig-mote-*.png")
	if err != nil {
		return nil, fmt.Errorf("create temp screenshot file: %w", err)
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpPath)

	if _, err := d.run(ctx, "screenshot", sid, "--out", tmpPath, "--json"); err != nil {
		return nil, fmt.Errorf("mote screenshot: %w", err)
	}
	data, err := os.ReadFile(tmpPath)
	if err != nil {
		return nil, fmt.Errorf("read screenshot %s: %w", tmpPath, err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("mote screenshot wrote empty file")
	}
	return data, nil
}

// Swipe performs a coordinate or directional swipe gesture via mote swipe.
// Exact CLI form: mote swipe <sessionId> <x1> <y1> <x2> <y2> [durationMs] --settle --json
func (d *Driver) Swipe(ctx context.Context, opts driver.SwipeOptions) error {
	sid, err := d.ensureSession(ctx)
	if err != nil {
		return err
	}
	x1, y1, x2, y2 := opts.X1, opts.Y1, opts.X2, opts.Y2
	if !opts.HasCoords {
		switch strings.ToLower(strings.TrimSpace(opts.Direction)) {
		case "up":
			x1, y1, x2, y2 = 0.5, 0.78, 0.5, 0.22
		case "down":
			x1, y1, x2, y2 = 0.5, 0.22, 0.5, 0.78
		case "left":
			x1, y1, x2, y2 = 0.85, 0.5, 0.15, 0.5
		case "right":
			x1, y1, x2, y2 = 0.15, 0.5, 0.85, 0.5
		default:
			return fmt.Errorf("mote swipe: direction %q must be up, down, left, or right (or provide x1,y1,x2,y2)", opts.Direction)
		}
	}
	args := []string{
		"swipe", sid,
		formatFloat(x1), formatFloat(y1), formatFloat(x2), formatFloat(y2),
	}
	if opts.DurationMS > 0 {
		args = append(args, strconv.Itoa(opts.DurationMS))
	}
	args = append(args, "--settle", "--json")
	if _, err := d.run(ctx, args...); err != nil {
		return fmt.Errorf("mote swipe: %w", err)
	}
	return nil
}

// Scroll performs a semantic scroll gesture via mote scroll.
// When opts.Selector is set, scrolls up to 6 times until the selector appears in snapshot.
// Exact CLI form: mote scroll <sessionId> <up|down|left|right|top|bottom|refresh> [amount] --settle --json
func (d *Driver) Scroll(ctx context.Context, opts driver.ScrollOptions) error {
	sid, err := d.ensureSession(ctx)
	if err != nil {
		return err
	}
	dir := strings.ToLower(strings.TrimSpace(opts.Direction))
	if dir == "" {
		dir = "down"
	}
	switch dir {
	case "up", "down", "left", "right", "top", "bottom", "refresh":
	default:
		return fmt.Errorf("mote scroll: invalid direction %q (expected up, down, left, right, top, bottom, or refresh)", opts.Direction)
	}

	buildArgs := func() []string {
		args := []string{"scroll", sid, dir}
		if opts.Amount > 0 {
			args = append(args, formatFloat(opts.Amount))
		}
		args = append(args, "--settle", "--json")
		return args
	}

	if strings.TrimSpace(opts.Selector) == "" {
		if _, err := d.run(ctx, buildArgs()...); err != nil {
			return fmt.Errorf("mote scroll %s: %w", dir, err)
		}
		return nil
	}

	const maxScrolls = 6
	for i := 0; i <= maxScrolls; i++ {
		out, err := d.run(ctx, "snapshot", sid, "--full", "--json")
		if err != nil {
			return fmt.Errorf("mote snapshot: %w", err)
		}
		if snapshotContains(parseSnapshot(out), opts.Selector) {
			return nil
		}
		if i == maxScrolls {
			break
		}
		if _, err := d.run(ctx, buildArgs()...); err != nil {
			return fmt.Errorf("mote scroll %s: %w", dir, err)
		}
	}
	return fmt.Errorf("mote scroll %s: selector %q not found after %d scrolls", dir, opts.Selector, maxScrolls)
}

// WaitFor waits for a selector or text to appear or disappear via mote wait.
// Exact CLI form: mote wait <sessionId> <idle | text "..." | absent "..." | selector> [--timeout <ms>] [--json]
func (d *Driver) WaitFor(ctx context.Context, opts driver.WaitForOptions) error {
	sid, err := d.ensureSession(ctx)
	if err != nil {
		return err
	}
	sel := strings.TrimSpace(opts.Selector)
	txt := strings.TrimSpace(opts.Text)
	if sel == "" && txt == "" {
		return fmt.Errorf("mote wait_for requires selector or text")
	}
	state := strings.ToLower(strings.TrimSpace(opts.State))
	if state == "" {
		state = "visible"
	}
	timeoutMS := opts.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = 5000
	}

	target := sel
	if target == "" {
		target = txt
	}

	var args []string
	switch state {
	case "hidden":
		args = []string{"wait", sid, "absent", target}
	case "visible", "attached":
		if sel == "" && txt != "" {
			args = []string{"wait", sid, "text", txt}
		} else {
			args = []string{"wait", sid, sel}
		}
	default:
		return fmt.Errorf("mote wait_for: invalid state %q (expected visible, hidden, or attached)", opts.State)
	}
	args = append(args, "--timeout", strconv.Itoa(timeoutMS), "--json")
	if _, err := d.run(ctx, args...); err != nil {
		return fmt.Errorf("mote wait %s %q: %w", state, target, err)
	}
	return nil
}

// DismissAlert dismisses a blocking native iOS/Android system alert via mote dismiss-alert.
// Exact CLI form: mote dismiss-alert <sessionId> --json
func (d *Driver) DismissAlert(ctx context.Context) error {
	sid, err := d.ensureSession(ctx)
	if err != nil {
		return err
	}
	if _, err := d.run(ctx, "dismiss-alert", sid, "--json"); err != nil {
		return fmt.Errorf("mote dismiss-alert: %w", err)
	}
	return nil
}

// Button presses a hardware or system button on the simulator.
// Exact CLI forms:
//   - home, back, app_switcher, rotate -> mote button <sessionId> <name> --settle --json
//   - lock -> mote device lock <sessionId> --settle --json
//   - unlock -> mote device unlock <sessionId> --settle --json
func (d *Driver) Button(ctx context.Context, name string) error {
	sid, err := d.ensureSession(ctx)
	if err != nil {
		return err
	}
	btn := strings.ToLower(strings.TrimSpace(name))
	switch btn {
	case "home", "back", "app_switcher", "rotate":
		if _, err := d.run(ctx, "button", sid, btn, "--settle", "--json"); err != nil {
			return fmt.Errorf("mote button %s: %w", btn, err)
		}
		return nil
	case "lock", "unlock":
		if _, err := d.run(ctx, "device", btn, sid, "--settle", "--json"); err != nil {
			return fmt.Errorf("mote device %s: %w", btn, err)
		}
		return nil
	default:
		return fmt.Errorf("mote button: unsupported button %q (expected home, back, app_switcher, rotate, lock, or unlock)", name)
	}
}

// StatusBar overrides or clears the simulator status bar for deterministic visual baselines.
// Exact CLI form: mote device status-bar <sessionId> override|clear|list [flags] --json
func (d *Driver) StatusBar(ctx context.Context, opts driver.StatusBarOptions) error {
	sid, err := d.ensureSession(ctx)
	if err != nil {
		return err
	}
	action := strings.ToLower(strings.TrimSpace(opts.Action))
	if action == "" {
		action = "override"
	}
	args := []string{"device", "status-bar", sid, action}
	switch action {
	case "clear", "list":
		args = append(args, "--json")
	case "override":
		hasFlag := false
		if strings.TrimSpace(opts.Time) != "" {
			args = append(args, "--time", strings.TrimSpace(opts.Time))
			hasFlag = true
		}
		if opts.BatteryLevel != nil {
			args = append(args, "--battery-level", strconv.Itoa(*opts.BatteryLevel))
			hasFlag = true
		}
		if opts.WifiBars != nil {
			args = append(args, "--wifi-bars", strconv.Itoa(*opts.WifiBars))
			hasFlag = true
		}
		if opts.CellularBars != nil {
			args = append(args, "--cellular-bars", strconv.Itoa(*opts.CellularBars))
			hasFlag = true
		}
		if !hasFlag {
			// Default deterministic Apple/marketing status bar when no flags specified.
			args = append(args, "--time", "9:41", "--battery-level", "100", "--wifi-bars", "3")
		}
		args = append(args, "--json")
	default:
		return fmt.Errorf("mote status_bar: invalid action %q (expected override, clear, or list)", opts.Action)
	}
	if _, err := d.run(ctx, args...); err != nil {
		return fmt.Errorf("mote device status-bar %s: %w", action, err)
	}
	return nil
}

func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// Close releases the leased mote session (if owned by this driver).
func (d *Driver) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	sid := d.sessionID
	owns := d.ownsSession
	d.mu.Unlock()

	if !owns || sid == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := d.run(ctx, "stop", sid, "--json"); err != nil {
		return fmt.Errorf("mote stop %s: %w", sid, err)
	}
	return nil
}

func (d *Driver) ensureSession(ctx context.Context) (string, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return "", fmt.Errorf("mote driver is closed")
	}
	if d.sessionID != "" {
		sid := d.sessionID
		d.mu.Unlock()
		return sid, nil
	}
	d.mu.Unlock()

	device := strings.TrimSpace(d.opts.Device)
	if strings.EqualFold(d.opts.Platform, "ios") && (device == "" || strings.EqualFold(device, "booted")) {
		if resolved, err := listBootedIOSDevice(ctx); err == nil && resolved != "" {
			device = resolved
		} else if strings.EqualFold(device, "booted") {
			if err != nil {
				return "", fmt.Errorf("mote lease: resolve booted iOS simulator: %w", err)
			}
			return "", fmt.Errorf("mote lease: no booted iOS simulator found")
		} else {
			device = ""
		}
	}

	args := []string{"lease", "--platform", d.opts.Platform}
	if device != "" {
		args = append(args, "--device", device)
	}
	if d.opts.Runtime != "" {
		args = append(args, "--runtime", d.opts.Runtime)
	}
	if d.opts.Host != "" {
		args = append(args, "--host", d.opts.Host)
	}
	if d.opts.Name != "" {
		args = append(args, "--name", d.opts.Name)
	}
	if d.opts.Idle != "" {
		args = append(args, "--idle", d.opts.Idle)
	}
	if d.opts.Record {
		args = append(args, "--record")
	} else {
		args = append(args, "--no-record")
	}
	if d.opts.AutoDismiss {
		args = append(args, "--auto-dismiss-alerts")
	}
	args = append(args, "--json")

	out, err := d.run(ctx, args...)
	if err != nil {
		return "", fmt.Errorf("mote lease: %w", err)
	}
	var res struct {
		SessionID   string `json:"sessionId"`
		SessionIDSn string `json:"session_id"`
		ID          string `json:"id"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &res); err != nil {
		return "", fmt.Errorf("parse mote lease output: %w (stdout=%s)", err, truncate(string(out), 200))
	}
	sid := res.SessionID
	if sid == "" {
		sid = res.SessionIDSn
	}
	if sid == "" {
		sid = res.ID
	}
	if sid == "" {
		return "", fmt.Errorf("mote lease returned no sessionId (stdout=%s)", truncate(string(out), 200))
	}

	d.mu.Lock()
	if d.sessionID == "" {
		d.sessionID = sid
		d.ownsSession = true
	} else {
		sid = d.sessionID
	}
	d.mu.Unlock()
	return sid, nil
}

func (d *Driver) run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, d.bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = strings.TrimSpace(stdout.String())
		}
		if errMsg != "" {
			return nil, fmt.Errorf("%w: %s", err, truncate(errMsg, 300))
		}
		return nil, err
	}
	return stdout.Bytes(), nil
}

type snapshotElement struct {
	Ref   string `json:"ref"`
	Role  string `json:"role"`
	Label string `json:"label"`
	Text  string `json:"text"`
	Title string `json:"title"`
	Value string `json:"value"`
	ID    string `json:"id"`
}

type snapshotData struct {
	Elements []snapshotElement `json:"elements"`
	RawText  string            `json:"-"`
}

func parseSnapshot(raw []byte) snapshotData {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return snapshotData{}
	}
	var sd snapshotData
	if err := json.Unmarshal(trimmed, &sd); err == nil && (len(sd.Elements) > 0 || trimmed[0] == '{') {
		return sd
	}
	var elems []snapshotElement
	if err := json.Unmarshal(trimmed, &elems); err == nil {
		return snapshotData{Elements: elems}
	}
	return snapshotData{RawText: string(trimmed)}
}

func snapshotTexts(sd snapshotData) []string {
	var out []string
	for _, el := range sd.Elements {
		for _, s := range []string{el.Text, el.Label, el.Title, el.Value} {
			if strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
	}
	if strings.TrimSpace(sd.RawText) != "" {
		out = append(out, sd.RawText)
	}
	return out
}

func snapshotContains(sd snapshotData, selector string) bool {
	q := strings.TrimSpace(selector)
	if q == "" {
		return false
	}

	// Support explicit mote selector prefixes: id=, label=, text=, role=, value=, @ref
	if strings.HasPrefix(q, "@") {
		for _, el := range sd.Elements {
			if strings.EqualFold(el.Ref, q) {
				return true
			}
		}
		return strings.Contains(sd.RawText, q)
	}
	if k, v, ok := strings.Cut(q, "="); ok {
		val := strings.ToLower(strings.Trim(strings.TrimSpace(v), `"'`))
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "id":
			for _, el := range sd.Elements {
				if strings.ToLower(el.ID) == val {
					return true
				}
			}
			return false
		case "role":
			for _, el := range sd.Elements {
				if strings.ToLower(el.Role) == val {
					return true
				}
			}
			return false
		case "label":
			for _, el := range sd.Elements {
				if strings.Contains(strings.ToLower(el.Label), val) || strings.Contains(strings.ToLower(el.Title), val) {
					return true
				}
			}
			return false
		case "text":
			for _, el := range sd.Elements {
				if strings.Contains(strings.ToLower(el.Text), val) || strings.Contains(strings.ToLower(el.Label), val) || strings.Contains(strings.ToLower(el.Title), val) {
					return true
				}
			}
			return false
		case "value":
			for _, el := range sd.Elements {
				if strings.Contains(strings.ToLower(el.Value), val) {
					return true
				}
			}
			return false
		}
	}

	needle := strings.ToLower(q)
	for _, el := range sd.Elements {
		for _, field := range []string{el.Text, el.Label, el.Title, el.Value, el.ID, el.Ref} {
			if strings.Contains(strings.ToLower(field), needle) {
				return true
			}
		}
	}
	if sd.RawText != "" && strings.Contains(strings.ToLower(sd.RawText), needle) {
		return true
	}
	return false
}

// listBootedIOSDevice deterministically selects the first booted iOS simulator UDID.
// Overridden in tests.
var listBootedIOSDevice = defaultListBootedIOSDevice

func defaultListBootedIOSDevice(ctx context.Context) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "xcrun", "simctl", "list", "devices", "booted", "-j").Output()
	if err != nil {
		return "", err
	}
	var payload struct {
		Devices map[string][]struct {
			UDID  string `json:"udid"`
			Name  string `json:"name"`
			State string `json:"state"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		return "", err
	}
	type bootedEntry struct {
		runtime string
		name    string
		udid    string
	}
	var booted []bootedEntry
	for rt, list := range payload.Devices {
		for _, dev := range list {
			if strings.EqualFold(dev.State, "Booted") && strings.TrimSpace(dev.UDID) != "" {
				booted = append(booted, bootedEntry{runtime: rt, name: dev.Name, udid: dev.UDID})
			}
		}
	}
	if len(booted) == 0 {
		return "", nil
	}
	sort.Slice(booted, func(i, j int) bool {
		if booted[i].runtime != booted[j].runtime {
			return booted[i].runtime < booted[j].runtime
		}
		if booted[i].name != booted[j].name {
			return booted[i].name < booted[j].name
		}
		return booted[i].udid < booted[j].udid
	})
	return booted[0].udid, nil
}

func truncate(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
