package config

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// SchemaViolation describes a single JSON Schema validation failure without
// leaking raw payload values or PII.
type SchemaViolation struct {
	Kind     string `json:"kind"` // missing_key | type_mismatch | schema_violation
	Path     string `json:"path"`
	Expected string `json:"expected,omitempty"`
	Actual   string `json:"actual,omitempty"`
	Message  string `json:"message"`
}

// ValidateJSONSchema validates a decoded JSON value against a practical subset
// of JSON Schema / OpenAPI 3.0 & 3.1 (type, type arrays, nullable, enum,
// required, properties, items, oneOf, anyOf, allOf).
// It reports ONLY JSON paths, types, and schema constraints — never raw values.
func ValidateJSONSchema(path string, schema map[string]any, val any) []SchemaViolation {
	if len(schema) == 0 {
		return nil
	}
	var out []SchemaViolation

	// OpenAPI 3.0 nullable: true
	if nullable, ok := schema["nullable"].(bool); ok && nullable && val == nil {
		return nil
	}

	// allOf: value must satisfy every subschema.
	if allOf, ok := schema["allOf"].([]any); ok && len(allOf) > 0 {
		for _, sub := range allOf {
			if subMap, ok := sub.(map[string]any); ok {
				out = append(out, ValidateJSONSchema(path, subMap, val)...)
			}
		}
	}

	// oneOf: value must satisfy EXACTLY ONE subschema.
	if oneOf, ok := schema["oneOf"].([]any); ok && len(oneOf) > 0 {
		matches := countMatchingSubschemas(path, oneOf, val)
		if matches != 1 {
			msg := fmt.Sprintf("%s: value of type %s does not match any oneOf branch", path, JSONType(val))
			if matches > 1 {
				msg = fmt.Sprintf("%s: value of type %s matches %d oneOf branches (expected exactly 1)", path, JSONType(val), matches)
			}
			out = append(out, SchemaViolation{
				Kind:     "schema_violation",
				Path:     path,
				Expected: "oneOf",
				Actual:   JSONType(val),
				Message:  msg,
			})
			return out
		}
	}

	// anyOf: value must satisfy at least one subschema.
	if anyOf, ok := schema["anyOf"].([]any); ok && len(anyOf) > 0 {
		if countMatchingSubschemas(path, anyOf, val) == 0 {
			out = append(out, SchemaViolation{
				Kind:     "schema_violation",
				Path:     path,
				Expected: "anyOf",
				Actual:   JSONType(val),
				Message:  fmt.Sprintf("%s: value of type %s does not match any anyOf branch", path, JSONType(val)),
			})
			return out
		}
	}

	// enum: value must equal one of the allowed enum values (without printing raw value).
	if enumVals, ok := schema["enum"].([]any); ok && len(enumVals) > 0 {
		matched := false
		for _, ev := range enumVals {
			if jsonEqual(ev, val) {
				matched = true
				break
			}
		}
		if !matched {
			out = append(out, SchemaViolation{
				Kind:     "schema_violation",
				Path:     path,
				Expected: "enum",
				Actual:   JSONType(val),
				Message:  fmt.Sprintf("%s: value does not match allowed enum values", path),
			})
		}
	}

	// type: string (OpenAPI 3.0) or []any of strings (OpenAPI 3.1).
	actType := JSONType(val)
	if rawType, hasType := schema["type"]; hasType && rawType != nil {
		if wantTypes := extractSchemaTypes(rawType); len(wantTypes) > 0 {
			matched := false
			for _, wt := range wantTypes {
				if schemaTypeMatches(wt, val, actType) {
					matched = true
					break
				}
			}
			if !matched {
				want := strings.Join(wantTypes, "|")
				out = append(out, SchemaViolation{
					Kind:     "type_mismatch",
					Path:     path,
					Expected: want,
					Actual:   actType,
					Message:  fmt.Sprintf("%s: expected type %s, got %s", path, want, actType),
				})
				return out
			}
		}
	}

	// Object required, properties, and additionalProperties: false checks.
	if obj, ok := val.(map[string]any); ok {
		for _, key := range ExtractRequired(schema) {
			if _, exists := obj[key]; !exists {
				out = append(out, SchemaViolation{
					Kind:     "missing_key",
					Path:     path + "." + key,
					Expected: "present",
					Actual:   "absent",
					Message:  fmt.Sprintf("%s.%s: required property missing", path, key),
				})
			}
		}
		props, _ := schema["properties"].(map[string]any)
		if len(props) > 0 {
			keys := make([]string, 0, len(props))
			for k := range props {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				subSchema, ok := props[k].(map[string]any)
				if !ok {
					continue
				}
				if v, exists := obj[k]; exists {
					out = append(out, ValidateJSONSchema(path+"."+k, subSchema, v)...)
				}
			}
		}
		if addProps, ok := schema["additionalProperties"].(bool); ok && !addProps {
			extraKeys := make([]string, 0)
			for k := range obj {
				if _, allowed := props[k]; !allowed {
					extraKeys = append(extraKeys, k)
				}
			}
			sort.Strings(extraKeys)
			for _, k := range extraKeys {
				out = append(out, SchemaViolation{
					Kind:     "schema_violation",
					Path:     path + "." + k,
					Expected: "absent",
					Actual:   JSONType(obj[k]),
					Message:  fmt.Sprintf("%s.%s: additional property is not allowed", path, k),
				})
			}
		}
	}

	// Array items check.
	if arr, ok := val.([]any); ok {
		if itemSchema, ok := schema["items"].(map[string]any); ok {
			for i, elem := range arr {
				out = append(out, ValidateJSONSchema(fmt.Sprintf("%s[%d]", path, i), itemSchema, elem)...)
			}
		}
	}

	return out
}

