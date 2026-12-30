package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/butttons/rig/internal/config"
)

func TestSimHardeningWhereFiltering(t *testing.T) {
	pack := &config.Pack{
		Name: "where-test",
		Tables: []config.TableSpec{
			{
				Name: "items",
				Columns: []config.ColumnSpec{
					{Name: "id", Type: "TEXT", PrimaryKey: true},
					{Name: "customer", Type: "TEXT"},
					{Name: "name", Type: "TEXT"},
				},
				Seed: []map[string]any{
					{"id": "1", "customer": "c1", "name": "alpha"},
					{"id": "2", "customer": "c2", "name": "beta"},
				},
			},
		},
		Routes: []config.RouteSpec{
			{
				Method: "GET",
				Path:   "/items",
				Op:     "select",
				Table:  "items",
				Where:  map[string]string{"customer": "{{query.customer}}"},
			},
			{
				Method: "DELETE",
				Path:   "/items",
				Op:     "delete",
				Table:  "items",
				Where:  map[string]string{"id": "{{query.id}}"},
			},
			{
				Method: "PATCH",
				Path:   "/items",
				Op:     "update",
				Table:  "items",
				Where:  map[string]string{"id": "{{query.id}}"},
				Set:    map[string]any{"name": "{{body.name}}"},
			},
		},
	}

	eng, err := NewEngine([]*config.Pack{pack}, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	// Missing query param on SELECT returns all rows.
	code, _, body, _ := eng.Probe("where-test", "GET", "/items", nil, nil)
	if code != 200 || !strings.Contains(string(body), "alpha") || !strings.Contains(string(body), "beta") {
		t.Fatalf("expected both rows when query param omitted, got %d %s", code, body)
	}

	// Explicit empty query param (?customer=) matches empty string, NOT all rows.
	code, _, body, _ = eng.Probe("where-test", "GET", "/items?customer=", nil, nil)
	if code != 200 || strings.Contains(string(body), "alpha") || strings.Contains(string(body), "beta") {
		t.Fatalf("expected 0 rows for explicit empty ?customer=, got %d %s", code, body)
	}

	// DELETE with missing required filter returns 400 and does NOT delete rows.
	code, _, _, _ = eng.Probe("where-test", "DELETE", "/items", nil, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unscoped DELETE, got %d", code)
	}
	code, _, _, _ = eng.Probe("where-test", "PATCH", "/items", []byte(`{"name":"wiped"}`), nil)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unscoped UPDATE, got %d", code)
	}
	// Empty where map on DELETE/UPDATE must also fail with 400.
	if _, _, err := buildWhereStrict(nil, map[string]string{"id": "TEXT"}, &EvalContext{}, true); err == nil {
		t.Fatalf("expected error for empty where on requireAll mutation")
	}
	// Invalid pack name rejected at registration.
	if _, err := NewEngine([]*config.Pack{{Name: "bad;pack", Routes: []config.RouteSpec{{Method: "GET", Path: "/x", Op: "static"}}}}, nil); err == nil {
		t.Fatalf("expected error for invalid pack name")
	}
	_, _, body, _ = eng.Probe("where-test", "GET", "/items", nil, nil)
	if !strings.Contains(string(body), "alpha") || !strings.Contains(string(body), "beta") {
		t.Fatalf("rows were unexpectedly mutated: %s", body)
	}
}

func TestSimHardeningWebhookRedirectBlocked(t *testing.T) {
	pack := &config.Pack{Name: "wh-test", Routes: []config.RouteSpec{{Method: "GET", Path: "/ok", Op: "static", Response: map[string]any{"ok": true}}}}
	eng, err := NewEngine([]*config.Pack{pack}, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/blocked", http.StatusFound)
	}))
	defer srv.Close()

	_, _, _, _, err = eng.TriggerWebhook(context.Background(), "wh-test", "", srv.URL, map[string]any{"ev": "test"}, nil)
	if err == nil || !strings.Contains(err.Error(), "Law #1 violation") {
		t.Fatalf("expected Law #1 redirect violation error, got %v", err)
	}
}

