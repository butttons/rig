package runner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/butttons/rig/internal/config"
)

func TestRunnerSecretRedactionAndCancellation(t *testing.T) {
	const secret = "tok_SUPER_SECRET_12345"
	cfg := &config.Config{
		Actors: map[string]config.ActorConfig{
			"alice": {Token: secret},
		},
	}
	secrets := collectSecrets(cfg)
	redacted := redactSecrets("request failed with Bearer "+secret, secrets)
	if strings.Contains(redacted, secret) || !strings.Contains(redacted, "[REDACTED]") {
		t.Fatalf("expected secret redacted, got %q", redacted)
	}

	// Cancelled context must fail, never PASS.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	flows := []*config.Flow{
		{ID: "cancel.test", Steps: []config.StepSpec{{Kind: "http", Surface: "api", Path: "/health"}}},
	}
	rep, err := Run(ctx, Options{Config: cfg, Flows: flows})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Passed != 0 || rep.Failed != 1 {
		t.Fatalf("expected 0 passed / 1 failed on cancelled context, got %+v", rep)
	}
}

func TestCheckExpectDeterministicOrder(t *testing.T) {
	exp := &config.ExpectSpec{
		Headers: map[string]string{"Z-Hdr": "z", "A-Hdr": "a"},
	}
	hdrs := http.Header{}
	err := checkExpect(exp, 200, hdrs, []byte("{}"))
	if err == nil || !strings.Contains(err.Error(), "A-Hdr") {
		t.Fatalf("expected deterministic first missing header A-Hdr, got %v", err)
	}
}

func TestRunnerExtraSecretsAndMCPInvalidJSON(t *testing.T) {
	cfg := &config.Config{
		Sim: &config.SimConfig{Secrets: map[string]string{"stripe": "whsec_SIM_SECRET_999"}},
		Actors: map[string]config.ActorConfig{
			"bob": {
				Headers: map[string]string{"Authorization": "Bearer BARE_BEARER_777"},
				Vars:    map[string]string{"api_key": "k_VAR_SECRET_888", "session_jwt": "s_JWT_666"},
			},
		},
	}
	secrets := collectSecrets(cfg)
	msg := redactSecrets(`err whsec_SIM_SECRET_999 k_VAR_SECRET_888 s_JWT_666 BARE_BEARER_777 {"token":"tok_abc"} {"access_token":"jwt_123"}`, secrets)
	for _, leaked := range []string{"whsec_SIM_SECRET_999", "k_VAR_SECRET_888", "s_JWT_666", "BARE_BEARER_777", "tok_abc", "jwt_123"} {
		if strings.Contains(msg, leaked) {
			t.Fatalf("secret leaked in redacted msg: %q", msg)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{not-json"))
	}))
	defer srv.Close()
	cfg.Surfaces = map[string]config.SurfaceConfig{"mcp": {Kind: "mcp", BaseURL: srv.URL}}
	allowed, _, _, err := callMCP(context.Background(), cfg, srv.Client(), "bob", cfg.Actors["bob"], "mcp", "tool", nil)
	if allowed || err == nil {
		t.Fatalf("expected allowed=false and error on invalid MCP JSON, got allowed=%v err=%v", allowed, err)
	}
}
