package runner_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/butttons/rig/internal/config"
	"github.com/butttons/rig/internal/runner"
)

func TestRunnerTimeExpressionsAndUnknownPreservation(t *testing.T) {
	t.Setenv("RIG_NOW", "2026-06-15T12:00:00Z")
	t.Setenv("RIG_TZ", "UTC")

	var gotQuery string
	var gotHeader string
	var gotReqBody map[string]any

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		gotHeader = r.Header.Get("X-Request-Date")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotReqBody)

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Server-Date", "2026-06-15")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date":       "2026-06-15",
			"expires_at": "2026-06-15T14:00:00Z",
			"unix":       "1781524800",
			"ms":         "1781524800000",
			"raw":        "{{req.body.id}}",
		})
	}))
	defer apiSrv.Close()

	cfg := &config.Config{
		Concurrency: 1,
		Surfaces: map[string]config.SurfaceConfig{
			"api": {Kind: "http", BaseURL: apiSrv.URL},
		},
		Actors: map[string]config.ActorConfig{
			"traveler": {
				Plan: "pro",
				Role: "user",
				Vars: map[string]string{
					"trip_date": "{{today+3d}}",
				},
			},
		},
	}

	flow := &config.Flow{
		ID: "orders.timeexpr",
		Steps: []config.StepSpec{
			{
				Name:    "create-order",
				Kind:    "http",
				Surface: "api",
				Method:  "POST",
				Path:    "/orders?date={{today}}&expires={{now_iso+2h}}",
				Headers: map[string]string{
					"X-Request-Date": "{{today}}",
				},
				Body: map[string]any{
					"actor":      "{{actor.name}}",
					"trip_date":  "{{actor.vars.trip_date}}",
					"depart":     "{{today+7d}}",
					"expires_at": "{{now_iso+2h}}",
					"unix":       "{{now_unix}}",
					"ms":         "{{now_ms}}",
					"preserved":  "{{req.body.id}}",
					"vars_keep":  "{{vars.foo}}",
				},
				Expect: &config.ExpectSpec{
					Status:   intPtr(200),
					Contains: "{{now_iso+2h}}",
					Headers: map[string]string{
						"X-Server-Date": "{{today}}",
					},
					JSON: map[string]any{
						"date":       "{{today}}",
						"expires_at": "{{now_iso+2h}}",
						"unix":       "{{now_unix}}",
						"ms":         "{{now_ms}}",
						"raw":        "{{req.body.id}}",
					},
				},
			},
		},
	}

	rep, err := runner.Run(context.Background(), runner.Options{
		Config: cfg,
		Flows:  []*config.Flow{flow},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Passed != 1 || rep.Failed != 0 {
		t.Fatalf("expected pass, got %+v", rep)
	}

	if gotQuery != "date=2026-06-15&expires=2026-06-15T14:00:00Z" {
		t.Errorf("query = %q, want date=2026-06-15&expires=2026-06-15T14:00:00Z", gotQuery)
	}
	if gotHeader != "2026-06-15" {
		t.Errorf("X-Request-Date = %q, want 2026-06-15", gotHeader)
	}

	wantBody := map[string]any{
		"actor":      "traveler",
		"trip_date":  "2026-06-18",
		"depart":     "2026-06-22",
		"expires_at": "2026-06-15T14:00:00Z",
		"unix":       "1781524800",
		"ms":         "1781524800000",
		"preserved":  "{{req.body.id}}",
		"vars_keep":  "{{vars.foo}}",
	}
	for k, want := range wantBody {
		if gotReqBody[k] != want {
			t.Errorf("req body[%q] = %#v, want %#v", k, gotReqBody[k], want)
		}
	}
}
