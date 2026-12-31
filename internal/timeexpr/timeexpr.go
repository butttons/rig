package timeexpr

import (
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	reToken      = regexp.MustCompile(`\{\{\s*([^{}]+?)\s*\}\}`)
	reExpr       = regexp.MustCompile(`^(today|now_iso|now_unix|now_ms)((?:[+-](?:\d+(?:ms|s|m|h|d|w))+)+)?(?:@([A-Za-z0-9_/+.-]+))?$`)
	reOffsetSign = regexp.MustCompile(`[+-](?:\d+(?:ms|s|m|h|d|w))+`)
	reOffsetPart = regexp.MustCompile(`(\d+)(ms|s|m|h|d|w)`)
)

// Now returns the current clock time in UTC.
// When RIG_NOW is set to a valid RFC3339 or RFC3339Nano timestamp, that pinned
// instant is returned in UTC instead of the wall clock.
func Now() time.Time {
	if raw := strings.TrimSpace(os.Getenv("RIG_NOW")); raw != "" {
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Now().UTC()
}

// DefaultLocation returns the timezone location configured by RIG_TZ, falling
// back to time.UTC if unset or invalid.
func DefaultLocation() *time.Location {
	if raw := strings.TrimSpace(os.Getenv("RIG_TZ")); raw != "" {
		if loc, err := time.LoadLocation(raw); err == nil {
			return loc
		}
	}
	return time.UTC
}

// Expand replaces relative date/time template tokens in s using Now() and
// DefaultLocation(). Unknown or invalid {{...}} placeholders are left untouched.
func Expand(s string) string {
	if !strings.Contains(s, "{{") {
		return s
	}
	return ExpandAt(s, Now())
}

// ExpandAt replaces relative date/time template tokens in s relative to base.
// If base is zero, Now() is used. Unknown or invalid {{...}} placeholders are
// left untouched.
func ExpandAt(s string, base time.Time) string {
	if !strings.Contains(s, "{{") {
		return s
	}
	if base.IsZero() {
		base = Now()
	}
	return reToken.ReplaceAllStringFunc(s, func(m string) string {
		sub := reToken.FindStringSubmatch(m)
		if len(sub) < 2 {
			return m
		}
		val, ok := Eval(sub[1], base)
		if !ok {
			return m
		}
		return val
	})
}

// ExpandAny recursively expands relative date/time template tokens inside
// strings, maps, and slices using Now(). Non-string scalar values (bool,
// numbers, nil) are returned unchanged.
func ExpandAny(v any) any {
	return ExpandAnyAt(v, Now())
}

// ExpandAnyAt recursively expands relative date/time template tokens inside
// strings, maps, and slices relative to base. If base is zero, Now() is used.
// Non-string scalar values (bool, numbers, nil) are returned unchanged.
func ExpandAnyAt(v any, base time.Time) any {
	if v == nil {
		return nil
	}
	if base.IsZero() {
		base = Now()
	}
	switch x := v.(type) {
	case string:
		return ExpandAt(x, base)
	case map[string]any:
		if x == nil {
			return x
		}
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = ExpandAnyAt(val, base)
		}
		return out
	case map[string]string:
		if x == nil {
			return x
		}
		out := make(map[string]string, len(x))
		for k, val := range x {
			out[k] = ExpandAt(val, base)
		}
		return out
	case []any:
		if x == nil {
			return x
		}
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = ExpandAnyAt(val, base)
		}
		return out
	case []string:
		if x == nil {
			return x
		}
		out := make([]string, len(x))
		for i, val := range x {
			out[i] = ExpandAt(val, base)
		}
		return out
	default:
		return v
	}
}

// Eval evaluates a single bare date/time expression (without surrounding {{ }}),
// such as "today", "today+7d@Asia/Kolkata", "now_iso-30m", "now_unix+3600s", or
// "now_ms+5000ms". It returns ("", false) for unknown or invalid expressions.
func Eval(expr string, base time.Time) (string, bool) {
	expr = strings.TrimSpace(expr)
	sub := reExpr.FindStringSubmatch(expr)
	if sub == nil {
		return "", false
	}
	kind := sub[1]
	offsetStr := sub[2]
	tzName := sub[3]

	var days int
	var subDay time.Duration
	if offsetStr != "" {
		var ok bool
		days, subDay, ok = parseOffset(offsetStr)
		if !ok {
			return "", false
		}
	}

	loc := DefaultLocation()
	if tzName != "" {
		var err error
		loc, err = time.LoadLocation(tzName)
		if err != nil {
			return "", false
		}
	}

	if base.IsZero() {
		base = Now()
	}
	t := base.In(loc)
	if days != 0 {
		t = t.AddDate(0, 0, days)
	}
	if subDay != 0 {
		t = t.Add(subDay)
	}

	switch kind {
	case "today":
		return t.Format("2006-01-02"), true
	case "now_iso":
		return t.Format(time.RFC3339), true
	case "now_unix":
		return strconv.FormatInt(t.Unix(), 10), true
	case "now_ms":
		return strconv.FormatInt(t.UnixMilli(), 10), true
	default:
		return "", false
	}
}

const maxOffsetDays = math.MaxInt64 / int64(24*time.Hour)

func parseOffset(raw string) (int, time.Duration, bool) {
	var totalDays int64
	var totalSubDay time.Duration
	groups := reOffsetSign.FindAllString(raw, -1)
	if len(groups) == 0 {
		return 0, 0, false
	}
	for _, g := range groups {
		sign := int64(1)
		if g[0] == '-' {
			sign = -1
		}
		parts := reOffsetPart.FindAllStringSubmatch(g[1:], -1)
		for _, p := range parts {
			n, err := strconv.ParseInt(p[1], 10, 64)
			if err != nil {
				return 0, 0, false
			}
			switch p[2] {
			case "d", "w":
				mult := int64(1)
				if p[2] == "w" {
					mult = 7
				}
				if n > maxOffsetDays/mult {
					return 0, 0, false
				}
				delta := n * mult * sign
				if (sign > 0 && totalDays > maxOffsetDays-delta) ||
					(sign < 0 && totalDays < -maxOffsetDays-delta) {
					return 0, 0, false
				}
				totalDays += delta
			default:
				unit, ok := subDayUnitDuration(p[2])
				if !ok {
					return 0, 0, false
				}
				unitInt := int64(unit)
				if n > math.MaxInt64/unitInt {
					return 0, 0, false
				}
				delta := n * unitInt * sign
				if (sign > 0 && int64(totalSubDay) > math.MaxInt64-delta) ||
					(sign < 0 && int64(totalSubDay) < math.MinInt64-delta) {
					return 0, 0, false
				}
				totalSubDay += time.Duration(delta)
			}
		}
	}
	return int(totalDays), totalSubDay, true
}

func subDayUnitDuration(u string) (time.Duration, bool) {
	switch u {
	case "ms":
		return time.Millisecond, true
	case "s":
		return time.Second, true
	case "m":
		return time.Minute, true
	case "h":
		return time.Hour, true
	default:
		return 0, false
	}
}
