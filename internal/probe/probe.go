package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/butttons/rig/internal/config"
	"github.com/butttons/rig/internal/sim"
	"github.com/butttons/rig/packs"
)

const maxLiveBodyBytes = 4 << 20 // 4 MiB safety cap

var reEnvVar = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// Options configures a drift-detection probe run.
type Options struct {
	Config    *config.Config
	Packs     []packs.LoadedPack
	Live      bool
	Client    *http.Client
	LookupEnv func(string) (string, bool)
}

// DriftFinding records one structural, schema, or live-shape drift issue.
// Findings NEVER include secret header values or raw response PII values.
type DriftFinding struct {
	Kind     string `json:"kind"` // missing_key | added_key | type_mismatch | status_class_mismatch | content_type_mismatch | schema_violation | structural_error | request_error
	Path     string `json:"path,omitempty"`
	Expected string `json:"expected,omitempty"`
	Actual   string `json:"actual,omitempty"`
	Message  string `json:"message"`
}

// CheckResult is the outcome of one offline pack check or live upstream probe.
type CheckResult struct {
	Name        string         `json:"name"`
	Pack        string         `json:"pack,omitempty"`
	Route       string         `json:"route,omitempty"`
	Mode        string         `json:"mode"`   // "offline" | "live"
	Status      string         `json:"status"` // "ok" | "drift" | "error"
	StatusClass string         `json:"status_class,omitempty"`
	ContentType string         `json:"content_type,omitempty"`
	Findings    []DriftFinding `json:"findings,omitempty"`
	DurationMS  int64          `json:"duration_ms"`
}

// Report summarizes a complete `rig probe` run.
type Report struct {
	Mode       string        `json:"mode"` // "offline" | "live"
	OK         bool          `json:"ok"`
	Total      int           `json:"total"`
	Passed     int           `json:"passed"`
	Drifted    int           `json:"drifted"`
	Errors     int           `json:"errors"`
	DurationMS int64         `json:"duration_ms"`
	Checks     []CheckResult `json:"checks"`
}

// Run executes either offline structural pack verification (default) or live
// read-only upstream drift detection (--live).
func Run(ctx context.Context, opts Options) (*Report, error) {
	if opts.Live {
		return RunLive(ctx, opts)
	}
	return RunOffline(opts)
}

