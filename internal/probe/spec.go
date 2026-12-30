package probe

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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

	raw, err := os.ReadFile(specPath)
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
		opObj, matched := matchOpenAPIOperation(pathsObj, method, fullPath, r.Path, p.BasePath)
		if !matched {
			findings = append(findings, DriftFinding{
				Kind:    "missing_in_spec",
				Path:    fmt.Sprintf("/routes/%d", i),
				Message: fmt.Sprintf("%s %s not found in OpenAPI spec", method, fullPath),
			})
			continue
		}

		// Extract resolved OpenAPI requestBody JSON schema (if any).
		specReqSchema := extractRequestSchema(doc, opObj)

		// Compare pack request_schema compatibility against OpenAPI requestBody schema.
		if len(specReqSchema) > 0 && len(r.RequestSchema) > 0 {
			reqPathPrefix := fmt.Sprintf("%s %s request_schema", method, fullPath)
			findings = append(findings, compareRequestSchemas(reqPathPrefix, specReqSchema, r.RequestSchema)...)
		}

		// Skip SSE routes for JSON response body validation.
		if r.Op == "sse" {
			continue
		}

		// Extract resolved OpenAPI 2xx application/json response schema (if any).
		_, specRespSchema := extractFirst2xxResponse(doc, opObj)
		if len(specRespSchema) == 0 {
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
		if status == http.StatusNotFound && strings.Contains(r.Path, ":") {
			continue
		}
		if status >= 400 {
			findings = append(findings, DriftFinding{
				Kind:     "status_class_mismatch",
				Path:     fmt.Sprintf("%s %s", method, fullPath),
				Expected: "2xx",
				Actual:   statusClass(status),
				Message:  fmt.Sprintf("%s %s returned HTTP %d during spec probe", method, fullPath, status),
			})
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

func resolveSpecPath(src, packSource, baseDir string) (string, error) {
	if filepath.IsAbs(src) {
		if _, err := os.Stat(src); err == nil {
			return src, nil
		}
		return "", fmt.Errorf("OpenAPI spec file not found: %q", src)
	}

	var tried []string
	if packSource != "" && !strings.HasPrefix(packSource, "embedded://") {
		cand := filepath.Join(filepath.Dir(packSource), src)
		tried = append(tried, cand)
		if _, err := os.Stat(cand); err == nil {
			return cand, nil
		}
	}
	if baseDir != "" {
		cand := filepath.Join(baseDir, src)
		tried = append(tried, cand)
		if _, err := os.Stat(cand); err == nil {
			return cand, nil
		}
	}
	if _, err := os.Stat(src); err == nil {
		return src, nil
	}
	return "", fmt.Errorf("OpenAPI spec file %q not found (tried: %s)", src, strings.Join(tried, ", "))
}

func matchOpenAPIOperation(pathsObj map[string]any, method, fullPath, rawRoutePath, basePath string) (map[string]any, bool) {
	mKey := strings.ToLower(method)
	candidates := []string{fullPath}
	if basePath != "" && rawRoutePath != fullPath {
		candidates = append(candidates, rawRoutePath)
	}

	for _, cand := range candidates {
		normCand := normalizePathPattern(cand)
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

func extractRequestSchema(doc, op map[string]any) map[string]any {
	rb, ok := op["requestBody"].(map[string]any)
	if !ok {
		return nil
	}
	if ref, ok := rb["$ref"].(string); ok && ref != "" {
		if resolved, ok := resolveRef(doc, ref); ok {
			rb = resolved
		}
	}
	schema := extractJSONContentSchema(rb)
	if len(schema) == 0 {
		return nil
	}
	return resolveSchema(doc, schema, map[string]bool{})
}

func extractFirst2xxResponse(doc, op map[string]any) (int, map[string]any) {
	resps, ok := op["responses"].(map[string]any)
	if !ok {
		return http.StatusOK, nil
	}
	var codes []string
	for k := range resps {
		if len(k) == 3 && k[0] == '2' {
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
			if resolved, ok := resolveRef(doc, ref); ok {
				respObj = resolved
			}
		}
		statusCode := http.StatusOK
		if n, err := strconv.Atoi(codeStr); err == nil {
			statusCode = n
		}
		if schema := extractJSONContentSchema(respObj); len(schema) > 0 {
			return statusCode, resolveSchema(doc, schema, map[string]bool{})
		}
	}
	if len(codes) > 0 {
		if n, err := strconv.Atoi(codes[0]); err == nil {
			return n, nil
		}
	}
	return http.StatusOK, nil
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

func resolveRef(doc map[string]any, ref string) (map[string]any, bool) {
	if !strings.HasPrefix(ref, "#/") {
		return nil, false
	}
	parts := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
	var cur any = doc
	for _, seg := range parts {
		seg = strings.ReplaceAll(seg, "~1", "/")
		seg = strings.ReplaceAll(seg, "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = m[seg]
		if !ok {
			return nil, false
		}
	}
	out, ok := cur.(map[string]any)
	return out, ok
}

func resolveSchema(doc, raw map[string]any, visited map[string]bool) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	if ref, ok := raw["$ref"].(string); ok && ref != "" {
		if visited[ref] {
			return map[string]any{}
		}
		target, ok := resolveRef(doc, ref)
		if !ok {
			return map[string]any{}
		}
		next := make(map[string]bool, len(visited)+1)
		for k, v := range visited {
			next[k] = v
		}
		next[ref] = true
		return resolveSchema(doc, target, next)
	}

	out := make(map[string]any, len(raw))
	for k, v := range raw {
		switch k {
		case "properties":
			if pm, ok := v.(map[string]any); ok {
				resolvedProps := make(map[string]any, len(pm))
				for pk, pv := range pm {
					if ps, ok := pv.(map[string]any); ok {
						resolvedProps[pk] = resolveSchema(doc, ps, visited)
					} else {
						resolvedProps[pk] = pv
					}
				}
				out[k] = resolvedProps
			}
		case "items":
			if im, ok := v.(map[string]any); ok {
				out[k] = resolveSchema(doc, im, visited)
			} else {
				out[k] = v
			}
		case "allOf", "oneOf", "anyOf":
			if arr, ok := v.([]any); ok {
				resolvedArr := make([]any, 0, len(arr))
				for _, elem := range arr {
					if em, ok := elem.(map[string]any); ok {
						resolvedArr = append(resolvedArr, resolveSchema(doc, em, visited))
					}
				}
				out[k] = resolvedArr
			}
		default:
			out[k] = v
		}
	}
	return out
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
		if len(merged) > 0 {
			return merged
		}
	}
	if oneOf, ok := schema["oneOf"].([]any); ok && len(oneOf) > 0 {
		if sm, ok := oneOf[0].(map[string]any); ok {
			return SynthesizeExample(sm)
		}
	}
	if anyOf, ok := schema["anyOf"].([]any); ok && len(anyOf) > 0 {
		if sm, ok := anyOf[0].(map[string]any); ok {
			return SynthesizeExample(sm)
		}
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

// SyncPackFromOpenAPI reads a local OpenAPI 3.0 / 3.1 JSON spec, computes its
// SHA-256 digest, and writes a valid, zero-drift .jsonc simulator pack.
func SyncPackFromOpenAPI(specPath, packName, outPath, basePath string) (*SyncResult, error) {
	raw, err := os.ReadFile(specPath)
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

	// Compute relative spec.source path from outPath's directory.
	absSpec, err := filepath.Abs(specPath)
	if err != nil {
		absSpec = specPath
	}
	absOut, err := filepath.Abs(outPath)
	if err != nil {
		absOut = outPath
	}
	relSource, err := filepath.Rel(filepath.Dir(absOut), absSpec)
	if err != nil {
		relSource = specPath
	}
	relSource = filepath.ToSlash(relSource)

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

	for _, specPathKey := range sortedKeys(pathsObj) {
		item, ok := pathsObj[specPathKey].(map[string]any)
		if !ok {
			continue
		}
		routePath := convertOpenAPIPath(specPathKey)
		if basePath != "" && strings.HasPrefix(routePath, basePath) {
			trimmed := strings.TrimPrefix(routePath, strings.TrimRight(basePath, "/"))
			if !strings.HasPrefix(trimmed, "/") {
				trimmed = "/" + trimmed
			}
			routePath = trimmed
		}
		for _, method := range specMethodOrder {
			op, ok := item[strings.ToLower(method)].(map[string]any)
			if !ok {
				continue
			}
			reqSchema := extractRequestSchema(doc, op)
			status, respSchema := extractFirst2xxResponse(doc, op)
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
	if err := os.WriteFile(absOut, append([]byte(header), append(encoded, '\n')...), 0o644); err != nil {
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
