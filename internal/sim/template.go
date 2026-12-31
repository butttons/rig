package sim

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/butttons/rig/internal/timeexpr"
	"github.com/google/uuid"
)

var rePlaceholder = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_.-]+)\s*\}\}`)

// EvalContext holds values available to template expressions.
type EvalContext struct {
	Params  map[string]string
	Query   map[string]string
	Headers map[string]string
	Body    map[string]any
	Row     map[string]any
	Rows    []map[string]any
	Now     time.Time
}

// Lookup resolves a dotted expression such as "body.recipient.id", "params.id", "rows", "uuid".
func (c *EvalContext) Lookup(expr string) (any, bool) {
	switch expr {
	case "uuid":
		return strings.ReplaceAll(uuid.NewString(), "-", "")[:16], true
	case "now":
		t := c.Now
		if t.IsZero() {
			t = timeexpr.Now()
		}
		return t.UTC().Format(time.RFC3339), true
	case "unix":
		t := c.Now
		if t.IsZero() {
			t = timeexpr.Now()
		}
		return t.Unix(), true
	case "row":
		if c.Row == nil {
			return nil, false
		}
		return c.Row, true
	case "rows":
		if c.Rows == nil {
			return []map[string]any{}, true
		}
		return c.Rows, true
	case "rows_count":
		return len(c.Rows), true
	}

	parts := strings.Split(expr, ".")
	if len(parts) < 2 {
		return nil, false
	}
	root := parts[0]
	rest := parts[1:]

	switch root {
	case "params":
		v, ok := c.Params[strings.Join(rest, ".")]
		return v, ok
	case "query":
		v, ok := c.Query[strings.Join(rest, ".")]
		return v, ok
	case "headers":
		key := strings.ToLower(strings.Join(rest, "."))
		v, ok := c.Headers[key]
		return v, ok
	case "body":
		return lookupNested(c.Body, rest)
	case "row":
		return lookupNested(c.Row, rest)
	default:
		return nil, false
	}
}

func lookupNested(m map[string]any, path []string) (any, bool) {
	if m == nil || len(path) == 0 {
		return nil, false
	}
	var cur any = m
	for _, seg := range path {
		switch typed := cur.(type) {
		case map[string]any:
			v, ok := typed[seg]
			if !ok {
				return nil, false
			}
			cur = v
		default:
			return nil, false
		}
	}
	return cur, true
}

func isSimExpr(expr string) bool {
	switch expr {
	case "uuid", "now", "unix", "row", "rows", "rows_count":
		return true
	}
	root, _, ok := strings.Cut(expr, ".")
	if !ok {
		return false
	}
	switch root {
	case "params", "query", "headers", "body", "row":
		return true
	default:
		return false
	}
}

// EvalValue recursively evaluates templates inside strings, maps, and slices.
// If a string is a single exact placeholder (e.g. "{{rows}}" or "{{body.metadata}}"),
// it returns the resolved Go value directly (preserving arrays, objects, ints, bools).
func EvalValue(v any, ctx *EvalContext) (any, bool) {
	switch x := v.(type) {
	case string:
		if !strings.Contains(x, "{{") {
			return x, true
		}
		baseNow := ctx.Now
		if baseNow.IsZero() {
			baseNow = timeexpr.Now()
		}
		trimmed := strings.TrimSpace(x)
		if loc := rePlaceholder.FindStringSubmatchIndex(trimmed); loc != nil && loc[0] == 0 && loc[1] == len(trimmed) {
			expr := trimmed[loc[2]:loc[3]]
			if val, ok := ctx.Lookup(expr); ok {
				return val, true
			}
			if tv, ok := timeexpr.Eval(expr, baseNow); ok {
				return tv, true
			}
			if isSimExpr(expr) {
				return nil, false
			}
			return x, true
		}
		expanded := timeexpr.ExpandAt(x, baseNow)
		if !strings.Contains(expanded, "{{") {
			return expanded, true
		}
		anyMatched := false
		anyMissingSim := false
		out := rePlaceholder.ReplaceAllStringFunc(expanded, func(m string) string {
			sub := rePlaceholder.FindStringSubmatch(m)
			if len(sub) < 2 {
				return m
			}
			expr := sub[1]
			val, ok := ctx.Lookup(expr)
			if !ok {
				if isSimExpr(expr) {
					anyMissingSim = true
					return ""
				}
				return m
			}
			if val == nil {
				return ""
			}
			anyMatched = true
			return stringify(val)
		})
		return out, anyMatched || !anyMissingSim

	case map[string]any:
		res := make(map[string]any, len(x))
		for k, val := range x {
			ev, _ := EvalValue(val, ctx)
			res[k] = ev
		}
		return res, true

	case []any:
		res := make([]any, len(x))
		for i, val := range x {
			ev, _ := EvalValue(val, ctx)
			res[i] = ev
		}
		return res, true

	default:
		return v, true
	}
}

func stringify(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	default:
		return fmt.Sprintf("%v", t)
	}
}