// RunOffline validates all configured packs structurally: JSONC/schema validity,
// route methods/paths, duplicate routes, simulated response JSON bodies, signer
// templates, fault bodies, and optional route response_schema validation.
func RunOffline(opts Options) (*Report, error) {
	start := time.Now()
	rep := &Report{
		Mode:   "offline",
		OK:     true,
		Checks: make([]CheckResult, 0, len(opts.Packs)),
	}

	packList := make([]*config.Pack, 0, len(opts.Packs))
	for _, lp := range opts.Packs {
		if lp.Pack != nil {
			packList = append(packList, lp.Pack)
		}
	}

	var secrets map[string]string
	if opts.Config != nil && opts.Config.Sim != nil {
		secrets = opts.Config.Sim.Secrets
	}

	for _, lp := range opts.Packs {
		cStart := time.Now()
		name := lp.Source
		packName := ""
		if lp.Pack != nil {
			packName = lp.Pack.Name
			name = lp.Pack.Name
		}
		cr := CheckResult{
			Name:   name,
			Pack:   packName,
			Mode:   "offline",
			Status: "ok",
		}

		// 1. Structural pack validation.
		for _, ve := range config.ValidatePack(lp.Source, lp.Pack) {
			cr.Findings = append(cr.Findings, DriftFinding{
				Kind:    "structural_error",
				Path:    ve.Pointer,
				Message: ve.Message,
			})
		}

		if lp.Pack != nil {
			// 2. Duplicate route detection & route/response structural checks.
			seenRoutes := make(map[string]bool, len(lp.Pack.Routes))
			for i, r := range lp.Pack.Routes {
				fullPath := fullRoutePath(lp.Pack, r.Path)
				key := strings.ToUpper(r.Method) + " " + fullPath
				if seenRoutes[key] {
					cr.Findings = append(cr.Findings, DriftFinding{
						Kind:    "structural_error",
						Path:    fmt.Sprintf("/routes/%d", i),
						Message: fmt.Sprintf("duplicate route %s", key),
					})
				}
				seenRoutes[key] = true

				if r.Response != nil {
					if _, err := json.Marshal(r.Response); err != nil {
						cr.Findings = append(cr.Findings, DriftFinding{
							Kind:    "structural_error",
							Path:    fmt.Sprintf("/routes/%d/response", i),
							Message: fmt.Sprintf("response is not JSON-serializable: %v", err),
						})
					}
				}
				for j, ev := range r.Events {
					if ev.Data != nil {
						if _, err := json.Marshal(ev.Data); err != nil {
							cr.Findings = append(cr.Findings, DriftFinding{
								Kind:    "structural_error",
								Path:    fmt.Sprintf("/routes/%d/events/%d/data", i, j),
								Message: fmt.Sprintf("SSE event data is not JSON-serializable: %v", err),
							})
						}
					}
				}
			}

			// 3. Fault body JSON serializability checks.
			for fname, f := range lp.Pack.Faults {
				if f.Body != nil {
					if _, err := json.Marshal(f.Body); err != nil {
						cr.Findings = append(cr.Findings, DriftFinding{
							Kind:    "structural_error",
							Path:    "/faults/" + fname + "/body",
							Message: fmt.Sprintf("fault body is not JSON-serializable: %v", err),
						})
					}
				}
			}

			// 4. Spin up an isolated in-memory engine for this pack to verify DDL/seed
			// compilation and validate GET static/select responses + response_schema.
			if len(cr.Findings) == 0 {
				eng, err := sim.NewEngine([]*config.Pack{lp.Pack}, secrets)
				if err != nil {
					cr.Findings = append(cr.Findings, DriftFinding{
						Kind:    "structural_error",
						Path:    "/",
						Message: fmt.Sprintf("simulator initialization failed: %v", err),
					})
				} else {
					for i, r := range lp.Pack.Routes {
						if !strings.EqualFold(r.Method, http.MethodGet) {
							continue
						}
						if r.Op != "static" && r.Op != "select" {
							continue
						}
						probePath := materializeRoutePath(fullRoutePath(lp.Pack, r.Path))
						status, hdrs, body, err := eng.Probe(lp.Pack.Name, http.MethodGet, probePath, nil, nil)
						if err != nil {
							cr.Findings = append(cr.Findings, DriftFinding{
								Kind:    "structural_error",
								Path:    fmt.Sprintf("/routes/%d", i),
								Message: fmt.Sprintf("simulated probe %s failed: %v", probePath, err),
							})
							continue
						}
						// If a single-row select with synthetic :param returned 404, skip response_schema
						// unless the path had no dynamic parameters.
						if status == http.StatusNotFound && strings.Contains(r.Path, ":") {
							continue
						}
						trimmed := strings.TrimSpace(string(body))
						if trimmed == "" {
							continue
						}
						ct := normalizeMediaType(hdrs.Get("Content-Type"))
						if ct == "" || ct == "application/json" || strings.HasSuffix(ct, "+json") {
							var decoded any
							if err := json.Unmarshal(body, &decoded); err != nil {
								cr.Findings = append(cr.Findings, DriftFinding{
									Kind:    "structural_error",
									Path:    fmt.Sprintf("/routes/%d/response", i),
									Message: fmt.Sprintf("simulated response for %s is invalid JSON: %v", r.Path, err),
								})
								continue
							}
							if len(r.ResponseSchema) > 0 {
								schemaFindings := ValidateJSONSchema("$", r.ResponseSchema, decoded)
								cr.Findings = append(cr.Findings, schemaFindings...)
							}
						}
					}
					_ = eng.Close()
				}
			}
		}

		cr.DurationMS = time.Since(cStart).Milliseconds()
		if len(cr.Findings) > 0 {
			hasSchema := false
			for _, f := range cr.Findings {
				if f.Kind == "schema_violation" {
					hasSchema = true
					break
				}
			}
			if hasSchema {
				cr.Status = "drift"
				rep.Drifted++
			} else {
				cr.Status = "error"
				rep.Errors++
			}
			rep.OK = false
		} else {
			rep.Passed++
		}
		rep.Checks = append(rep.Checks, cr)
	}

	_ = packList
	rep.Total = len(rep.Checks)
	rep.DurationMS = time.Since(start).Milliseconds()
	return rep, nil
}

