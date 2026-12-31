package sim

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/butttons/rig/internal/config"
	"github.com/butttons/rig/internal/timeexpr"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

// LedgerEntry records every API request processed by the simulator.
type LedgerEntry struct {
	ID      string            `json:"id"`
	TS      string            `json:"ts"`
	Pack    string            `json:"pack"`
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Query   string            `json:"query,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    any               `json:"body,omitempty"`
	Status  int               `json:"status"`
	Fault   string            `json:"fault,omitempty"`
}

type activeFault struct {
	name      string
	spec      config.FaultSpec
	remaining int // -1 means persistent until cleared
}

type snapshotState struct {
	tables map[string][]map[string]any // keyed by sqlTableName(pack, table)
	faults map[string][]activeFault    // keyed by pack name
	ledger []LedgerEntry
}

type compiledRoute struct {
	pack     *config.Pack
	spec     config.RouteSpec
	segments []string
}

const (
	maxSimBodyBytes     = 10 << 20 // 10 MiB safety cap
	maxWebhookRespBytes = 4 << 20  // 4 MiB safety cap
	maxNamespaces       = 128
	maxNamespaceLen     = 64
	maxSnapshots        = 64
	maxSeedRows         = 10000
	maxActiveFaults     = 256
	maxLedgerEntries    = 2000
	maxLedgerBodyBytes  = 64 << 10 // 64 KiB
)

var (
	reNamespace       = regexp.MustCompile(`^[a-zA-Z0-9._:/-]+$`)
	rePackIdent       = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]*$`)
	reSQLIdent        = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	reOrderBy         = regexp.MustCompile(`(?i)^[a-z_][a-z0-9_]*(\s+(asc|desc))?(\s*,\s*[a-z_][a-z0-9_]*(\s+(asc|desc))?)*$`)
	reQueryTemplate   = regexp.MustCompile(`^\{\{\s*query\.([a-zA-Z0-9_.-]+)\s*\}\}$`)
	reParamsTemplate  = regexp.MustCompile(`^\{\{\s*params\.([a-zA-Z0-9_.-]+)\s*\}\}$`)
	sensitiveHdrNames = map[string]bool{
		"authorization": true,
		"cookie":        true,
		"set-cookie":    true,
		"x-api-key":     true,
		"x-auth-token":  true,
	}
)

type simHTTPError struct {
	status int
	msg    string
}

func (e simHTTPError) Error() string { return e.msg }

func isLoopbackHost(host string) bool {
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// Engine is a generic, stateful, SQLite-backed HTTP/SSE/Webhook simulator.
type Engine struct {
	mu         sync.Mutex
	db         *sql.DB
	packs      map[string]*config.Pack
	packOrder  []string
	routes     []compiledRoute
	colTypes   map[string]map[string]string // sqlTable -> colName -> UPPER type
	secrets    map[string]string
	faults     map[string][]activeFault
	ledger     []LedgerEntry
	snapshots  map[string]*snapshotState
	snapOrder  []string
	snapSeq    int
	client     *http.Client
	nowFn      func() time.Time
	nsMu       sync.RWMutex
	namespaces map[string]*Engine
}

// NewEngine creates an in-memory SQLite simulator engine loaded with packs.
func NewEngine(packs []*config.Pack, secrets map[string]string) (*Engine, error) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, fmt.Errorf("open sqlite :memory:: %w", err)
	}
	db.SetMaxOpenConns(1)

	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			if !isLoopbackHost(req.URL.Hostname()) {
				return fmt.Errorf("Law #1 violation: webhook redirect target %q must be loopback (127.0.0.1, localhost, or ::1)", req.URL.String())
			}
			return nil
		},
	}

	e := &Engine{
		db:         db,
		packs:      make(map[string]*config.Pack, len(packs)),
		colTypes:   make(map[string]map[string]string),
		secrets:    cloneStringMap(secrets),
		faults:     make(map[string][]activeFault),
		snapshots:  make(map[string]*snapshotState),
		client:     client,
		nowFn:      timeexpr.Now,
		namespaces: make(map[string]*Engine),
	}

	for _, p := range packs {
		if err := e.registerPackLocked(p); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return e, nil
}

// Packs returns the loaded packs in registration order.
func (e *Engine) Packs() []*config.Pack {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]*config.Pack, 0, len(e.packOrder))
	for _, name := range e.packOrder {
		out = append(out, e.packs[name])
	}
	return out
}

