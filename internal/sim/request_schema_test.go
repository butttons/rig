package sim

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/butttons/rig/internal/config"
)

func TestStrictRequestSchemaEnforcement(t *testing.T) {
	pack := &config.Pack{
		Name: "orders",
		Routes: []config.RouteSpec{
			{
				Method: "POST",
				Path:   "/v1/orders",
				Op:     "static",
				Status: http.StatusCreated,
				RequestSchema: map[string]any{
					"type":     "object",
					"required": []any{"customer_id", "amount", "items"},
					"properties": map[string]any{
						"customer_id": map[string]any{"type": "string"},
						"amount":      map[string]any{"type": "integer"},
						"items": map[string]any{
							"type": "array",
							"items": map[string]any{
								"type":     "object",
								"required": []any{"sku", "qty"},
								"properties": map[string]any{
									"sku": map[string]any{"type": "string"},
									"qty": map[string]any{"type": "integer"},
								},
							},
						},
					},
				},
				Response: map[string]any{"id": "ord_1", "status": "created"},
			},
		},
	}

	eng, err := NewEngine([]*config.Pack{pack}, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	// 1. Valid request succeeds with 201.
	t.Run("valid", func(t *testing.T) {
		body := []byte(`{"customer_id":"cus_1","amount":500,"items":[{"sku":"A1","qty":2}]}`)
		code, _, respBody, err := eng.Probe("orders", http.MethodPost, "/v1/orders", body, nil)
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if code != http.StatusCreated {
			t.Fatalf("expected 201, got %d (%s)", code, string(respBody))
		}
	})

	// 2. Missing required field returns 422 with rig_request_schema_violation.
	t.Run("missing_required", func(t *testing.T) {
		body := []byte(`{"customer_id":"cus_1","items":[]}`)
		code, _, respBody, err := eng.Probe("orders", http.MethodPost, "/v1/orders", body, nil)
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422, got %d (%s)", code, string(respBody))
		}
		var env map[string]any
		if err := json.Unmarshal(respBody, &env); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if env["error"] != "rig_request_schema_violation" || env["pack"] != "orders" || env["route"] != "POST /v1/orders" {
			t.Fatalf("unexpected error envelope: %+v", env)
		}
		violations, ok := env["violations"].([]any)
		if !ok || len(violations) != 1 {
			t.Fatalf("expected 1 violation, got %+v", env["violations"])
		}
	})

	// 3. Wrong nested type returns 422.
	t.Run("wrong_nested_type", func(t *testing.T) {
		body := []byte(`{"customer_id":"cus_1","amount":500,"items":[{"sku":"A1","qty":"two"}]}`)
		code, _, respBody, err := eng.Probe("orders", http.MethodPost, "/v1/orders", body, nil)
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422, got %d (%s)", code, string(respBody))
		}
		var env map[string]any
		if err := json.Unmarshal(respBody, &env); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if env["error"] != "rig_request_schema_violation" {
			t.Fatalf("expected rig_request_schema_violation, got %+v", env)
		}
	})

	// 4. Invalid JSON body returns 422.
	t.Run("invalid_json", func(t *testing.T) {
		code, _, respBody, err := eng.Probe("orders", http.MethodPost, "/v1/orders", []byte(`{not-json`), nil)
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422, got %d (%s)", code, string(respBody))
		}
	})

	// 5. Oversized request body (>10 MiB) returns 413 Request Entity Too Large.
	t.Run("oversized_body_413", func(t *testing.T) {
		huge := bytes.Repeat([]byte("a"), maxSimBodyBytes+1)
		code, _, respBody, err := eng.Probe("orders", http.MethodPost, "/v1/orders", huge, nil)
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if code != http.StatusRequestEntityTooLarge {
			t.Fatalf("expected 413, got %d (%s)", code, string(respBody))
		}
	})
}

func TestFormURLEncodedRequestSchemaValidation(t *testing.T) {
	pack := &config.Pack{
		Name: "stripe",
		Routes: []config.RouteSpec{
			{
				Method: "POST",
				Path:   "/v1/customers",
				Op:     "static",
				Status: http.StatusCreated,
				RequestSchema: map[string]any{
					"type":     "object",
					"required": []any{"email"},
					"properties": map[string]any{
						"email": map[string]any{"type": "string"},
						"name":  map[string]any{"type": "string"},
						"tags": map[string]any{
							"type":  "array",
							"items": map[string]any{"type": "string"},
						},
					},
				},
				Response: map[string]any{"id": "cus_1"},
			},
		},
	}

	eng, err := NewEngine([]*config.Pack{pack}, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	headers := map[string]string{"Content-Type": "application/x-www-form-urlencoded; charset=utf-8"}

	t.Run("valid_single_and_multi_value", func(t *testing.T) {
		body := []byte("email=alice%40example.com&name=Alice+Smith&tags=vip&tags=beta")
		code, _, respBody, err := eng.Probe("stripe", http.MethodPost, "/v1/customers", body, headers)
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if code != http.StatusCreated {
			t.Fatalf("expected 201, got %d (%s)", code, string(respBody))
		}
	})

	t.Run("missing_required_field", func(t *testing.T) {
		body := []byte("name=Alice")
		code, _, respBody, err := eng.Probe("stripe", http.MethodPost, "/v1/customers", body, headers)
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422, got %d (%s)", code, string(respBody))
		}
		var env map[string]any
		if err := json.Unmarshal(respBody, &env); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if env["error"] != "rig_request_schema_violation" {
			t.Fatalf("expected rig_request_schema_violation, got %+v", env)
		}
	})

	t.Run("wrong_type_multi_value_for_string", func(t *testing.T) {
		body := []byte("email=a%40example.com&email=b%40example.com")
		code, _, respBody, err := eng.Probe("stripe", http.MethodPost, "/v1/customers", body, headers)
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422, got %d (%s)", code, string(respBody))
		}
	})

	t.Run("malformed_percent_encoding", func(t *testing.T) {
		body := []byte("email=%ZZ")
		code, _, respBody, err := eng.Probe("stripe", http.MethodPost, "/v1/customers", body, headers)
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422, got %d (%s)", code, string(respBody))
		}
		var env map[string]any
		if err := json.Unmarshal(respBody, &env); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if env["error"] != "rig_request_schema_violation" {
			t.Fatalf("expected rig_request_schema_violation, got %+v", env)
		}
	})
}
