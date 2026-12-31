package runner

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/butttons/rig/internal/driver"
)

const (
	// TraceFileName is the default filename written inside the output directory.
	TraceFileName = "trace.json"

	// MaxTraceBodyBytes caps HTTP request/response body previews stored in trace.json.
	MaxTraceBodyBytes = 4096

	// TraceVersion identifies the trace JSON schema version.
	TraceVersion = "1"
)

// Trace captures the complete structured execution trace of a `rig run`.
type Trace struct {
	Version         string      `json:"version"`
	GeneratedAt     string      `json:"generated_at"`
	OutDir          string      `json:"out_dir,omitempty"`
	TotalFlows      int         `json:"total_flows"`
	Passed          int         `json:"passed"`
	Failed          int         `json:"failed"`
	Skipped         int         `json:"skipped"`
	TotalInvariants int         `json:"total_invariants"`
	DurationMS      int64       `json:"duration_ms"`
	Flows           []FlowTrace `json:"flows"`
}

// FlowTrace captures the trace of a single (flow, actor) execution.
type FlowTrace struct {
	FlowID     string      `json:"flow_id"`
	Actor      string      `json:"actor"`
	Plan       string      `json:"plan,omitempty"`
	Role       string      `json:"role,omitempty"`
	Tenant     string      `json:"tenant,omitempty"`
	Status     string      `json:"status"` // pass | fail | skip
	DurationMS int64       `json:"duration_ms"`
	Error      string      `json:"error,omitempty"`
	Steps      []StepTrace `json:"steps"`
}

// StepTrace captures the execution details of a single step within a flow.
type StepTrace struct {
	Index      int                       `json:"index"`
	Name       string                    `json:"name,omitempty"`
	Verb       string                    `json:"verb"`
	Target     string                    `json:"target,omitempty"`
	Status     string                    `json:"status"` // pass | fail | skip
	DurationMS int64                     `json:"duration_ms"`
	Error      string                    `json:"error,omitempty"`
	HTTP       *HTTPTrace                `json:"http,omitempty"`
	Visual     *VisualTrace              `json:"visual,omitempty"`
	Assertions []AssertionTrace          `json:"assertions,omitempty"`
	Invariants []driver.InvariantFailure `json:"invariants,omitempty"`
}

// HTTPTrace captures redacted HTTP request and response summaries.
type HTTPTrace struct {
	Method      string            `json:"method"`
	URL         string            `json:"url"`
	Status      int               `json:"status,omitempty"`
	ReqHeaders  map[string]string `json:"req_headers,omitempty"`
	ReqBody     string            `json:"req_body,omitempty"`
	RespHeaders map[string]string `json:"resp_headers,omitempty"`
	RespBody    string            `json:"resp_body,omitempty"`
}

// VisualTrace captures visual comparison metadata for a screenshot step.
type VisualTrace struct {
	State          string  `json:"state,omitempty"`
	Status         string  `json:"status,omitempty"` // match | changed | new | error
	ChangedPixels  int     `json:"changed_pixels,omitempty"`
	TotalPixels    int     `json:"total_pixels,omitempty"`
	ChangedPercent float64 `json:"changed_percent,omitempty"`
	BaselinePath   string  `json:"baseline_path,omitempty"`
	ActualPath     string  `json:"actual_path,omitempty"`
	DiffPath       string  `json:"diff_path,omitempty"`
}

// AssertionTrace captures an individual assertion result on a step.
type AssertionTrace struct {
	Label  string `json:"label"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail,omitempty"`
}

// SaveTrace writes trace.json inside outDir.
func SaveTrace(outDir string, tr *Trace) (string, error) {
	if tr == nil {
		return "", fmt.Errorf("nil trace")
	}
	if strings.TrimSpace(outDir) == "" {
		return "", fmt.Errorf("empty trace output directory")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", err
	}
	if tr.Version == "" {
		tr.Version = TraceVersion
	}
	if tr.GeneratedAt == "" {
		tr.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if tr.OutDir == "" {
		tr.OutDir = outDir
	}
	outPath := filepath.Join(outDir, TraceFileName)
	b, err := json.MarshalIndent(tr, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(outPath, b, 0o644); err != nil {
		return "", err
	}
	return outPath, nil
}

// LoadTrace reads and parses a trace.json file from either a directory or a file path.
func LoadTrace(pathOrDir string) (*Trace, string, error) {
	p := strings.TrimSpace(pathOrDir)
	if p == "" {
		return nil, "", fmt.Errorf("trace path is empty")
	}
	info, err := os.Stat(p)
	if err != nil {
		return nil, "", err
	}
	traceFile := p
	baseDir := filepath.Dir(p)
	if info.IsDir() {
		baseDir = p
		traceFile = filepath.Join(p, TraceFileName)
	}
	b, err := os.ReadFile(traceFile)
	if err != nil {
		return nil, "", fmt.Errorf("read trace %s: %w", traceFile, err)
	}
	var tr Trace
	if err := json.Unmarshal(b, &tr); err != nil {
		return nil, "", fmt.Errorf("parse trace %s: %w", traceFile, err)
	}
	if tr.OutDir == "" {
		tr.OutDir = baseDir
	}
	return &tr, baseDir, nil
}

// RedactSecrets masks known secret values and secret-named JSON fields in s.
func RedactSecrets(s string, secrets []string) string {
	return redactSecrets(s, secrets)
}

// RedactHeaders returns a shallow copy of http.Header with sensitive values masked.
func RedactHeaders(h http.Header, secrets []string) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string]string, len(h))
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		joined := strings.Join(h.Values(k), ", ")
		if isSensitiveHeaderName(k) {
			out[k] = "[REDACTED]"
		} else if strings.EqualFold(k, "location") {
			out[k] = redactSecrets(redactURLQueryParams(joined), secrets)
		} else {
			out[k] = redactSecrets(joined, secrets)
		}
	}
	return out
}

