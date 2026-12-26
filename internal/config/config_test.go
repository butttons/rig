package config

import (
	"strings"
	"testing"
)

func TestValidateConfigErrors(t *testing.T) {
	cfg := &Config{
		Concurrency: 999,
		Driver:      "appium",
		Mote:        &MoteConfig{Platform: "windows"},
		PgProxy: &PgProxyConfig{
			Enabled:      true,
			ReadCacheTTL: "not-a-duration",
		},
		Surfaces: map[string]SurfaceConfig{
			"api": {Kind: "grpc", BaseURL: "not-a-url"},
		},
	}
	errs := ValidateConfig("rig.jsonc", cfg)
	if len(errs) < 6 {
		t.Fatalf("expected >=6 errors, got %d: %v", len(errs), errs)
	}
	joined := ""
	for _, e := range errs {
		joined += e.Error() + "\n"
		if e.Hint == "" {
			t.Errorf("expected runnable hint on error: %v", e)
		}
	}
	for _, want := range []string{"/concurrency", "/driver", "/mote/platform", "/pg_proxy/read_cache_ttl", "/pg_proxy/upstream", "/surfaces/api/kind", "/surfaces/api/base_url"} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected pointer %s in errors:\n%s", want, joined)
		}
	}
}

func TestValidatePackErrors(t *testing.T) {
	p := &Pack{
		Name: "Invalid Name!",
		Tables: []TableSpec{
			{Name: "users", Columns: []ColumnSpec{{Name: "id", Type: "UUID"}}},
		},
		Routes: []RouteSpec{
			{Method: "FETCH", Path: "no-slash", Op: "select", Table: "missing_table"},
		},
		Signers: map[string]SignerSpec{
			"bad": {Format: "md5", Header: ""},
		},
	}
	errs := ValidatePack("bad.jsonc", p)
	if len(errs) < 6 {
		t.Fatalf("expected >=6 errors, got %d: %v", len(errs), errs)
	}
}

func TestValidateFlowErrors(t *testing.T) {
	f := &Flow{
		ID: "Bad Flow",
		Steps: []StepSpec{
			{Kind: "http"},
			{Kind: "parity"},
			{Kind: "bogus"},
		},
	}
	errs := ValidateFlow("bad.flow.jsonc", f, nil)
	if len(errs) < 5 {
		t.Fatalf("expected >=5 errors, got %d: %v", len(errs), errs)
	}
}
