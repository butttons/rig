package runner_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestRunnerSharedSimStateAndConnRefusedHint(t *testing.T) {
	pack := &config.Pack{
		Name: "items",
		Tables: []config.TableSpec{
			{
				Name: "rows",
				Columns: []config.ColumnSpec{
					{Name: "id", Type: "TEXT", PrimaryKey: true},
					{Name: "label", Type: "TEXT"},
				},
			},
		},
		Routes: []config.RouteSpec{
			{Method: "GET", Path: "/items/:id", Op: "select", Table: "rows", Where: map[string]string{"id": "{{params.id}}"}, Single: true, NotFoundStatus: 404},
		},
	}
	eng, err := sim.NewEngine([]*config.Pack{pack}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// 1. In-process sim.Engine: sim.seed + http surface:"sim" + sim.assert_ledger hit exact same state.
	flow := &config.Flow{
		ID: "sim.shared",
		Steps: []config.StepSpec{
			{
				Kind:  "sim.seed",
				Pack:  "items",
				Table: "rows",
				Rows:  []map[string]any{{"id": "x1", "label": "seeded"}},
			},
			{
				Kind:    "http",
				Surface: "sim",
				Method:  "GET",
				Path:    "/items/items/x1",
				Expect:  &config.ExpectSpec{Status: intPtr(200), Contains: "seeded"},
			},
			{
				Kind:   "sim.assert_ledger",
				Pack:   "items",
				Method: "GET",
				Path:   "/items/x1",
				Expect: &config.ExpectSpec{ExactCount: intPtr(1)},
			},
		},
	}

	rep, err := runner.Run(context.Background(), runner.Options{
		Config: config.DefaultConfig(),
		Flows:  []*config.Flow{flow},
		Sim:    eng,
	})
	if err != nil {
		t.Fatalf("Run in-process: %v", err)
	}
	if rep.Failed != 0 || rep.Passed != 1 {
		t.Fatalf("expected shared in-process sim pass, got %+v", rep)
	}

	// 2. External SimBaseURL mode: sim.* routes via /_sim/* HTTP calls to the running server.
	extSrv := httptest.NewServer(eng)
	defer extSrv.Close()
	repExt, err := runner.Run(context.Background(), runner.Options{
		Config:     config.DefaultConfig(),
		Flows:      []*config.Flow{flow},
		SimBaseURL: extSrv.URL,
	})
	if err != nil {
		t.Fatalf("Run external sim: %v", err)
	}
	if repExt.Failed != 0 || repExt.Passed != 1 {
		t.Fatalf("expected external SimBaseURL pass, got %+v", repExt)
	}

	// 3. Connection refused includes helpful `rig up` hint.
	deadCfg := config.DefaultConfig()
	deadCfg.Surfaces["api"] = config.SurfaceConfig{Kind: "http", BaseURL: "http://127.0.0.1:1"}
	deadFlow := &config.Flow{
		ID: "api.down",
		Steps: []config.StepSpec{
			{Kind: "http", Surface: "api", Method: "GET", Path: "/health"},
		},
	}
	repDead, err := runner.Run(context.Background(), runner.Options{
		Config: deadCfg,
		Flows:  []*config.Flow{deadFlow},
	})
	if err != nil {
		t.Fatalf("Run dead: %v", err)
	}
	if repDead.Failed != 1 || !strings.Contains(repDead.Results[0].RootCause, "rig up") {
		t.Fatalf("expected connection refused hint mentioning `rig up`, got %+v", repDead.Results)
	}
}