type resolvedProbe struct {
	spec           config.ProbeSpec
	responseSchema map[string]any
}

// RunLive executes all configured read-only live probes (from rig.jsonc probes[]
// and pack route probe blocks) and compares live responses against simulated
// pack responses or expect_shape without ever printing secret headers or raw PII.
func RunLive(ctx context.Context, opts Options) (*Report, error) {
	start := time.Now()
	lookupEnv := opts.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}

	packList := make([]*config.Pack, 0, len(opts.Packs))
	routeSchemas := make(map[string]map[string]any)
	var probes []resolvedProbe

	for _, lp := range opts.Packs {
		if lp.Pack == nil {
			continue
		}
		packList = append(packList, lp.Pack)
		for _, r := range lp.Pack.Routes {
			fp := fullRoutePath(lp.Pack, r.Path)
			if len(r.ResponseSchema) > 0 {
				routeSchemas[lp.Pack.Name+":"+fp] = r.ResponseSchema
			}
			if r.Probe != nil {
				ps := *r.Probe
				if ps.Pack == "" {
					ps.Pack = lp.Pack.Name
				}
				if ps.Route == "" {
					ps.Route = fp
				}
				if ps.Name == "" {
					ps.Name = ps.Pack + " " + ps.Route
				}
				probes = append(probes, resolvedProbe{spec: ps, responseSchema: r.ResponseSchema})
			}
		}
	}

	if opts.Config != nil {
		for i, ps := range opts.Config.Probes {
			if ps.Name == "" {
				if ps.Pack != "" && ps.Route != "" {
					ps.Name = ps.Pack + " " + ps.Route
				} else {
					ps.Name = fmt.Sprintf("probe[%d]", i)
				}
			}
			var schema map[string]any
			if ps.Pack != "" && ps.Route != "" {
				schema = routeSchemas[ps.Pack+":"+ps.Route]
			}
			probes = append(probes, resolvedProbe{spec: ps, responseSchema: schema})
		}
	}

	var secrets map[string]string
	if opts.Config != nil && opts.Config.Sim != nil {
		secrets = opts.Config.Sim.Secrets
	}
	var eng *sim.Engine
	if len(packList) > 0 {
		var err error
		eng, err = sim.NewEngine(packList, secrets)
		if err != nil {
			return nil, fmt.Errorf("init simulator for live probe comparison: %w", err)
		}
		defer eng.Close()
	}

	rep := &Report{
		Mode:   "live",
		OK:     true,
		Checks: make([]CheckResult, 0, len(probes)),
	}

	for _, rp := range probes {
		cr := runSingleLiveProbe(ctx, client, eng, lookupEnv, rp)
		switch cr.Status {
		case "ok":
			rep.Passed++
		case "drift":
			rep.Drifted++
			rep.OK = false
		default:
			rep.Errors++
			rep.OK = false
		}
		rep.Checks = append(rep.Checks, cr)
	}

	rep.Total = len(rep.Checks)
	rep.DurationMS = time.Since(start).Milliseconds()
	return rep, nil
}

