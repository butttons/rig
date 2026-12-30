package runner

import (
	"context"
	"net/http"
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
