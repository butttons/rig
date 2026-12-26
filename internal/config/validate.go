package config

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// ValidationError is a structured, self-teaching validation error with JSON Pointer.
type ValidationError struct {
	File    string `json:"file"`
	Pointer string `json:"pointer"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

func (e ValidationError) Error() string {
	if e.Hint != "" {
		return fmt.Sprintf("%s#%s: %s (fix: %s)", e.File, e.Pointer, e.Message, e.Hint)
	}
	return fmt.Sprintf("%s#%s: %s", e.File, e.Pointer, e.Message)
}

var (
	rePackName  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	reIdent     = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	reFlowID    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	validOps    = map[string]bool{"select": true, "insert": true, "update": true, "delete": true, "static": true, "sse": true}
	validMethod = map[string]bool{"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "HEAD": true, "OPTIONS": true}
	validSigner = map[string]bool{"hmac-sha256": true, "stripe": true, "meta": true}
	validColTyp = map[string]bool{"": true, "TEXT": true, "INTEGER": true, "REAL": true, "BOOLEAN": true, "JSON": true}
	validStep   = map[string]bool{
		"sim.seed": true, "sim.fault": true, "sim.webhook": true, "sim.assert_ledger": true,
		"http": true, "mcp": true, "parity": true,
		"cdp.visit": true, "cdp.click": true, "cdp.fill": true,
		"cdp.expect_visible": true, "cdp.check_invariants": true, "cdp.screenshot": true,
		"cdp.press_key": true, "cdp.upload_file": true, "cdp.emulate_media": true,
		"cdp.hover": true, "cdp.select_option": true, "cdp.wait_for": true,
		"cdp.assert_text": true, "cdp.assert_url": true, "cdp.eval": true,
		"cdp.set_storage": true,
	}
	validModifiers = map[string]bool{"meta": true, "cmd": true, "command": true, "control": true, "ctrl": true, "shift": true, "alt": true}
)

// ValidateConfig validates a rig.jsonc Config.
func ValidateConfig(file string, cfg *Config) []ValidationError {
	var errs []ValidationError
	if cfg == nil {
		return []ValidationError{{File: file, Pointer: "/", Message: "config is nil", Hint: "run `rig schema config` to view the expected rig.jsonc structure"}}
	}
	if cfg.Concurrency < 0 || cfg.Concurrency > 128 {
		errs = append(errs, ValidationError{
			File:    file,
			Pointer: "/concurrency",
			Message: fmt.Sprintf("concurrency %d must be between 1 and 128", cfg.Concurrency),
			Hint:    `set "concurrency": 8 in rig.jsonc`,
		})
	}
	if cfg.Driver != "" && cfg.Driver != "cdp" && cfg.Driver != "mote" {
		errs = append(errs, ValidationError{
			File:    file,
			Pointer: "/driver",
			Message: fmt.Sprintf("invalid driver %q (expected cdp or mote)", cfg.Driver),
			Hint:    `set "driver": "cdp" or "driver": "mote" in rig.jsonc`,
		})
	}
	if cfg.Mote != nil && cfg.Mote.Platform != "" && cfg.Mote.Platform != "ios" && cfg.Mote.Platform != "android" {
		errs = append(errs, ValidationError{
			File:    file,
			Pointer: "/mote/platform",
			Message: fmt.Sprintf("invalid mote platform %q (expected ios or android)", cfg.Mote.Platform),
			Hint:    `set "platform": "ios" or "platform": "android" under "mote" in rig.jsonc`,
		})
	}
	if cfg.PgProxy != nil {
		if cfg.PgProxy.ReadCacheTTL != "" {
			d, err := time.ParseDuration(cfg.PgProxy.ReadCacheTTL)
			if err != nil || d < 0 {
				errs = append(errs, ValidationError{
					File:    file,
					Pointer: "/pg_proxy/read_cache_ttl",
					Message: fmt.Sprintf("invalid duration %q", cfg.PgProxy.ReadCacheTTL),
					Hint:    `use a Go duration like "60s" or "5m"`,
				})
			}
		}
		if cfg.PgProxy.Enabled && strings.TrimSpace(cfg.PgProxy.Upstream) == "" {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: "/pg_proxy/upstream",
				Message: "pg_proxy.upstream is required when pg_proxy.enabled is true",
				Hint:    `set "upstream": "127.0.0.1:5432" in rig.jsonc`,
			})
		}
	}
	for name, s := range cfg.Surfaces {
		ptr := "/surfaces/" + escapePointer(name)
		if s.Kind != "" && s.Kind != "http" && s.Kind != "mcp" {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/kind",
				Message: fmt.Sprintf("invalid surface kind %q (expected http or mcp)", s.Kind),
				Hint:    `set "kind": "http" or "kind": "mcp"`,
			})
		}
		if strings.TrimSpace(s.BaseURL) == "" {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/base_url",
				Message: "base_url is required",
				Hint:    `set "base_url": "http://127.0.0.1:8787" (must be local for offline execution)`,
			})
		} else if u, err := url.Parse(s.BaseURL); err != nil || u.Scheme == "" || u.Host == "" {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/base_url",
				Message: fmt.Sprintf("invalid base_url %q", s.BaseURL),
				Hint:    `use a full local URL like "http://127.0.0.1:8787"`,
			})
		}
	}
	for i, pr := range cfg.Probes {
		errs = append(errs, validateProbeSpec(file, fmt.Sprintf("/probes/%d", i), pr)...)
	}
	return errs
}

var (
	reEnvVarPlaceholder = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}`)
	validStatusClasses  = map[string]bool{"": true, "1xx": true, "2xx": true, "3xx": true, "4xx": true, "5xx": true}
)

