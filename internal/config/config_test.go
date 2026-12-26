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

func TestValidateCDPv04Verbs(t *testing.T) {
	valid := &Flow{
		ID: "cdp.v04.valid",
		Steps: []StepSpec{
			{Kind: "cdp.press_key", Selector: "#q", Key: "Enter", Modifiers: []string{"Meta", "Shift"}},
			{Kind: "cdp.upload_file", Selector: "input[type=file]", Files: []string{"fixtures/a.png"}},
			{Kind: "cdp.emulate_media", ReducedMotion: "reduce", ColorScheme: "no-preference", Media: "print"},
			{Kind: "cdp.hover", Selector: "#menu"},
			{Kind: "cdp.select_option", Selector: "#country", Value: "us"},
			{Kind: "cdp.wait_for", Selector: "#toast", State: "visible", TimeoutMS: 2000},
			{Kind: "cdp.wait_for", Text: "Saved", State: "hidden"},
			{Kind: "cdp.assert_text", Selector: "#title", Contains: "Rig", Equals: "Rig App"},
			{Kind: "cdp.assert_url", Contains: "/dashboard", Equals: "http://127.0.0.1:3000/dashboard"},
			{Kind: "cdp.eval", Script: "document.title", Contains: "Rig"},
			{
				Kind:           "cdp.set_storage",
				LocalStorage:   map[string]string{"k": "v"},
				SessionStorage: map[string]string{"s": "1"},
				Cookies:        []CookieSpec{{Name: "sid", Value: "abc", URL: "http://127.0.0.1:3000", HTTPOnly: true}},
			},
		},
	}
	if errs := ValidateFlow("valid.flow.jsonc", valid, nil); len(errs) != 0 {
		t.Fatalf("expected 0 errors for valid v0.4 flow, got %v", errs)
	}

	invalid := &Flow{
		ID: "cdp.v04.invalid",
		Steps: []StepSpec{
			{Kind: "cdp.press_key", Modifiers: []string{"Super"}},
			{Kind: "cdp.upload_file"},
			{Kind: "cdp.emulate_media", ReducedMotion: "fast", ColorScheme: "sepia", Media: "tv"},
			{Kind: "cdp.hover"},
			{Kind: "cdp.select_option"},
			{Kind: "cdp.wait_for", State: "detached", TimeoutMS: -1},
			{Kind: "cdp.assert_text"},
			{Kind: "cdp.eval"},
			{Kind: "cdp.set_storage", Cookies: []CookieSpec{{Value: "abc"}}},
		},
	}
	errs := ValidateFlow("invalid.flow.jsonc", invalid, nil)
	if len(errs) < 14 {
		t.Fatalf("expected >=14 errors for invalid v0.4 flow, got %d: %v", len(errs), errs)
	}
}