// Close releases the underlying SQLite connection and any lazy namespace engines.
func (e *Engine) Close() error {
	e.nsMu.Lock()
	children := make([]*Engine, 0, len(e.namespaces))
	for _, child := range e.namespaces {
		children = append(children, child)
	}
	clear(e.namespaces)
	e.nsMu.Unlock()

	for _, child := range children {
		_ = child.Close()
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.db != nil {
		return e.db.Close()
	}
	return nil
}

func (e *Engine) engineForNamespace(rawNS string) (*Engine, error) {
	ns := strings.TrimSpace(rawNS)
	if ns == "" || ns == "default" {
		return e, nil
	}
	if len(ns) > maxNamespaceLen || !reNamespace.MatchString(ns) {
		return nil, simHTTPError{status: http.StatusBadRequest, msg: fmt.Sprintf("invalid X-Rig-Namespace %q (max %d chars, [a-zA-Z0-9._-]+)", ns, maxNamespaceLen)}
	}

	e.nsMu.RLock()
	child, ok := e.namespaces[ns]
	e.nsMu.RUnlock()
	if ok {
		return child, nil
	}

	e.nsMu.Lock()
	defer e.nsMu.Unlock()
	if child, ok := e.namespaces[ns]; ok {
		return child, nil
	}
	if len(e.namespaces) >= maxNamespaces {
		return nil, simHTTPError{status: http.StatusTooManyRequests, msg: fmt.Sprintf("namespace limit exceeded (max %d)", maxNamespaces)}
	}

	e.mu.Lock()
	packsList := make([]*config.Pack, 0, len(e.packOrder))
	for _, name := range e.packOrder {
		packsList = append(packsList, e.packs[name])
	}
	secrets := cloneStringMap(e.secrets)
	nowFn := e.nowFn
	e.mu.Unlock()

	child, err := NewEngine(packsList, secrets)
	if err != nil {
		return nil, fmt.Errorf("create namespace %q: %w", ns, err)
	}
	child.nowFn = nowFn
	e.namespaces[ns] = child
	return child, nil
}

// Clone creates an independent in-memory Engine copy with the current state (tables, faults, ledger).
func (e *Engine) Clone() (*Engine, error) {
	e.mu.Lock()
	packsList := make([]*config.Pack, 0, len(e.packOrder))
	for _, name := range e.packOrder {
		packsList = append(packsList, e.packs[name])
	}
	snap, err := e.captureSnapshotLocked()
	secrets := cloneStringMap(e.secrets)
	e.mu.Unlock()
	if err != nil {
		return nil, err
	}

	clone, err := NewEngine(packsList, secrets)
	if err != nil {
		return nil, err
	}
	clone.mu.Lock()
	defer clone.mu.Unlock()
	if err := clone.applySnapshotLocked(snap); err != nil {
		_ = clone.db.Close()
		return nil, err
	}
	return clone, nil
}

func sqlTableName(packName, tableName string) string {
	safePack := strings.ReplaceAll(packName, "-", "_")
	return fmt.Sprintf("p_%s__%s", safePack, tableName)
}

func (e *Engine) registerPackLocked(p *config.Pack) error {
	if !rePackIdent.MatchString(p.Name) {
		return fmt.Errorf("invalid pack name %q (must match ^[a-zA-Z][a-zA-Z0-9_-]*$)", p.Name)
	}
	if _, exists := e.packs[p.Name]; exists {
		return fmt.Errorf("duplicate pack %q", p.Name)
	}
	e.packs[p.Name] = p
	e.packOrder = append(e.packOrder, p.Name)

	for _, tbl := range p.Tables {
		if !reSQLIdent.MatchString(tbl.Name) {
			return fmt.Errorf("invalid table identifier %q in pack %q", tbl.Name, p.Name)
		}
		tname := sqlTableName(p.Name, tbl.Name)
		colMap := make(map[string]string, len(tbl.Columns))
		colsDDL := make([]string, 0, len(tbl.Columns))
		for _, col := range tbl.Columns {
			if !reSQLIdent.MatchString(col.Name) {
				return fmt.Errorf("invalid column identifier %q in table %s.%s", col.Name, p.Name, tbl.Name)
			}
			ct := strings.ToUpper(col.Type)
			if ct == "" {
				ct = "TEXT"
			}
			colMap[col.Name] = ct
			sqlType := "TEXT"
			switch ct {
			case "INTEGER", "BOOLEAN":
				sqlType = "INTEGER"
			case "REAL":
				sqlType = "REAL"
			}
			def := fmt.Sprintf(`"%s" %s`, col.Name, sqlType)
			if col.PrimaryKey {
				def += " PRIMARY KEY"
			}
			colsDDL = append(colsDDL, def)
		}
		e.colTypes[tname] = colMap
		ddl := fmt.Sprintf(`CREATE TABLE "%s" (%s);`, tname, strings.Join(colsDDL, ", "))
		if _, err := e.db.Exec(ddl); err != nil {
			return fmt.Errorf("create table %s.%s: %w", p.Name, tbl.Name, err)
		}
		if len(tbl.Seed) > 0 {
			if err := e.insertRowsLocked(p.Name, tbl.Name, expandSeedRows(tbl.Seed, e.nowFn())); err != nil {
				return fmt.Errorf("seed table %s.%s: %w", p.Name, tbl.Name, err)
			}
		}
	}

	for _, r := range p.Routes {
		fullPath := r.Path
		if p.BasePath != "" && !strings.HasPrefix(fullPath, p.BasePath) {
			fullPath = strings.TrimRight(p.BasePath, "/") + "/" + strings.TrimLeft(r.Path, "/")
		}
		e.routes = append(e.routes, compiledRoute{
			pack:     p,
			spec:     r,
			segments: splitPath(fullPath),
		})
	}
	return nil
}

// Reset restores all tables to their initial pack seeds and clears active faults and ledger.
func (e *Engine) Reset() error {
	e.mu.Lock()
	defer e.mu.Unlock()

	tx, err := e.db.Begin()
	if err != nil {
		return err
	}
	for _, pname := range e.packOrder {
		p := e.packs[pname]
		for _, tbl := range p.Tables {
			tname := sqlTableName(p.Name, tbl.Name)
			if _, err := tx.Exec(fmt.Sprintf(`DELETE FROM "%s"`, tname)); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	for _, pname := range e.packOrder {
		p := e.packs[pname]
		for _, tbl := range p.Tables {
			if len(tbl.Seed) > 0 {
				if err := e.insertRowsLocked(p.Name, tbl.Name, expandSeedRows(tbl.Seed, e.nowFn())); err != nil {
					return err
				}
			}
		}
	}
	e.faults = make(map[string][]activeFault)
	e.ledger = nil
	e.snapshots = make(map[string]*snapshotState)
	e.snapOrder = nil
	return nil
}

// Snapshot captures all table data, active faults, and ledger into memory and returns a snapshot ID.
func (e *Engine) Snapshot() (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	snap, err := e.captureSnapshotLocked()
	if err != nil {
		return "", err
	}
	for len(e.snapOrder) >= maxSnapshots {
		oldest := e.snapOrder[0]
		e.snapOrder = e.snapOrder[1:]
		delete(e.snapshots, oldest)
	}
	e.snapSeq++
	id := fmt.Sprintf("snap_%d", e.snapSeq)
	e.snapshots[id] = snap
	e.snapOrder = append(e.snapOrder, id)
	return id, nil
}

// Restore restores a previously captured snapshot ID.
func (e *Engine) Restore(id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	snap, ok := e.snapshots[id]
	if !ok {
		return fmt.Errorf("unknown snapshot %q", id)
	}
	return e.applySnapshotLocked(snap)
}

// Seed inserts or replaces rows into a pack table.
func (e *Engine) Seed(packName, tableName string, rows []map[string]any) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.packs[packName]; !ok {
		return fmt.Errorf("unknown pack %q", packName)
	}
	return e.insertRowsLocked(packName, tableName, expandSeedRows(rows, e.nowFn()))
}

// SetFault activates a named fault on a pack, or clears all faults on that pack when clear=true.
func (e *Engine) SetFault(packName, faultName string, clear bool, count int) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, ok := e.packs[packName]
	if !ok {
		return fmt.Errorf("unknown pack %q", packName)
	}
	if clear {
		delete(e.faults, packName)
		return nil
	}
	spec, ok := p.Faults[faultName]
	if !ok {
		return fmt.Errorf("unknown fault %q in pack %q", faultName, packName)
	}
	rem := -1
	if count > 0 {
		rem = count
	} else if spec.Count > 0 {
		rem = spec.Count
	} else if spec.Once {
		rem = 1
	}
	if len(e.faults[packName]) >= maxActiveFaults {
		return fmt.Errorf("active fault limit exceeded (max %d) in pack %q", maxActiveFaults, packName)
	}
	e.faults[packName] = append(e.faults[packName], activeFault{
		name:      faultName,
		spec:      spec,
		remaining: rem,
	})
	return nil
}

// Ledger returns recorded outbound calls, optionally filtered by pack, method, and path substring.
func (e *Engine) Ledger(packFilter, methodFilter, pathContains string) []LedgerEntry {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]LedgerEntry, 0, len(e.ledger))
	for _, entry := range e.ledger {
		if packFilter != "" && entry.Pack != packFilter {
			continue
		}
		if methodFilter != "" && !strings.EqualFold(entry.Method, methodFilter) {
			continue
		}
		if pathContains != "" && !strings.Contains(entry.Path, pathContains) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// TriggerWebhook signs payload using packName's signer and POSTs to target (must be loopback).
func (e *Engine) TriggerWebhook(ctx context.Context, packName, signerName, target string, payload any, extraHeaders map[string]string) (int, []byte, string, string, error) {
	u, err := url.Parse(target)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return 0, nil, "", "", fmt.Errorf("invalid webhook target %q", target)
	}
	host := u.Hostname()
	if !isLoopbackHost(host) {
		return 0, nil, "", "", fmt.Errorf("Law #1 violation: webhook target %q must be loopback (127.0.0.1, localhost, or ::1)", target)
	}

	e.mu.Lock()
	p, ok := e.packs[packName]
	secretOverride := e.secrets[packName]
	now := e.nowFn()
	e.mu.Unlock()
	if !ok {
		return 0, nil, "", "", fmt.Errorf("unknown pack %q", packName)
	}

	var bodyBytes []byte
	switch v := payload.(type) {
	case string:
		bodyBytes = []byte(timeexpr.ExpandAt(v, now))
	case []byte:
		bodyBytes = []byte(timeexpr.ExpandAt(string(v), now))
	default:
		bodyBytes, err = json.Marshal(timeexpr.ExpandAnyAt(payload, now))
		if err != nil {
			return 0, nil, "", "", err
		}
	}

	if signerName == "" {
		signerName = "webhook"
	}
	var sigHeader, sigValue string
	if spec, ok := p.Signers[signerName]; ok {
		sigHeader, sigValue, err = Sign(spec, bodyBytes, secretOverride, now)
		if err != nil {
			return 0, nil, "", "", err
		}
	} else if len(p.Signers) > 0 {
		valid := make([]string, 0, len(p.Signers))
		for name := range p.Signers {
			valid = append(valid, name)
		}
		sort.Strings(valid)
		return 0, nil, "", "", fmt.Errorf("unknown signer %q in pack %q (valid: %s)", signerName, packName, strings.Join(valid, ", "))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(bodyBytes))
	if err != nil {
		return 0, nil, "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range extraHeaders {
		req.Header.Set(k, timeexpr.ExpandAt(v, now))
	}
	if sigHeader != "" {
		req.Header.Set(sigHeader, sigValue)
	}

	resp, err := e.client.Do(req)
	if err != nil {
		return 0, nil, sigHeader, sigValue, err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxWebhookRespBytes))
	return resp.StatusCode, respBody, sigHeader, sigValue, nil
}

