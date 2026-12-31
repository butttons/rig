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

func TestHardeningConfigAndJSONSchema(t *testing.T) {
	// order_by validation
	badPack := &Pack{
		Name:   "ob-test",
		Tables: []TableSpec{{Name: "items", Columns: []ColumnSpec{{Name: "id", Type: "TEXT"}}}},
		Routes: []RouteSpec{{Method: "GET", Path: "/items", Op: "select", Table: "items", OrderBy: "id; DROP TABLE items"}},
	}
	if errs := ValidatePack("ob.jsonc", badPack); len(errs) == 0 {
		t.Fatalf("expected validation error for unsafe order_by")
	}
	okPack := &Pack{
		Name:   "ob-test",
		Tables: []TableSpec{{Name: "items", Columns: []ColumnSpec{{Name: "id", Type: "TEXT"}, {Name: "created_at", Type: "TEXT"}}}},
		Routes: []RouteSpec{{Method: "GET", Path: "/items", Op: "select", Table: "items", OrderBy: "created_at DESC, id ASC"}},
	}
	if errs := ValidatePack("ob.jsonc", okPack); len(errs) != 0 {
		t.Fatalf("expected valid order_by to pass, got %v", errs)
	}

	// extensions validation
	badCfg := &Config{
		Extensions: map[string]ExtensionConfig{"Bad Name!": {Command: ""}},
	}
	if errs := ValidateConfig("rig.jsonc", badCfg); len(errs) < 2 {
		t.Fatalf("expected >=2 errors for invalid extension config, got %v", errs)
	}
	okCfg := &Config{
		Extensions: map[string]ExtensionConfig{"audit-log": {Command: "rig-ext-audit", Args: []string{"--strict"}}},
	}
	if errs := ValidateConfig("rig.jsonc", okCfg); len(errs) != 0 {
		t.Fatalf("expected valid extension config to pass, got %v", errs)
	}

	// additionalProperties: false
	strictSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"id": map[string]any{"type": "string"}},
	}
	if v := ValidateJSONSchema("$", strictSchema, map[string]any{"id": "1", "extra": "nope"}); len(v) != 1 || v[0].Path != "$.extra" {
		t.Fatalf("expected additionalProperties violation at $.extra, got %+v", v)
	}

	// SchemaAllowsNull with enum containing null and allOf
	if !SchemaAllowsNull(map[string]any{"enum": []any{"a", nil}}) {
		t.Fatalf("expected SchemaAllowsNull true for enum containing null")
	}
	if !SchemaAllowsNull(map[string]any{"allOf": []any{map[string]any{"type": "null"}}}) {
		t.Fatalf("expected SchemaAllowsNull true for allOf containing null")
	}

	// ext.<name>.<verb> flow step validation
	extFlow := &Flow{ID: "ext.test", Steps: []StepSpec{{Kind: "ext.pgproxy.stats"}}}
	if errs := ValidateFlow("ext.flow.jsonc", extFlow, nil); len(errs) != 0 {
		t.Fatalf("expected valid ext step, got %v", errs)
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

func TestValidateMoteV06VerbsAndMasks(t *testing.T) {
	x1, y1, x2, y2 := 0.5, 0.8, 0.5, 0.2
	batt, wifi, cell := 100, 3, 4
	valid := &Flow{
		ID: "mote.v06.valid",
		Steps: []StepSpec{
			{Kind: "mote.status_bar", Action: "override", Time: "9:41", BatteryLevel: &batt, WifiBars: &wifi, CellularBars: &cell},
			{Kind: "mote.dismiss_alert"},
			{Kind: "mote.visit", URL: "myapp://radar"},
			{Kind: "mote.swipe", Direction: "up", DurationMS: 250},
			{Kind: "ui.swipe", X1: &x1, Y1: &y1, X2: &x2, Y2: &y2},
			{Kind: "mote.scroll", Direction: "down", Amount: 0.6, Selector: "Passport"},
			{Kind: "ui.wait_for", Text: "Radar Ready", State: "visible", TimeoutMS: 3000},
			{Kind: "mote.button", Button: "home"},
			{Kind: "ui.button", Button: "lock"},
			{
				Kind:  "mote.screenshot",
				State: "radar-default",
				MaskRegions: []MaskSpec{
					{X: 0, Y: 0, Width: 390, Height: 300},
				},
			},
			{
				Kind:  "ui.screenshot",
				State: "passport-globe",
				Masks: []MaskSpec{
					{X: 0, Y: 100, Width: 390, Height: 260},
				},
			},
		},
	}
	if errs := ValidateFlow("mote-valid.flow.jsonc", valid, nil); len(errs) != 0 {
		t.Fatalf("expected 0 errors for valid v0.6 mote flow, got %v", errs)
	}

	badBatt, badWifi, badCell := 120, 5, -1
	invalid := &Flow{
		ID: "mote.v06.invalid",
		Steps: []StepSpec{
			{Kind: "mote.swipe", Direction: "diagonal", DurationMS: -5},
			{Kind: "ui.swipe", X1: &x1},
			{Kind: "mote.scroll", Direction: "diagonal", Amount: 1.5},
			{Kind: "mote.button", Button: "eject"},
			{Kind: "mote.status_bar", Action: "freeze", BatteryLevel: &badBatt, WifiBars: &badWifi, CellularBars: &badCell},
			{Kind: "mote.screenshot", State: "bad", MaskRegions: []MaskSpec{{X: -1, Y: 0, Width: 0, Height: 10}}},
		},
	}
	errs := ValidateFlow("mote-invalid.flow.jsonc", invalid, nil)
	if len(errs) < 11 {
		t.Fatalf("expected >=11 errors for invalid v0.6 mote flow, got %d: %v", len(errs), errs)
	}
}

func TestValidateIgnoreInvariants(t *testing.T) {
	valid := &Flow{
		ID: "cdp.ignore.valid",
		Steps: []StepSpec{
			{
				Kind:             "cdp.visit",
				URL:              "http://127.0.0.1:3000/",
				IgnoreInvariants: []string{"no-blank-screen", "no-network-error"},
			},
		},
	}
	if errs := ValidateFlow("ignore-valid.flow.jsonc", valid, nil); len(errs) != 0 {
		t.Fatalf("expected 0 errors for valid ignore_invariants, got %v", errs)
	}

	invalid := &Flow{
		ID: "cdp.ignore.invalid",
		Steps: []StepSpec{
			{
				Kind:             "cdp.visit",
				URL:              "http://127.0.0.1:3000/",
				IgnoreInvariants: []string{"no-blank-screen", "not-a-real-rule"},
			},
		},
	}
	errs := ValidateFlow("ignore-invalid.flow.jsonc", invalid, nil)
	if len(errs) != 1 || !strings.Contains(errs[0].Message, "unknown invariant") {
		t.Fatalf("expected 1 unknown invariant error, got %v", errs)
	}
}

func TestValidateWaitForResponse(t *testing.T) {
	valid := &Flow{
		ID: "cdp.wait-resp.valid",
		Steps: []StepSpec{
			{
				Kind:       "cdp.wait_for_response",
				URLPattern: "/v1/profiles/*",
				Method:     "GET",
				Status:     200,
				TimeoutMS:  5000,
				Since:      "step",
			},
			{
				Kind:             "cdp.wait_for_response",
				URLPattern:       "/api/users",
				AllowErrorStatus: true,
				Since:            "navigation",
			},
		},
	}
	if errs := ValidateFlow("wait-resp-valid.flow.jsonc", valid, nil); len(errs) != 0 {
		t.Fatalf("expected 0 errors for valid cdp.wait_for_response, got %v", errs)
	}

	invalid := &Flow{
		ID: "cdp.wait-resp.invalid",
		Steps: []StepSpec{
			{Kind: "cdp.wait_for_response"},
			{Kind: "cdp.wait_for_response", URLPattern: "/x", Method: "BREW", Status: 99, TimeoutMS: -1, Since: "forever"},
		},
	}
	errs := ValidateFlow("wait-resp-invalid.flow.jsonc", invalid, nil)
	if len(errs) != 5 {
		t.Fatalf("expected 5 validation errors, got %d: %v", len(errs), errs)
	}
}

func TestValidateCDPDrag(t *testing.T) {
	valid := &Flow{
		ID: "cdp.drag.valid",
		Steps: []StepSpec{
			{Kind: "cdp.drag", Selector: "#slider", DX: 120, DY: 0, Steps: 12, DurationMS: 250},
			{Kind: "cdp.drag", Selector: "#card", DX: -40, DY: 60},
		},
	}
	if errs := ValidateFlow("drag-valid.flow.jsonc", valid, nil); len(errs) != 0 {
		t.Fatalf("expected 0 errors for valid cdp.drag flow, got %v", errs)
	}

	invalid := &Flow{
		ID: "cdp.drag.invalid",
		Steps: []StepSpec{
			{Kind: "cdp.drag"},
			{Kind: "cdp.drag", Selector: "#slider", Steps: -1, DurationMS: 6000},
			{Kind: "cdp.drag", Selector: "#slider", Steps: 61, DurationMS: -5},
		},
	}
	errs := ValidateFlow("drag-invalid.flow.jsonc", invalid, nil)
	if len(errs) != 5 {
		t.Fatalf("expected 5 validation errors for invalid cdp.drag flow, got %d: %v", len(errs), errs)
	}
}
