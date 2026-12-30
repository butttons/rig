package probe

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/butttons/rig/internal/config"
	"github.com/butttons/rig/internal/sim"
	"github.com/butttons/rig/packs"
)

const (
	maxSpecBytes     = 16 << 20 // 16 MiB safety cap
	maxExpandedNodes = 4096     // prevent exponential $ref DAG expansion
)

var specMethodOrder = []string{"GET", "POST", "PUT", "PATCH", "DELETE"}

// SyncResult summarizes a `rig pack sync --from-openapi` generation run.
type SyncResult struct {
	PackName   string `json:"pack"`
	SpecPath   string `json:"spec_path"`
	SpecSource string `json:"spec_source"`
	SHA256     string `json:"sha256"`
	OutPath    string `json:"out_path"`
	Routes     int    `json:"routes"`
}

// RunSpec validates all configured packs that declare `spec.source` against
// their local OpenAPI 3.0 / 3.1 JSON contract (100% offline/deterministic).
func RunSpec(opts Options) (*Report, error) {
	start := time.Now()
	rep := &Report{
		Mode:   "spec",
		OK:     true,
		Checks: make([]CheckResult, 0, len(opts.Packs)),
	}

	var secrets map[string]string
	if opts.Config != nil && opts.Config.Sim != nil {
		secrets = opts.Config.Sim.Secrets
	}

	for _, lp := range opts.Packs {
		if lp.Pack == nil || lp.Pack.Spec == nil || strings.TrimSpace(lp.Pack.Spec.Source) == "" {
			continue
		}
		cStart := time.Now()
		cr := CheckResult{
			Name:   lp.Pack.Name,
			Pack:   lp.Pack.Name,
			Mode:   "spec",
			Status: "ok",
		}
		findings := checkPackSpec(lp, opts.BaseDir, secrets)
		cr.Findings = append(cr.Findings, findings...)
		cr.DurationMS = time.Since(cStart).Milliseconds()

		if len(cr.Findings) > 0 {
			if hasDriftFinding(cr.Findings) {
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

	rep.Total = len(rep.Checks)
	rep.DurationMS = time.Since(start).Milliseconds()
	return rep, nil
}

func checkPackSpec(lp packs.LoadedPack, baseDir string, secrets map[string]string) []DriftFinding {
	p := lp.Pack
	if p == nil || p.Spec == nil {
		return nil
	}
	src := strings.TrimSpace(p.Spec.Source)
	if src == "" {
		return nil
	}
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		return []DriftFinding{{
			Kind:    "request_error",
			Path:    "/spec/source",
			Message: "remote OpenAPI spec URLs are not fetched offline; download the spec locally and point spec.source to a local file",
		}}
	}

	specPath, err := resolveSpecPath(src, lp.Source, baseDir)
	if err != nil {
		return []DriftFinding{{
			Kind:    "request_error",
			Path:    "/spec/source",
			Message: err.Error(),
		}}
	}

	raw, err := readBoundedRegularFile(specPath)
	if err != nil {
		return []DriftFinding{{
			Kind:    "request_error",
			Path:    "/spec/source",
			Message: fmt.Sprintf("read OpenAPI spec %q: %v", src, err),
		}}
	}

	var findings []DriftFinding

	// 1. Verify SHA-256 digest if declared.
	sum := sha256.Sum256(raw)
	actualSHA := hex.EncodeToString(sum[:])
	if wantSHA := strings.ToLower(strings.TrimSpace(p.Spec.SHA256)); wantSHA != "" && actualSHA != wantSHA {
		findings = append(findings, DriftFinding{
			Kind:     "spec_hash_mismatch",
			Path:     "/spec/sha256",
			Expected: wantSHA,
			Actual:   actualSHA,
			Message:  fmt.Sprintf("spec SHA-256 mismatch: expected %s, got %s", wantSHA, actualSHA),
		})
	}

	// 2. Parse OpenAPI JSON document.
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		findings = append(findings, DriftFinding{
			Kind:    "structural_error",
			Path:    "/spec/source",
			Message: fmt.Sprintf("invalid OpenAPI JSON in %q: %v", src, err),
		})
		return findings
	}
	pathsObj, ok := doc["paths"].(map[string]any)
	if !ok {
		findings = append(findings, DriftFinding{
			Kind:    "structural_error",
			Path:    "/spec/source",
			Message: fmt.Sprintf("OpenAPI spec %q is missing top-level \"paths\" object", src),
		})
		return findings
	}

	// 3. Spin up an isolated in-memory simulator engine for route execution.
	eng, engErr := sim.NewEngine([]*config.Pack{p}, secrets)
	if engErr != nil {
		findings = append(findings, DriftFinding{
			Kind:    "structural_error",
			Path:    "/",
			Message: fmt.Sprintf("simulator initialization failed: %v", engErr),
		})
		return findings
	}
	defer eng.Close()

	// 4. Validate every route in the pack against the OpenAPI spec.
	for i, r := range p.Routes {
		method := strings.ToUpper(strings.TrimSpace(r.Method))
		fullPath := fullRoutePath(p, r.Path)
		opObj, matched := matchOpenAPIOperation(pathsObj, method, fullPath)
		if !matched {
			findings = append(findings, DriftFinding{
				Kind:    "missing_in_spec",
				Path:    fmt.Sprintf("/routes/%d", i),
				Message: fmt.Sprintf("%s %s not found in OpenAPI spec", method, fullPath),
			})
			continue
		}

		// Extract resolved OpenAPI requestBody JSON schema (if any).
		specReqSchema, reqRefErr := extractRequestSchema(doc, opObj)
		if reqRefErr != nil {
			findings = append(findings, DriftFinding{
				Kind:    "schema_violation",
				Path:    fmt.Sprintf("%s %s requestBody", method, fullPath),
				Message: reqRefErr.Error(),
			})
		}

		// Compare pack request_schema compatibility against OpenAPI requestBody schema.
		if len(specReqSchema) > 0 && len(r.RequestSchema) > 0 {
			reqPathPrefix := fmt.Sprintf("%s %s request_schema", method, fullPath)
			findings = append(findings, compareRequestSchemas(reqPathPrefix, specReqSchema, r.RequestSchema)...)
		}

		// Skip SSE routes for JSON response body validation.
		if r.Op == "sse" {
			continue
		}

		// Prepare request body for mutating methods so required_fields / request_schema
		// and {{body.*}} templates succeed during in-memory probing.
		var reqBody []byte
		if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
			var synthSource map[string]any
			if len(r.RequestSchema) > 0 {
				synthSource = r.RequestSchema
			} else if len(specReqSchema) > 0 {
				synthSource = specReqSchema
			}
			if len(synthSource) > 0 {
				ex := SynthesizeExample(synthSource)
				if b, err := json.Marshal(ex); err == nil {
					reqBody = b
				}
			} else {
				reqBody = []byte("{}")
			}
		}

		probePath := materializeRoutePath(fullPath)
		status, hdrs, body, err := eng.Probe(p.Name, method, probePath, reqBody, nil)
		if err != nil {
			findings = append(findings, DriftFinding{
				Kind:    "structural_error",
				Path:    fmt.Sprintf("/routes/%d", i),
				Message: fmt.Sprintf("simulated probe %s %s failed: %v", method, probePath, err),
			})
			continue
		}
		// Only skip 404 on parameterized DB-backed routes with no matching seed row.
		if status == http.StatusNotFound && strings.Contains(r.Path, ":") &&
			(r.Op == "select" || r.Op == "update" || r.Op == "delete") {
			continue
		}
		if status < 200 || status >= 300 {
			findings = append(findings, DriftFinding{
				Kind:     "status_class_mismatch",
				Path:     fmt.Sprintf("%s %s", method, fullPath),
				Expected: "2xx",
				Actual:   statusClass(status),
				Message:  fmt.Sprintf("%s %s returned HTTP %d during spec probe", method, fullPath, status),
			})
			continue
		}

		// Select the OpenAPI response schema matching the actual returned status code.
		specRespSchema, respRefErr := extractResponseSchemaForStatus(doc, opObj, status)
		if respRefErr != nil {
			findings = append(findings, DriftFinding{
				Kind:    "schema_violation",
				Path:    fmt.Sprintf("%s %s responses.%d", method, fullPath, status),
				Message: respRefErr.Error(),
			})
			continue
		}
		if len(specRespSchema) == 0 {
			continue
		}

		trimmed := strings.TrimSpace(string(body))
		if trimmed == "" {
			continue
		}
		ct := normalizeMediaType(hdrs.Get("Content-Type"))
		if ct != "" && ct != "application/json" && !strings.HasSuffix(ct, "+json") {
			continue
		}

		var decoded any
		if err := json.Unmarshal(body, &decoded); err != nil {
			findings = append(findings, DriftFinding{
				Kind:    "type_mismatch",
				Path:    fmt.Sprintf("%s %s $", method, fullPath),
				Message: fmt.Sprintf("%s %s simulated response is not valid JSON: %v", method, fullPath, err),
			})
			continue
		}

		violations := config.ValidateJSONSchema("$", specRespSchema, decoded)
		for _, v := range violations {
			findings = append(findings, DriftFinding{
				Kind:     v.Kind,
				Path:     fmt.Sprintf("%s %s %s", method, fullPath, v.Path),
				Expected: v.Expected,
				Actual:   v.Actual,
				Message:  fmt.Sprintf("%s %s: %s", method, fullPath, v.Message),
			})
		}
	}

	return findings
}