// Probe executes a single request directly against packName in-process without opening a socket.
func (e *Engine) Probe(packName, method, reqPath string, body []byte, headers map[string]string) (int, http.Header, []byte, error) {
	if !strings.HasPrefix(reqPath, "/") {
		reqPath = "/" + reqPath
	}
	target := "/" + packName + reqPath
	req := httptest.NewRequest(strings.ToUpper(method), target, bytes.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if len(body) > 0 && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec.Code, rec.Header(), rec.Body.Bytes(), nil
}

// ServeHTTP handles both /_sim/* control plane endpoints and simulated pack routes.
// Requests carrying X-Rig-Namespace are routed to an isolated lazy-cloned Engine per namespace.
func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	target, err := e.engineForNamespace(r.Header.Get("X-Rig-Namespace"))
	if err != nil {
		status := http.StatusInternalServerError
		if se, ok := err.(simHTTPError); ok {
			status = se.status
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	if strings.HasPrefix(r.URL.Path, "/_sim/") {
		target.handleControl(w, r)
		return
	}
	target.handlePackRequest(w, r)
}

func decodeControlJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxSimBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
			"error": fmt.Sprintf("request body exceeds maximum size of %d bytes", maxSimBodyBytes),
		})
		return false
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return false
	}
	return true
}

