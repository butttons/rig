package probe

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/butttons/rig/internal/config"
	"github.com/butttons/rig/packs"
)

const sampleOpenAPI31 = `{
  "openapi": "3.1.0",
  "info": {
    "title": "Sample Widgets API",
    "version": "1.0.0"
  },
  "paths": {
    "/v1/widgets": {
      "get": {
        "responses": {
          "200": {
            "$ref": "#/components/responses/WidgetListResponse"
          }
        }
      },
      "post": {
        "requestBody": {
          "required": true,
          "content": {
            "application/json": {
              "schema": {
                "$ref": "#/components/schemas/CreateWidgetRequest"
              }
            }
          }
        },
        "responses": {
          "201": {
            "description": "Created",
            "content": {
              "application/json": {
                "schema": {
                  "$ref": "#/components/schemas/Widget"
                }
              }
            }
          }
        }
      }
    },
    "/v1/widgets/{widgetId}": {
      "get": {
        "responses": {
          "200": {
            "description": "Single widget",
            "content": {
              "application/json": {
                "schema": {
                  "$ref": "#/components/schemas/Widget"
                }
              }
            }
          }
        }
      },
      "delete": {
        "responses": {
          "200": {
            "description": "Deleted",
            "content": {
              "application/json": {
                "schema": {
                  "type": "object",
                  "required": ["deleted", "id"],
                  "properties": {
                    "deleted": { "type": "boolean" },
                    "id": { "type": "string" }
                  }
                }
              }
            }
          }
        }
      }
    }
  },
  "components": {
    "responses": {
      "WidgetListResponse": {
        "description": "List of widgets",
        "content": {
          "application/json": {
            "schema": {
              "type": "object",
              "required": ["data"],
              "properties": {
                "data": {
                  "type": "array",
                  "items": {
                    "$ref": "#/components/schemas/Widget"
                  }
                }
              }
            }
          }
        }
      }
    },
    "schemas": {
      "Widget": {
        "type": "object",
        "required": ["id", "name", "count", "status", "meta"],
        "properties": {
          "id": { "type": "string", "format": "uuid" },
          "name": { "type": "string" },
          "count": { "type": "integer" },
          "note": { "type": ["string", "null"] },
          "status": { "type": "string", "enum": ["active", "archived"] },
          "meta": {
            "type": "object",
            "required": ["owner"],
            "properties": {
              "owner": { "type": "string", "format": "email" },
              "tags": {
                "type": "array",
                "items": { "type": "string" }
              }
            }
          }
        }
      },
      "CreateWidgetRequest": {
        "type": "object",
        "required": ["name", "count"],
        "properties": {
          "name": { "type": "string" },
          "count": { "type": "integer" },
          "meta": {
            "type": "object",
            "properties": {
              "owner": { "type": "string" }
            }
          }
        }
      }
    }
  }
}`

func writeTempSpec(t *testing.T, dir, name, content string) (string, string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write spec: %v", err)
	}
	sum := sha256.Sum256([]byte(content))
	return p, hex.EncodeToString(sum[:])
}

func TestSyncPackFromOpenAPIRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	specPath, wantSHA := writeTempSpec(t, tmp, "openapi.json", sampleOpenAPI31)
	outPath := filepath.Join(tmp, "packs", "widgets.jsonc")

	res, err := SyncPackFromOpenAPI(specPath, "widgets", outPath, "")
	if err != nil {
		t.Fatalf("SyncPackFromOpenAPI: %v", err)
	}
	if res.SHA256 != wantSHA {
		t.Fatalf("sha256 mismatch: got %s, want %s", res.SHA256, wantSHA)
	}
	if res.Routes != 4 {
		t.Fatalf("expected 4 routes (GET/POST /v1/widgets, GET/DELETE /v1/widgets/:widgetId), got %d", res.Routes)
	}
	if res.SpecSource != "../openapi.json" {
		t.Fatalf("expected relative spec source ../openapi.json, got %q", res.SpecSource)
	}

	pack, err := config.LoadPack(outPath)
	if err != nil {
		t.Fatalf("LoadPack: %v", err)
	}
	if errs := config.ValidatePack(outPath, pack); len(errs) > 0 {
		t.Fatalf("generated pack failed validation: %v", errs)
	}

	lp := packs.LoadedPack{Pack: pack, Source: outPath}
	rep, err := RunSpec(Options{Packs: []packs.LoadedPack{lp}, BaseDir: tmp})
	if err != nil {
		t.Fatalf("RunSpec: %v", err)
	}
	if !rep.OK || rep.Passed != 1 || rep.Drifted != 0 || rep.Errors != 0 {
		raw, _ := json.MarshalIndent(rep, "", "  ")
		t.Fatalf("expected 0 drift after pack sync, got:\n%s", raw)
	}

	// Verify --offline also runs local spec check automatically and passes.
	offRep, err := RunOffline(Options{Packs: []packs.LoadedPack{lp}, BaseDir: tmp})
	if err != nil {
		t.Fatalf("RunOffline: %v", err)
	}
	if !offRep.OK || offRep.Passed != 1 || offRep.Drifted != 0 {
		raw, _ := json.MarshalIndent(offRep, "", "  ")
		t.Fatalf("expected offline ok with local spec, got:\n%s", raw)
	}
}

