package pgproxy

import (
	"regexp"
	"strings"
)

var (
	reWriteWord = regexp.MustCompile(`(?i)\b(insert|update|delete|merge|truncate|create|alter|drop|grant|revoke|copy|lock|call|do|vacuum|reindex|refresh|set|begin|commit|rollback|savepoint|prepare|deallocate)\b`)
	reForLock   = regexp.MustCompile(`(?i)\bfor\s+(update|no\s+key\s+update|share|key\s+share)\b`)
	reSelectInto = regexp.MustCompile(`(?i)\bselect\b[\s\S]*\binto\b`)
)

// StripLeadingSQLComments removes leading whitespace, -- line comments, and /* ... */ block comments.
func StripLeadingSQLComments(sql string) string {
	s := sql
	for {
		s = strings.TrimSpace(s)
		if strings.HasPrefix(s, "--") {
			if idx := strings.IndexByte(s, '\n'); idx >= 0 {
				s = s[idx+1:]
				continue
			}
			return ""
		}
		if strings.HasPrefix(s, "/*") {
			if idx := strings.Index(s[2:], "*/"); idx >= 0 {
				s = s[idx+4:]
				continue
			}
			return ""
		}
		return s
	}
}

// HasFreshMarker reports whether sql contains the freshMarker substring (case-insensitive).
func HasFreshMarker(sql, freshMarker string) bool {
	if strings.TrimSpace(freshMarker) == "" {
		return false
	}
	return strings.Contains(strings.ToLower(sql), strings.ToLower(freshMarker))
}

// IsCacheableSelect reports whether sql is a read-only SELECT (or read-only CTE)
// eligible for Hyperdrive-style read caching.
func IsCacheableSelect(sql, freshMarker string) bool {
	if HasFreshMarker(sql, freshMarker) {
		return false
	}
	clean := StripLeadingSQLComments(sql)
	if clean == "" {
		return false
	}
	upper := strings.ToUpper(clean)
	if !strings.HasPrefix(upper, "SELECT") && !strings.HasPrefix(upper, "WITH") {
		return false
	}
	// Multi-statement simple queries are not cached.
	trimmedSemi := strings.TrimRight(clean, " \t\r\n;")
	if strings.Contains(trimmedSemi, ";") {
		return false
	}
	if reWriteWord.MatchString(clean) {
		return false
	}
	if reForLock.MatchString(clean) {
		return false
	}
	if reSelectInto.MatchString(clean) {
		return false
	}
	return true
}

// IsWriteQuery reports whether sql mutates state (used to track stale-after-write serves).
func IsWriteQuery(sql string) bool {
	clean := StripLeadingSQLComments(sql)
	if clean == "" {
		return false
	}
	upper := strings.ToUpper(clean)
	for _, prefix := range []string{"INSERT", "UPDATE", "DELETE", "MERGE", "TRUNCATE", "CREATE", "ALTER", "DROP"} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	if strings.HasPrefix(upper, "WITH") && reWriteWord.MatchString(clean) {
		return true
	}
	return false
}
