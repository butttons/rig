package mote

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/butttons/rig/internal/driver"
)

// Compile-time check that *Driver implements driver.UIDriver.
var _ driver.UIDriver = (*Driver)(nil)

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
	return &Driver{
		bin:       bin,
		opts:      opts,
		sessionID: strings.TrimSpace(opts.SessionID),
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

	args := []string{"lease", "--platform", d.opts.Platform}
	if d.opts.Device != "" {
		args = append(args, "--device", d.opts.Device)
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

func truncate(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