func TestRunSpecDriftKinds(t *testing.T) {
	tmp := t.TempDir()
	specPath, validSHA := writeTempSpec(t, tmp, "openapi.json", sampleOpenAPI31)

	findKind := func(rep *Report, want string) bool {
		for _, c := range rep.Checks {
			for _, f := range c.Findings {
				if f.Kind == want {
					return true
				}
			}
		}
		return false
	}

	t.Run("spec_hash_mismatch", func(t *testing.T) {
		p := &config.Pack{
			Name: "widgets",
			Spec: &config.PackSpec{
				Source: specPath,
				SHA256: "0000000000000000000000000000000000000000000000000000000000000000",
			},
			Routes: []config.RouteSpec{
				{
					Method: "GET",
					Path:   "/v1/widgets/:widgetId",
					Op:     "static",
					Status: 200,
					Response: map[string]any{
						"id":     "00000000-0000-0000-0000-000000000000",
						"name":   "ok",
						"count":  1,
						"status": "active",
						"meta":   map[string]any{"owner": "user@example.com"},
					},
				},
			},
		}
		rep, err := RunSpec(Options{Packs: []packs.LoadedPack{{Pack: p, Source: filepath.Join(tmp, "widgets.jsonc")}}})
		if err != nil {
			t.Fatalf("RunSpec: %v", err)
		}
		if rep.OK || rep.Drifted != 1 || !findKind(rep, "spec_hash_mismatch") {
			t.Fatalf("expected spec_hash_mismatch drift, got %+v", rep)
		}
	})

	t.Run("missing_in_spec_and_response_drift", func(t *testing.T) {
		p := &config.Pack{
			Name: "widgets",
			Spec: &config.PackSpec{
				Source: specPath,
				SHA256: validSHA,
			},
			Routes: []config.RouteSpec{
				{
					Method: "GET",
					Path:   "/v1/nonexistent",
					Op:     "static",
					Status: 200,
					Response: map[string]any{
						"ok": true,
					},
				},
				{
					Method: "GET",
					Path:   "/v1/widgets/:widgetId",
					Op:     "static",
					Status: 200,
					Response: map[string]any{
						"id":     12345,       // type_mismatch (expected string)
						"name":   "renamed",   // missing_key: count, meta
						"status": "bad_value", // schema_violation (enum)
					},
				},
				{
					Method: "POST",
					Path:   "/v1/widgets",
					Op:     "static",
					Status: 201,
					RequestSchema: map[string]any{
						"type":     "object",
						"required": []any{"name"}, // missing required field "count" vs OpenAPI
						"properties": map[string]any{
							"name":  map[string]any{"type": "string"},
							"count": map[string]any{"type": "string"}, // type_mismatch vs OpenAPI integer
						},
					},
					Response: map[string]any{
						"id":     "00000000-0000-0000-0000-000000000000",
						"name":   "ok",
						"count":  1,
						"status": "active",
						"meta":   map[string]any{"owner": "user@example.com"},
					},
				},
			},
		}

		rep, err := RunSpec(Options{Packs: []packs.LoadedPack{{Pack: p, Source: filepath.Join(tmp, "widgets.jsonc")}}})
		if err != nil {
			t.Fatalf("RunSpec: %v", err)
		}
		if rep.OK || rep.Drifted != 1 {
			t.Fatalf("expected drift, got %+v", rep)
		}
		for _, want := range []string{"missing_in_spec", "missing_key", "type_mismatch", "schema_violation"} {
			if !findKind(rep, want) {
				raw, _ := json.MarshalIndent(rep, "", "  ")
				t.Fatalf("expected finding kind %q in report:\n%s", want, raw)
			}
		}
	})

	t.Run("remote_spec_not_fetched_offline", func(t *testing.T) {
		p := &config.Pack{
			Name: "remote-demo",
			Spec: &config.PackSpec{Source: "https://api.example.com/openapi.json"},
			Routes: []config.RouteSpec{
				{Method: "GET", Path: "/v1/ping", Op: "static", Status: 200, Response: map[string]any{"ok": true}},
			},
		}
		rep, err := RunSpec(Options{Packs: []packs.LoadedPack{{Pack: p, Source: "remote-demo.jsonc"}}})
		if err != nil {
			t.Fatalf("RunSpec: %v", err)
		}
		if rep.OK || rep.Errors != 1 {
			t.Fatalf("expected offline error for remote spec URL, got %+v", rep)
		}
	})
}
