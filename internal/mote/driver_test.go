package mote

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/butttons/rig/internal/driver"
)

func writeFakeMote(t *testing.T, logPath, pngPath, snapshotJSON string) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "fake-mote")
	snapFile := filepath.Join(t.TempDir(), "snapshot.json")
	if err := os.WriteFile(snapFile, []byte(snapshotJSON), 0644); err != nil {
		t.Fatalf("write snapshot file: %v", err)
	}
	script := `#!/bin/sh
echo "$*" >> "` + logPath + `"
cmd="$1"
shift
case "$cmd" in
  lease)
    echo '{"sessionId":"sess_test_123"}'
    ;;
  open|tap|fill|stop|swipe|scroll|wait|dismiss-alert|button|device)
    echo '{"ok":true}'
    ;;
  snapshot)
    cat "` + snapFile + `"
    ;;
  screenshot)
    out=""
    while [ $# -gt 0 ]; do
      if [ "$1" = "--out" ] || [ "$1" = "-o" ]; then
        out="$2"
        shift 2
      else
        shift
      fi
    done
    if [ -z "$out" ]; then
      echo "missing --out" >&2
      exit 1
    fi
    cp "` + pngPath + `" "$out"
    echo '{"ok":true}'
    ;;
  *)
    echo "unexpected command: $cmd" >&2
    exit 1
    ;;
esac
`
	if err := os.WriteFile(binPath, []byte(script), 0755); err != nil {
		t.Fatalf("write fake mote: %v", err)
	}
	return binPath
}

func makeTestPNG(t *testing.T) (string, []byte) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, color.RGBA{R: 12, G: 120, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	p := filepath.Join(t.TempDir(), "sample.png")
	if err := os.WriteFile(p, buf.Bytes(), 0644); err != nil {
		t.Fatalf("write sample png: %v", err)
	}
	return p, buf.Bytes()
}

func TestDiscoverMoteEnv(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "mote")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RIG_MOTE_BIN", fake)
	got, err := DiscoverMote()
	if err != nil || got != fake {
		t.Fatalf("DiscoverMote() = (%q, %v), want (%q, nil)", got, err, fake)
	}

	nonExec := filepath.Join(dir, "not-exec")
	if err := os.WriteFile(nonExec, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RIG_MOTE_BIN", nonExec)
	if _, err := DiscoverMote(); err == nil {
		t.Fatalf("expected error for non-executable RIG_MOTE_BIN")
	}
}

