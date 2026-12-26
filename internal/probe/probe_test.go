package probe

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/butttons/rig/internal/config"
	"github.com/butttons/rig/packs"
)

func makeDemoPack(resp map[string]any, schema map[string]any) packs.LoadedPack {
	return packs.LoadedPack{
		Source: "demo-api.jsonc",
		Pack: &config.Pack{
			Name: "demo-api",
			Routes: []config.RouteSpec{
				{
					Method:         "GET",
					Path:           "/v1/items",
					Op:             "static",
					Status:         200,
					Response:       resp,
					ResponseSchema: schema,
				},
			},
		},
	}
}

func TestRunOfflineValidAndSchemaViolation(t *testing.T) {
	validPack := makeDemoPack(
		map[string]any{
			"object": "list",
			"data": []any{
				map[string]any{"id": "itm_1", "count": float64(3)},
			},
		},
		map[string]any{
			"type":     "object",
			"required": []any{"object", "data"},
			"properties": map[string]any{
				"object": map[string]any{"type": "string"},
				"data": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type":     "object",
						"required": []any{"id", "count"},
						"properties": map[string]any{
							"id":    map[string]any{"type": "string"},
							"count": map[string]any{"type": "integer"},
						},
					},
				},
			},
		},
	)

	rep, err := RunOffline(Options{Packs: []packs.LoadedPack{validPack}})
	if err != nil {
		t.Fatalf("RunOffline: %v", err)
	}
	if !rep.OK || rep.Passed != 1 || rep.Drifted != 0 || rep.Errors != 0 {
		t.Fatalf("expected offline ok, got %+v", rep)
	}

	// Now break the simulated response against response_schema.
	badPack := makeDemoPack(
		map[string]any{
			"object": "list",
			"data": []any{
				map[string]any{"id": float64(42)}, // wrong type for id + missing required count
			},
		},
		validPack.Pack.Routes[0].ResponseSchema,
	)

	badRep, err := RunOffline(Options{Packs: []packs.LoadedPack{badPack}})
	if err != nil {
		t.Fatalf("RunOffline bad: %v", err)
	}
	if badRep.OK || badRep.Drifted != 1 {
		t.Fatalf("expected offline schema drift, got %+v", badRep)
	}
	if len(badRep.Checks[0].Findings) < 2 {
		t.Fatalf("expected >=2 schema findings, got %+v", badRep.Checks[0].Findings)
	}
}