func isSensitiveHeaderName(name string) bool {
	lk := strings.ToLower(strings.TrimSpace(name))
	switch lk {
	case "authorization", "proxy-authorization", "cookie", "set-cookie",
		"x-api-key", "x-auth-token", "x-access-token", "x-session-token",
		"x-csrf-token", "x-hub-signature", "x-hub-signature-256", "stripe-signature":
		return true
	}
	for _, sub := range []string{"secret", "token", "password", "passwd", "api-key", "apikey", "credential", "cookie", "jwt", "session"} {
		if strings.Contains(lk, sub) {
			return true
		}
	}
	return false
}

func redactAndTruncateBody(raw []byte, secrets []string, maxBytes int) string {
	if len(raw) == 0 {
		return ""
	}
	if maxBytes <= 0 {
		maxBytes = MaxTraceBodyBytes
	}
	s := redactSecrets(string(raw), secrets)
	if len(s) > maxBytes {
		return s[:maxBytes] + "... [truncated]"
	}
	return s
}

func redactTrace(tr *Trace, secrets []string) {
	if tr == nil {
		return
	}
	for fi := range tr.Flows {
		fl := &tr.Flows[fi]
		fl.Error = redactSecrets(fl.Error, secrets)
		for si := range fl.Steps {
			st := &fl.Steps[si]
			st.Target = redactSecrets(st.Target, secrets)
			st.Error = redactSecrets(st.Error, secrets)
			if st.HTTP != nil {
				st.HTTP.URL = redactSecrets(st.HTTP.URL, secrets)
				st.HTTP.ReqHeaders = redactHeaderMap(st.HTTP.ReqHeaders, secrets)
				st.HTTP.RespHeaders = redactHeaderMap(st.HTTP.RespHeaders, secrets)
				if st.HTTP.ReqBody != "" {
					st.HTTP.ReqBody = redactAndTruncateBody([]byte(st.HTTP.ReqBody), secrets, MaxTraceBodyBytes)
				}
				if st.HTTP.RespBody != "" {
					st.HTTP.RespBody = redactAndTruncateBody([]byte(st.HTTP.RespBody), secrets, MaxTraceBodyBytes)
				}
			}
			for ai := range st.Assertions {
				st.Assertions[ai].Detail = redactSecrets(st.Assertions[ai].Detail, secrets)
			}
			for ii := range st.Invariants {
				st.Invariants[ii].Message = redactSecrets(st.Invariants[ii].Message, secrets)
				st.Invariants[ii].Detail = redactSecrets(st.Invariants[ii].Detail, secrets)
			}
			if st.Visual != nil {
				st.Visual.State = redactSecrets(st.Visual.State, secrets)
			}
		}
	}
}

func redactHeaderMap(m map[string]string, secrets []string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if isSensitiveHeaderName(k) {
			out[k] = "[REDACTED]"
		} else if strings.EqualFold(k, "location") {
			out[k] = redactSecrets(redactURLQueryParams(v), secrets)
		} else {
			out[k] = redactSecrets(v, secrets)
		}
	}
	return out
}

func buildTrace(outDir string, durationMS int64, flows []FlowTrace, secrets []string) *Trace {
	tr := &Trace{
		Version:     TraceVersion,
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		OutDir:      outDir,
		TotalFlows:  len(flows),
		DurationMS:  durationMS,
		Flows:       flows,
	}
	for _, fl := range flows {
		switch fl.Status {
		case "pass":
			tr.Passed++
		case "fail":
			tr.Failed++
		case "skip":
			tr.Skipped++
		}
		for _, st := range fl.Steps {
			tr.TotalInvariants += len(st.Invariants)
		}
	}
	redactTrace(tr, secrets)
	return tr
}