func validateProbeSpec(file, ptr string, pr ProbeSpec) []ValidationError {
	var errs []ValidationError
	method := strings.ToUpper(strings.TrimSpace(pr.Method))
	if method != "" && method != "GET" {
		errs = append(errs, ValidationError{
			File:    file,
			Pointer: ptr + "/method",
			Message: fmt.Sprintf("probe method %q is not read-only (only GET is allowed)", pr.Method),
			Hint:    `set "method": "GET" (live probes are strictly read-only)`,
		})
	}
	rawURL := strings.TrimSpace(pr.URL)
	if rawURL == "" {
		errs = append(errs, ValidationError{
			File:    file,
			Pointer: ptr + "/url",
			Message: "probe url is required",
			Hint:    `set "url": "https://api.example.com/v1/resource"`,
		})
	} else {
		sanitized := reEnvVarPlaceholder.ReplaceAllString(rawURL, "placeholder")
		if u, err := url.Parse(sanitized); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/url",
				Message: fmt.Sprintf("invalid probe url %q", rawURL),
				Hint:    `use a full http:// or https:// URL`,
			})
		}
	}
	if !validStatusClasses[strings.ToLower(strings.TrimSpace(pr.ExpectStatusClass))] {
		errs = append(errs, ValidationError{
			File:    file,
			Pointer: ptr + "/expect_status_class",
			Message: fmt.Sprintf("invalid expect_status_class %q (expected 1xx, 2xx, 3xx, 4xx, or 5xx)", pr.ExpectStatusClass),
			Hint:    `set "expect_status_class": "2xx"`,
		})
	}
	if pr.TimeoutMS < 0 {
		errs = append(errs, ValidationError{
			File:    file,
			Pointer: ptr + "/timeout_ms",
			Message: fmt.Sprintf("timeout_ms must be >= 0, got %d", pr.TimeoutMS),
			Hint:    `set a positive timeout in milliseconds, e.g. 5000`,
		})
	}
	return errs
}

