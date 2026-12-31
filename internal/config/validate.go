package config

import (
	"fmt"
	"net"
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
	reOrderBy   = regexp.MustCompile(`(?i)^[a-z_][a-z0-9_]*(\s+(asc|desc))?(\s*,\s*[a-z_][a-z0-9_]*(\s+(asc|desc))?)*$`)
	reFlowID    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	reExtStep   = regexp.MustCompile(`^ext\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`)
	reSHA256    = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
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
		"cdp.hover": true, "cdp.drag": true, "cdp.select_option": true, "cdp.wait_for": true,
		"cdp.wait_for_response": true,
		"cdp.assert_text": true, "cdp.assert_url": true, "cdp.eval": true,
		"cdp.set_storage": true,
		"mote.visit": true, "mote.click": true, "mote.fill": true,
		"mote.expect_visible": true, "mote.check_invariants": true, "mote.screenshot": true,
		"mote.swipe": true, "mote.scroll": true, "mote.wait_for": true,
		"mote.dismiss_alert": true, "mote.button": true, "mote.status_bar": true,
		"ui.visit": true, "ui.click": true, "ui.fill": true,
		"ui.expect_visible": true, "ui.check_invariants": true, "ui.screenshot": true,
		"ui.swipe": true, "ui.scroll": true, "ui.wait_for": true,
		"ui.dismiss_alert": true, "ui.button": true, "ui.status_bar": true,
	}
	validModifiers       = map[string]bool{"meta": true, "cmd": true, "command": true, "control": true, "ctrl": true, "shift": true, "alt": true}
	validSwipeDirs       = map[string]bool{"up": true, "down": true, "left": true, "right": true}
	validScrollDirs      = map[string]bool{"": true, "up": true, "down": true, "left": true, "right": true, "top": true, "bottom": true, "refresh": true}
	validButtons         = map[string]bool{"home": true, "back": true, "app_switcher": true, "rotate": true, "lock": true, "unlock": true}
	validStatusBarAction = map[string]bool{"": true, "override": true, "clear": true, "list": true}
	validWaitSince       = map[string]bool{"": true, "step": true, "action": true, "navigation": true, "any": true}
	validInvariants      = map[string]bool{
		"no-console-error":       true,
		"no-5xx":                 true,
		"no-external-request":    true,
		"no-network-error":       true,
		"no-horizontal-overflow": true,
		"popovers-in-viewport":   true,
		"no-blank-screen":        true,
	}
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
	if cfg.Sim != nil && strings.TrimSpace(cfg.Sim.Proxy) != "" {
		if err := ValidateLoopbackAddr(cfg.Sim.Proxy); err != nil {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: "/sim/proxy",
				Message: err.Error(),
				Hint:    `use a loopback address like "127.0.0.1:18081", "localhost:18081", or "[::1]:18081"`,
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
	for name, ext := range cfg.Extensions {
		ptr := "/extensions/" + escapePointer(name)
		if !rePackName.MatchString(name) {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr,
				Message: fmt.Sprintf("invalid extension name %q (must match ^[a-z0-9][a-z0-9_-]*$)", name),
				Hint:    `use a lowercase slug like "custom-auth" or "audit-log"`,
			})
		}
		if strings.TrimSpace(ext.Command) == "" {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/command",
				Message: "extension command is required",
				Hint:    `set "command": "rig-ext-example"`,
			})
		}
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
	seenHosts := make(map[string]bool, len(p.Hosts))
	for i, h := range p.Hosts {
		ptr := fmt.Sprintf("/hosts/%d", i)
		if err := validatePackHost(h); err != nil {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr,
				Message: err.Error(),
				Hint:    `use a lowercase hostname without scheme, path, or whitespace (e.g. "api.stripe.com")`,
			})
			continue
		}
		if seenHosts[h] {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr,
				Message: fmt.Sprintf("duplicate host %q in pack %q", h, p.Name),
				Hint:    `remove the duplicate hostname entry from "hosts"`,
			})
			continue
		}
		seenHosts[h] = true
	}
	if p.Spec != nil {
		if strings.TrimSpace(p.Spec.Source) == "" {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: "/spec/source",
				Message: "spec.source is required when spec is specified",
				Hint:    `set "source": "openapi.json" relative to the pack or config directory`,
			})
		}
		if s := strings.TrimSpace(p.Spec.SHA256); s != "" && !reSHA256.MatchString(s) {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: "/spec/sha256",
				Message: fmt.Sprintf("invalid spec.sha256 %q (expected 64-character hex SHA-256)", p.Spec.SHA256),
				Hint:    `compute it with sha256sum or regenerate the pack via rig pack sync`,
			})
		}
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
		if ob := strings.TrimSpace(r.OrderBy); ob != "" && !reOrderBy.MatchString(ob) {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/order_by",
				Message: fmt.Sprintf("invalid order_by expression %q", r.OrderBy),
				Hint:    `use column identifiers with optional ASC/DESC, e.g. "created_at DESC"`,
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
		if !validStep[st.Kind] && !reExtStep.MatchString(st.Kind) {
			errs = append(errs, ValidationError{
				File:    file,
				Pointer: ptr + "/kind",
				Message: fmt.Sprintf("unknown step kind %q", st.Kind),
				Hint:    "use one of: sim.seed, sim.fault, sim.webhook, sim.assert_ledger, http, mcp, parity, cdp.*, mote.*, ui.*, ext.<name>.<verb> (see `rig schema flow`)",
			})
			continue
		}
		for j, inv := range st.IgnoreInvariants {
			if !validInvariants[inv] {
				errs = append(errs, ValidationError{
					File:    file,
					Pointer: fmt.Sprintf("%s/ignore_invariants/%d", ptr, j),
					Message: fmt.Sprintf("unknown invariant %q", inv),
					Hint:    "use one of: no-console-error, no-5xx, no-external-request, no-network-error, no-horizontal-overflow, popovers-in-viewport, no-blank-screen",
				})
			}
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
		case "cdp.visit", "mote.visit", "ui.visit":
			if st.URL == "" && (st.Surface == "" || st.Path == "") {
				errs = append(errs, ValidationError{File: file, Pointer: ptr, Message: st.Kind + " requires either url or surface+path", Hint: `set "url": "http://127.0.0.1:3000/" or "surface": "web", "path": "/"`})
			}
			if st.ColorScheme != "" && st.ColorScheme != "light" && st.ColorScheme != "dark" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/color_scheme", Message: fmt.Sprintf("invalid color_scheme %q", st.ColorScheme), Hint: `use "light" or "dark"`})
			}
		case "cdp.click", "cdp.expect_visible", "cdp.hover", "mote.click", "mote.expect_visible", "ui.click", "ui.expect_visible":
			if st.Selector == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/selector", Message: st.Kind + " requires selector", Hint: `set "selector": "#submit-btn"`})
			}
		case "cdp.drag":
			if st.Selector == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/selector", Message: "cdp.drag requires selector", Hint: `set "selector": "#slider-thumb"`})
			}
			if st.Steps < 0 || st.Steps > 60 {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/steps", Message: fmt.Sprintf("steps %d must be between 0 and 60", st.Steps), Hint: `set "steps": 10 (or omit for default 10)`})
			}
			if st.DurationMS < 0 || st.DurationMS > 5000 {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/duration_ms", Message: fmt.Sprintf("duration_ms %d must be between 0 and 5000", st.DurationMS), Hint: `set "duration_ms": 200 (or omit for default 200)`})
			}
		case "cdp.fill", "mote.fill", "ui.fill":
			if st.Selector == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/selector", Message: st.Kind + " requires selector", Hint: `set "selector": "input[name=email]"`})
			}
		case "cdp.screenshot", "mote.screenshot", "ui.screenshot":
			if st.State == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/state", Message: st.Kind + " requires state", Hint: `set "state": "dashboard-light"`})
			}
			for j, m := range st.MaskRegions {
				mptr := fmt.Sprintf("%s/mask_regions/%d", ptr, j)
				if m.X < 0 || m.Y < 0 {
					errs = append(errs, ValidationError{File: file, Pointer: mptr, Message: "mask_regions x and y must be >= 0", Hint: `set non-negative integer coordinates`})
				}
				if m.Width < 1 || m.Height < 1 {
					errs = append(errs, ValidationError{File: file, Pointer: mptr, Message: "mask_regions width and height must be >= 1", Hint: `set positive integer width and height`})
				}
			}
			for j, m := range st.Masks {
				mptr := fmt.Sprintf("%s/masks/%d", ptr, j)
				if m.X < 0 || m.Y < 0 {
					errs = append(errs, ValidationError{File: file, Pointer: mptr, Message: "masks x and y must be >= 0", Hint: `set non-negative integer coordinates`})
				}
				if m.Width < 1 || m.Height < 1 {
					errs = append(errs, ValidationError{File: file, Pointer: mptr, Message: "masks width and height must be >= 1", Hint: `set positive integer width and height`})
				}
			}
		case "mote.swipe", "ui.swipe":
			hasCoords := st.X1 != nil && st.Y1 != nil && st.X2 != nil && st.Y2 != nil
			anyCoord := st.X1 != nil || st.Y1 != nil || st.X2 != nil || st.Y2 != nil
			if anyCoord && !hasCoords {
				errs = append(errs, ValidationError{File: file, Pointer: ptr, Message: st.Kind + " requires all four coordinates (x1, y1, x2, y2) when using coordinates", Hint: `provide x1, y1, x2, and y2 or use direction`})
			}
			if !hasCoords && !validSwipeDirs[strings.ToLower(strings.TrimSpace(st.Direction))] {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/direction", Message: fmt.Sprintf("invalid swipe direction %q", st.Direction), Hint: `use "up", "down", "left", or "right" (or provide x1, y1, x2, y2)`})
			}
			if st.DurationMS < 0 {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/duration_ms", Message: fmt.Sprintf("duration_ms %d must be >= 0", st.DurationMS), Hint: `set "duration_ms": 300`})
			}
		case "mote.scroll", "ui.scroll":
			if !validScrollDirs[strings.ToLower(strings.TrimSpace(st.Direction))] {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/direction", Message: fmt.Sprintf("invalid scroll direction %q", st.Direction), Hint: `use up, down, left, right, top, bottom, or refresh`})
			}
			if st.Amount < 0 || st.Amount > 1 {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/amount", Message: fmt.Sprintf("scroll amount %v must be between 0 and 1", st.Amount), Hint: `set "amount": 0.6`})
			}
		case "mote.button", "ui.button":
			if !validButtons[strings.ToLower(strings.TrimSpace(st.Button))] {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/button", Message: fmt.Sprintf("invalid button %q", st.Button), Hint: `use home, back, app_switcher, rotate, lock, or unlock`})
			}
		case "mote.status_bar", "ui.status_bar":
			if !validStatusBarAction[strings.ToLower(strings.TrimSpace(st.Action))] {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/action", Message: fmt.Sprintf("invalid status_bar action %q", st.Action), Hint: `use "override", "clear", or "list"`})
			}
			if st.BatteryLevel != nil && (*st.BatteryLevel < 0 || *st.BatteryLevel > 100) {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/battery_level", Message: fmt.Sprintf("battery_level %d must be between 0 and 100", *st.BatteryLevel), Hint: `set "battery_level": 100`})
			}
			if st.WifiBars != nil && (*st.WifiBars < 0 || *st.WifiBars > 3) {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/wifi_bars", Message: fmt.Sprintf("wifi_bars %d must be between 0 and 3", *st.WifiBars), Hint: `set "wifi_bars": 3`})
			}
			if st.CellularBars != nil && (*st.CellularBars < 0 || *st.CellularBars > 4) {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/cellular_bars", Message: fmt.Sprintf("cellular_bars %d must be between 0 and 4", *st.CellularBars), Hint: `set "cellular_bars": 4`})
			}
		case "mote.dismiss_alert", "ui.dismiss_alert", "mote.check_invariants", "ui.check_invariants":
			// no required fields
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
		case "cdp.wait_for", "mote.wait_for", "ui.wait_for":
			if st.Selector == "" && st.Text == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr, Message: st.Kind + " requires selector or text", Hint: `set "selector": "#modal" or "text": "Saved"`})
			}
			if st.State != "" && st.State != "visible" && st.State != "hidden" && st.State != "attached" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/state", Message: fmt.Sprintf("invalid wait_for state %q", st.State), Hint: `use "visible", "hidden", or "attached"`})
			}
			if st.TimeoutMS < 0 {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/timeout_ms", Message: fmt.Sprintf("timeout_ms %d must be >= 0", st.TimeoutMS), Hint: `set "timeout_ms": 5000`})
			}
		case "cdp.wait_for_response":
			if strings.TrimSpace(st.URLPattern) == "" {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/url_pattern", Message: "cdp.wait_for_response requires url_pattern", Hint: `set "url_pattern": "/v1/profiles/*" or "/api/users"`})
			}
			if st.Method != "" && !validMethod[strings.ToUpper(strings.TrimSpace(st.Method))] {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/method", Message: fmt.Sprintf("invalid HTTP method %q", st.Method), Hint: `use GET, POST, PUT, PATCH, DELETE, HEAD, or OPTIONS`})
			}
			if st.Status != 0 && (st.Status < 100 || st.Status > 599) {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/status", Message: fmt.Sprintf("invalid HTTP status %d", st.Status), Hint: `use an HTTP status code between 100 and 599, e.g. 200`})
			}
			if !validWaitSince[strings.ToLower(strings.TrimSpace(st.Since))] {
				errs = append(errs, ValidationError{File: file, Pointer: ptr + "/since", Message: fmt.Sprintf("invalid since %q", st.Since), Hint: `use "step", "action", "navigation", or "any"`})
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

// ValidateLoopbackAddr checks that addr is a valid host:port bound to loopback
// (127.0.0.1, localhost, or ::1).
func ValidateLoopbackAddr(addr string) error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if port == "" {
		return fmt.Errorf("listen address %q is missing port", addr)
	}
	lh := strings.ToLower(strings.TrimSuffix(host, "."))
	if lh != "127.0.0.1" && lh != "localhost" && lh != "::1" {
		return fmt.Errorf("listen address %q must be loopback (127.0.0.1, localhost, or ::1)", addr)
	}
	return nil
}

func validatePackHost(h string) error {
	if h == "" {
		return fmt.Errorf("host must not be empty")
	}
	if strings.TrimSpace(h) != h {
		return fmt.Errorf("host %q must not have leading or trailing whitespace", h)
	}
	if strings.ToLower(h) != h {
		return fmt.Errorf("host %q must be lowercase", h)
	}
	if strings.ContainsAny(h, " \t\r\n/?#@:\\") {
		return fmt.Errorf("host %q must be a bare hostname without scheme, port, path, or whitespace", h)
	}
	if strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") || strings.Contains(h, "..") {
		return fmt.Errorf("host %q is not a valid hostname", h)
	}
	return nil
}

// PackEntry pairs a source file label with a parsed Pack for cross-pack validation.
type PackEntry struct {
	Source string
	Pack   *Pack
}

// ValidatePackHosts checks for duplicate hostname claims across loaded packs.
func ValidatePackHosts(entries []PackEntry) []ValidationError {
	var errs []ValidationError
	type owner struct {
		name   string
		source string
	}
	claimed := make(map[string]owner)
	for _, entry := range entries {
		if entry.Pack == nil {
			continue
		}
		for i, raw := range entry.Pack.Hosts {
			h := strings.ToLower(strings.TrimSpace(raw))
			if h == "" {
				continue
			}
			if prev, exists := claimed[h]; exists {
				if prev.name == entry.Pack.Name && prev.source == entry.Source {
					continue
				}
				errs = append(errs, ValidationError{
					File:    entry.Source,
					Pointer: fmt.Sprintf("/hosts/%d", i),
					Message: fmt.Sprintf("host %q in pack %q is already claimed by pack %q (%s)", h, entry.Pack.Name, prev.name, prev.source),
					Hint:    fmt.Sprintf("each upstream hostname can belong to only one pack; remove %q from %q or %q", h, entry.Pack.Name, prev.name),
				})
				continue
			}
			claimed[h] = owner{name: entry.Pack.Name, source: entry.Source}
		}
	}
	return errs
}
