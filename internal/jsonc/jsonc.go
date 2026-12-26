package jsonc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// SyntaxError reports a JSONC/JSON syntax error with 1-based line and column.
type SyntaxError struct {
	Line    int
	Column  int
	Message string
	Err     error
}

func (e *SyntaxError) Error() string {
	return fmt.Sprintf("line %d, col %d: %s", e.Line, e.Column, e.Message)
}

func (e *SyntaxError) Unwrap() error {
	return e.Err
}

// Strip removes // line comments, /* block comments */, and trailing commas
// before '}' or ']' while preserving string literals and newline positions.
func Strip(src []byte) ([]byte, error) {
	noComments, err := stripComments(src)
	if err != nil {
		return nil, err
	}
	return stripTrailingCommas(noComments), nil
}

func stripComments(src []byte) ([]byte, error) {
	out := make([]byte, 0, len(src))
	n := len(src)
	inString := false
	escaped := false

	for i := 0; i < n; i++ {
		ch := src[i]
		if inString {
			out = append(out, ch)
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}

		if ch == '"' {
			inString = true
			out = append(out, ch)
			continue
		}

		if ch == '/' && i+1 < n {
			next := src[i+1]
			if next == '/' {
				// Line comment: replace with spaces up to newline.
				out = append(out, ' ', ' ')
				i += 2
				for i < n && src[i] != '\n' && src[i] != '\r' {
					out = append(out, ' ')
					i++
				}
				if i < n {
					out = append(out, src[i])
				}
				continue
			}
			if next == '*' {
				startOffset := i
				out = append(out, ' ', ' ')
				i += 2
				closed := false
				for i < n {
					if src[i] == '*' && i+1 < n && src[i+1] == '/' {
						out = append(out, ' ', ' ')
						i++
						closed = true
						break
					}
					if src[i] == '\n' || src[i] == '\r' {
						out = append(out, src[i])
					} else {
						out = append(out, ' ')
					}
					i++
				}
				if !closed {
					line, col := LineCol(src, int64(startOffset))
					return nil, &SyntaxError{
						Line:    line,
						Column:  col,
						Message: "unterminated block comment /* ... */",
					}
				}
				continue
			}
		}

		out = append(out, ch)
	}

	return out, nil
}

func stripTrailingCommas(src []byte) []byte {
	out := make([]byte, 0, len(src))
	n := len(src)
	inString := false
	escaped := false

	for i := 0; i < n; i++ {
		ch := src[i]
		if inString {
			out = append(out, ch)
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}

		if ch == '"' {
			inString = true
			out = append(out, ch)
			continue
		}

		if ch == ',' {
			// Look ahead past whitespace to see if next token is } or ].
			j := i + 1
			for j < n && isWhitespace(src[j]) {
				j++
			}
			if j < n && (src[j] == '}' || src[j] == ']') {
				out = append(out, ' ')
				continue
			}
		}

		out = append(out, ch)
	}

	return out
}

func isWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// Unmarshal strips JSONC syntax and unmarshals into dst.
func Unmarshal(src []byte, dst any) error {
	clean, err := Strip(src)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(clean)) == 0 {
		return &SyntaxError{Line: 1, Column: 1, Message: "empty JSONC document"}
	}
	if err := json.Unmarshal(clean, dst); err != nil {
		var syn *json.SyntaxError
		if errors.As(err, &syn) {
			line, col := LineCol(clean, syn.Offset)
			return &SyntaxError{
				Line:    line,
				Column:  col,
				Message: syn.Error(),
				Err:     err,
			}
		}
		return err
	}
	return nil
}

// LineCol returns 1-based line and column for a byte offset.
func LineCol(src []byte, offset int64) (int, int) {
	if offset < 0 {
		return 1, 1
	}
	if int(offset) > len(src) {
		offset = int64(len(src))
	}
	line, col := 1, 1
	for i := int64(0); i < offset; i++ {
		if src[i] == '\n' {
			line++
			col = 1
		} else {
			col++
		}
	}
	return line, col
}