func compareRequestSchemas(prefix string, specSchema, packSchema map[string]any) []DriftFinding {
	var findings []DriftFinding

	specReq := config.ExtractRequired(specSchema)
	packReqSet := map[string]bool{}
	for _, k := range config.ExtractRequired(packSchema) {
		packReqSet[k] = true
	}
	packProps, _ := packSchema["properties"].(map[string]any)

	for _, key := range specReq {
		if !packReqSet[key] {
			findings = append(findings, DriftFinding{
				Kind:     "missing_key",
				Path:     prefix + "." + key,
				Expected: "required",
				Actual:   "optional_or_absent",
				Message:  fmt.Sprintf("%s.%s: required in OpenAPI requestBody but not required in pack request_schema", prefix, key),
			})
		}
	}

	specProps, _ := specSchema["properties"].(map[string]any)
	for _, k := range sortedKeys(specProps) {
		sp, ok := specProps[k].(map[string]any)
		if !ok {
			continue
		}
		pp, ok := packProps[k].(map[string]any)
		if !ok {
			continue
		}
		sType := firstSchemaType(sp)
		pType := firstSchemaType(pp)
		if sType != "" && pType != "" && sType != pType {
			if (sType == "number" && pType == "integer") || (sType == "integer" && pType == "number") {
				continue
			}
			findings = append(findings, DriftFinding{
				Kind:     "type_mismatch",
				Path:     prefix + "." + k,
				Expected: sType,
				Actual:   pType,
				Message:  fmt.Sprintf("%s.%s: OpenAPI requestBody expects type %s, pack request_schema declares %s", prefix, k, sType, pType),
			})
		}
	}

	return findings
}

func readBoundedRegularFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing to follow symlink %q", path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("spec path %q is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxSpecBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSpecBytes {
		return nil, fmt.Errorf("spec file %q exceeds maximum size of %d bytes", path, maxSpecBytes)
	}
	return data, nil
}

func resolveSpecPath(src, packSource, baseDir string) (string, error) {
	if filepath.IsAbs(src) {
		return "", fmt.Errorf("spec.source %q must be a relative path within the pack or config directory", src)
	}

	var roots []string
	var realRoots []string
	addRoot := func(dir string) {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return
		}
		roots = append(roots, abs)
		if realDir, err := filepath.EvalSymlinks(abs); err == nil {
			realRoots = append(realRoots, realDir)
		} else {
			realRoots = append(realRoots, abs)
		}
	}
	if packSource != "" && !strings.HasPrefix(packSource, "embedded://") {
		addRoot(filepath.Dir(packSource))
	}
	if baseDir != "" {
		addRoot(baseDir)
	}

	var tried []string
	escaped := false
	for _, root := range roots {
		cand := filepath.Clean(filepath.Join(root, src))
		tried = append(tried, cand)
		// Lexical containment check against allowed roots before touching disk.
		withinLex := false
		for _, r := range roots {
			if isWithinDir(r, cand) {
				withinLex = true
				break
			}
		}
		if !withinLex {
			escaped = true
			continue
		}
		info, err := os.Lstat(cand)
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("refusing to follow symlink %q", src)
		}
		realCand, err := filepath.EvalSymlinks(cand)
		if err != nil {
			return "", fmt.Errorf("resolve OpenAPI spec path %q: %w", src, err)
		}
		withinReal := false
		for _, rr := range realRoots {
			if isWithinDir(rr, realCand) {
				withinReal = true
				break
			}
		}
		if !withinReal {
			return "", fmt.Errorf("spec.source %q escapes pack/config directory via symlink", src)
		}
		return realCand, nil
	}

	if escaped {
		return "", fmt.Errorf("spec.source %q escapes pack/config directory", src)
	}
	return "", fmt.Errorf("OpenAPI spec file %q not found (tried: %s)", src, strings.Join(tried, ", "))
}