// ExtractRequired extracts string property names from a JSON Schema "required" field.
func ExtractRequired(schema map[string]any) []string {
	if schema == nil {
		return nil
	}
	switch r := schema["required"].(type) {
	case []string:
		out := make([]string, len(r))
		copy(out, r)
		return out
	case []any:
		out := make([]string, 0, len(r))
		for _, item := range r {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// JSONType returns the JSON Schema primitive type name for a decoded Go value.
func JSONType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case float64, float32, int, int64, int32, uint, uint64, json.Number:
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

func extractSchemaTypes(raw any) []string {
	switch t := raw.(type) {
	case string:
		if strings.TrimSpace(t) == "" {
			return nil
		}
		return []string{t}
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func schemaTypeMatches(want string, val any, actual string) bool {
	if want == actual {
		return true
	}
	if want == "integer" && actual == "number" {
		switch n := val.(type) {
		case float64:
			return n == float64(int64(n))
		case json.Number:
			if _, err := n.Int64(); err == nil {
				return true
			}
		case int, int64, int32, uint, uint64:
			return true
		}
	}
	return false
}

// SchemaAllowsNull reports whether schema explicitly permits JSON null.
func SchemaAllowsNull(schema map[string]any) bool {
	if len(schema) == 0 {
		return false
	}
	if nullable, ok := schema["nullable"].(bool); ok && nullable {
		return true
	}
	for _, t := range extractSchemaTypes(schema["type"]) {
		if t == "null" {
			return true
		}
	}
	if enumVals, ok := schema["enum"].([]any); ok {
		for _, ev := range enumVals {
			if ev == nil {
				return true
			}
		}
	}
	for _, key := range []string{"oneOf", "anyOf", "allOf"} {
		if branches, ok := schema[key].([]any); ok {
			for _, b := range branches {
				if bm, ok := b.(map[string]any); ok && SchemaAllowsNull(bm) {
					return true
				}
			}
		}
	}
	return false
}

func countMatchingSubschemas(path string, branches []any, val any) int {
	matches := 0
	for _, b := range branches {
		subMap, ok := b.(map[string]any)
		if !ok {
			continue
		}
		if len(ValidateJSONSchema(path, subMap, val)) == 0 {
			matches++
		}
	}
	return matches
}

func jsonEqual(a, b any) bool {
	// Normalize numbers so int(1) == float64(1).
	na, _ := json.Marshal(a)
	nb, _ := json.Marshal(b)
	if len(na) > 0 && len(nb) > 0 && string(na) == string(nb) {
		return true
	}
	return reflect.DeepEqual(a, b)
}