func TestRunLiveMatchMissingExtraTypeAndSecretRedaction(t *testing.T) {
	const (
		secretToken = "sk_live_SUPER_SECRET_TOKEN_987654321"
		piiEmail    = "alice.private@secret-customer.example"
		piiPhone    = "+1-555-019-9999"
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/match", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secretToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data": []any{
				map[string]any{"id": "live_1", "email": piiEmail, "active": true},
			},
		})
	})
	mux.HandleFunc("/missing-key", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data": []any{
				map[string]any{"id": "live_1", "active": true}, // missing email
			},
		})
	})
	mux.HandleFunc("/extra-key", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data": []any{
				map[string]any{"id": "live_1", "email": piiEmail, "active": true, "phone": piiPhone},
			},
		})
	})
	mux.HandleFunc("/type-mismatch", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data": []any{
				map[string]any{"id": 12345, "email": piiEmail, "active": "yes"},
			},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	simPack := makeDemoPack(map[string]any{
		"object": "list",
		"data": []any{
			map[string]any{"id": "sim_1", "email": "sim@example.test", "active": true},
		},
	}, nil)

	env := func(k string) (string, bool) {
		if k == "LIVE_API_TOKEN" {
			return secretToken, true
		}
		return "", false
	}

	// 1. Exact match
	t.Run("match", func(t *testing.T) {
		cfg := &config.Config{
			Probes: []config.ProbeSpec{{
				Name:    "items-match",
				Method:  "GET",
				URL:     srv.URL + "/match",
				Headers: map[string]string{"Authorization": "Bearer ${LIVE_API_TOKEN}"},
				Pack:    "demo-api",
				Route:   "/v1/items",
			}},
		}
		rep, err := RunLive(context.Background(), Options{Config: cfg, Packs: []packs.LoadedPack{simPack}, LookupEnv: env})
		if err != nil {
			t.Fatalf("RunLive match: %v", err)
		}
		if !rep.OK || rep.Passed != 1 || rep.Drifted != 0 {
			t.Fatalf("expected live match, got %+v", rep)
		}
		assertNoLeak(t, rep, secretToken, piiEmail, piiPhone)
	})

	// 2. Missing key
	t.Run("missing_key", func(t *testing.T) {
		cfg := &config.Config{
			Probes: []config.ProbeSpec{{
				Name:    "items-missing",
				Method:  "GET",
				URL:     srv.URL + "/missing-key",
				Headers: map[string]string{"Authorization": "Bearer ${LIVE_API_TOKEN}"},
				Pack:    "demo-api",
				Route:   "/v1/items",
			}},
		}
		rep, err := RunLive(context.Background(), Options{Config: cfg, Packs: []packs.LoadedPack{simPack}, LookupEnv: env})
		if err != nil {
			t.Fatalf("RunLive missing: %v", err)
		}
		if rep.OK || rep.Drifted != 1 {
			t.Fatalf("expected drift, got %+v", rep)
		}
		f := rep.Checks[0].Findings[0]
		if f.Kind != "missing_key" || f.Path != "$.data[].email" {
			t.Fatalf("expected missing_key at $.data[].email, got %+v", f)
		}
		assertNoLeak(t, rep, secretToken, piiEmail, piiPhone)
	})

	// 3. Added / extra key
	t.Run("added_key", func(t *testing.T) {
		cfg := &config.Config{
			Probes: []config.ProbeSpec{{
				Name:    "items-extra",
				Method:  "GET",
				URL:     srv.URL + "/extra-key",
				Headers: map[string]string{"Authorization": "Bearer ${LIVE_API_TOKEN}"},
				Pack:    "demo-api",
				Route:   "/v1/items",
			}},
		}
		rep, err := RunLive(context.Background(), Options{Config: cfg, Packs: []packs.LoadedPack{simPack}, LookupEnv: env})
		if err != nil {
			t.Fatalf("RunLive extra: %v", err)
		}
		if rep.OK || rep.Drifted != 1 {
			t.Fatalf("expected drift, got %+v", rep)
		}
		f := rep.Checks[0].Findings[0]
		if f.Kind != "added_key" || f.Path != "$.data[].phone" || f.Actual != "string" {
			t.Fatalf("expected added_key at $.data[].phone (string), got %+v", f)
		}
		assertNoLeak(t, rep, secretToken, piiEmail, piiPhone)
	})

	// 4. Type mismatch
	t.Run("type_mismatch", func(t *testing.T) {
		cfg := &config.Config{
			Probes: []config.ProbeSpec{{
				Name:    "items-type",
				Method:  "GET",
				URL:     srv.URL + "/type-mismatch",
				Headers: map[string]string{"Authorization": "Bearer ${LIVE_API_TOKEN}"},
				Pack:    "demo-api",
				Route:   "/v1/items",
			}},
		}
		rep, err := RunLive(context.Background(), Options{Config: cfg, Packs: []packs.LoadedPack{simPack}, LookupEnv: env})
		if err != nil {
			t.Fatalf("RunLive type_mismatch: %v", err)
		}
		if rep.OK || rep.Drifted != 1 || len(rep.Checks[0].Findings) != 2 {
			t.Fatalf("expected 2 type_mismatch findings, got %+v", rep)
		}
		for _, f := range rep.Checks[0].Findings {
			if f.Kind != "type_mismatch" {
				t.Fatalf("expected type_mismatch, got %+v", f)
			}
		}
		assertNoLeak(t, rep, secretToken, piiEmail, piiPhone)
	})

	// 5. Read-only enforcement (non-GET rejected)
	t.Run("readonly_enforcement", func(t *testing.T) {
		cfg := &config.Config{
			Probes: []config.ProbeSpec{{
				Name:   "mutating-probe",
				Method: "POST",
				URL:    srv.URL + "/match",
			}},
		}
		rep, err := RunLive(context.Background(), Options{Config: cfg, Packs: []packs.LoadedPack{simPack}, LookupEnv: env})
		if err != nil {
			t.Fatalf("RunLive readonly: %v", err)
		}
		if rep.OK || rep.Errors != 1 {
			t.Fatalf("expected error for POST probe, got %+v", rep)
		}
	})
}

func assertNoLeak(t *testing.T, rep *Report, secrets ...string) {
	t.Helper()
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	s := string(raw)
	for _, sec := range secrets {
		if strings.Contains(s, sec) {
			t.Fatalf("report leaked secret/PII %q: %s", sec, s)
		}
	}
}
