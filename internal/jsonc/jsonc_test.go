package jsonc

import (
	"errors"
	"testing"
)

func TestStripAndUnmarshal(t *testing.T) {
	input := `{
		// line comment with "quotes" and /* nested */
		"name": "rig-demo", /* inline block */
		"url": "https://example.com/a//b/*c*/",
		"items": [
			1,
			2, // trailing comma in array
		],
		/* multi-line
		   block comment */
		"nested": {
			"ok": true,
		},
	}`

	var out struct {
		Name   string `json:"name"`
		URL    string `json:"url"`
		Items  []int  `json:"items"`
		Nested struct {
			OK bool `json:"ok"`
		} `json:"nested"`
	}

	if err := Unmarshal([]byte(input), &out); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Name != "rig-demo" {
		t.Fatalf("expected name rig-demo, got %q", out.Name)
	}
	if out.URL != "https://example.com/a//b/*c*/" {
		t.Fatalf("string content mangled: %q", out.URL)
	}
	if len(out.Items) != 2 || out.Items[0] != 1 || out.Items[1] != 2 {
		t.Fatalf("unexpected items: %#v", out.Items)
	}
	if !out.Nested.OK {
		t.Fatalf("expected nested.ok true")
	}
}

func TestUnterminatedBlockComment(t *testing.T) {
	_, err := Strip([]byte("{\n  /* never closed\n  \"a\": 1\n}"))
	if err == nil {
		t.Fatal("expected error for unterminated block comment")
	}
	var se *SyntaxError
	if !errors.As(err, &se) {
		t.Fatalf("expected SyntaxError, got %T: %v", err, err)
	}
	if se.Line != 2 {
		t.Fatalf("expected line 2, got %d", se.Line)
	}
}

func TestSyntaxErrorPreservesLine(t *testing.T) {
	input := "{\n  // comment\n  \"a\": 1\n  \"b\": 2\n}"
	var m map[string]any
	err := Unmarshal([]byte(input), &m)
	if err == nil {
		t.Fatal("expected syntax error")
	}
	var se *SyntaxError
	if !errors.As(err, &se) {
		t.Fatalf("expected SyntaxError, got %T: %v", err, err)
	}
	if se.Line != 4 {
		t.Fatalf("expected line 4, got %d (%v)", se.Line, se)
	}
}
