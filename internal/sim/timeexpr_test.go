package sim_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/butttons/rig/internal/config"
	"github.com/butttons/rig/internal/sim"
)

func TestTimeExpressionsInPackResponsesSeedsAndWebhooks(t *testing.T) {
	t.Setenv("RIG_NOW", "2026-06-15T12:00:00Z")
	t.Setenv("RIG_TZ", "UTC")

	pack := &config.Pack{
		Name: "flights",
		Tables: []config.TableSpec{
			{
				Name: "bookings",
				Columns: []config.ColumnSpec{
					{Name: "id", Type: "TEXT", PrimaryKey: true},
					{Name: "depart_date", Type: "TEXT"},
					{Name: "expires_at", Type: "TEXT"},
				},
				Seed: []map[string]any{
					{
						"id":          "bk_seed_1",
						"depart_date": "{{today+7d}}",
						"expires_at":  "{{now_iso+2h}}",
					},
				},
			},
		},
		Routes: []config.RouteSpec{
			{
				Method: "GET",
				Path:   "/bookings/:id",
				Op:     "select",
				Table:  "bookings",
				Where:  map[string]string{"id": "{{params.id}}"},
				Single: true,
			},
			{
				Method: "POST",
				Path:   "/orders/:id/quote",
				Op:     "static",
				Headers: map[string]string{
					"X-Quote-Date": "{{today}}",
				},
				Response: map[string]any{
					"id":          "{{params.id}}",
					"user":        "{{body.user}}",
					"date":        "{{today}}",
					"return_date": "{{today+5d}}",
					"expires_at":  "{{now_iso+2h}}",
					"local_day":   "{{today@Asia/Kolkata}}",
					"unix":        "{{now_unix+3600s}}",
					"ms":          "{{now_ms+5000ms}}",
					"label":       "order-{{params.id}}-{{today}}",
				},
			},
		},
	}

	eng, err := sim.NewEngine([]*config.Pack{pack}, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	// 1. Seed row expanded on initial load.
	code, _, body, err := eng.Probe("flights", "GET", "/bookings/bk_seed_1", nil, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET seeded booking: code=%d err=%v body=%s", code, err, string(body))
	}
	var seeded map[string]any
	if err := json.Unmarshal(body, &seeded); err != nil {
		t.Fatalf("unmarshal seeded booking: %v", err)
	}
	if seeded["depart_date"] != "2026-06-22" || seeded["expires_at"] != "2026-06-15T14:00:00Z" {
		t.Fatalf("unexpected seeded values: %+v", seeded)
	}

	// 2. Dynamic Seed() expands time expressions.
	if err := eng.Seed("flights", "bookings", []map[string]any{
		{"id": "bk_seed_2", "depart_date": "{{today+1d}}", "expires_at": "{{now_iso-30m}}"},
	}); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	code, _, body, _ = eng.Probe("flights", "GET", "/bookings/bk_seed_2", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET dynamic seed: code=%d body=%s", code, string(body))
	}
	var dynSeed map[string]any
	_ = json.Unmarshal(body, &dynSeed)
	if dynSeed["depart_date"] != "2026-06-16" || dynSeed["expires_at"] != "2026-06-15T11:30:00Z" {
		t.Fatalf("unexpected dynamic seed values: %+v", dynSeed)
	}

	// 3. Templated static response + header combines timeexpr with params & body.
	code, hdrs, body, _ := eng.Probe("flights", "POST", "/orders/ord_42/quote", []byte(`{"user":"alice@example.com"}`), nil)
	if code != http.StatusOK {
		t.Fatalf("POST quote: code=%d body=%s", code, string(body))
	}
	if got := hdrs.Get("X-Quote-Date"); got != "2026-06-15" {
		t.Fatalf("X-Quote-Date = %q, want 2026-06-15", got)
	}
	var quote map[string]any
	if err := json.Unmarshal(body, &quote); err != nil {
		t.Fatalf("unmarshal quote: %v", err)
	}
	wantQuote := map[string]any{
		"id":          "ord_42",
		"user":        "alice@example.com",
		"date":        "2026-06-15",
		"return_date": "2026-06-20",
		"expires_at":  "2026-06-15T14:00:00Z",
		"local_day":   "2026-06-15",
		"unix":        "1781528400",
		"ms":          "1781524805000",
		"label":       "order-ord_42-2026-06-15",
	}
	for k, want := range wantQuote {
		if quote[k] != want {
			t.Errorf("quote[%q] = %#v, want %#v", k, quote[k], want)
		}
	}

	// 4. Webhook payload and extra headers expand timeexpr and preserve unknown tokens.
	var gotHeader string
	var gotBody []byte
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Event-Date")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()

	payload := map[string]any{
		"event":    "order.created",
		"date":     "{{today}}",
		"due_at":   "{{now_iso+2h}}",
		"template": "{{req.body.id}}",
	}
	status, _, _, _, err := eng.TriggerWebhook(context.Background(), "flights", "", receiver.URL, payload, map[string]string{
		"X-Event-Date": "{{today+1d}}",
	})
	if err != nil || status != http.StatusOK {
		t.Fatalf("TriggerWebhook: status=%d err=%v", status, err)
	}
	if gotHeader != "2026-06-16" {
		t.Fatalf("webhook X-Event-Date = %q, want 2026-06-16", gotHeader)
	}
	var wh map[string]any
	if err := json.Unmarshal(gotBody, &wh); err != nil {
		t.Fatalf("unmarshal webhook body: %v", err)
	}
	if wh["date"] != "2026-06-15" || wh["due_at"] != "2026-06-15T14:00:00Z" || wh["template"] != "{{req.body.id}}" {
		t.Fatalf("unexpected webhook payload: %+v", wh)
	}
}

func TestEvalValuePreservesUnknownTokens(t *testing.T) {
	t.Setenv("RIG_NOW", "2026-06-15T12:00:00Z")
	t.Setenv("RIG_TZ", "UTC")

	ctx := &sim.EvalContext{
		Params: map[string]string{"id": "ord_1"},
	}

	// Missing sim-namespace tokens still return (nil, false) / empty string.
	if val, ok := sim.EvalValue("{{params.missing}}", ctx); ok || val != nil {
		t.Fatalf("EvalValue({{params.missing}}) = (%#v, %v), want (nil, false)", val, ok)
	}
	if val, ok := sim.EvalValue("{{body.missing}}", ctx); ok || val != nil {
		t.Fatalf("EvalValue({{body.missing}}) = (%#v, %v), want (nil, false)", val, ok)
	}
	if val, ok := sim.EvalValue("id={{params.missing}}", ctx); ok || val != "id=" {
		t.Fatalf("EvalValue(id={{params.missing}}) = (%#v, %v), want (\"id=\", false)", val, ok)
	}

	// Unknown non-sim tokens and invalid timeexpr tokens are preserved verbatim.
	for _, tok := range []string{"{{today-2x}}", "{{today+2x}}", "{{req.body.id}}", "{{actor.token}}"} {
		if val, ok := sim.EvalValue(tok, ctx); !ok || val != tok {
			t.Errorf("EvalValue(%q) = (%#v, %v), want (%q, true)", tok, val, ok, tok)
		}
	}
	if val, ok := sim.EvalValue("d={{today}} bad={{today-2x}} id={{params.id}}", ctx); !ok || val != "d=2026-06-15 bad={{today-2x}} id=ord_1" {
		t.Fatalf("mixed EvalValue = (%#v, %v), want (\"d=2026-06-15 bad={{today-2x}} id=ord_1\", true)", val, ok)
	}
}