func TestDriverLifecycleAndActions(t *testing.T) {
	t.Setenv("MOTE_SESSION", "")
	t.Setenv("RIG_MOTE_DEVICE", "")
	logPath := filepath.Join(t.TempDir(), "mote.log")
	pngPath, wantPNG := makeTestPNG(t)
	snap := `{"elements":[
		{"ref":"@e1","role":"AXStaticText","label":"Welcome Back","text":"Welcome Back","id":"welcome-title"},
		{"ref":"@e2","role":"AXTextField","label":"Email","id":"email-input","value":""},
		{"ref":"@e3","role":"AXButton","label":"Continue","id":"continue-btn"}
	]}`
	bin := writeFakeMote(t, logPath, pngPath, snap)

	d, err := New(Options{
		Bin:         bin,
		Platform:    "ios",
		Device:      "iPhone 16",
		Name:        "rig-test",
		AutoDismiss: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx := context.Background()
	res, err := d.Visit(ctx, "myapp://home", driver.VisitOptions{})
	if err != nil {
		t.Fatalf("Visit: %v", err)
	}
	if res.URL != "myapp://home" || len(res.Failures) != 0 {
		t.Fatalf("unexpected VisitResult: %+v", res)
	}
	if d.SessionID() != "sess_test_123" {
		t.Fatalf("SessionID() = %q, want sess_test_123", d.SessionID())
	}

	if err := d.Fill(ctx, "email-input", "user@example.com"); err != nil {
		t.Fatalf("Fill: %v", err)
	}
	if err := d.Click(ctx, "Continue"); err != nil {
		t.Fatalf("Click: %v", err)
	}

	for _, sel := range []string{"Welcome Back", "@e1", "id=email-input", "label=Continue", "role=AXButton"} {
		if err := d.AssertVisible(ctx, sel); err != nil {
			t.Errorf("AssertVisible(%q): %v", sel, err)
		}
	}
	if err := d.AssertVisible(ctx, "Definitely Not Here"); err == nil {
		t.Errorf("expected AssertVisible to fail for missing text")
	}

	shot, err := d.Screenshot(ctx, driver.ScreenshotOptions{})
	if err != nil {
		t.Fatalf("Screenshot: %v", err)
	}
	if !bytes.Equal(shot, wantPNG) {
		t.Fatalf("Screenshot bytes mismatch: got %d bytes, want %d", len(shot), len(wantPNG))
	}

	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Second Close is idempotent.
	if err := d.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	logStr := string(logBytes)
	for _, want := range []string{
		"lease --platform ios --device iPhone 16 --name rig-test --no-record --auto-dismiss-alerts --json",
		"open sess_test_123 myapp://home --auto-dismiss-alerts --json",
		"fill sess_test_123 email-input user@example.com --settle --json",
		"tap sess_test_123 Continue --settle --json",
		"screenshot sess_test_123 --out ",
		"stop sess_test_123 --json",
	} {
		if !strings.Contains(logStr, want) {
			t.Errorf("expected command %q in log:\n%s", want, logStr)
		}
	}
	if count := strings.Count(logStr, "stop sess_test_123"); count != 1 {
		t.Errorf("expected exactly 1 stop call, got %d", count)
	}
}

func TestDriverExistingSessionDoesNotLeaseOrStop(t *testing.T) {
	t.Setenv("MOTE_SESSION", "")
	logPath := filepath.Join(t.TempDir(), "mote.log")
	pngPath, _ := makeTestPNG(t)
	bin := writeFakeMote(t, logPath, pngPath, `{"elements":[{"ref":"@e1","text":"Ready"}]}`)

	d, err := New(Options{
		Bin:       bin,
		SessionID: "sess_existing",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := d.AssertVisible(context.Background(), "Ready"); err != nil {
		t.Fatalf("AssertVisible: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	logBytes, _ := os.ReadFile(logPath)
	logStr := string(logBytes)
	if strings.Contains(logStr, "lease ") || strings.Contains(logStr, "stop ") {
		t.Fatalf("existing session should not lease or stop, got log:\n%s", logStr)
	}
}

func TestDriverMoteSessionEnvFallbackAndPrecedence(t *testing.T) {
	t.Run("picks up MOTE_SESSION when SessionID empty", func(t *testing.T) {
		t.Setenv("MOTE_SESSION", "  sess_from_env  ")
		logPath := filepath.Join(t.TempDir(), "mote.log")
		pngPath, _ := makeTestPNG(t)
		bin := writeFakeMote(t, logPath, pngPath, `{"elements":[{"ref":"@e1","text":"Ready"}]}`)

		d, err := New(Options{Bin: bin})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if d.SessionID() != "sess_from_env" {
			t.Fatalf("SessionID() = %q, want sess_from_env", d.SessionID())
		}
		if err := d.AssertVisible(context.Background(), "Ready"); err != nil {
			t.Fatalf("AssertVisible: %v", err)
		}
		if err := d.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		logBytes, _ := os.ReadFile(logPath)
		logStr := string(logBytes)
		if !strings.Contains(logStr, "snapshot sess_from_env --full --json") {
			t.Fatalf("expected snapshot to use sess_from_env, got log:\n%s", logStr)
		}
		if strings.Contains(logStr, "lease ") || strings.Contains(logStr, "stop ") {
			t.Fatalf("MOTE_SESSION session should not lease or stop, got log:\n%s", logStr)
		}
	})

	t.Run("explicit SessionID takes precedence over MOTE_SESSION", func(t *testing.T) {
		t.Setenv("MOTE_SESSION", "sess_from_env")
		logPath := filepath.Join(t.TempDir(), "mote.log")
		pngPath, _ := makeTestPNG(t)
		bin := writeFakeMote(t, logPath, pngPath, `{"elements":[{"ref":"@e1","text":"Ready"}]}`)

		d, err := New(Options{Bin: bin, SessionID: "sess_explicit"})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if d.SessionID() != "sess_explicit" {
			t.Fatalf("SessionID() = %q, want sess_explicit", d.SessionID())
		}
		if err := d.AssertVisible(context.Background(), "Ready"); err != nil {
			t.Fatalf("AssertVisible: %v", err)
		}
		if err := d.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		logBytes, _ := os.ReadFile(logPath)
		logStr := string(logBytes)
		if !strings.Contains(logStr, "snapshot sess_explicit --full --json") {
			t.Fatalf("expected snapshot to use sess_explicit, got log:\n%s", logStr)
		}
		if strings.Contains(logStr, "lease ") || strings.Contains(logStr, "stop ") {
			t.Fatalf("explicit session should not lease or stop, got log:\n%s", logStr)
		}
	})

	t.Run("RIG_MOTE_DEVICE overrides Device on lease", func(t *testing.T) {
		t.Setenv("MOTE_SESSION", "")
		t.Setenv("RIG_MOTE_DEVICE", "iPhone 16 Pro")
		logPath := filepath.Join(t.TempDir(), "mote.log")
		pngPath, _ := makeTestPNG(t)
		bin := writeFakeMote(t, logPath, pngPath, `{"elements":[{"ref":"@e1","text":"Ready"}]}`)

		d, err := New(Options{Bin: bin, Platform: "ios", Device: "iPhone 15"})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := d.AssertVisible(context.Background(), "Ready"); err != nil {
			t.Fatalf("AssertVisible: %v", err)
		}
		if err := d.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		logBytes, _ := os.ReadFile(logPath)
		logStr := string(logBytes)
		if !strings.Contains(logStr, "lease --platform ios --device iPhone 16 Pro ") {
			t.Fatalf("expected RIG_MOTE_DEVICE override in lease args, got log:\n%s", logStr)
		}
	})
}

func TestDriverInvariants(t *testing.T) {
	pngPath, _ := makeTestPNG(t)

	t.Run("empty screen", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "mote.log")
		bin := writeFakeMote(t, logPath, pngPath, `{"elements":[]}`)
		d, err := New(Options{Bin: bin, SessionID: "s1"})
		if err != nil {
			t.Fatal(err)
		}
		failures, err := d.CheckInvariants(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(failures) != 1 || failures[0].Rule != "non-empty-screen" {
			t.Fatalf("expected non-empty-screen failure, got %+v", failures)
		}
	})

	t.Run("error banner", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "mote.log")
		bin := writeFakeMote(t, logPath, pngPath, `{"elements":[{"ref":"@e1","text":"Something went wrong. Please retry."}]}`)
		d, err := New(Options{Bin: bin, SessionID: "s1"})
		if err != nil {
			t.Fatal(err)
		}
		failures, err := d.CheckInvariants(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(failures) != 1 || failures[0].Rule != "no-error-banner" {
			t.Fatalf("expected no-error-banner failure, got %+v", failures)
		}
	})
}

func TestDriverMobileVerbs(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "mote.log")
	pngPath, _ := makeTestPNG(t)
	snap := `{"elements":[
		{"ref":"@e1","role":"AXStaticText","label":"Radar","text":"Radar","id":"radar-title"}
	]}`
	bin := writeFakeMote(t, logPath, pngPath, snap)

	d, err := New(Options{Bin: bin, SessionID: "sess_m1"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	// Swipe: directional + coords with duration + invalid direction.
	if err := d.Swipe(ctx, driver.SwipeOptions{Direction: "up"}); err != nil {
		t.Fatalf("Swipe up: %v", err)
	}
	if err := d.Swipe(ctx, driver.SwipeOptions{Direction: "left", DurationMS: 250}); err != nil {
		t.Fatalf("Swipe left: %v", err)
	}
	if err := d.Swipe(ctx, driver.SwipeOptions{HasCoords: true, X1: 0.5, Y1: 0.8, X2: 0.5, Y2: 0.2, DurationMS: 300}); err != nil {
		t.Fatalf("Swipe coords: %v", err)
	}
	if err := d.Swipe(ctx, driver.SwipeOptions{Direction: "diagonal"}); err == nil {
		t.Errorf("expected error for invalid swipe direction")
	}

	// Scroll: directional + amount + selector already visible + invalid direction.
	if err := d.Scroll(ctx, driver.ScrollOptions{Direction: "down", Amount: 0.7}); err != nil {
		t.Fatalf("Scroll down: %v", err)
	}
	if err := d.Scroll(ctx, driver.ScrollOptions{Direction: "down", Selector: "Radar"}); err != nil {
		t.Fatalf("Scroll to existing selector: %v", err)
	}
	if err := d.Scroll(ctx, driver.ScrollOptions{Direction: "sideways"}); err == nil {
		t.Errorf("expected error for invalid scroll direction")
	}

	// WaitFor: selector visible, text visible, hidden (absent), invalid state.
	if err := d.WaitFor(ctx, driver.WaitForOptions{Selector: "#sheet", TimeoutMS: 2500}); err != nil {
		t.Fatalf("WaitFor selector: %v", err)
	}
	if err := d.WaitFor(ctx, driver.WaitForOptions{Text: "Loaded", State: "visible", TimeoutMS: 4000}); err != nil {
		t.Fatalf("WaitFor text: %v", err)
	}
	if err := d.WaitFor(ctx, driver.WaitForOptions{Text: "Spinner", State: "hidden"}); err != nil {
		t.Fatalf("WaitFor hidden: %v", err)
	}
	if err := d.WaitFor(ctx, driver.WaitForOptions{Selector: "#x", State: "bogus"}); err == nil {
		t.Errorf("expected error for invalid wait state")
	}

	// DismissAlert.
	if err := d.DismissAlert(ctx); err != nil {
		t.Fatalf("DismissAlert: %v", err)
	}

	// Button: standard + lock + unlock + invalid.
	for _, b := range []string{"home", "back", "app_switcher", "rotate", "lock", "unlock"} {
		if err := d.Button(ctx, b); err != nil {
			t.Fatalf("Button(%q): %v", b, err)
		}
	}
	if err := d.Button(ctx, "power"); err == nil {
		t.Errorf("expected error for unsupported button")
	}

	// StatusBar: default override, explicit override, clear, list, invalid.
	batt, wifi, cell := 85, 2, 4
	if err := d.StatusBar(ctx, driver.StatusBarOptions{}); err != nil {
		t.Fatalf("StatusBar default override: %v", err)
	}
	if err := d.StatusBar(ctx, driver.StatusBarOptions{
		Action:       "override",
		Time:         "10:30",
		BatteryLevel: &batt,
		WifiBars:     &wifi,
		CellularBars: &cell,
	}); err != nil {
		t.Fatalf("StatusBar explicit override: %v", err)
	}
	if err := d.StatusBar(ctx, driver.StatusBarOptions{Action: "clear"}); err != nil {
		t.Fatalf("StatusBar clear: %v", err)
	}
	if err := d.StatusBar(ctx, driver.StatusBarOptions{Action: "list"}); err != nil {
		t.Fatalf("StatusBar list: %v", err)
	}
	if err := d.StatusBar(ctx, driver.StatusBarOptions{Action: "reset"}); err == nil {
		t.Errorf("expected error for invalid status_bar action")
	}

	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	logStr := string(logBytes)
	for _, want := range []string{
		"swipe sess_m1 0.5 0.78 0.5 0.22 --settle --json",
		"swipe sess_m1 0.85 0.5 0.15 0.5 250 --settle --json",
		"swipe sess_m1 0.5 0.8 0.5 0.2 300 --settle --json",
		"scroll sess_m1 down 0.7 --settle --json",
		"wait sess_m1 #sheet --timeout 2500 --json",
		"wait sess_m1 text Loaded --timeout 4000 --json",
		"wait sess_m1 absent Spinner --timeout 5000 --json",
		"dismiss-alert sess_m1 --json",
		"button sess_m1 home --settle --json",
		"button sess_m1 back --settle --json",
		"button sess_m1 app_switcher --settle --json",
		"button sess_m1 rotate --settle --json",
		"device lock sess_m1 --settle --json",
		"device unlock sess_m1 --settle --json",
		"device status-bar sess_m1 override --time 9:41 --battery-level 100 --wifi-bars 3 --json",
		"device status-bar sess_m1 override --time 10:30 --battery-level 85 --wifi-bars 2 --cellular-bars 4 --json",
		"device status-bar sess_m1 clear --json",
		"device status-bar sess_m1 list --json",
	} {
		if !strings.Contains(logStr, want) {
			t.Errorf("expected command %q in log:\n%s", want, logStr)
		}
	}
}

func TestDriverAutoSelectsBootedDevice(t *testing.T) {
	t.Setenv("MOTE_SESSION", "")
	t.Setenv("RIG_MOTE_DEVICE", "")
	orig := listBootedIOSDevice
	t.Cleanup(func() { listBootedIOSDevice = orig })
	listBootedIOSDevice = func(context.Context) (string, error) {
		return "BOOTED-UDID-001", nil
	}

	logPath := filepath.Join(t.TempDir(), "mote.log")
	pngPath, _ := makeTestPNG(t)
	bin := writeFakeMote(t, logPath, pngPath, `{"elements":[{"ref":"@e1","text":"Ready"}]}`)

	d, err := New(Options{Bin: bin, Platform: "ios", Device: "booted"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := d.AssertVisible(context.Background(), "Ready"); err != nil {
		t.Fatalf("AssertVisible: %v", err)
	}
	_ = d.Close()

	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if !strings.Contains(string(logBytes), "lease --platform ios --device BOOTED-UDID-001 ") {
		t.Fatalf("expected booted UDID in lease args, got:\n%s", string(logBytes))
	}
}
