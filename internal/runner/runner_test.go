package runner_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/butttons/rig/internal/config"
	"github.com/butttons/rig/internal/runner"
	"github.com/butttons/rig/internal/sim"
	"github.com/butttons/rig/packs"
)

func intPtr(i int) *int    { return &i }
func boolPtr(b bool) *bool { return &b }

func TestMatrixRunnerParityAndClustering(t *testing.T) {
	// Mock local API surface: allows "admin" role, denies "viewer" role.
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		role := r.Header.Get("X-Role")
		if role != "admin" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"forbidden"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"tenant":"` + r.Header.Get("X-Tenant") + `"}`))
	}))
	defer apiSrv.Close()

	// Mock local MCP surface: intentionally has a parity bug for tenant_b viewer (allows when API denies).
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		role := r.Header.Get("X-Role")
		tenant := r.Header.Get("X-Tenant")
		w.Header().Set("Content-Type", "application/json")
		if role != "admin" && tenant != "tenant_b" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"error":   map[string]any{"code": -32001, "message": "forbidden"},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}},
		})
	}))
	defer mcpSrv.Close()

	packList, _, err := packs.LoadAll("")
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	simEng, err := sim.NewEngine(packList, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer simEng.Close()

	cfg := &config.Config{
		Concurrency: 4,
		Surfaces: map[string]config.SurfaceConfig{
			"api": {Kind: "http", BaseURL: apiSrv.URL},
			"mcp": {Kind: "mcp", BaseURL: mcpSrv.URL},
		},
		Actors: map[string]config.ActorConfig{
			"pro_admin_a":  {Plan: "pro", Role: "admin", Tenant: "tenant_a", Headers: map[string]string{"X-Role": "admin", "X-Tenant": "tenant_a"}},
			"pro_viewer_a": {Plan: "pro", Role: "viewer", Tenant: "tenant_a", Headers: map[string]string{"X-Role": "viewer", "X-Tenant": "tenant_a"}},
			"pro_viewer_b": {Plan: "pro", Role: "viewer", Tenant: "tenant_b", Headers: map[string]string{"X-Role": "viewer", "X-Tenant": "tenant_b"}},
		},
	}

	flow := &config.Flow{
		ID: "rbac.parity",
		Steps: []config.StepSpec{
			{
				Name:  "seed-customer",
				Kind:  "sim.seed",
				Pack:  "stripe",
				Table: "customers",
				Rows:  []map[string]any{{"id": "cus_{{actor.name}}", "email": "{{actor.name}}@rig.local"}},
			},
			{
				Name: "api-mcp-parity",
				Kind: "parity",
				Left: &config.ParitySide{
					Surface: "api",
					Method:  "GET",
					Path:    "/v1/items",
				},
				Right: &config.ParitySide{
					Surface:   "mcp",
					Tool:      "list_items",
					Arguments: map[string]any{"tenant": "{{actor.tenant}}"},
				},
			},
		},
	}

	rep, err := runner.Run(context.Background(), runner.Options{
		Config: cfg,
		Flows:  []*config.Flow{flow},
		Sim:    simEng,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Total != 3 || rep.Passed != 2 || rep.Failed != 1 {
		t.Fatalf("expected total=3 passed=2 failed=1, got %+v", rep)
	}
	if len(rep.Clusters) != 1 {
		t.Fatalf("expected 1 failure cluster, got %d", len(rep.Clusters))
	}
	if rep.Clusters[0].Repro != "rig run --flow rbac.parity --actor pro_viewer_b" {
		t.Fatalf("unexpected repro: %q", rep.Clusters[0].Repro)
	}
	_ = intPtr(200)
	_ = boolPtr(true)
}