func (e *Engine) handleControl(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/_sim/reset":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
			return
		}
		if err := e.Reset(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"reset": true})

	case "/_sim/snapshot":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
			return
		}
		id, err := e.Snapshot()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"snapshot_id": id})

	case "/_sim/restore":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
			return
		}
		var req struct {
			SnapshotID string `json:"snapshot_id"`
		}
		if !decodeControlJSON(w, r, &req) {
			return
		}
		if err := e.Restore(req.SnapshotID); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"restored": req.SnapshotID})

	case "/_sim/seed":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
			return
		}
		var req struct {
			Pack  string           `json:"pack"`
			Table string           `json:"table"`
			Rows  []map[string]any `json:"rows"`
		}
		if !decodeControlJSON(w, r, &req) {
			return
		}
		if len(req.Rows) > maxSeedRows {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("seed row count %d exceeds maximum of %d", len(req.Rows), maxSeedRows)})
			return
		}
		if err := e.Seed(req.Pack, req.Table, req.Rows); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"seeded": len(req.Rows), "pack": req.Pack, "table": req.Table})

	case "/_sim/fault":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
			return
		}
		var req struct {
			Pack  string `json:"pack"`
			Fault string `json:"fault"`
			Clear bool   `json:"clear"`
			Count int    `json:"count"`
		}
		if !decodeControlJSON(w, r, &req) {
			return
		}
		if err := e.SetFault(req.Pack, req.Fault, req.Clear, req.Count); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pack": req.Pack, "fault": req.Fault, "cleared": req.Clear})

	case "/_sim/webhook":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
			return
		}
		var req struct {
			Pack    string            `json:"pack"`
			Signer  string            `json:"signer"`
			Target  string            `json:"target"`
			Payload any               `json:"payload"`
			Headers map[string]string `json:"headers"`
		}
		if !decodeControlJSON(w, r, &req) {
			return
		}
		status, body, sigHdr, sigVal, err := e.TriggerWebhook(r.Context(), req.Pack, req.Signer, req.Target, req.Payload, req.Headers)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":           status,
			"signature_header": sigHdr,
			"signature":        sigVal,
			"response_body":    string(body),
		})

	case "/_sim/ledger":
		q := r.URL.Query()
		entries := e.Ledger(q.Get("pack"), q.Get("method"), q.Get("path"))
		writeJSON(w, http.StatusOK, map[string]any{"count": len(entries), "entries": entries})

	case "/_sim/packs":
		e.mu.Lock()
		type routeSummary struct {
			Method string `json:"method"`
			Path   string `json:"path"`
			Op     string `json:"op"`
		}
		type packSummary struct {
			Name        string         `json:"name"`
			Description string         `json:"description,omitempty"`
			Routes      []routeSummary `json:"routes"`
			Tables      []string       `json:"tables,omitempty"`
			Signers     []string       `json:"signers,omitempty"`
			Faults      []string       `json:"faults,omitempty"`
		}
		out := make([]packSummary, 0, len(e.packOrder))
		for _, name := range e.packOrder {
			p := e.packs[name]
			var fnames []string
			for fn := range p.Faults {
				fnames = append(fnames, fn)
			}
			sort.Strings(fnames)
			var snames []string
			for sn := range p.Signers {
				snames = append(snames, sn)
			}
			sort.Strings(snames)
			var tnames []string
			for _, t := range p.Tables {
				tnames = append(tnames, t.Name)
			}
			sort.Strings(tnames)
			rs := make([]routeSummary, 0, len(p.Routes))
			for _, rt := range p.Routes {
				fullPath := rt.Path
				if p.BasePath != "" && !strings.HasPrefix(fullPath, p.BasePath) {
					fullPath = strings.TrimRight(p.BasePath, "/") + "/" + strings.TrimLeft(rt.Path, "/")
				}
				rs = append(rs, routeSummary{
					Method: strings.ToUpper(rt.Method),
					Path:   fullPath,
					Op:     rt.Op,
				})
			}
			out = append(out, packSummary{
				Name:        p.Name,
				Description: p.Description,
				Routes:      rs,
				Tables:      tnames,
				Signers:     snames,
				Faults:      fnames,
			})
		}
		e.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"packs": out})

	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown /_sim endpoint"})
	}
}