func runSingleLiveProbe(ctx context.Context, client *http.Client, eng *sim.Engine, lookupEnv func(string) (string, bool), rp resolvedProbe) CheckResult {
	cStart := time.Now()
	ps := rp.spec
	cr := CheckResult{
		Name:   ps.Name,
		Pack:   ps.Pack,
		Route:  ps.Route,
		Mode:   "live",
		Status: "ok",
	}

	method := strings.ToUpper(strings.TrimSpace(ps.Method))
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet {
		cr.Status = "error"
		cr.Findings = append(cr.Findings, DriftFinding{
			Kind:    "structural_error",
			Message: fmt.Sprintf("probe method %q rejected: live probes are strictly read-only (GET only)", method),
		})
		cr.DurationMS = time.Since(cStart).Milliseconds()
		return cr
	}

	// Expand ${ENV_VAR} in URL and headers without ever logging expanded values.
	expandedURL, missingVar := expandEnvString(ps.URL, lookupEnv)
	if missingVar != "" {
		cr.Status = "error"
		cr.Findings = append(cr.Findings, DriftFinding{
			Kind:    "request_error",
			Message: fmt.Sprintf("missing environment variable %q referenced in probe URL", missingVar),
		})
		cr.DurationMS = time.Since(cStart).Milliseconds()
		return cr
	}

	expandedHeaders := make(map[string]string, len(ps.Headers))
	for k, v := range ps.Headers {
		ev, missing := expandEnvString(v, lookupEnv)
		if missing != "" {
			cr.Status = "error"
			cr.Findings = append(cr.Findings, DriftFinding{
				Kind:    "request_error",
				Message: fmt.Sprintf("missing environment variable %q referenced in header %q", missing, k),
			})
			cr.DurationMS = time.Since(cStart).Milliseconds()
			return cr
		}
		expandedHeaders[k] = ev
	}

	// Build expected baseline from simulator pack route and/or expect_shape.
	var (
		hasExpectedShape bool
		expectedShape    any
		expectedStatus   = strings.ToLower(strings.TrimSpace(ps.ExpectStatusClass))
		expectedCT       string
	)
	if ps.Pack != "" && ps.Route != "" {
		if eng == nil {
			cr.Status = "error"
			cr.Findings = append(cr.Findings, DriftFinding{
				Kind:    "structural_error",
				Message: fmt.Sprintf("no simulator packs loaded to compare against %s %s", ps.Pack, ps.Route),
			})
			cr.DurationMS = time.Since(cStart).Milliseconds()
			return cr
		}
		simStatus, simHdrs, simBody, err := eng.Probe(ps.Pack, http.MethodGet, ps.Route, nil, nil)
		if err != nil {
			cr.Status = "error"
			cr.Findings = append(cr.Findings, DriftFinding{
				Kind:    "structural_error",
				Message: fmt.Sprintf("simulator probe %s %s failed: %v", ps.Pack, ps.Route, err),
			})
			cr.DurationMS = time.Since(cStart).Milliseconds()
			return cr
		}
		if expectedStatus == "" {
			expectedStatus = statusClass(simStatus)
		}
		expectedCT = normalizeMediaType(simHdrs.Get("Content-Type"))
		if len(strings.TrimSpace(string(simBody))) > 0 {
			if err := json.Unmarshal(simBody, &expectedShape); err == nil {
				hasExpectedShape = true
			}
		}
	}
	if ps.ExpectShape != nil {
		expectedShape = ps.ExpectShape
		hasExpectedShape = true
	}
	if expectedStatus == "" {
		expectedStatus = "2xx"
	}

	reqCtx := ctx
	var cancel context.CancelFunc
	if ps.TimeoutMS > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, time.Duration(ps.TimeoutMS)*time.Millisecond)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, expandedURL, nil)
	if err != nil {
		cr.Status = "error"
		cr.Findings = append(cr.Findings, DriftFinding{
			Kind:    "request_error",
			Message: fmt.Sprintf("invalid probe request URL: %s", redactURLInError(err, expandedURL)),
		})
		cr.DurationMS = time.Since(cStart).Milliseconds()
		return cr
	}
	for k, v := range expandedHeaders {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		cr.Status = "error"
		cr.Findings = append(cr.Findings, DriftFinding{
			Kind:    "request_error",
			Message: fmt.Sprintf("live probe request failed: %s", redactURLInError(err, expandedURL)),
		})
		cr.DurationMS = time.Since(cStart).Milliseconds()
		return cr
	}
	defer resp.Body.Close()

	liveBody, err := io.ReadAll(io.LimitReader(resp.Body, maxLiveBodyBytes))
	if err != nil {
		cr.Status = "error"
		cr.Findings = append(cr.Findings, DriftFinding{
			Kind:    "request_error",
			Message: fmt.Sprintf("read live response body failed: %v", err),
		})
		cr.DurationMS = time.Since(cStart).Milliseconds()
		return cr
	}

	liveClass := statusClass(resp.StatusCode)
	liveCT := normalizeMediaType(resp.Header.Get("Content-Type"))
	cr.StatusClass = liveClass
	cr.ContentType = liveCT

	if liveClass != expectedStatus {
		cr.Findings = append(cr.Findings, DriftFinding{
			Kind:     "status_class_mismatch",
			Path:     "$status",
			Expected: expectedStatus,
			Actual:   liveClass,
			Message:  fmt.Sprintf("HTTP status class drifted: expected %s, got %s", expectedStatus, liveClass),
		})
	}

	if expectedCT != "" && liveCT != "" && !strings.EqualFold(expectedCT, liveCT) {
		cr.Findings = append(cr.Findings, DriftFinding{
			Kind:     "content_type_mismatch",
			Path:     "$content_type",
			Expected: expectedCT,
			Actual:   liveCT,
			Message:  fmt.Sprintf("Content-Type drifted: expected %s, got %s", expectedCT, liveCT),
		})
	}

	if hasExpectedShape || len(rp.responseSchema) > 0 {
		var liveVal any
		if err := json.Unmarshal(liveBody, &liveVal); err != nil {
			cr.Findings = append(cr.Findings, DriftFinding{
				Kind:     "type_mismatch",
				Path:     "$",
				Expected: "json",
				Actual:   "non-json",
				Message:  "live response body is not valid JSON",
			})
		} else {
			if hasExpectedShape {
				cr.Findings = append(cr.Findings, CompareShapes("$", expectedShape, liveVal)...)
			}
			if len(rp.responseSchema) > 0 {
				cr.Findings = append(cr.Findings, ValidateJSONSchema("$", rp.responseSchema, liveVal)...)
			}
		}
	}

	if len(cr.Findings) > 0 {
		cr.Status = "drift"
	}
	cr.DurationMS = time.Since(cStart).Milliseconds()
	return cr
}