func TestSimHardeningSQLIdentifiersAndOrderBy(t *testing.T) {
	badTable := &config.Pack{
		Name: "bad-tbl",
		Tables: []config.TableSpec{
			{Name: "users; DROP TABLE x", Columns: []config.ColumnSpec{{Name: "id", Type: "TEXT"}}},
		},
		Routes: []config.RouteSpec{{Method: "GET", Path: "/u", Op: "select", Table: "users; DROP TABLE x"}},
	}
	if _, err := NewEngine([]*config.Pack{badTable}, nil); err == nil {
		t.Fatalf("expected error for invalid SQL table identifier")
	}

	badOrder := &config.Pack{
		Name: "bad-order",
		Tables: []config.TableSpec{
			{Name: "items", Columns: []config.ColumnSpec{{Name: "id", Type: "TEXT", PrimaryKey: true}}},
		},
		Routes: []config.RouteSpec{
			{Method: "GET", Path: "/items", Op: "select", Table: "items", OrderBy: "id; DROP TABLE items"},
		},
	}
	eng, err := NewEngine([]*config.Pack{badOrder}, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()
	code, _, _, _ := eng.Probe("bad-order", "GET", "/items", nil, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for SQLi order_by, got %d", code)
	}
}

func TestSimHardeningCapsSnapshotsLedgerAndNamespaces(t *testing.T) {
	pack := &config.Pack{
		Name: "cap-test",
		Tables: []config.TableSpec{
			{Name: "items", Columns: []config.ColumnSpec{{Name: "id", Type: "TEXT", PrimaryKey: true}}},
		},
		Faults: map[string]config.FaultSpec{"f": {Status: 500, Body: map[string]any{"err": true}}},
		Routes: []config.RouteSpec{{Method: "POST", Path: "/echo", Op: "static", Response: map[string]any{"ok": true}}},
	}
	eng, err := NewEngine([]*config.Pack{pack}, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	// Snapshot cap eviction + Reset clears snapshots.
	firstSnap, err := eng.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	for i := 0; i < maxSnapshots; i++ {
		if _, err := eng.Snapshot(); err != nil {
			t.Fatalf("Snapshot %d: %v", i, err)
		}
	}
	if err := eng.Restore(firstSnap); err == nil {
		t.Fatalf("expected oldest snapshot %s to be evicted", firstSnap)
	}
	if err := eng.Reset(); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if len(eng.snapshots) != 0 {
		t.Fatalf("expected Reset to clear snapshots, got %d", len(eng.snapshots))
	}

	// Fault cap.
	for i := 0; i < maxActiveFaults; i++ {
		if err := eng.SetFault("cap-test", "f", false, 0); err != nil {
			t.Fatalf("SetFault %d: %v", i, err)
		}
	}
	if err := eng.SetFault("cap-test", "f", false, 0); err == nil {
		t.Fatalf("expected fault cap error after %d active faults", maxActiveFaults)
	}

	// Invalid namespace returns 400.
	code, _, _, _ := eng.Probe("cap-test", "POST", "/echo", []byte(`{}`), map[string]string{"X-Rig-Namespace": "bad ns!"})
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid namespace, got %d", code)
	}

	// Namespace cap returns 429.
	for i := 0; i < maxNamespaces; i++ {
		c, _, _, _ := eng.Probe("cap-test", "POST", "/echo", []byte(`{}`), map[string]string{"X-Rig-Namespace": fmt.Sprintf("ns_%d", i)})
		if c != 200 {
			t.Fatalf("expected 200 for ns_%d, got %d", i, c)
		}
	}
	c, _, _, _ := eng.Probe("cap-test", "POST", "/echo", []byte(`{}`), map[string]string{"X-Rig-Namespace": "ns_overflow"})
	if c != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for namespace overflow, got %d", c)
	}

	// Ledger redaction, body truncation, and FIFO ring cap.
	hugeBody := map[string]any{"data": strings.Repeat("x", maxLedgerBodyBytes+1024)}
	b, _ := json.Marshal(hugeBody)
	eng.Probe("cap-test", "POST", "/echo", b, map[string]string{
		"Authorization": "Bearer secret-tok",
		"X-API-Key":     "k-secret",
	})
	entries := eng.Ledger("cap-test", "", "")
	last := entries[len(entries)-1]
	if last.Headers["authorization"] != "[REDACTED]" || last.Headers["x-api-key"] != "[REDACTED]" {
		t.Fatalf("expected sensitive headers redacted, got %+v", last.Headers)
	}
	if m, ok := last.Body.(map[string]any); !ok || m["_truncated"] != true {
		t.Fatalf("expected oversized ledger body truncated, got %T", last.Body)
	}
	for i := 0; i < maxLedgerEntries+10; i++ {
		eng.recordLedgerLocked(LedgerEntry{ID: fmt.Sprintf("e_%d", i), Pack: "cap-test"})
	}
	if len(eng.ledger) != maxLedgerEntries {
		t.Fatalf("expected ledger capped at %d, got %d", maxLedgerEntries, len(eng.ledger))
	}

	// Control plane body cap (413).
	req := httptest.NewRequest(http.MethodPost, "/_sim/seed", bytes.NewReader(bytes.Repeat([]byte("a"), maxSimBodyBytes+1)))
	rec := httptest.NewRecorder()
	eng.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized /_sim/seed body, got %d", rec.Code)
	}
}