func isWithinDir(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func matchOpenAPIOperation(pathsObj map[string]any, method, fullPath string) (map[string]any, bool) {
	mKey := strings.ToLower(method)
	normCand := normalizePathPattern(fullPath)
	for specPath, itemRaw := range pathsObj {
		if normalizePathPattern(specPath) != normCand {
			continue
		}
		item, ok := itemRaw.(map[string]any)
		if !ok {
			continue
		}
		if op, ok := item[mKey].(map[string]any); ok {
			return op, true
		}
	}
	return nil, false
}

func normalizePathPattern(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "/" {
		return "/"
	}
	p = strings.TrimSuffix(p, "/")
	parts := strings.Split(p, "/")
	for i, seg := range parts {
		if strings.HasPrefix(seg, ":") || (strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}")) {
			parts[i] = "{}"
		}
	}
	return strings.Join(parts, "/")
}

func extractRequestSchema(doc, op map[string]any) (map[string]any, error) {
	rb, ok := op["requestBody"].(map[string]any)
	if !ok {
		return nil, nil
	}
	if ref, ok := rb["$ref"].(string); ok && ref != "" {
		resolved, err := resolveRef(doc, ref)
		if err != nil {
			return nil, err
		}
		rb = resolved
	}
	schema := extractJSONContentSchema(rb)
	if len(schema) == 0 {
		return nil, nil
	}
	return resolveSchema(doc, schema, map[string]bool{})
}

func extractResponseSchemaForStatus(doc, op map[string]any, status int) (map[string]any, error) {
	resps, ok := op["responses"].(map[string]any)
	if !ok {
		return nil, nil
	}
	keys := []string{strconv.Itoa(status), "2XX", "2xx", "default"}
	for _, k := range keys {
		respObj, ok := resps[k].(map[string]any)
		if !ok {
			continue
		}
		if ref, ok := respObj["$ref"].(string); ok && ref != "" {
			resolved, err := resolveRef(doc, ref)
			if err != nil {
				return nil, err
			}
			respObj = resolved
		}
		schema := extractJSONContentSchema(respObj)
		if len(schema) == 0 {
			return nil, nil
		}
		return resolveSchema(doc, schema, map[string]bool{})
	}
	return nil, nil
}

func extractFirst2xxResponse(doc, op map[string]any) (int, map[string]any, error) {
	resps, ok := op["responses"].(map[string]any)
	if !ok {
		return http.StatusOK, nil, nil
	}
	var codes []string
	for k := range resps {
		if len(k) == 3 && k[0] == '2' && k[1] >= '0' && k[1] <= '9' && k[2] >= '0' && k[2] <= '9' {
			codes = append(codes, k)
		}
	}
	sort.Strings(codes)
	for _, codeStr := range codes {
		respObj, ok := resps[codeStr].(map[string]any)
		if !ok {
			continue
		}
		if ref, ok := respObj["$ref"].(string); ok && ref != "" {
			resolved, err := resolveRef(doc, ref)
			if err != nil {
				return 0, nil, err
			}
			respObj = resolved
		}
		statusCode := http.StatusOK
		if n, err := strconv.Atoi(codeStr); err == nil {
			statusCode = n
		}
		if schema := extractJSONContentSchema(respObj); len(schema) > 0 {
			resolved, err := resolveSchema(doc, schema, map[string]bool{})
			if err != nil {
				return 0, nil, err
			}
			return statusCode, resolved, nil
		}
	}
	if len(codes) > 0 {
		if n, err := strconv.Atoi(codes[0]); err == nil {
			return n, nil, nil
		}
	}
	// Fallback to 2XX / 2xx / default when no explicit 3-digit 2xx response is declared.
	for _, key := range []string{"2XX", "2xx", "default"} {
		respObj, ok := resps[key].(map[string]any)
		if !ok {
			continue
		}
		if ref, ok := respObj["$ref"].(string); ok && ref != "" {
			resolved, err := resolveRef(doc, ref)
			if err != nil {
				return 0, nil, err
			}
			respObj = resolved
		}
		if schema := extractJSONContentSchema(respObj); len(schema) > 0 {
			resolved, err := resolveSchema(doc, schema, map[string]bool{})
			if err != nil {
				return 0, nil, err
			}
			return http.StatusOK, resolved, nil
		}
	}
	return http.StatusOK, nil, nil
}