func (e *Engine) handlePackRequest(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxSimBodyBytes)
	rawBody, readErr := io.ReadAll(r.Body)
	if readErr != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
			"error": fmt.Sprintf("request body exceeds maximum size of %d bytes", maxSimBodyBytes),
		})
		return
	}
	parsedBody := parseRequestBody(r.Header.Get("Content-Type"), rawBody)
	rawBodyTrimmed := bytes.TrimSpace(rawBody)

	reqHeaders := make(map[string]string, len(r.Header))
	for k, vals := range r.Header {
		if len(vals) > 0 {
			reqHeaders[strings.ToLower(k)] = vals[0]
		}
	}
	queryMap := make(map[string]string, len(r.URL.Query()))
	for k, vals := range r.URL.Query() {
		if len(vals) > 0 {
			queryMap[k] = vals[0]
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	packHint := r.Header.Get("X-Rig-Pack")
	reqPath := r.URL.Path
	// Support /<packName>/<routePath> prefix.
	segs := splitPath(reqPath)
	if packHint == "" && len(segs) > 0 {
		if _, ok := e.packs[segs[0]]; ok {
			packHint = segs[0]
			reqPath = "/" + strings.Join(segs[1:], "/")
		}
	}

	// Match route.
	var matched *compiledRoute
	var params map[string]string
	reqSegs := splitPath(reqPath)
	for i := range e.routes {
		rt := &e.routes[i]
		if packHint != "" && rt.pack.Name != packHint {
			continue
		}
		if !strings.EqualFold(rt.spec.Method, r.Method) {
			continue
		}
		if p, ok := matchSegments(rt.segments, reqSegs); ok {
			matched = rt
			params = p
			break
		}
	}

	if matched == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error":  fmt.Sprintf("no simulator route matched %s %s", r.Method, r.URL.Path),
			"hint":   "inspect loaded packs via GET /_sim/packs or run `rig sim probe <pack> <METHOD> <path>`",
			"pack":   packHint,
			"method": r.Method,
			"path":   reqPath,
		})
		return
	}

	// Check active faults for this pack.
	if f, ok := e.consumeMatchingFaultLocked(matched.pack.Name, r.Method, reqSegs); ok {
		for k, v := range f.spec.Headers {
			w.Header().Set(k, v)
		}
		status := f.spec.Status
		if status == 0 {
			status = http.StatusInternalServerError
		}
		e.recordLedgerLocked(LedgerEntry{
			ID:      "req_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
			TS:      e.nowFn().Format(time.RFC3339Nano),
			Pack:    matched.pack.Name,
			Method:  r.Method,
			Path:    reqPath,
			Query:   r.URL.RawQuery,
			Headers: reqHeaders,
			Body:    parsedBody,
			Status:  status,
			Fault:   f.name,
		})
		writeJSON(w, status, f.spec.Body)
		return
	}

	ctx := &EvalContext{
		Params:  params,
		Query:   queryMap,
		Headers: reqHeaders,
		Body:    parsedBody,
		Now:     e.nowFn(),
	}

	var status int
	var respHeaders map[string]string
	var respPayload any
	var sseEvents []config.SSEEventSpec

	// Strict outbound request_schema validation (catches App -> Pack drift).
	if len(matched.spec.RequestSchema) > 0 {
		reqVal, parseViolation := parseRequestSchemaBody(r.Header.Get("Content-Type"), rawBodyTrimmed)
		var violations []config.SchemaViolation
		if parseViolation != nil {
			violations = []config.SchemaViolation{*parseViolation}
		} else {
			violations = config.ValidateJSONSchema("$", matched.spec.RequestSchema, reqVal)
		}
		if len(violations) > 0 {
			status = http.StatusUnprocessableEntity
			respPayload = map[string]any{
				"error":      "rig_request_schema_violation",
				"pack":       matched.pack.Name,
				"route":      strings.ToUpper(r.Method) + " " + matched.spec.Path,
				"violations": violations,
			}
			if matched.spec.RecordLedger == nil || *matched.spec.RecordLedger {
				e.recordLedgerLocked(LedgerEntry{
					ID:      "req_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
					TS:      e.nowFn().Format(time.RFC3339Nano),
					Pack:    matched.pack.Name,
					Method:  r.Method,
					Path:    reqPath,
					Query:   r.URL.RawQuery,
					Headers: reqHeaders,
					Body:    parsedBody,
					Status:  status,
				})
			}
			if matched.spec.Op == "static" && respPayload == nil && status != http.StatusNoContent && config.SchemaAllowsNull(matched.spec.ResponseSchema) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte("null"))
		return
	}

	writeJSON(w, status, respPayload)
			return
		}
	}

	var err error
	status, respHeaders, respPayload, sseEvents, err = e.executeRouteLocked(matched, ctx)
	if err != nil {
		status = http.StatusBadRequest
		respPayload = map[string]any{"error": err.Error()}
	}

	if matched.spec.RecordLedger == nil || *matched.spec.RecordLedger {
		e.recordLedgerLocked(LedgerEntry{
			ID:      "req_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
			TS:      e.nowFn().Format(time.RFC3339Nano),
			Pack:    matched.pack.Name,
			Method:  r.Method,
			Path:    reqPath,
			Query:   r.URL.RawQuery,
			Headers: reqHeaders,
			Body:    parsedBody,
			Status:  status,
		})
	}

	for k, v := range respHeaders {
		w.Header().Set(k, v)
	}

	if matched.spec.Op == "sse" && err == nil {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(status)
		for _, ev := range sseEvents {
			if ev.Event != "" {
				fmt.Fprintf(w, "event: %s\n", ev.Event)
			}
			if ev.ID != "" {
				fmt.Fprintf(w, "id: %s\n", ev.ID)
			}
			b, _ := json.Marshal(ev.Data)
			fmt.Fprintf(w, "data: %s\n\n", string(b))
		}
		return
	}

	if matched.spec.Op == "static" && respPayload == nil && status != http.StatusNoContent && config.SchemaAllowsNull(matched.spec.ResponseSchema) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte("null"))
		return
	}

	writeJSON(w, status, respPayload)
}

