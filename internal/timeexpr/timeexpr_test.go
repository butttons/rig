package timeexpr_test

import (
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/butttons/rig/internal/timeexpr"
)

func TestEvalExpressions(t *testing.T) {
	t.Setenv("RIG_NOW", "")
	t.Setenv("RIG_TZ", "")

	base := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		expr string
		want string
		ok   bool
	}{
		{"today", "2026-06-15", true},
		{"today+0d", "2026-06-15", true},
		{"today+1d", "2026-06-16", true},
		{"today-3d", "2026-06-12", true},
		{"today+2w", "2026-06-29", true},
		{"today+13h", "2026-06-16", true},
		{"today-13h", "2026-06-14", true},
		{"today+2h", "2026-06-15", true},
		{"today+30m", "2026-06-15", true},
		{"today+45s", "2026-06-15", true},
		{"today+1d2h", "2026-06-16", true},
		{"today@UTC", "2026-06-15", true},
		{"today+1d@Asia/Kolkata", "2026-06-16", true},

		{"now_iso", "2026-06-15T12:00:00Z", true},
		{"now_iso+2h", "2026-06-15T14:00:00Z", true},
		{"now_iso-30m", "2026-06-15T11:30:00Z", true},
		{"now_iso+1d", "2026-06-16T12:00:00Z", true},
		{"now_iso+1d2h30m", "2026-06-16T14:30:00Z", true},
		{"now_iso+1d-2h", "2026-06-16T10:00:00Z", true},
		{"now_iso+1w", "2026-06-22T12:00:00Z", true},
		{"now_iso@Asia/Kolkata", "2026-06-15T17:30:00+05:30", true},
		{"now_iso+2h@Asia/Kolkata", "2026-06-15T19:30:00+05:30", true},

		{"now_unix", strconv.FormatInt(base.Unix(), 10), true},
		{"now_unix+3600s", strconv.FormatInt(base.Add(3600*time.Second).Unix(), 10), true},
		{"now_unix-60s", strconv.FormatInt(base.Add(-60*time.Second).Unix(), 10), true},

		{"now_ms", strconv.FormatInt(base.UnixMilli(), 10), true},
		{"now_ms+5000ms", strconv.FormatInt(base.Add(5000*time.Millisecond).UnixMilli(), 10), true},
		{"now_ms-250ms", strconv.FormatInt(base.Add(-250*time.Millisecond).UnixMilli(), 10), true},

		// Unknown / invalid expressions must not match.
		{"req.body.id", "", false},
		{"actor.token", "", false},
		{"vars.foo", "", false},
		{"params.id", "", false},
		{"uuid", "", false},
		{"now", "", false},
		{"unix", "", false},
		{"today+2x", "", false},
		{"today@Invalid/Timezone", "", false},
		{"tomorrow", "", false},
		{"today+999999999999999d", "", false},
	}

	for _, tc := range tests {
		got, ok := timeexpr.Eval(tc.expr, base)
		if ok != tc.ok || got != tc.want {
			t.Errorf("Eval(%q) = (%q, %v), want (%q, %v)", tc.expr, got, ok, tc.want, tc.ok)
		}
	}
}

func TestTimezoneBoundaryAndRigTZ(t *testing.T) {
	t.Setenv("RIG_NOW", "2026-06-15T20:00:00Z")
	t.Setenv("RIG_TZ", "Asia/Kolkata")

	if got := timeexpr.Expand("{{today}}"); got != "2026-06-16" {
		t.Fatalf("RIG_TZ=Asia/Kolkata today = %q, want 2026-06-16", got)
	}
	if got := timeexpr.Expand("{{today@UTC}}"); got != "2026-06-15" {
		t.Fatalf("explicit @UTC today = %q, want 2026-06-15", got)
	}
	if got := timeexpr.Expand("{{now_iso}}"); got != "2026-06-16T01:30:00+05:30" {
		t.Fatalf("RIG_TZ=Asia/Kolkata now_iso = %q, want 2026-06-16T01:30:00+05:30", got)
	}

	// Invalid RIG_TZ falls back safely to UTC.
	t.Setenv("RIG_TZ", "Not/A_Real_Zone")
	if got := timeexpr.Expand("{{today}}"); got != "2026-06-15" {
		t.Fatalf("invalid RIG_TZ should fall back to UTC, got %q", got)
	}
}

func TestRigNowPinningAndFallback(t *testing.T) {
	t.Setenv("RIG_TZ", "")
	t.Setenv("RIG_NOW", "2026-06-15T12:00:00Z")

	if got := timeexpr.Now().Format(time.RFC3339); got != "2026-06-15T12:00:00Z" {
		t.Fatalf("Now() = %q, want 2026-06-15T12:00:00Z", got)
	}

	in := "flight={{today+7d}} depart={{now_iso+2h}} ts={{now_unix}} ms={{now_ms}} id={{req.body.id}} tok={{actor.token}} v={{vars.foo}}"
	want := "flight=2026-06-22 depart=2026-06-15T14:00:00Z ts=1781524800 ms=1781524800000 id={{req.body.id}} tok={{actor.token}} v={{vars.foo}}"
	if got := timeexpr.Expand(in); got != want {
		t.Fatalf("Expand() =\n  got:  %s\n  want: %s", got, want)
	}

	// Invalid RIG_NOW falls back to wall clock.
	t.Setenv("RIG_NOW", "not-a-timestamp")
	now := timeexpr.Now()
	if time.Since(now) > 5*time.Second || time.Since(now) < -5*time.Second {
		t.Fatalf("expected wall clock fallback for invalid RIG_NOW, got %v", now)
	}
}

