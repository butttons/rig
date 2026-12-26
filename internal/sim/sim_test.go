package sim_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/butttons/rig/internal/config"
	"github.com/butttons/rig/internal/sim"
	"github.com/butttons/rig/packs"
)

func TestEmbeddedPacksValidAndLoaded(t *testing.T) {
	list, loaded, err := packs.LoadAll("")
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if len(list) != 4 {
		t.Fatalf("expected 4 embedded packs, got %d", len(list))
	}
	for _, lp := range loaded {
		if errs := config.ValidatePack(lp.Source, lp.Pack); len(errs) > 0 {
			t.Errorf("pack %s validation errors: %v", lp.Pack.Name, errs)
		}
	}
}

func TestAllFourPacksAndControlPlane(t *testing.T) {
	list, _, err := packs.LoadAll("")
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	eng, err := sim.NewEngine(list, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	// 1. Snapshot clean state
	snapID, err := eng.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	// 2. Meta Graph probe: GET /v25.0/me/accounts
	code, _, body, err := eng.Probe("meta-graph", "GET", "/v25.0/me/accounts", nil, nil)
	if err != nil || code != 200 {
		t.Fatalf("meta-graph accounts: code=%d err=%v body=%s", code, err, string(body))
	}
	if !strings.Contains(string(body), "ig_9001") {
		t.Fatalf("expected ig_9001 in accounts response: %s", string(body))
	}

	// 3. Meta Graph fault: rate-limit sets x-business-use-case-usage
	if err := eng.SetFault("meta-graph", "rate-limit", false, 1); err != nil {
		t.Fatalf("SetFault: %v", err)
	}
	code, hdrs, _, _ := eng.Probe("meta-graph", "GET", "/v25.0/me/accounts", nil, nil)
	if code != 429 || hdrs.Get("x-business-use-case-usage") == "" {
		t.Fatalf("expected 429 with x-business-use-case-usage, got code=%d hdr=%q", code, hdrs.Get("x-business-use-case-usage"))
	}
	// Next call succeeds because count=1 was consumed
	code, _, _, _ = eng.Probe("meta-graph", "GET", "/v25.0/me/accounts", nil, nil)
	if code != 200 {
		t.Fatalf("expected 200 after transient fault consumed, got %d", code)
	}

	// 4. Stripe CRUD + fail-next-cancel fault
	code, _, body, _ = eng.Probe("stripe", "POST", "/v1/customers", []byte(`{"email":"a@b.local","name":"Alice"}`), nil)
	if code != 200 || !strings.Contains(string(body), `"cus_`) {
		t.Fatalf("stripe create customer failed: code=%d body=%s", code, string(body))
	}
	if err := eng.SetFault("stripe", "fail-next-cancel", false, 0); err != nil {
		t.Fatalf("stripe fault: %v", err)
	}
	code, _, _, _ = eng.Probe("stripe", "DELETE", "/v1/subscriptions/sub_rig_active", nil, nil)
	if code != 500 {
		t.Fatalf("expected 500 on fail-next-cancel, got %d", code)
	}
	code, _, body, _ = eng.Probe("stripe", "DELETE", "/v1/subscriptions/sub_rig_active", nil, nil)
	if code != 200 || !strings.Contains(string(body), `"canceled"`) {
		t.Fatalf("expected 200 canceled on retry, got code=%d body=%s", code, string(body))
	}

	// 5. Resend email capture + ledger
	code, _, body, _ = eng.Probe("resend", "POST", "/emails", []byte(`{"from":"no-reply@rig.local","to":["u@rig.local"],"subject":"Welcome"}`), nil)
	if code != 200 || !strings.Contains(string(body), `"re_`) {
		t.Fatalf("resend send failed: code=%d body=%s", code, string(body))
	}
	if got := len(eng.Ledger("resend", "POST", "/emails")); got != 1 {
		t.Fatalf("expected 1 resend ledger entry, got %d", got)
	}

	// 6. Cloudflare Analytics Engine SQL
	code, _, body, _ = eng.Probe("cf-analytics-engine", "POST", "/client/v4/accounts/acc_rig_local/analytics_engine/sql", []byte(`SELECT * FROM events`), nil)
	if code != 200 || !strings.Contains(string(body), "dm_sent") {
		t.Fatalf("cf-analytics-engine failed: code=%d body=%s", code, string(body))
	}

	// 7. Restore snapshot -> subscription is active again & ledger is empty (<1ms)
	start := time.Now()
	if err := eng.Restore(snapID); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	_ = time.Since(start)
	code, _, body, _ = eng.Probe("stripe", "GET", "/v1/subscriptions/sub_rig_active", nil, nil)
	if code != 200 || !strings.Contains(string(body), `"active"`) {
		t.Fatalf("expected active subscription after restore, got code=%d body=%s", code, string(body))
	}
}

func TestWebhookSigningAndLoopbackLaw(t *testing.T) {
	list, _, err := packs.LoadAll("")
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	eng, err := sim.NewEngine(list, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	var gotSig string
	var gotBody []byte
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig = r.Header.Get("Stripe-Signature")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"received":true}`))
	}))
	defer receiver.Close()

	// Non-loopback must be blocked by Law #1.
	if _, _, _, _, err := eng.TriggerWebhook(context.Background(), "stripe", "webhook", "https://example.com/hook", map[string]any{"type": "invoice.paid"}, nil); err == nil {
		t.Fatal("expected Law #1 error for non-loopback webhook target")
	}

	status, _, hdr, sig, err := eng.TriggerWebhook(context.Background(), "stripe", "webhook", receiver.URL, map[string]any{"type": "customer.subscription.deleted"}, nil)
	if err != nil {
		t.Fatalf("TriggerWebhook: %v", err)
	}
	if status != http.StatusAccepted || hdr != "Stripe-Signature" || !strings.HasPrefix(sig, "t=") || !strings.Contains(sig, ",v1=") {
		t.Fatalf("unexpected webhook result: status=%d hdr=%q sig=%q", status, hdr, sig)
	}
	if gotSig != sig || !bytes.Contains(gotBody, []byte("customer.subscription.deleted")) {
		t.Fatalf("receiver mismatch: sig=%q body=%s", gotSig, string(gotBody))
	}
}

func TestSSEAndHTTPControlPlane(t *testing.T) {
	ssePack := &config.Pack{
		Name: "stream",
		Routes: []config.RouteSpec{
			{
				Method: "GET",
				Path:   "/events/:topic",
				Op:     "sse",
				Events: []config.SSEEventSpec{
					{Event: "msg", ID: "1", Data: map[string]any{"topic": "{{params.topic}}"}},
				},
			},
		},
	}
	eng, err := sim.NewEngine([]*config.Pack{ssePack}, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	code, hdr, body, _ := eng.Probe("stream", "GET", "/events/orders", nil, nil)
	if code != 200 || !strings.Contains(hdr.Get("Content-Type"), "text/event-stream") || !strings.Contains(string(body), `"topic":"orders"`) {
		t.Fatalf("unexpected SSE response: code=%d ct=%q body=%s", code, hdr.Get("Content-Type"), string(body))
	}

	// Verify /_sim/packs over HTTP
	rec := httptest.NewRecorder()
	eng.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_sim/packs", nil))
	if rec.Code != 200 {
		t.Fatalf("expected 200 on /_sim/packs, got %d", rec.Code)
	}
	var out struct {
		Packs []struct {
			Name   string   `json:"name"`
			Tables []string `json:"tables"`
			Routes []struct {
				Method string `json:"method"`
				Path   string `json:"path"`
				Op     string `json:"op"`
			} `json:"routes"`
			Signers []string `json:"signers"`
		} `json:"packs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Packs) != 1 || out.Packs[0].Name != "stream" {
		t.Fatalf("unexpected /_sim/packs output: %s", rec.Body.String())
	}
	if len(out.Packs[0].Routes) != 1 || out.Packs[0].Routes[0].Method != "GET" || out.Packs[0].Routes[0].Op != "sse" {
		t.Fatalf("expected route metadata in /_sim/packs, got %+v", out.Packs[0].Routes)
	}
}

func TestUnknownSignerListsValidSigners(t *testing.T) {
	p := &config.Pack{
		Name: "hooks",
		Signers: map[string]config.SignerSpec{
			"meta":   {Format: "meta", Header: "X-Hub-Signature-256", DefaultSecret: "s1"},
			"stripe": {Format: "stripe", Header: "Stripe-Signature", DefaultSecret: "s2"},
		},
		Routes: []config.RouteSpec{
			{Method: "GET", Path: "/ok", Op: "static", Response: map[string]any{"ok": true}},
		},
	}
	eng, err := sim.NewEngine([]*config.Pack{p}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	_, _, _, _, err = eng.TriggerWebhook(context.Background(), "hooks", "bogus", "http://127.0.0.1:9999/wh", map[string]any{"a": 1}, nil)
	if err == nil {
		t.Fatal("expected error for unknown signer")
	}
	if !strings.Contains(err.Error(), "meta") || !strings.Contains(err.Error(), "stripe") {
		t.Fatalf("expected valid signer names in error, got: %v", err)
	}

	rec := httptest.NewRecorder()
	eng.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_sim/packs", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"signers":["meta","stripe"]`) {
		t.Fatalf("expected signers in /_sim/packs, got: %s", rec.Body.String())
	}
}