func (e *Engine) executeRouteLocked(rt *compiledRoute, ctx *EvalContext) (int, map[string]string, any, []config.SSEEventSpec, error) {
	spec := rt.spec
	respHeaders := make(map[string]string, len(spec.Headers))
	for k, v := range spec.Headers {
		if ev, ok := EvalValue(v, ctx); ok && ev != nil {
			respHeaders[k] = stringify(ev)
		}
	}

	// Validate required fields on body if specified.
	for _, field := range spec.RequiredFields {
		val, ok := lookupNested(ctx.Body, strings.Split(field, "."))
		if !ok || val == nil || val == "" {
			return http.StatusBadRequest, respHeaders, map[string]any{
				"error": map[string]any{
					"type":    "invalid_request_error",
					"message": fmt.Sprintf("missing required field %q", field),
				},
			}, nil, nil
		}
	}

	switch spec.Op {
	case "static":
		status := spec.Status
		if status == 0 {
			status = http.StatusOK
		}
		body, _ := EvalValue(spec.Response, ctx)
		return status, respHeaders, body, nil, nil

	case "sse":
		status := spec.Status
		if status == 0 {
			status = http.StatusOK
		}
		events := make([]config.SSEEventSpec, 0, len(spec.Events))
		for _, ev := range spec.Events {
			data, _ := EvalValue(ev.Data, ctx)
			evName := ev.Event
			if v, ok := EvalValue(ev.Event, ctx); ok && v != nil {
				evName = stringify(v)
			}
			evID := ev.ID
			if v, ok := EvalValue(ev.ID, ctx); ok && v != nil {
				evID = stringify(v)
			}
			events = append(events, config.SSEEventSpec{Event: evName, ID: evID, Data: data})
		}
		return status, respHeaders, nil, events, nil

	case "select":
		rows, err := e.selectRowsLocked(rt.pack.Name, spec.Table, spec.Where, spec.OrderBy, spec.Limit, ctx)
		if err != nil {
			if se, ok := err.(simHTTPError); ok {
				return se.status, respHeaders, map[string]any{"error": se.msg}, nil, nil
			}
			return http.StatusInternalServerError, respHeaders, nil, nil, err
		}
		if spec.Single {
			if len(rows) == 0 {
				nfStatus := spec.NotFoundStatus
				if nfStatus == 0 {
					nfStatus = http.StatusNotFound
				}
				nfBody := spec.NotFoundBody
				if nfBody == nil {
					nfBody = map[string]any{"error": "not found"}
				}
				return nfStatus, respHeaders, nfBody, nil, nil
			}
			ctx.Row = rows[0]
			ctx.Rows = rows
		} else {
			ctx.Rows = rows
		}
		status := spec.Status
		if status == 0 {
			status = http.StatusOK
		}
		if spec.Response != nil {
			body, _ := EvalValue(spec.Response, ctx)
			return status, respHeaders, body, nil, nil
		}
		if spec.Single {
			return status, respHeaders, ctx.Row, nil, nil
		}
		return status, respHeaders, map[string]any{"data": rows}, nil, nil

	case "insert":
		row := make(map[string]any, len(spec.Values))
		for col, tmpl := range spec.Values {
			val, ok := EvalValue(tmpl, ctx)
			if ok {
				row[col] = val
			}
		}
		if err := e.insertRowsLocked(rt.pack.Name, spec.Table, []map[string]any{row}); err != nil {
			return http.StatusInternalServerError, respHeaders, nil, nil, err
		}
		ctx.Row = row
		status := spec.Status
		if status == 0 {
			status = http.StatusCreated
		}
		if spec.Response != nil {
			body, _ := EvalValue(spec.Response, ctx)
			return status, respHeaders, body, nil, nil
		}
		return status, respHeaders, row, nil, nil

	case "update":
		updated, err := e.updateRowsLocked(rt.pack.Name, spec.Table, spec.Where, spec.Set, ctx)
		if err != nil {
			if se, ok := err.(simHTTPError); ok {
				return se.status, respHeaders, map[string]any{"error": se.msg}, nil, nil
			}
			return http.StatusInternalServerError, respHeaders, nil, nil, err
		}
		if len(updated) == 0 {
			nfStatus := spec.NotFoundStatus
			if nfStatus == 0 {
				nfStatus = http.StatusNotFound
			}
			nfBody := spec.NotFoundBody
			if nfBody == nil {
				nfBody = map[string]any{"error": "not found"}
			}
			return nfStatus, respHeaders, nfBody, nil, nil
		}
		ctx.Row = updated[0]
		ctx.Rows = updated
		status := spec.Status
		if status == 0 {
			status = http.StatusOK
		}
		if spec.Response != nil {
			body, _ := EvalValue(spec.Response, ctx)
			return status, respHeaders, body, nil, nil
		}
		return status, respHeaders, ctx.Row, nil, nil

	case "delete":
		affected, err := e.deleteRowsLocked(rt.pack.Name, spec.Table, spec.Where, ctx)
		if err != nil {
			if se, ok := err.(simHTTPError); ok {
				return se.status, respHeaders, map[string]any{"error": se.msg}, nil, nil
			}
			return http.StatusInternalServerError, respHeaders, nil, nil, err
		}
		if spec.Single && affected == 0 {
			nfStatus := spec.NotFoundStatus
			if nfStatus == 0 {
				nfStatus = http.StatusNotFound
			}
			nfBody := spec.NotFoundBody
			if nfBody == nil {
				nfBody = map[string]any{"error": "not found"}
			}
			return nfStatus, respHeaders, nfBody, nil, nil
		}
		status := spec.Status
		if status == 0 {
			status = http.StatusOK
		}
		if spec.Response != nil {
			body, _ := EvalValue(spec.Response, ctx)
			return status, respHeaders, body, nil, nil
		}
		return status, respHeaders, map[string]any{"deleted": true, "affected": affected}, nil, nil
	}

	return http.StatusInternalServerError, respHeaders, nil, nil, fmt.Errorf("unsupported op %q", spec.Op)
}

func expandSeedRows(rows []map[string]any, now time.Time) []map[string]any {
	if len(rows) == 0 {
		return rows
	}
	out := make([]map[string]any, len(rows))
	for i, row := range rows {
		if expanded, ok := timeexpr.ExpandAnyAt(row, now).(map[string]any); ok {
			out[i] = expanded
		} else {
			out[i] = row
		}
	}
	return out
}

func (e *Engine) insertRowsLocked(packName, tableName string, rows []map[string]any) error {
	tname := sqlTableName(packName, tableName)
	colTypes, ok := e.colTypes[tname]
	if !ok {
		return fmt.Errorf("unknown table %s.%s", packName, tableName)
	}
	for _, row := range rows {
		cols := make([]string, 0, len(row))
		for c := range row {
			if _, valid := colTypes[c]; valid {
				cols = append(cols, c)
			}
		}
		sort.Strings(cols)
		if len(cols) == 0 {
			continue
		}
		quoted := make([]string, len(cols))
		placeholders := make([]string, len(cols))
		args := make([]any, len(cols))
		for i, c := range cols {
			quoted[i] = `"` + c + `"`
			placeholders[i] = "?"
			args[i] = encodeSQLValue(colTypes[c], row[c])
		}
		q := fmt.Sprintf(`INSERT OR REPLACE INTO "%s" (%s) VALUES (%s)`, tname, strings.Join(quoted, ", "), strings.Join(placeholders, ", "))
		if _, err := e.db.Exec(q, args...); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) selectRowsLocked(packName, tableName string, where map[string]string, orderBy string, limit int, ctx *EvalContext) ([]map[string]any, error) {
	if !reSQLIdent.MatchString(tableName) {
		return nil, simHTTPError{status: http.StatusBadRequest, msg: fmt.Sprintf("invalid table identifier %q", tableName)}
	}
	tname := sqlTableName(packName, tableName)
	colTypes, ok := e.colTypes[tname]
	if !ok {
		return nil, fmt.Errorf("unknown table %s.%s", packName, tableName)
	}
	clauses, args, err := buildWhereStrict(where, colTypes, ctx, false)
	if err != nil {
		return nil, err
	}
	q := fmt.Sprintf(`SELECT * FROM "%s"`, tname)
	if len(clauses) > 0 {
		q += " WHERE " + strings.Join(clauses, " AND ")
	}
	if ob := strings.TrimSpace(orderBy); ob != "" {
		if !reOrderBy.MatchString(ob) {
			return nil, simHTTPError{status: http.StatusBadRequest, msg: fmt.Sprintf("invalid order_by expression %q", orderBy)}
		}
		q += " ORDER BY " + ob
	}
	if limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", limit)
	}
	return e.queryRowsLocked(q, args, colTypes)
}