// CompareShapes recursively compares JSON key-shapes and value types between
// expected (simulated) and actual (live) decoded JSON values. It ONLY reports
// paths and JSON types — never raw values or PII.
func CompareShapes(path string, expected, actual any) []DriftFinding {
	expType := jsonType(expected)
	actType := jsonType(actual)

	if expType != actType {
		return []DriftFinding{{
			Kind:     "type_mismatch",
			Path:     path,
			Expected: expType,
			Actual:   actType,
			Message:  fmt.Sprintf("%s: expected type %s, got %s", path, expType, actType),
		}}
	}

	switch expType {
	case "object":
		expObj := expected.(map[string]any)
		actObj := actual.(map[string]any)
		var findings []DriftFinding

		expKeys := sortedKeys(expObj)
		actKeys := sortedKeys(actObj)

		for _, k := range expKeys {
			childPath := path + "." + k
			av, ok := actObj[k]
			if !ok {
				findings = append(findings, DriftFinding{
					Kind:     "missing_key",
					Path:     childPath,
					Expected: jsonType(expObj[k]),
					Actual:   "absent",
					Message:  fmt.Sprintf("%s: missing key in live response (expected %s)", childPath, jsonType(expObj[k])),
				})
				continue
			}
			findings = append(findings, CompareShapes(childPath, expObj[k], av)...)
		}
		for _, k := range actKeys {
			if _, ok := expObj[k]; !ok {
				childPath := path + "." + k
				findings = append(findings, DriftFinding{
					Kind:     "added_key",
					Path:     childPath,
					Expected: "absent",
					Actual:   jsonType(actObj[k]),
					Message:  fmt.Sprintf("%s: unexpected key added in live response (type %s)", childPath, jsonType(actObj[k])),
				})
			}
		}
		return findings

	case "array":
		expArr := expected.([]any)
		actArr := actual.([]any)
		if len(expArr) > 0 && len(actArr) > 0 {
			return CompareShapes(path+"[]", expArr[0], actArr[0])
		}
		return nil

	default:
		return nil
	}
}

