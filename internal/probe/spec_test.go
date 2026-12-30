package probe

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	if res.SpecSource != "openapi.json" {
		t.Fatalf("expected relative spec source openapi.json, got %q", res.SpecSource)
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
	_, validSHA := writeTempSpec(t, tmp, "openapi.json", sampleOpenAPI31)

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
				Source: "openapi.json",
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
				Source: "openapi.json",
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

func TestSpecSecurityAndEdgeCases(t *testing.T) {
	tmp := t.TempDir()
	outsideDir := t.TempDir()
	outsideSpec, _ := writeTempSpec(t, outsideDir, "secret.json", sampleOpenAPI31)
	localSpec, _ := writeTempSpec(t, tmp, "openapi.json", sampleOpenAPI31)

	// High #1: reject absolute spec.source
	t.Run("reject_absolute_spec_source", func(t *testing.T) {
		p := &config.Pack{
			Name:   "abs",
			Spec:   &config.PackSpec{Source: outsideSpec},
			Routes: []config.RouteSpec{{Method: "GET", Path: "/v1/widgets", Op: "static", Status: 200, Response: map[string]any{}}},
		}
		rep, _ := RunSpec(Options{Packs: []packs.LoadedPack{{Pack: p, Source: filepath.Join(tmp, "abs.jsonc")}}, BaseDir: tmp})
		if rep.OK || rep.Errors != 1 {
			t.Fatalf("expected error for absolute spec.source, got %+v", rep)
		}
	})

	// High #1: reject .. traversal escaping pack/config dir
	t.Run("reject_traversal_spec_source", func(t *testing.T) {
		rel, err := filepath.Rel(tmp, outsideSpec)
		if err != nil {
			t.Fatalf("rel: %v", err)
		}
		p := &config.Pack{
			Name:   "trav",
			Spec:   &config.PackSpec{Source: rel},
			Routes: []config.RouteSpec{{Method: "GET", Path: "/v1/widgets", Op: "static", Status: 200, Response: map[string]any{}}},
		}
		rep, _ := RunSpec(Options{Packs: []packs.LoadedPack{{Pack: p, Source: filepath.Join(tmp, "trav.jsonc")}}, BaseDir: tmp})
		if rep.OK || rep.Errors != 1 {
			t.Fatalf("expected error for traversal spec.source, got %+v", rep)
		}
	})

	// High #1: reject symlink spec.source
	t.Run("reject_symlink_spec_source", func(t *testing.T) {
		linkPath := filepath.Join(tmp, "link.json")
		if err := os.Symlink(localSpec, linkPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		p := &config.Pack{
			Name:   "sym",
			Spec:   &config.PackSpec{Source: "link.json"},
			Routes: []config.RouteSpec{{Method: "GET", Path: "/v1/widgets", Op: "static", Status: 200, Response: map[string]any{}}},
		}
		rep, _ := RunSpec(Options{Packs: []packs.LoadedPack{{Pack: p, Source: filepath.Join(tmp, "sym.jsonc")}}, BaseDir: tmp})
		if rep.OK || rep.Errors != 1 {
			t.Fatalf("expected error for symlink spec.source, got %+v", rep)
		}
	})

	// High #2: SynthesizeExample merges allOf + parent properties and preserves null response
	t.Run("synthesize_allof_parent_and_null_roundtrip", func(t *testing.T) {
		spec := `{
			"openapi": "3.1.0",
			"info": {"title": "Comp API", "version": "1.0.0"},
			"paths": {
				"/v1/comp": {
					"get": {
						"responses": {
							"200": {
								"description": "ok",
								"content": {
									"application/json": {
										"schema": {
											"type": "object",
											"required": ["id", "extra"],
											"properties": {
												"extra": {"type": "string"}
											},
											"allOf": [
												{
													"type": "object",
													"required": ["id"],
													"properties": {"id": {"type": "string"}}
												}
											]
										}
									}
								}
							}
						}
					}
				},
				"/v1/empty": {
					"get": {
						"responses": {
							"200": {
								"description": "null body",
								"content": {
									"application/json": {
										"schema": {"type": "null"}
									}
								}
							}
						}
					}
				}
			}
		}`
		sp, _ := writeTempSpec(t, tmp, "comp.json", spec)
		out := filepath.Join(tmp, "comp.jsonc")
		if _, err := SyncPackFromOpenAPI(sp, "comp", out, ""); err != nil {
			t.Fatalf("SyncPackFromOpenAPI: %v", err)
		}
		pk, err := config.LoadPack(out)
		if err != nil {
			t.Fatalf("LoadPack: %v", err)
		}
		rep, err := RunSpec(Options{Packs: []packs.LoadedPack{{Pack: pk, Source: out}}, BaseDir: tmp})
		if err != nil {
			t.Fatalf("RunSpec: %v", err)
		}
		if !rep.OK || rep.Passed != 1 {
			raw, _ := json.MarshalIndent(rep, "", "  ")
			t.Fatalf("expected 0 drift for allOf+parent and null schema, got:\n%s", raw)
		}
	})

	// High #3: --base-path segment boundary (/v1 must NOT strip /v1beta; reject mismatched paths)
	t.Run("base_path_segment_boundary", func(t *testing.T) {
		okSpec := `{
			"openapi": "3.1.0",
			"info": {"title": "Base API", "version": "1.0.0"},
			"paths": {
				"/v1/items": {"get": {"responses": {"200": {"description": "ok"}}}}
			}
		}`
		spOK, _ := writeTempSpec(t, tmp, "base_ok.json", okSpec)
		out := filepath.Join(tmp, "base.jsonc")
		if _, err := SyncPackFromOpenAPI(spOK, "base", out, "/v1"); err != nil {
			t.Fatalf("SyncPackFromOpenAPI ok: %v", err)
		}
		pk, err := config.LoadPack(out)
		if err != nil {
			t.Fatalf("LoadPack: %v", err)
		}
		if len(pk.Routes) != 1 || pk.Routes[0].Path != "/items" {
			t.Fatalf("expected /items, got %+v", pk.Routes)
		}

		badSpec := `{
			"openapi": "3.1.0",
			"info": {"title": "Base API", "version": "1.0.0"},
			"paths": {
				"/v1/items": {"get": {"responses": {"200": {"description": "ok"}}}},
				"/v1beta/items": {"get": {"responses": {"200": {"description": "ok"}}}}
			}
		}`
		spBad, _ := writeTempSpec(t, tmp, "base_bad.json", badSpec)
		if _, err := SyncPackFromOpenAPI(spBad, "base", filepath.Join(tmp, "base_bad.jsonc"), "/v1"); err == nil {
			t.Fatalf("expected error when spec contains /v1beta/items outside --base-path /v1")
		}
	})

	// High #4: 3xx status fails as status_class_mismatch & static 404 is NOT skipped
	t.Run("reject_3xx_and_static_404", func(t *testing.T) {
		spec := `{
			"openapi": "3.1.0",
			"info": {"title": "Status API", "version": "1.0.0"},
			"paths": {
				"/v1/redir": {"get": {"responses": {"200": {"description": "ok"}}}},
				"/v1/items/{id}": {"get": {"responses": {"200": {"description": "ok"}}}}
			}
		}`
		writeTempSpec(t, tmp, "status.json", spec)
		p := &config.Pack{
			Name: "status",
			Spec: &config.PackSpec{Source: "status.json"},
			Routes: []config.RouteSpec{
				{Method: "GET", Path: "/v1/redir", Op: "static", Status: 302, Response: map[string]any{}},
				{Method: "GET", Path: "/v1/items/:id", Op: "static", Status: 404, Response: map[string]any{}},
			},
		}
		rep, _ := RunSpec(Options{Packs: []packs.LoadedPack{{Pack: p, Source: filepath.Join(tmp, "status.jsonc")}}, BaseDir: tmp})
		if rep.OK || len(rep.Checks[0].Findings) != 2 {
			raw, _ := json.MarshalIndent(rep, "", "  ")
			t.Fatalf("expected 2 status_class_mismatch findings, got:\n%s", raw)
		}
	})

	// Medium #6: oneOf requires EXACTLY ONE match
	t.Run("oneof_exact_single_match", func(t *testing.T) {
		schema := map[string]any{
			"oneOf": []any{
				map[string]any{"type": "number"},
				map[string]any{"type": "integer"},
			},
		}
		if v := config.ValidateJSONSchema("$", schema, float64(42)); len(v) == 0 {
			t.Fatalf("expected oneOf violation when value matches 2 branches")
		}
		if v := config.ValidateJSONSchema("$", schema, float64(3.14)); len(v) != 0 {
			t.Fatalf("expected valid oneOf when value matches exactly 1 branch, got %+v", v)
		}
	})

	// Medium #7: external / unresolved $ref fails explicitly
	t.Run("reject_external_and_unresolved_ref", func(t *testing.T) {
		spec := `{
			"openapi": "3.1.0",
			"info": {"title": "BadRef", "version": "1.0.0"},
			"paths": {
				"/v1/ext": {
					"get": {
						"responses": {
							"200": {"content": {"application/json": {"schema": {"$ref": "https://example.com/other.json#/Foo"}}}}
						}
					}
				},
				"/v1/missing": {
					"get": {
						"responses": {
							"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/DoesNotExist"}}}}
						}
					}
				}
			}
		}`
		sp, _ := writeTempSpec(t, tmp, "badref.json", spec)
		if _, err := SyncPackFromOpenAPI(sp, "badref", filepath.Join(tmp, "badref.jsonc"), ""); err == nil {
			t.Fatalf("expected SyncPackFromOpenAPI to fail on external/unresolved $ref")
		}
		p := &config.Pack{
			Name: "badref",
			Spec: &config.PackSpec{Source: "badref.json"},
			Routes: []config.RouteSpec{
				{Method: "GET", Path: "/v1/ext", Op: "static", Status: 200, Response: map[string]any{}},
				{Method: "GET", Path: "/v1/missing", Op: "static", Status: 200, Response: map[string]any{}},
			},
		}
		rep, _ := RunSpec(Options{Packs: []packs.LoadedPack{{Pack: p, Source: filepath.Join(tmp, "badref.jsonc")}}, BaseDir: tmp})
		if rep.OK || len(rep.Checks[0].Findings) != 2 {
			raw, _ := json.MarshalIndent(rep, "", "  ")
			t.Fatalf("expected 2 schema_violation findings for bad $refs, got:\n%s", raw)
		}
	})

	// Medium #8: strict base_path matching (must NOT fall back to raw route path)
	t.Run("strict_base_path_matching", func(t *testing.T) {
		spec := `{
			"openapi": "3.1.0",
			"info": {"title": "StrictBase", "version": "1.0.0"},
			"paths": {
				"/items": {"get": {"responses": {"200": {"description": "ok"}}}}
			}
		}`
		writeTempSpec(t, tmp, "strict.json", spec)
		p := &config.Pack{
			Name:     "strict",
			BasePath: "/v1",
			Spec:     &config.PackSpec{Source: "strict.json"},
			Routes: []config.RouteSpec{
				{Method: "GET", Path: "/items", Op: "static", Status: 200, Response: map[string]any{}},
			},
		}
		rep, _ := RunSpec(Options{Packs: []packs.LoadedPack{{Pack: p, Source: filepath.Join(tmp, "strict.jsonc")}}, BaseDir: tmp})
		if rep.OK || len(rep.Checks[0].Findings) != 1 || rep.Checks[0].Findings[0].Kind != "missing_in_spec" {
			raw, _ := json.MarshalIndent(rep, "", "  ")
			t.Fatalf("expected missing_in_spec for /v1/items, got:\n%s", raw)
		}
	})

	// R2 #1: intermediate-directory symlink escape
	t.Run("reject_intermediate_symlink_dir", func(t *testing.T) {
		linkDir := filepath.Join(tmp, "linkdir")
		if err := os.Symlink(outsideDir, linkDir); err != nil {
			t.Fatalf("symlink dir: %v", err)
		}
		p := &config.Pack{
			Name:   "symdir",
			Spec:   &config.PackSpec{Source: "linkdir/secret.json"},
			Routes: []config.RouteSpec{{Method: "GET", Path: "/v1/widgets", Op: "static", Status: 200, Response: map[string]any{}}},
		}
		rep, _ := RunSpec(Options{Packs: []packs.LoadedPack{{Pack: p, Source: filepath.Join(tmp, "symdir.jsonc")}}, BaseDir: tmp})
		if rep.OK || rep.Errors != 1 {
			t.Fatalf("expected error for intermediate symlink directory escape, got %+v", rep)
		}
	})

	// R2 #2: SynthesizeExample picks a oneOf branch matching EXACTLY 1 branch with parent required fields
	t.Run("synthesize_oneof_with_parent_required", func(t *testing.T) {
		schema := map[string]any{
			"type":     "object",
			"required": []any{"id"},
			"properties": map[string]any{
				"id": map[string]any{"type": "string"},
			},
			"oneOf": []any{
				map[string]any{
					"type":     "object",
					"required": []any{"kind", "a"},
					"properties": map[string]any{
						"kind": map[string]any{"type": "string", "enum": []any{"alpha"}},
						"a":    map[string]any{"type": "integer"},
					},
				},
				map[string]any{
					"type":     "object",
					"required": []any{"kind", "b"},
					"properties": map[string]any{
						"kind": map[string]any{"type": "string", "enum": []any{"beta"}},
						"b":    map[string]any{"type": "boolean"},
					},
				},
			},
		}
		ex := SynthesizeExample(schema)
		if violations := config.ValidateJSONSchema("$", schema, ex); len(violations) > 0 {
			t.Fatalf("synthesized oneOf example failed validation: %+v (ex=%+v)", violations, ex)
		}
	})

	// R2 #3: 2XX-only and default-only OpenAPI specs sync cleanly and pass probe --spec
	t.Run("sync_2XX_and_default_only_responses", func(t *testing.T) {
		spec := `{
			"openapi": "3.1.0",
			"info": {"title": "RangeResp API", "version": "1.0.0"},
			"paths": {
				"/v1/twoxx": {
					"get": {
						"responses": {
							"2XX": {
								"description": "ok",
								"content": {
									"application/json": {
										"schema": {
											"type": "object",
											"required": ["ok"],
											"properties": {"ok": {"type": "boolean"}}
										}
									}
								}
							}
						}
					}
				},
				"/v1/default": {
					"get": {
						"responses": {
							"default": {
								"description": "default",
								"content": {
									"application/json": {
										"schema": {
											"type": "object",
											"required": ["msg"],
											"properties": {"msg": {"type": "string"}}
										}
									}
								}
							}
						}
					}
				}
			}
		}`
		sp, _ := writeTempSpec(t, tmp, "rangeresp.json", spec)
		out := filepath.Join(tmp, "rangeresp.jsonc")
		if _, err := SyncPackFromOpenAPI(sp, "rangeresp", out, ""); err != nil {
			t.Fatalf("SyncPackFromOpenAPI: %v", err)
		}
		pk, err := config.LoadPack(out)
		if err != nil {
			t.Fatalf("LoadPack: %v", err)
		}
		rep, err := RunSpec(Options{Packs: []packs.LoadedPack{{Pack: pk, Source: out}}, BaseDir: tmp})
		if err != nil {
			t.Fatalf("RunSpec: %v", err)
		}
		if !rep.OK || rep.Passed != 1 {
			raw, _ := json.MarshalIndent(rep, "", "  ")
			t.Fatalf("expected 0 drift for 2XX/default-only spec, got:\n%s", raw)
		}
	})

	// R2 #4: SyncPackFromOpenAPI rejects --from-openapi outside the pack/config root
	t.Run("reject_outside_root_from_openapi", func(t *testing.T) {
		out := filepath.Join(tmp, "packs", "escaped.jsonc")
		if _, err := SyncPackFromOpenAPI(outsideSpec, "escaped", out, ""); err == nil {
			t.Fatalf("expected error when --from-openapi is outside pack/config root")
		}
	})

	// R3: Canonical layout (<tmp>/rig.jsonc, <tmp>/openapi.json, --out <tmp>/rig/packs/canonical.jsonc)
	t.Run("canonical_grandparent_config_root", func(t *testing.T) {
		repoDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(repoDir, "rig.jsonc"), []byte(`{"name":"canonical"}`), 0o644); err != nil {
			t.Fatalf("write rig.jsonc: %v", err)
		}
		sp, _ := writeTempSpec(t, repoDir, "openapi.json", sampleOpenAPI31)
		out := filepath.Join(repoDir, "rig", "packs", "canonical.jsonc")
		res, err := SyncPack(SyncPackOptions{
			SpecPath:  sp,
			PackName:  "canonical",
			OutPath:   out,
			ConfigDir: repoDir,
		})
		if err != nil {
			t.Fatalf("SyncPack canonical: %v", err)
		}
		if res.SpecSource != "openapi.json" {
			t.Fatalf("expected spec.source openapi.json, got %q", res.SpecSource)
		}
		pk, err := config.LoadPack(out)
		if err != nil {
			t.Fatalf("LoadPack: %v", err)
		}
		rep, err := RunSpec(Options{Packs: []packs.LoadedPack{{Pack: pk, Source: out}}, BaseDir: repoDir})
		if err != nil {
			t.Fatalf("RunSpec: %v", err)
		}
		if !rep.OK || rep.Passed != 1 || rep.Drifted != 0 {
			raw, _ := json.MarshalIndent(rep, "", "  ")
			t.Fatalf("expected 0 drift for canonical layout, got:\n%s", raw)
		}

		// Also verify auto-discovery of rig.jsonc walking up from outDir.
		outAuto := filepath.Join(repoDir, "rig", "packs", "canonical-auto.jsonc")
		if _, err := SyncPackFromOpenAPI(sp, "canonical-auto", outAuto, ""); err != nil {
			t.Fatalf("SyncPackFromOpenAPI auto-discover rig.jsonc: %v", err)
		}

		// Outside repoDir is still rejected even when ConfigDir is explicitly set.
		if _, err := SyncPack(SyncPackOptions{
			SpecPath:  outsideSpec,
			PackName:  "outside",
			OutPath:   filepath.Join(repoDir, "rig", "packs", "outside.jsonc"),
			ConfigDir: repoDir,
		}); err == nil {
			t.Fatalf("expected error for spec outside canonical config root")
		}
	})

	// High #7: exponential $ref DAG expansion budget cap
	t.Run("reject_ref_dag_expansion_bomb", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(`{"openapi":"3.1.0","info":{"title":"Bomb","version":"1.0"},"paths":{"/x":{"get":{"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/N0"}}}}}}}},"components":{"schemas":{`)
		for i := 0; i < 14; i++ {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, `"N%d":{"type":"object","properties":{"a":{"$ref":"#/components/schemas/N%d"},"b":{"$ref":"#/components/schemas/N%d"}}}`, i, i+1, i+1)
		}
		b.WriteString(`,"N14":{"type":"string"}}}}`)
		sp, _ := writeTempSpec(t, tmp, "bomb.json", b.String())
		if _, err := SyncPackFromOpenAPI(sp, "bomb", filepath.Join(tmp, "bomb.jsonc"), ""); err == nil || !strings.Contains(err.Error(), "node budget") {
			t.Fatalf("expected node budget error for exponential $ref DAG, got %v", err)
		}
	})
}