func (e *Engine) updateRowsLocked(packName, tableName string, where map[string]string, set map[string]any, ctx *EvalContext) ([]map[string]any, error) {
	if !reSQLIdent.MatchString(tableName) {
		return nil, simHTTPError{status: http.StatusBadRequest, msg: fmt.Sprintf("invalid table identifier %q", tableName)}
	}
	tname := sqlTableName(packName, tableName)
	colTypes, ok := e.colTypes[tname]
	if !ok {
		return nil, fmt.Errorf("unknown table %s.%s", packName, tableName)
	}
	whereClauses, whereArgs, err := buildWhereStrict(where, colTypes, ctx, true)
	if err != nil {
		return nil, err
	}
	var setClauses []string
	var args []any
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, col := range keys {
		ct, valid := colTypes[col]
		if !valid || !reSQLIdent.MatchString(col) {
			continue
		}
		val, present := EvalValue(set[col], ctx)
		if !present || val == nil {
			continue
		}
		setClauses = append(setClauses, fmt.Sprintf(`"%s" = ?`, col))
		args = append(args, encodeSQLValue(ct, val))
	}
	if len(setClauses) > 0 {
		q := fmt.Sprintf(`UPDATE "%s" SET %s`, tname, strings.Join(setClauses, ", "))
		if len(whereClauses) > 0 {
			q += " WHERE " + strings.Join(whereClauses, " AND ")
		}
		allArgs := append(args, whereArgs...)
		res, err := e.db.Exec(q, allArgs...)
		if err != nil {
			return nil, err
		}
		affected, _ := res.RowsAffected()
		if affected == 0 {
			return nil, nil
		}
	}
	return e.selectRowsLocked(packName, tableName, where, "", 0, ctx)
}

