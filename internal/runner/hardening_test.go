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

func TestTraceURLQueryParamAndPreTruncationRedaction(t *testing.T) {
	secrets := []string{"super_secret_spanning_boundary_value"}
	hdrs := http.Header{}
	hdrs.Set("Location", "http://127.0.0.1:8080/callback?code=oauth_code_123&token=tok_456&ok=1")
	redHdrs := RedactHeaders(hdrs, secrets)
	loc := redHdrs["Location"]
	if strings.Contains(loc, "oauth_code_123") || strings.Contains(loc, "tok_456") || !strings.Contains(loc, "ok=1") {
		t.Fatalf("expected Location query params redacted while keeping ok=1, got %q", loc)
	}

	// Build a body where a secret straddles MaxTraceBodyBytes boundary.
	prefix := strings.Repeat("a", MaxTraceBodyBytes-10)
	rawBody := []byte(prefix + secrets[0] + strings.Repeat("b", 64))
	out := redactAndTruncateBody(rawBody, secrets, MaxTraceBodyBytes)
	if strings.Contains(out, "super_secret") {
		t.Fatalf("expected secret redacted BEFORE truncation (no partial prefix leak), got tail %q", out[len(out)-40:])
	}

	// Verify redactTrace covers URL params in Target, HTTP.URL, and VisualTrace.State.
	tr := &Trace{
		Flows: []FlowTrace{
			{
				FlowID: "auth",
				Steps: []StepTrace{
					{
						Target: "http://127.0.0.1:8080/cb?access_token=at_1&api_key=ak_2&apikey=ak_3&secret=s_4&password=p_5&sig=s_6&signature=s_7&key=k_8&auth=a_9&keep=yes",
						HTTP: &HTTPTrace{
							URL: "http://127.0.0.1:8080/cb?token=t_1&code=c_2&keep=yes",
						},
						Visual: &VisualTrace{
							State: "state-" + secrets[0],
						},
					},
				},
			},
		},
	}
	redactTrace(tr, secrets)
	st := tr.Flows[0].Steps[0]
	for _, leak := range []string{"at_1", "ak_2", "ak_3", "s_4", "p_5", "s_6", "s_7", "k_8", "a_9"} {
		if strings.Contains(st.Target, leak) {
			t.Fatalf("query param secret %q leaked in Target: %q", leak, st.Target)
		}
	}
	if !strings.Contains(st.Target, "keep=yes") {
		t.Fatalf("expected non-secret query param preserved in Target: %q", st.Target)
	}
	if strings.Contains(st.HTTP.URL, "t_1") || strings.Contains(st.HTTP.URL, "c_2") || !strings.Contains(st.HTTP.URL, "keep=yes") {
		t.Fatalf("unexpected redacted HTTP.URL: %q", st.HTTP.URL)
	}
	if strings.Contains(st.Visual.State, secrets[0]) || !strings.Contains(st.Visual.State, "[REDACTED]") {
		t.Fatalf("expected VisualTrace.State redacted, got %q", st.Visual.State)
	}
}
