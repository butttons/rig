package main

import (
	"fmt"
	"strings"
	"testing"
)

func TestBoundText(t *testing.T) {
	var lines []string
	for i := 1; i <= 100; i++ {
		lines = append(lines, fmt.Sprintf("line-%d", i))
	}
	big := strings.Join(lines, "\n") + "\n"

	bounded := BoundText(big, false)
	if !strings.Contains(bounded, "lines omitted; re-run with --full") {
		t.Fatalf("expected omission marker in bounded output")
	}
	if !strings.Contains(bounded, "line-1\n") || !strings.Contains(bounded, "line-100\n") {
		t.Fatalf("expected both head and tail preserved")
	}
	if BoundText(big, true) != big {
		t.Fatalf("expected --full to return unbounded output")
	}
}

func TestCLISubcommands(t *testing.T) {
	if code := runCLI([]string{"version", "--json"}); code != 0 {
		t.Fatalf("version exited %d", code)
	}
	if code := runCLI([]string{"guide", "packs"}); code != 0 {
		t.Fatalf("guide packs exited %d", code)
	}
	if code := runCLI([]string{"guide", "mote"}); code != 0 {
		t.Fatalf("guide mote exited %d", code)
	}
	if code := runCLI([]string{"schema", "pack"}); code != 0 {
		t.Fatalf("schema pack exited %d", code)
	}
	if code := runCLI([]string{"validate"}); code != 0 {
		t.Fatalf("validate exited %d", code)
	}
	if code := runCLI([]string{"doctor"}); code != 0 {
		t.Fatalf("doctor exited %d", code)
	}
	if code := runCLI([]string{"sim", "probe", "meta-graph", "GET", "/v25.0/me/accounts"}); code != 0 {
		t.Fatalf("sim probe exited %d", code)
	}
	if code := runCLI([]string{"probe", "--offline", "--json"}); code != 0 {
		t.Fatalf("probe --offline exited %d", code)
	}
	if code := runCLI([]string{"guide", "probe"}); code != 0 {
		t.Fatalf("guide probe exited %d", code)
	}
}