func (e *Engine) deleteRowsLocked(packName, tableName string, where map[string]string, ctx *EvalContext) (int64, error) {
	if !reSQLIdent.MatchString(tableName) {
		return 0, simHTTPError{status: http.StatusBadRequest, msg: fmt.Sprintf("invalid table identifier %q", tableName)}
	}
	tname := sqlTableName(packName, tableName)
	colTypes, ok := e.colTypes[tname]
	if !ok {
		return 0, fmt.Errorf("unknown table %s.%s", packName, tableName)
	}
	clauses, args, err := buildWhereStrict(where, colTypes, ctx, true)
	if err != nil {
		return 0, err
	}
	q := fmt.Sprintf(`DELETE FROM "%s"`, tname)
	if len(clauses) > 0 {
		q += " WHERE " + strings.Join(clauses, " AND ")
	}
	res, err := e.db.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (e *Engine) queryRowsLocked(q string, args []any, colTypes map[string]string) ([]map[string]any, error) {
	rows, err := e.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0)
	for rows.Next() {
		dest := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range dest {
			ptrs[i] = &dest[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		rec := make(map[string]any, len(cols))
		for i, c := range cols {
			rec[c] = decodeSQLValue(colTypes[c], dest[i])
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (e *Engine) captureSnapshotLocked() (*snapshotState, error) {
	snap := &snapshotState{
		tables: make(map[string][]map[string]any, len(e.colTypes)),
		faults: make(map[string][]activeFault, len(e.faults)),
		ledger: append([]LedgerEntry(nil), e.ledger...),
	}
	for tname, colTypes := range e.colTypes {
		rows, err := e.queryRowsLocked(fmt.Sprintf(`SELECT * FROM "%s"`, tname), nil, colTypes)
		if err != nil {
			return nil, err
		}
		snap.tables[tname] = rows
	}
	for k, fl := range e.faults {
		snap.faults[k] = append([]activeFault(nil), fl...)
	}
	return snap, nil
}

func (e *Engine) applySnapshotLocked(snap *snapshotState) error {
	tx, err := e.db.Begin()
	if err != nil {
		return err
	}
	for tname, colTypes := range e.colTypes {
		if _, err := tx.Exec(fmt.Sprintf(`DELETE FROM "%s"`, tname)); err != nil {
			_ = tx.Rollback()
			return err
		}
		for _, row := range snap.tables[tname] {
			cols := make([]string, 0, len(row))
			for c := range row {
				if _, ok := colTypes[c]; ok {
					cols = append(cols, c)
				}
			}
			sort.Strings(cols)
			if len(cols) == 0 {
				continue
			}
			quoted := make([]string, len(cols))
			placeholders := make([]string, len(cols))
			args := make([]any, len(cols))
			for i, c := range cols {
				quoted[i] = `"` + c + `"`
				placeholders[i] = "?"
				args[i] = encodeSQLValue(colTypes[c], row[c])
			}
			q := fmt.Sprintf(`INSERT INTO "%s" (%s) VALUES (%s)`, tname, strings.Join(quoted, ", "), strings.Join(placeholders, ", "))
			if _, err := tx.Exec(q, args...); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	e.faults = make(map[string][]activeFault, len(snap.faults))
	for k, fl := range snap.faults {
		e.faults[k] = append([]activeFault(nil), fl...)
	}
	e.ledger = append([]LedgerEntry(nil), snap.ledger...)
	return nil
}

func (e *Engine) consumeMatchingFaultLocked(packName, method string, reqSegs []string) (activeFault, bool) {
	list := e.faults[packName]
	for i := range list {
		f := list[i]
		if f.spec.Match.Method != "" && !strings.EqualFold(f.spec.Match.Method, method) {
			continue
		}
		if f.spec.Match.Path != "" {
			if _, ok := matchSegments(splitPath(f.spec.Match.Path), reqSegs); !ok {
				continue
			}
		}
		if f.remaining > 0 {
			list[i].remaining--
			if list[i].remaining == 0 {
				e.faults[packName] = append(list[:i], list[i+1:]...)
			}
		}
		return f, true
	}
	return activeFault{}, false
}

func (e *Engine) recordLedgerLocked(entry LedgerEntry) {
	// Redact sensitive headers.
	if len(entry.Headers) > 0 {
		redacted := make(map[string]string, len(entry.Headers))
		for k, v := range entry.Headers {
			if sensitiveHdrNames[strings.ToLower(k)] {
				redacted[k] = "[REDACTED]"
			} else {
				redacted[k] = v
			}
		}
		entry.Headers = redacted
	}
	// Cap stored ledger body size.
	if entry.Body != nil {
		if b, err := json.Marshal(entry.Body); err == nil && len(b) > maxLedgerBodyBytes {
			entry.Body = map[string]any{
				"_truncated": true,
				"_bytes":     len(b),
				"_preview":   string(b[:maxLedgerBodyBytes]),
			}
		}
	}
	if len(e.ledger) >= maxLedgerEntries {
		e.ledger = append(e.ledger[len(e.ledger)-maxLedgerEntries+1:], entry)
		return
	}
	e.ledger = append(e.ledger, entry)
}

func isMaxBytesError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "http: request body too large")
}

func buildWhereStrict(where map[string]string, colTypes map[string]string, ctx *EvalContext, requireAll bool) ([]string, []any, error) {
	if len(where) == 0 {
		if requireAll {
			return nil, nil, simHTTPError{status: http.StatusBadRequest, msg: "unscoped mutation requires where filter"}
		}
		return nil, nil, nil
	}
	keys := make([]string, 0, len(where))
	for k := range where {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var clauses []string
	var args []any
	for _, col := range keys {
		if !reSQLIdent.MatchString(col) {
			return nil, nil, simHTTPError{status: http.StatusBadRequest, msg: fmt.Sprintf("invalid where column identifier %q", col)}
		}
		ct, ok := colTypes[col]
		if !ok {
			if requireAll {
				return nil, nil, simHTTPError{status: http.StatusBadRequest, msg: fmt.Sprintf("unknown filter column %q", col)}
			}
			continue
		}
		rawTmpl := strings.TrimSpace(where[col])
		val, present := EvalValue(where[col], ctx)

		// Detect empty/missing filter values cleanly.
		if !present || val == nil || val == "" {
			if requireAll {
				return nil, nil, simHTTPError{status: http.StatusBadRequest, msg: fmt.Sprintf("missing required filter %q", col)}
			}
			if m := reParamsTemplate.FindStringSubmatch(rawTmpl); len(m) == 2 {
				return nil, nil, simHTTPError{status: http.StatusBadRequest, msg: fmt.Sprintf("missing required path parameter %q", m[1])}
			}
			if m := reQueryTemplate.FindStringSubmatch(rawTmpl); len(m) == 2 {
				if _, supplied := ctx.Query[m[1]]; supplied {
					// Explicit empty query param (?customer=) matches empty string instead of all rows.
					clauses = append(clauses, fmt.Sprintf(`"%s" = ?`, col))
					args = append(args, "")
				}
				continue
			}
			continue
		}
		clauses = append(clauses, fmt.Sprintf(`"%s" = ?`, col))
		args = append(args, encodeSQLValue(ct, val))
	}
	return clauses, args, nil
}

func encodeSQLValue(colType string, v any) any {
	if v == nil {
		return nil
	}
	switch colType {
	case "JSON":
		b, _ := json.Marshal(v)
		return string(b)
	case "BOOLEAN":
		switch b := v.(type) {
		case bool:
			if b {
				return 1
			}
			return 0
		case string:
			if strings.EqualFold(b, "true") || b == "1" {
				return 1
			}
			return 0
		}
		return v
	default:
		return v
	}
}

func decodeSQLValue(colType string, v any) any {
	if v == nil {
		return nil
	}
	switch colType {
	case "JSON":
		var s string
		switch t := v.(type) {
		case string:
			s = t
		case []byte:
			s = string(t)
		default:
			return v
		}
		if s == "" {
			return nil
		}
		var out any
		if err := json.Unmarshal([]byte(s), &out); err == nil {
			return out
		}
		return s
	case "BOOLEAN":
		switch t := v.(type) {
		case int64:
			return t != 0
		case int:
			return t != 0
		case bool:
			return t
		}
	}
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return v
}

func parseRequestSchemaBody(contentType string, rawBodyTrimmed []byte) (any, *config.SchemaViolation) {
	if len(rawBodyTrimmed) == 0 {
		return map[string]any{}, nil
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "application/x-www-form-urlencoded") {
		vals, err := url.ParseQuery(string(rawBodyTrimmed))
		if err != nil {
			return nil, &config.SchemaViolation{
				Kind:     "type_mismatch",
				Path:     "$",
				Expected: "form-urlencoded",
				Actual:   "invalid_form",
				Message:  "$: request body is not valid application/x-www-form-urlencoded",
			}
		}
		out := make(map[string]any, len(vals))
		for k, v := range vals {
			if len(v) == 1 {
				out[k] = v[0]
			} else if len(v) > 1 {
				items := make([]any, len(v))
				for i, s := range v {
					items[i] = s
				}
				out[k] = items
			}
		}
		return out, nil
	}
	var reqVal any
	if err := json.Unmarshal(rawBodyTrimmed, &reqVal); err != nil {
		return nil, &config.SchemaViolation{
			Kind:     "type_mismatch",
			Path:     "$",
			Expected: "json",
			Actual:   "invalid_json",
			Message:  "$: request body is not valid JSON",
		}
	}
	return reqVal, nil
}

func parseRequestBody(contentType string, raw []byte) map[string]any {
	out := map[string]any{}
	if len(bytes.TrimSpace(raw)) == 0 {
		return out
	}
	if strings.Contains(strings.ToLower(contentType), "application/x-www-form-urlencoded") {
		vals, err := url.ParseQuery(string(raw))
		if err == nil {
			for k, v := range vals {
				if len(v) > 0 {
					out[k] = v[0]
				}
			}
			return out
		}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err == nil && m != nil {
		return m
	}
	out["_raw"] = string(raw)
	return out
}

func splitPath(p string) []string {
	trimmed := strings.Trim(p, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

func matchSegments(pattern, actual []string) (map[string]string, bool) {
	if len(pattern) != len(actual) {
		return nil, false
	}
	params := map[string]string{}
	for i := range pattern {
		pat := pattern[i]
		if strings.HasPrefix(pat, ":") {
			params[pat[1:]] = actual[i]
			continue
		}
		if pat == "*" {
			continue
		}
		if pat != actual[i] {
			return nil, false
		}
	}
	return params, true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if payload == nil {
		_, _ = w.Write([]byte("{}"))
		return
	}
	_ = json.NewEncoder(w).Encode(payload)
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