func extractJSONContentSchema(container map[string]any) map[string]any {
	content, ok := container["content"].(map[string]any)
	if !ok {
		return nil
	}
	if jsonMedia, ok := content["application/json"].(map[string]any); ok {
		if schema, ok := jsonMedia["schema"].(map[string]any); ok {
			return schema
		}
	}
	// Fallback to any *+json media type in sorted order.
	for _, mt := range sortedKeys(content) {
		if strings.HasSuffix(strings.ToLower(mt), "+json") {
			if media, ok := content[mt].(map[string]any); ok {
				if schema, ok := media["schema"].(map[string]any); ok {
					return schema
				}
			}
		}
	}
	return nil
}

func resolveRef(doc map[string]any, ref string) (map[string]any, error) {
	if !strings.HasPrefix(ref, "#/") {
		return nil, fmt.Errorf("external $ref %q is not supported offline", ref)
	}
	parts := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
	var cur any = doc
	for _, seg := range parts {
		seg = strings.ReplaceAll(seg, "~1", "/")
		seg = strings.ReplaceAll(seg, "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("unresolved $ref %q", ref)
		}
		cur, ok = m[seg]
		if !ok {
			return nil, fmt.Errorf("unresolved $ref %q", ref)
		}
	}
	out, ok := cur.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("$ref %q does not point to a JSON object", ref)
	}
	return out, nil
}

func resolveSchema(doc, raw map[string]any, visited map[string]bool) (map[string]any, error) {
	budget := maxExpandedNodes
	return resolveSchemaBudget(doc, raw, visited, &budget)
}

func resolveSchemaBudget(doc, raw map[string]any, visited map[string]bool, budget *int) (map[string]any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	*budget--
	if *budget < 0 {
		return nil, fmt.Errorf("OpenAPI schema expansion exceeded maximum node budget (%d)", maxExpandedNodes)
	}
	if ref, ok := raw["$ref"].(string); ok && ref != "" {
		if visited[ref] {
			return map[string]any{}, nil
		}
		target, err := resolveRef(doc, ref)
		if err != nil {
			return nil, err
		}
		next := make(map[string]bool, len(visited)+1)
		for k, v := range visited {
			next[k] = v
		}
		next[ref] = true
		return resolveSchemaBudget(doc, target, next, budget)
	}

	out := make(map[string]any, len(raw))
	for k, v := range raw {
		switch k {
		case "properties":
			if pm, ok := v.(map[string]any); ok {
				resolvedProps := make(map[string]any, len(pm))
				for pk, pv := range pm {
					if ps, ok := pv.(map[string]any); ok {
						rs, err := resolveSchemaBudget(doc, ps, visited, budget)
						if err != nil {
							return nil, err
						}
						resolvedProps[pk] = rs
					} else {
						resolvedProps[pk] = pv
					}
				}
				out[k] = resolvedProps
			}
		case "items":
			if im, ok := v.(map[string]any); ok {
				rs, err := resolveSchemaBudget(doc, im, visited, budget)
				if err != nil {
					return nil, err
				}
				out[k] = rs
			} else {
				out[k] = v
			}
		case "allOf", "oneOf", "anyOf":
			if arr, ok := v.([]any); ok {
				resolvedArr := make([]any, 0, len(arr))
				for _, elem := range arr {
					if em, ok := elem.(map[string]any); ok {
						rs, err := resolveSchemaBudget(doc, em, visited, budget)
						if err != nil {
							return nil, err
						}
						resolvedArr = append(resolvedArr, rs)
					}
				}
				out[k] = resolvedArr
			}
		default:
			out[k] = v
		}
	}
	return out, nil
}