// ValidateJSONSchema validates a decoded JSON value against a lightweight subset
// of JSON Schema (type, required, properties, items) without printing raw values.
func ValidateJSONSchema(path string, schema map[string]any, val any) []DriftFinding {
	if len(schema) == 0 {
		return nil
	}
	var findings []DriftFinding
	actType := jsonType(val)

	if wantType, ok := schema["type"].(string); ok && wantType != "" {
		if !schemaTypeMatches(wantType, val, actType) {
			findings = append(findings, DriftFinding{
				Kind:     "schema_violation",
				Path:     path,
				Expected: wantType,
				Actual:   actType,
				Message:  fmt.Sprintf("%s: schema expects type %s, got %s", path, wantType, actType),
			})
			return findings
		}
	}

	if obj, ok := val.(map[string]any); ok {
		if reqRaw, ok := schema["required"].([]any); ok {
			for _, r := range reqRaw {
				if key, ok := r.(string); ok {
					if _, exists := obj[key]; !exists {
						findings = append(findings, DriftFinding{
							Kind:     "schema_violation",
							Path:     path + "." + key,
							Expected: "present",
							Actual:   "absent",
							Message:  fmt.Sprintf("%s.%s: required property missing", path, key),
						})
					}
				}
			}
		}
		if props, ok := schema["properties"].(map[string]any); ok {
			for _, k := range sortedKeys(props) {
				subSchema, ok := props[k].(map[string]any)
				if !ok {
					continue
				}
				if v, exists := obj[k]; exists {
					findings = append(findings, ValidateJSONSchema(path+"."+k, subSchema, v)...)
				}
			}
		}
	}

	if arr, ok := val.([]any); ok {
		if itemSchema, ok := schema["items"].(map[string]any); ok {
			for i, elem := range arr {
				findings = append(findings, ValidateJSONSchema(fmt.Sprintf("%s[%d]", path, i), itemSchema, elem)...)
			}
		}
	}

	return findings
}

func schemaTypeMatches(want string, val any, actual string) bool {
	if want == actual {
		return true
	}
	if want == "integer" && actual == "number" {
		if f, ok := val.(float64); ok && f == float64(int64(f)) {
			return true
		}
	}
	return false
}

func jsonType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case float64, int, int64, json.Number:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return fmt.Sprintf("%T", v)
	}
}

func statusClass(code int) string {
	if code < 100 || code > 599 {
		return "unknown"
	}
	return fmt.Sprintf("%dxx", code/100)
}

func normalizeMediaType(ct string) string {
	ct = strings.TrimSpace(ct)
	if ct == "" {
		return ""
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		if semi := strings.IndexByte(ct, ';'); semi >= 0 {
			return strings.ToLower(strings.TrimSpace(ct[:semi]))
		}
		return strings.ToLower(ct)
	}
	return strings.ToLower(mt)
}

func expandEnvString(s string, lookup func(string) (string, bool)) (string, string) {
	var missing string
	out := reEnvVar.ReplaceAllStringFunc(s, func(match string) string {
		if missing != "" {
			return match
		}
		sub := reEnvVar.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		val, ok := lookup(sub[1])
		if !ok || val == "" {
			missing = sub[1]
			return match
		}
		return val
	})
	return out, missing
}

// redactURLInError strips query parameters and userinfo from any URL echoed inside an error.
func redactURLInError(err error, rawURL string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if rawURL != "" {
		safeURL := rawURL
		if u, perr := url.Parse(rawURL); perr == nil {
			u.User = nil
			u.RawQuery = ""
			safeURL = u.String()
		}
		msg = strings.ReplaceAll(msg, rawURL, safeURL)
	}
	return msg
}

func fullRoutePath(p *config.Pack, routePath string) string {
	if p.BasePath != "" && !strings.HasPrefix(routePath, p.BasePath) {
		return strings.TrimRight(p.BasePath, "/") + "/" + strings.TrimLeft(routePath, "/")
	}
	return routePath
}

func materializeRoutePath(p string) string {
	parts := strings.Split(p, "/")
	for i, seg := range parts {
		if strings.HasPrefix(seg, ":") {
			parts[i] = "probe_sample"
		}
	}
	return strings.Join(parts, "/")
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