// ValidatePack validates a declarative simulator pack.
func ValidatePack(file string, p *Pack) []ValidationError {
	var errs []ValidationError
	if p == nil {
		return []ValidationError{{File: file, Pointer: "/", Message: "pack is nil", Hint: "run `rig schema pack` to inspect the pack schema"}}
	}
	if !rePackName.MatchString(p.Name) {
		errs = append(errs, ValidationError{
			File:    file,
			Pointer: "/name",
			Message: fmt.Sprintf("invalid pack name %q (must match ^[a-z0-9][a-z0-9_-]*$)", p.Name),
			Hint:    `use a lowercase slug like "stripe" or "meta-graph"`,
		})
	}

	tables := map[string]bool{}
	for i, tbl := range p.Tables {
		ptr := fmt.Sprintf("/tables/%d", i)
		if !reIdent.MatchString(tbl.Name) {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/name",
				Message: fmt.Sprintf("invalid table name %q", tbl.Name),
				Hint:    `use an SQL identifier like "customers" or "sent_emails"`,
			})
		}
		if tables[tbl.Name] {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/name",
				Message: fmt.Sprintf("duplicate table %q", tbl.Name),
				Hint:    "remove or rename the duplicate table definition",
			})
		}
		tables[tbl.Name] = true
		if len(tbl.Columns) == 0 {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/columns",
				Message: "table must define at least one column",
				Hint:    `add columns such as [{"name": "id", "type": "TEXT", "primary_key": true}]`,
			})
		}
		for j, col := range tbl.Columns {
			cptr := fmt.Sprintf("%s/columns/%d", ptr, j)
			if !reIdent.MatchString(col.Name) {
				errs = append(errs, ValidationError{
					File:    file,
					Pointer: cptr + "/name",
					Message: fmt.Sprintf("invalid column name %q", col.Name),
					Hint:    "use alphanumeric/underscore SQL column names",
				})
			}
			if !validColTyp[strings.ToUpper(col.Type)] {
				errs = append(errs, ValidationError{
					File:    file,
					Pointer: cptr + "/type",
					Message: fmt.Sprintf("unsupported column type %q", col.Type),
					Hint:    "use one of TEXT, INTEGER, REAL, BOOLEAN, JSON",
				})
			}
		}
	}

	if len(p.Routes) == 0 {
		errs = append(errs, ValidationError{
			File:    file,
			Pointer: "/routes",
			Message: "pack must define at least one route",
			Hint:    "add at least one route with method, path, and op; see `rig guide packs`",
		})
	}
	for i, r := range p.Routes {
		ptr := fmt.Sprintf("/routes/%d", i)
		method := strings.ToUpper(r.Method)
		if !validMethod[method] {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/method",
				Message: fmt.Sprintf("invalid HTTP method %q", r.Method),
				Hint:    "use GET, POST, PUT, PATCH, DELETE, HEAD, or OPTIONS",
			})
		}
		if !strings.HasPrefix(r.Path, "/") {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/path",
				Message: fmt.Sprintf("route path %q must start with '/'", r.Path),
				Hint:    fmt.Sprintf(`change path to "/%s"`, strings.TrimPrefix(r.Path, "/")),
			})
		}
		if !validOps[r.Op] {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/op",
				Message: fmt.Sprintf("invalid op %q", r.Op),
				Hint:    "use one of: select, insert, update, delete, static, sse",
			})
		}
		if (r.Op == "select" || r.Op == "insert" || r.Op == "update" || r.Op == "delete") && !tables[r.Table] {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/table",
				Message: fmt.Sprintf("route op %q references unknown table %q", r.Op, r.Table),
				Hint:    fmt.Sprintf("declare table %q under /tables or fix the table name", r.Table),
			})
		}
		if r.Status != 0 && (r.Status < 100 || r.Status > 599) {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/status",
				Message: fmt.Sprintf("invalid HTTP status %d", r.Status),
				Hint:    "use a valid HTTP status code between 100 and 599",
			})
		}
		if r.Probe != nil {
			errs = append(errs, validateProbeSpec(file, ptr+"/probe", *r.Probe)...)
		}
	}

	for name, s := range p.Signers {
		ptr := "/signers/" + escapePointer(name)
		if !validSigner[s.Format] {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/format",
				Message: fmt.Sprintf("invalid signer format %q", s.Format),
				Hint:    "use one of: hmac-sha256, stripe, meta",
			})
		}
		if strings.TrimSpace(s.Header) == "" {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/header",
				Message: "signer header is required",
				Hint:    `set "header": "Stripe-Signature" or "X-Hub-Signature-256"`,
			})
		}
	}

	for name, f := range p.Faults {
		ptr := "/faults/" + escapePointer(name)
		if f.Status < 100 || f.Status > 599 {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/status",
				Message: fmt.Sprintf("fault status %d must be between 100 and 599", f.Status),
				Hint:    `set "status": 429 or 500`,
			})
		}
	}

	return errs
}