// SynthesizeExample produces a deterministic, minimal valid JSON value matching
// the given resolved JSON Schema / OpenAPI 3.0 & 3.1 schema.
func SynthesizeExample(schema map[string]any) any {
	if len(schema) == 0 {
		return map[string]any{}
	}

	if ex, ok := schema["example"]; ok {
		if len(config.ValidateJSONSchema("$", schema, ex)) == 0 {
			return ex
		}
	}
	if def, ok := schema["default"]; ok {
		if len(config.ValidateJSONSchema("$", schema, def)) == 0 {
			return def
		}
	}
	if enumVals, ok := schema["enum"].([]any); ok && len(enumVals) > 0 {
		return enumVals[0]
	}

	// Merge parent properties/required with allOf/oneOf/anyOf branches.
	if allOf, ok := schema["allOf"].([]any); ok && len(allOf) > 0 {
		merged := map[string]any{}
		for _, sub := range allOf {
			if sm, ok := sub.(map[string]any); ok {
				if val, ok := SynthesizeExample(sm).(map[string]any); ok {
					for k, v := range val {
						merged[k] = v
					}
				}
			}
		}
		parentObj := synthesizeObjectFields(schema)
		for k, v := range parentObj {
			if _, exists := merged[k]; !exists {
				merged[k] = v
			}
		}
		return merged
	}
	if oneOf, ok := schema["oneOf"].([]any); ok && len(oneOf) > 0 {
		parentObj := synthesizeObjectFields(schema)
		var fallback any
		for i, sub := range oneOf {
			sm, ok := sub.(map[string]any)
			if !ok {
				continue
			}
			cand := mergeParentFields(SynthesizeExample(sm), parentObj)
			if i == 0 || fallback == nil {
				fallback = cand
			}
			if len(config.ValidateJSONSchema("$", schema, cand)) == 0 {
				return cand
			}
		}
		return fallback
	}
	if anyOf, ok := schema["anyOf"].([]any); ok && len(anyOf) > 0 {
		parentObj := synthesizeObjectFields(schema)
		var fallback any
		for i, sub := range anyOf {
			sm, ok := sub.(map[string]any)
			if !ok {
				continue
			}
			cand := mergeParentFields(SynthesizeExample(sm), parentObj)
			if i == 0 || fallback == nil {
				fallback = cand
			}
			if len(config.ValidateJSONSchema("$", schema, cand)) == 0 {
				return cand
			}
		}
		return fallback
	}

	typ := firstSchemaType(schema)
	if typ == "" {
		if _, hasProps := schema["properties"]; hasProps {
			typ = "object"
		} else if _, hasItems := schema["items"]; hasItems {
			typ = "array"
		} else {
			return map[string]any{}
		}
	}

	switch typ {
	case "object":
		return synthesizeObjectFields(schema)

	case "array":
		if itemSchema, ok := schema["items"].(map[string]any); ok {
			return []any{SynthesizeExample(itemSchema)}
		}
		return []any{}

	case "string":
		format, _ := schema["format"].(string)
		switch format {
		case "date-time":
			return "2026-01-01T00:00:00Z"
		case "date":
			return "2026-01-01"
		case "email":
			return "user@example.com"
		case "uuid":
			return "00000000-0000-0000-0000-000000000000"
		case "uri", "url":
			return "https://example.com"
		default:
			return "string"
		}

	case "integer", "number":
		return 0

	case "boolean":
		return false

	case "null":
		return nil

	default:
		return "string"
	}
}

func mergeParentFields(branch any, parentObj map[string]any) any {
	if cm, ok := branch.(map[string]any); ok {
		out := make(map[string]any, len(cm)+len(parentObj))
		for k, v := range cm {
			out[k] = v
		}
		for k, v := range parentObj {
			if _, exists := out[k]; !exists {
				out[k] = v
			}
		}
		return out
	}
	if len(parentObj) > 0 {
		return parentObj
	}
	return branch
}

func synthesizeObjectFields(schema map[string]any) map[string]any {
	obj := map[string]any{}
	props, _ := schema["properties"].(map[string]any)
	req := config.ExtractRequired(schema)
	if len(req) > 0 {
		for _, k := range req {
			if ps, ok := props[k].(map[string]any); ok {
				obj[k] = SynthesizeExample(ps)
			} else {
				obj[k] = "string"
			}
		}
	} else {
		for _, k := range sortedKeys(props) {
			if ps, ok := props[k].(map[string]any); ok {
				obj[k] = SynthesizeExample(ps)
			}
		}
	}
	return obj
}

