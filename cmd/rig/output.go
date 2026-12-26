package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	defaultMaxLines = 60
	headLines       = 35
	tailLines       = 20
)

func isTTY(f *os.File) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// BoundText applies head+tail bounding unless full is true.
func BoundText(text string, full bool) string {
	if full {
		return text
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) <= defaultMaxLines {
		return text
	}
	omitted := len(lines) - headLines - tailLines
	var b strings.Builder
	b.WriteString(strings.Join(lines[:headLines], "\n"))
	fmt.Fprintf(&b, "\n... [%d lines omitted; re-run with --full to view all %d lines] ...\n", omitted, len(lines))
	b.WriteString(strings.Join(lines[len(lines)-tailLines:], "\n"))
	b.WriteByte('\n')
	return b.String()
}

func printText(w io.Writer, text string, full bool, next ...string) {
	out := BoundText(text, full)
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	_, _ = io.WriteString(w, out)
	if len(next) > 0 {
		fmt.Fprintf(w, "Next: %s\n", strings.Join(next, " | "))
	}
}

func printJSON(w io.Writer, v any, full bool) error {
	var b []byte
	var err error
	if isTTY(os.Stdout) {
		b, err = json.MarshalIndent(v, "", "  ")
	} else {
		b, err = json.Marshal(v)
	}
	if err != nil {
		return err
	}
	out := BoundText(string(b), full)
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	_, err = io.WriteString(w, out)
	return err
}

func printCLIError(w io.Writer, msg, fix string, next ...string) int {
	fmt.Fprintf(w, "error: %s\n", msg)
	if fix != "" {
		fmt.Fprintf(w, "fix:   %s\n", fix)
	}
	if len(next) > 0 {
		fmt.Fprintf(w, "Next:  %s\n", strings.Join(next, " | "))
	}
	return 1
}