func TestExpandPreservesUnknownAndTypes(t *testing.T) {
	t.Setenv("RIG_NOW", "2026-06-15T12:00:00Z")
	t.Setenv("RIG_TZ", "UTC")

	in := map[string]any{
		"date":    "{{ today+3d }}",
		"mixed":   "/orders?since={{now_iso-1h}}&user={{actor.name}}",
		"unknown": "{{vars.foo}}",
		"count":   42,
		"ratio":   3.5,
		"active":  true,
		"empty":   nil,
		"tags":    []any{"d:{{today}}", 99, false},
		"nested": map[string]string{
			"created": "{{now_iso}}",
			"ref":     "{{req.body.id}}",
		},
		"strs": []string{"{{today-1d}}", "{{params.id}}"},
	}

	got := timeexpr.ExpandAny(in)
	want := map[string]any{
		"date":    "2026-06-18",
		"mixed":   "/orders?since=2026-06-15T11:00:00Z&user={{actor.name}}",
		"unknown": "{{vars.foo}}",
		"count":   42,
		"ratio":   3.5,
		"active":  true,
		"empty":   nil,
		"tags":    []any{"d:2026-06-15", 99, false},
		"nested": map[string]string{
			"created": "2026-06-15T12:00:00Z",
			"ref":     "{{req.body.id}}",
		},
		"strs": []string{"2026-06-14", "{{params.id}}"},
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ExpandAny mismatch:\n  got:  %#v\n  want: %#v", got, want)
	}
}

func TestDSTCalendarDayMath(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadLocation(America/New_York): %v", err)
	}

	// Spring-forward: 2026-03-08 clocks jump 02:00 -> 03:00 (23-hour day).
	springBase := time.Date(2026, 3, 7, 23, 30, 0, 0, ny)
	if got, ok := timeexpr.Eval("today+1d@America/New_York", springBase); !ok || got != "2026-03-08" {
		t.Fatalf("spring-forward today+1d = (%q, %v), want (\"2026-03-08\", true)", got, ok)
	}
	if got, ok := timeexpr.Eval("now_iso+1d@America/New_York", springBase); !ok || got != "2026-03-08T23:30:00-04:00" {
		t.Fatalf("spring-forward now_iso+1d = (%q, %v), want (\"2026-03-08T23:30:00-04:00\", true)", got, ok)
	}

	// Fall-back: 2026-11-01 clocks fall back 02:00 -> 01:00 (25-hour day).
	fallBase := time.Date(2026, 11, 1, 23, 30, 0, 0, ny)
	if got, ok := timeexpr.Eval("today-1d@America/New_York", fallBase); !ok || got != "2026-10-31" {
		t.Fatalf("fall-back today-1d = (%q, %v), want (\"2026-10-31\", true)", got, ok)
	}
	if got, ok := timeexpr.Eval("now_iso-1d@America/New_York", fallBase); !ok || got != "2026-10-31T23:30:00-04:00" {
		t.Fatalf("fall-back now_iso-1d = (%q, %v), want (\"2026-10-31T23:30:00-04:00\", true)", got, ok)
	}
}

func TestExpandAnyPreservesTypedNil(t *testing.T) {
	base := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	var nilMap map[string]any
	if got := timeexpr.ExpandAnyAt(nilMap, base); got != nil {
		if m, ok := got.(map[string]any); !ok || m != nil {
			t.Fatalf("ExpandAnyAt(map[string]any(nil)) = %#v, want typed nil map[string]any(nil)", got)
		}
	} else {
		t.Fatalf("ExpandAnyAt(map[string]any(nil)) returned untyped nil, want typed nil map[string]any(nil)")
	}

	var nilSlice []any
	if got := timeexpr.ExpandAnyAt(nilSlice, base); got != nil {
		if s, ok := got.([]any); !ok || s != nil {
			t.Fatalf("ExpandAnyAt([]any(nil)) = %#v, want typed nil []any(nil)", got)
		}
	} else {
		t.Fatalf("ExpandAnyAt([]any(nil)) returned untyped nil, want typed nil []any(nil)")
	}

	var nilStrMap map[string]string
	if got := timeexpr.ExpandAnyAt(nilStrMap, base); got != nil {
		if m, ok := got.(map[string]string); !ok || m != nil {
			t.Fatalf("ExpandAnyAt(map[string]string(nil)) = %#v, want typed nil map[string]string(nil)", got)
		}
	} else {
		t.Fatalf("ExpandAnyAt(map[string]string(nil)) returned untyped nil, want typed nil map[string]string(nil)")
	}

	var nilStrSlice []string
	if got := timeexpr.ExpandAnyAt(nilStrSlice, base); got != nil {
		if s, ok := got.([]string); !ok || s != nil {
			t.Fatalf("ExpandAnyAt([]string(nil)) = %#v, want typed nil []string(nil)", got)
		}
	} else {
		t.Fatalf("ExpandAnyAt([]string(nil)) returned untyped nil, want typed nil []string(nil)")
	}
}