func firstSchemaType(schema map[string]any) string {
	switch t := schema["type"].(type) {
	case string:
		return t
	case []string:
		for _, s := range t {
			if s != "null" {
				return s
			}
		}
		if len(t) > 0 {
			return t[0]
		}
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok && s != "null" {
				return s
			}
		}
		if len(t) > 0 {
			if s, ok := t[0].(string); ok {
				return s
			}
		}
	}
	return ""
}

// SyncPackOptions configures SyncPack.
type SyncPackOptions struct {
	SpecPath  string
	PackName  string
	OutPath   string
	BasePath  string
	ConfigDir string
}

// SyncPackFromOpenAPI reads a local OpenAPI 3.0 / 3.1 JSON spec, computes its
// SHA-256 digest, and atomically writes a valid, zero-drift .jsonc simulator pack.
func SyncPackFromOpenAPI(specPath, packName, outPath, basePath string) (*SyncResult, error) {
	return SyncPack(SyncPackOptions{
		SpecPath: specPath,
		PackName: packName,
		OutPath:  outPath,
		BasePath: basePath,
	})
}

// SyncPack reads a local OpenAPI 3.0 / 3.1 JSON spec, verifies spec.source
// containment with the exact same resolveSpecPath logic used by `rig probe --spec`,
// and atomically writes a valid, zero-drift .jsonc simulator pack.
func SyncPack(opts SyncPackOptions) (*SyncResult, error) {
	specPath, packName, outPath, basePath := opts.SpecPath, opts.PackName, opts.OutPath, opts.BasePath
	raw, err := readBoundedRegularFile(specPath)
	if err != nil {
		return nil, fmt.Errorf("read OpenAPI spec %q: %w", specPath, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse OpenAPI JSON %q: %w", specPath, err)
	}
	pathsObj, ok := doc["paths"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("OpenAPI spec %q missing top-level \"paths\" object", specPath)
	}

	sum := sha256.Sum256(raw)
	sha := hex.EncodeToString(sum[:])

	// Compute relative spec.source and verify containment with resolveSpecPath
	// (100% parity with `rig probe --spec`).
	absSpec, err := filepath.Abs(specPath)
	if err != nil {
		absSpec = specPath
	}
	absOut, err := filepath.Abs(outPath)
	if err != nil {
		absOut = outPath
	}
	outDir := filepath.Dir(absOut)
	configDir := strings.TrimSpace(opts.ConfigDir)
	if configDir == "" {
		configDir = discoverConfigDir(outDir)
	}
	if configDir != "" {
		if absCfg, err := filepath.Abs(configDir); err == nil {
			configDir = absCfg
		}
	}

	realSpec := absSpec
	if rs, err := filepath.EvalSymlinks(absSpec); err == nil {
		realSpec = rs
	}
	realOutDir := outDir
	if ro, err := filepath.EvalSymlinks(outDir); err == nil {
		realOutDir = ro
	}

	relSource := ""
	if isWithinDir(realOutDir, realSpec) {
		if r, err := filepath.Rel(outDir, absSpec); err == nil {
			relSource = filepath.ToSlash(r)
		}
	} else if configDir != "" {
		realCfgDir := configDir
		if rc, err := filepath.EvalSymlinks(configDir); err == nil {
			realCfgDir = rc
		}
		if isWithinDir(realCfgDir, realSpec) {
			if r, err := filepath.Rel(configDir, absSpec); err == nil {
				relSource = filepath.ToSlash(r)
			}
		}
	}
	if relSource == "" {
		// Fall back to relative path from outDir for error reporting, then verify via resolveSpecPath.
		if r, err := filepath.Rel(outDir, absSpec); err == nil {
			relSource = filepath.ToSlash(r)
		} else {
			relSource = specPath
		}
	}
	resolvedPath, err := resolveSpecPath(relSource, absOut, configDir)
	if err != nil {
		return nil, fmt.Errorf("OpenAPI spec %q is outside the pack/config directory: %w", specPath, err)
	}
	if resolvedPath != realSpec {
		return nil, fmt.Errorf("spec.source %q resolves to a different file (%q) than %q (shadowed file mismatch)", relSource, resolvedPath, realSpec)
	}

	desc := fmt.Sprintf("Generated from OpenAPI spec %s", filepath.Base(specPath))
	if info, ok := doc["info"].(map[string]any); ok {
		if title, ok := info["title"].(string); ok && strings.TrimSpace(title) != "" {
			desc = strings.TrimSpace(title)
			if ver, ok := info["version"].(string); ok && strings.TrimSpace(ver) != "" {
				desc += " " + strings.TrimSpace(ver)
			}
		}
	}

	pack := &config.Pack{
		Name:        packName,
		Description: desc,
		BasePath:    basePath,
		Spec: &config.PackSpec{
			Source: relSource,
			SHA256: sha,
		},
	}

	normBase := strings.TrimRight(basePath, "/")
	for _, specPathKey := range sortedKeys(pathsObj) {
		item, ok := pathsObj[specPathKey].(map[string]any)
		if !ok {
			continue
		}
		routePath := convertOpenAPIPath(specPathKey)
		if normBase != "" {
			if routePath != normBase && !strings.HasPrefix(routePath, normBase+"/") {
				return nil, fmt.Errorf("OpenAPI path %q does not start with --base-path %q (omit --base-path or split into separate packs)", specPathKey, normBase)
			}
			trimmed := strings.TrimPrefix(routePath, normBase)
			if trimmed == "" {
				trimmed = "/"
			}
			routePath = trimmed
		}
		for _, method := range specMethodOrder {
			op, ok := item[strings.ToLower(method)].(map[string]any)
			if !ok {
				continue
			}
			reqSchema, err := extractRequestSchema(doc, op)
			if err != nil {
				return nil, fmt.Errorf("%s %s requestBody: %w", method, specPathKey, err)
			}
			status, respSchema, err := extractFirst2xxResponse(doc, op)
			if err != nil {
				return nil, fmt.Errorf("%s %s response: %w", method, specPathKey, err)
			}
			var respBody any
			if len(respSchema) > 0 {
				respBody = SynthesizeExample(respSchema)
			} else if status != http.StatusNoContent {
				respBody = map[string]any{}
			}
			pack.Routes = append(pack.Routes, config.RouteSpec{
				Method:         method,
				Path:           routePath,
				Op:             "static",
				Status:         status,
				RequestSchema:  reqSchema,
				ResponseSchema: respSchema,
				Response:       respBody,
			})
		}
	}

	if errs := config.ValidatePack(outPath, pack); len(errs) > 0 {
		return nil, fmt.Errorf("generated pack validation failed: %s", errs[0].Error())
	}

	if err := os.MkdirAll(filepath.Dir(absOut), 0o755); err != nil {
		return nil, fmt.Errorf("create output directory: %w", err)
	}
	encoded, err := json.MarshalIndent(pack, "", "  ")
	if err != nil {
		return nil, err
	}
	header := fmt.Sprintf("// Generated by rig pack sync from %s\n", relSource)
	content := append([]byte(header), append(encoded, '\n')...)
	if err := writeFileAtomic(absOut, content, 0o644); err != nil {
		return nil, fmt.Errorf("write pack %q: %w", outPath, err)
	}

	return &SyncResult{
		PackName:   packName,
		SpecPath:   specPath,
		SpecSource: relSource,
		SHA256:     sha,
		OutPath:    outPath,
		Routes:     len(pack.Routes),
	}, nil
}

func discoverConfigDir(startDir string) string {
	dir := filepath.Clean(startDir)
	for {
		if _, err := os.Stat(filepath.Join(dir, "rig.jsonc")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return filepath.Dir(startDir)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".rig-pack-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func convertOpenAPIPath(p string) string {
	parts := strings.Split(p, "/")
	for i, seg := range parts {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") && len(seg) > 2 {
			parts[i] = ":" + seg[1:len(seg)-1]
		}
	}
	return strings.Join(parts, "/")
}

func hasDriftFinding(findings []DriftFinding) bool {
	for _, f := range findings {
		switch f.Kind {
		case "schema_violation", "missing_key", "added_key", "type_mismatch", "missing_in_spec", "spec_hash_mismatch", "status_class_mismatch", "content_type_mismatch":
			return true
		}
	}
	return false
}