// ValidateFlow validates a verification flow against optional config context.
func ValidateFlow(file string, f *Flow, cfg *Config) []ValidationError {
	var errs []ValidationError
	if f == nil {
		return []ValidationError{{File: file, Pointer: "/", Message: "flow is nil", Hint: "run `rig schema flow` to inspect the flow schema"}}
	}
	if !reFlowID.MatchString(f.ID) {
		errs = append(errs, ValidationError{
			File:    file,
			Pointer: "/id",
			Message: fmt.Sprintf("invalid flow id %q (must match ^[a-z0-9][a-z0-9._-]*$)", f.ID),
			Hint:    `use a slug like "billing.cancel-sub"`,
		})
	}
	if len(f.Steps) == 0 {
		errs = append(errs, ValidationError{
			File:    file,
			Pointer: "/steps",
			Message: "flow must contain at least one step",
			Hint:    "add a step (http, mcp, parity, sim.seed, sim.fault, sim.webhook, sim.assert_ledger); see `rig guide flows`",
		})
	}
	for i, st := range f.Steps {
		ptr := fmt.Sprintf("/steps/%d", i)
		if !validStep[st.Kind] {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/kind",
				Message: fmt.Sprintf("unknown step kind %q", st.Kind),
				Hint:    "use one of: sim.seed, sim.fault, sim.webhook, sim.assert_ledger, http, mcp, parity, cdp.visit, cdp.click, cdp.fill, cdp.expect_visible, cdp.check_invariants, cdp.screenshot, cdp.press_key, cdp.upload_file, cdp.emulate_media, cdp.hover, cdp.select_option, cdp.wait_for, cdp.assert_text, cdp.assert_url, cdp.eval, cdp.set_storage",
			})
			continue
		}
		switch st.Kind {
		case "sim.seed":
			if st.Pack == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/pack", Message: "sim.seed requires pack", Hint: `set "pack": "stripe"`})
			}
			if st.Table == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/table", Message: "sim.seed requires table", Hint: `set "table": "customers"`})
			}
		case "sim.fault":
			if st.Pack == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/pack", Message: "sim.fault requires pack", Hint: `set "pack": "meta-graph"`})
			}
			if !st.Clear && st.Fault == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/fault", Message: "sim.fault requires fault name unless clear=true", Hint: `set "fault": "rate-limit" or "clear": true`})
			}
		case "sim.webhook":
			if st.Pack == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/pack", Message: "sim.webhook requires pack", Hint: `set "pack": "stripe"`})
			}
			if st.Target == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/target", Message: "sim.webhook requires target URL or surface path", Hint: `set "target": "http://127.0.0.1:8787/webhooks/stripe"`})
			}
		case "http":
			if st.Surface == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/surface", Message: "http step requires surface", Hint: `set "surface": "api"`})
			} else if cfg != nil && len(cfg.Surfaces) > 0 {
				if _, ok := cfg.Surfaces[st.Surface]; !ok {
					errs = append(errs, ValidationError{File: file, Pointer: ptr + "/surface", Message: fmt.Sprintf("unknown surface %q", st.Surface), Hint: fmt.Sprintf("declare %q under surfaces in rig.jsonc", st.Surface)})
				}
			}
			if st.Path == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/path", Message: "http step requires path", Hint: `set "path": "/v1/health"`})
			}
		case "mcp":
			if st.Surface == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/surface", Message: "mcp step requires surface", Hint: `set "surface": "mcp"`})
			}
			if st.Tool == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/tool", Message: "mcp step requires tool", Hint: `set "tool": "list_items"`})
			}
		case "parity":
			if st.Left == nil || st.Right == nil {
				errs = append(errs, ValidationError{File: file, Pointer: ptr, Message: "parity step requires both left and right sides", Hint: "provide left and right objects comparing two surfaces (e.g. api and mcp)"})
			}
		case "cdp.visit":
			if st.URL == "" && (st.Surface == "" || st.Path == "") {
				errs = append(errs, ValidationError{File: file, Pointer: ptr, Message: "cdp.visit requires either url or surface+path", Hint: `set "url": "http://127.0.0.1:3000/" or "surface": "web", "path": "/"`})
			}
			if st.ColorScheme != "" && st.ColorScheme != "light" && st.ColorScheme != "dark" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/color_scheme", Message: fmt.Sprintf("invalid color_scheme %q", st.ColorScheme), Hint: `use "light" or "dark"`})
			}
		case "cdp.click", "cdp.expect_visible", "cdp.hover":
			if st.Selector == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/selector", Message: st.Kind + " requires selector", Hint: `set "selector": "#submit-btn"`})
			}
		case "cdp.fill":
			if st.Selector == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/selector", Message: "cdp.fill requires selector", Hint: `set "selector": "input[name=email]"`})
			}
		case "cdp.screenshot":
			if st.State == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/state", Message: "cdp.screenshot requires state", Hint: `set "state": "dashboard-light"`})
			}
		case "cdp.press_key":
			if st.Key == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/key", Message: "cdp.press_key requires key", Hint: `set "key": "Enter" or "Escape"`})
			}
			for j, m := range st.Modifiers {
				if !validModifiers[strings.ToLower(strings.TrimSpace(m))] {
					errs = append(errs, ValidationError{
						File:    file,
						Pointer: fmt.Sprintf("%s/modifiers/%d", ptr, j),
						Message: fmt.Sprintf("invalid modifier %q", m),
						Hint:    `use one of: "Meta", "Control", "Shift", "Alt"`,
					})
				}
			}
		case "cdp.upload_file":
			if st.Selector == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/selector", Message: "cdp.upload_file requires selector", Hint: `set "selector": "input[type=file]"`})
			}
			if len(st.Files) == 0 {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/files", Message: "cdp.upload_file requires at least one file", Hint: `set "files": ["fixtures/sample.png"]`})
			}
		case "cdp.emulate_media":
			if st.ReducedMotion != "" && st.ReducedMotion != "reduce" && st.ReducedMotion != "no-preference" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/reduced_motion", Message: fmt.Sprintf("invalid reduced_motion %q", st.ReducedMotion), Hint: `use "reduce" or "no-preference"`})
			}
			if st.ColorScheme != "" && st.ColorScheme != "light" && st.ColorScheme != "dark" && st.ColorScheme != "no-preference" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/color_scheme", Message: fmt.Sprintf("invalid color_scheme %q", st.ColorScheme), Hint: `use "light", "dark", or "no-preference"`})
			}
			if st.Media != "" && st.Media != "screen" && st.Media != "print" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/media", Message: fmt.Sprintf("invalid media %q", st.Media), Hint: `use "screen" or "print"`})
			}
		case "cdp.select_option":
			if st.Selector == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/selector", Message: "cdp.select_option requires selector", Hint: `set "selector": "select#country"`})
			}
			if st.Value == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/value", Message: "cdp.select_option requires value", Hint: `set "value": "us"`})
			}
		case "cdp.wait_for":
			if st.Selector == "" && st.Text == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr, Message: "cdp.wait_for requires selector or text", Hint: `set "selector": "#modal" or "text": "Saved"`})
			}
			if st.State != "" && st.State != "visible" && st.State != "hidden" && st.State != "attached" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/state", Message: fmt.Sprintf("invalid wait_for state %q", st.State), Hint: `use "visible", "hidden", or "attached"`})
			}
			if st.TimeoutMS < 0 {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/timeout_ms", Message: fmt.Sprintf("timeout_ms %d must be >= 0", st.TimeoutMS), Hint: `set "timeout_ms": 5000`})
			}
		case "cdp.assert_text":
			if st.Selector == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/selector", Message: "cdp.assert_text requires selector", Hint: `set "selector": "#status"`})
			}
		case "cdp.assert_url":
			// contains and/or equals are optional
		case "cdp.eval":
			if strings.TrimSpace(st.Script) == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/script", Message: "cdp.eval requires script", Hint: `set "script": "document.title"`})
			}
		case "cdp.set_storage":
			for j, c := range st.Cookies {
				if c.Name == "" {
					errs = append(errs, ValidationError{File: file, Pointer: fmt.Sprintf("%s/cookies/%d/name", ptr, j), Message: "cookie requires name", Hint: `set "name": "session"`})
				}
			}
		}
	}
	return errs
}

func escapePointer(s string) string {
	s = strings.ReplaceAll(s, "~", "~0")
	return strings.ReplaceAll(s, "/", "~1")
}
