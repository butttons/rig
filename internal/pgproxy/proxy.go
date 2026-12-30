package pgproxy

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgproto3/v2"
)

// Options configures a Hyperdrive-mimicking wire-level Postgres proxy.
type Options struct {
	ListenAddr   string
	UpstreamAddr string
	ReadCacheTTL time.Duration
	FreshMarker  string
	Now          func() time.Time
}

// StatsSnapshot captures live cache and stale-read metrics.
type StatsSnapshot struct {
	Hits            uint64 `json:"hits"`
	Misses          uint64 `json:"misses"`
	Bypasses        uint64 `json:"bypasses"`
	Writes          uint64 `json:"writes"`
	StaleAfterWrite uint64 `json:"stale_after_write"`
	Entries         int    `json:"entries"`
	ReadCacheTTL    string `json:"read_cache_ttl"`
	FreshMarker     string `json:"fresh_marker"`
}

const (
	maxCacheEntries        = 4096
	maxCacheBytes          = 64 << 20 // 64 MiB
	maxCachedResponseBytes = 4 << 20  // 4 MiB
	startupDeadline        = 30 * time.Second
)

type cacheEntry struct {
	key        string
	wireBytes  []byte
	expiresAt  time.Time
	writeEpoch uint64
	elem       *list.Element
}

// Proxy is a wire-level Postgres proxy that caches read-only SELECT responses
// for ReadCacheTTL and intentionally never invalidates on writes.
type Proxy struct {
	opts Options

	mu         sync.RWMutex
	cache      map[string]*cacheEntry
	lru        *list.List
	cacheBytes int64

	hits            atomic.Uint64
	misses          atomic.Uint64
	bypasses        atomic.Uint64
	writes          atomic.Uint64
	staleAfterWrite atomic.Uint64
	writeEpoch      atomic.Uint64

	lnMu    sync.Mutex
	ln      net.Listener
	connsMu sync.Mutex
	conns   map[net.Conn]struct{}
	connSeq atomic.Uint64
}

// New creates a new Proxy with sensible defaults.
func New(opts Options) *Proxy {
	if opts.ReadCacheTTL == 0 {
		opts.ReadCacheTTL = 60 * time.Second
	}
	if opts.FreshMarker == "" {
		opts.FreshMarker = "now() is not null"
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Proxy{
		opts:  opts,
		cache: make(map[string]*cacheEntry),
		lru:   list.New(),
		conns: make(map[net.Conn]struct{}),
	}
}

// Stats returns a point-in-time snapshot of proxy counters.
func (p *Proxy) Stats() StatsSnapshot {
	p.mu.RLock()
	entries := len(p.cache)
	p.mu.RUnlock()
	return StatsSnapshot{
		Hits:            p.hits.Load(),
		Misses:          p.misses.Load(),
		Bypasses:        p.bypasses.Load(),
		Writes:          p.writes.Load(),
		StaleAfterWrite: p.staleAfterWrite.Load(),
		Entries:         entries,
		ReadCacheTTL:    p.opts.ReadCacheTTL.String(),
		FreshMarker:     p.opts.FreshMarker,
	}
}

// ClearCache removes all cached entries (does not happen automatically on writes).
func (p *Proxy) ClearCache() {
	p.mu.Lock()
	clear(p.cache)
	p.lru.Init()
	p.cacheBytes = 0
	p.mu.Unlock()
}

// StatsHandler exposes GET /_pg/stats and POST /_pg/cache/clear.
func (p *Proxy) StatsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/_pg/stats", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(p.Stats())
	})
	mux.HandleFunc("/_pg/cache/clear", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		p.ClearCache()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"cleared": true})
	})
	return mux
}

// ListenAndServe starts accepting Postgres client connections on opts.ListenAddr.
func (p *Proxy) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", p.opts.ListenAddr)
	if err != nil {
		return fmt.Errorf("pgproxy listen %s: %w", p.opts.ListenAddr, err)
	}
	return p.Serve(ctx, ln)
}

// Serve accepts Postgres connections on ln until ctx is cancelled.
func (p *Proxy) Serve(ctx context.Context, ln net.Listener) error {
	p.lnMu.Lock()
	p.ln = ln
	p.lnMu.Unlock()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = ln.Close()
			p.closeAllConns()
		case <-done:
			return
		}
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go p.handleConn(ctx, conn)
	}
}

func (p *Proxy) trackConn(c net.Conn) {
	p.connsMu.Lock()
	p.conns[c] = struct{}{}
	p.connsMu.Unlock()
}

func (p *Proxy) untrackConn(c net.Conn) {
	p.connsMu.Lock()
	delete(p.conns, c)
	p.connsMu.Unlock()
}

func (p *Proxy) closeAllConns() {
	p.connsMu.Lock()
	list := make([]net.Conn, 0, len(p.conns))
	for c := range p.conns {
		list = append(list, c)
	}
	clear(p.conns)
	p.connsMu.Unlock()
	for _, c := range list {
		_ = c.Close()
	}
}

func connIdentityKey(startup *pgproto3.StartupMessage) string {
	if startup == nil || len(startup.Parameters) == 0 {
		return ""
	}
	keys := make([]string, 0, len(startup.Parameters))
	for k := range startup.Parameters {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(startup.Parameters[k])
		b.WriteByte(0)
	}
	return b.String()
}

var reSetConfig = regexp.MustCompile(`(?i)\bset_config\s*\(`)

func normalizeSQLForInspection(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	n := len(sql)
	inSingle := false
	for i := 0; i < n; {
		ch := sql[i]
		if inSingle {
			b.WriteByte(ch)
			if ch == '\'' {
				if i+1 < n && sql[i+1] == '\'' {
					b.WriteByte('\'')
					i += 2
					continue
				}
				inSingle = false
			}
			i++
			continue
		}
		if ch == '\'' {
			inSingle = true
			b.WriteByte(ch)
			i++
			continue
		}
		if ch == '-' && i+1 < n && sql[i+1] == '-' {
			i += 2
			for i < n && sql[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
			continue
		}
		if ch == '/' && i+1 < n && sql[i+1] == '*' {
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if sql[i] == '/' && i+1 < n && sql[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if sql[i] == '*' && i+1 < n && sql[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(ch)
		i++
	}
	return b.String()
}

func isSessionMutatingQuery(sql string) bool {
	norm := normalizeSQLForInspection(sql)
	if strings.TrimSpace(norm) == "" {
		return false
	}
	if reSetConfig.MatchString(norm) {
		return true
	}
	fields := strings.Fields(strings.ToUpper(norm))
	if len(fields) == 0 {
		return false
	}
	first := strings.TrimRight(fields[0], ";")
	switch first {
	case "SET", "RESET", "DISCARD", "BEGIN":
		return true
	case "START":
		if len(fields) > 1 && strings.TrimRight(fields[1], ";") == "TRANSACTION" {
			return true
		}
	}
	return false
}

func scopedConnKey(baseConnKey string, connID, sessionEpoch uint64) string {
	if sessionEpoch == 0 {
		return baseConnKey
	}
	return fmt.Sprintf("%s:c%d:e%d", baseConnKey, connID, sessionEpoch)
}

// Addr returns the listener address if serving.
func (p *Proxy) Addr() string {
	p.lnMu.Lock()
	defer p.lnMu.Unlock()
	if p.ln == nil {
		return p.opts.ListenAddr
	}
	return p.ln.Addr().String()
}

func (p *Proxy) handleConn(ctx context.Context, clientConn net.Conn) {
	p.trackConn(clientConn)
	defer func() {
		p.untrackConn(clientConn)
		_ = clientConn.Close()
	}()
	_ = clientConn.SetDeadline(time.Now().Add(startupDeadline))

	backend := pgproto3.NewBackend(pgproto3.NewChunkReader(clientConn), clientConn)

	// Handle optional SSLRequest before StartupMessage.
	var startup *pgproto3.StartupMessage
	for {
		msg, err := backend.ReceiveStartupMessage()
		if err != nil {
			return
		}
		switch m := msg.(type) {
		case *pgproto3.SSLRequest:
			if _, err := clientConn.Write([]byte{'N'}); err != nil {
				return
			}
		case *pgproto3.StartupMessage:
			startup = m
		case *pgproto3.CancelRequest:
			// Forward cancel request directly to upstream.
			if up, err := net.DialTimeout("tcp", p.opts.UpstreamAddr, 5*time.Second); err == nil {
				if raw, err := m.Encode(nil); err == nil {
					_, _ = up.Write(raw)
				}
				_ = up.Close()
			}
			return
		default:
			return
		}
		if startup != nil {
			break
		}
	}

	dialer := net.Dialer{Timeout: 5 * time.Second}
	upConn, err := dialer.DialContext(ctx, "tcp", p.opts.UpstreamAddr)
	if err != nil {
		errMsg := &pgproto3.ErrorResponse{
			Severity: "FATAL",
			Code:     "08006",
			Message:  fmt.Sprintf("rig pgproxy: upstream %s unavailable: %v", p.opts.UpstreamAddr, err),
		}
		if raw, err := errMsg.Encode(nil); err == nil {
			_, _ = clientConn.Write(raw)
		}
		return
	}
	p.trackConn(upConn)
	defer func() {
		p.untrackConn(upConn)
		_ = upConn.Close()
	}()
	_ = upConn.SetDeadline(time.Now().Add(startupDeadline))

	frontend := pgproto3.NewFrontend(pgproto3.NewChunkReader(upConn), upConn)

	// Send startup message to upstream.
	if raw, err := startup.Encode(nil); err != nil {
		return
	} else if _, err := upConn.Write(raw); err != nil {
		return
	}

	// Relay startup & auth exchange until ReadyForQuery.
	var txStatus byte = 'I'
	for {
		upMsg, err := frontend.Receive()
		if err != nil {
			return
		}
		if raw, err := upMsg.Encode(nil); err != nil {
			return
		} else if _, err := clientConn.Write(raw); err != nil {
			return
		}
		switch m := upMsg.(type) {
		case *pgproto3.AuthenticationCleartextPassword,
			*pgproto3.AuthenticationMD5Password,
			*pgproto3.AuthenticationSASL,
			*pgproto3.AuthenticationSASLContinue:
			cMsg, err := backend.Receive()
			if err != nil {
				return
			}
			if raw, err := cMsg.Encode(nil); err != nil {
				return
			} else if _, err := upConn.Write(raw); err != nil {
				return
			}
		case *pgproto3.ReadyForQuery:
			txStatus = m.TxStatus
			goto ready
		case *pgproto3.ErrorResponse:
			_ = m
			return
		}
	}

ready:
	_ = clientConn.SetDeadline(time.Time{})
	_ = upConn.SetDeadline(time.Time{})
	connID := p.connSeq.Add(1)
	baseConnKey := hashString(connIdentityKey(startup))
	var sessionEpoch uint64
	prepared := make(map[string]string)
	upstreamParsed := make(map[string]string)
	portals := make(map[string]portalInfo)
	inExtendedError := false
	var extBatch []pgproto3.FrontendMessage

	for {
		msg, err := backend.Receive()
		if err != nil {
			return
		}

		switch m := msg.(type) {
		case *pgproto3.Terminate:
			if raw, err := m.Encode(nil); err == nil {
				_, _ = upConn.Write(raw)
			}
			return

		case *pgproto3.Query:
			if err := p.handleSimpleQuery(clientConn, upConn, backend, frontend, baseConnKey, connID, &sessionEpoch, upstreamParsed, m, &txStatus); err != nil {
				return
			}

		case *pgproto3.Parse:
			cp := cloneParse(m)
			extBatch = append(extBatch, cp)

		case *pgproto3.Bind:
			cp := cloneBind(m)
			extBatch = append(extBatch, cp)

		case *pgproto3.Describe:
			cp := &pgproto3.Describe{ObjectType: m.ObjectType, Name: m.Name}
			extBatch = append(extBatch, cp)

		case *pgproto3.Execute:
			cp := &pgproto3.Execute{Portal: m.Portal, MaxRows: m.MaxRows}
			extBatch = append(extBatch, cp)

		case *pgproto3.Close:
			cp := &pgproto3.Close{ObjectType: m.ObjectType, Name: m.Name}
			extBatch = append(extBatch, cp)

		case *pgproto3.Flush:
			extBatch = append(extBatch, &pgproto3.Flush{})
			if err := p.handleExtendedFlush(clientConn, upConn, backend, frontend, &sessionEpoch, extBatch, prepared, upstreamParsed, portals, &inExtendedError); err != nil {
				return
			}
			extBatch = extBatch[:0]

		case *pgproto3.Sync:
			extBatch = append(extBatch, &pgproto3.Sync{})
			if err := p.handleExtendedBatch(clientConn, upConn, backend, frontend, baseConnKey, connID, &sessionEpoch, extBatch, prepared, upstreamParsed, portals, &txStatus, &inExtendedError); err != nil {
				return
			}
			extBatch = extBatch[:0]

		default:
			// Pass through any other message directly.
			if raw, err := m.Encode(nil); err != nil {
				return
			} else if _, err := upConn.Write(raw); err != nil {
				return
			}
		}
	}
}

type portalInfo struct {
	stmtName string
	sql      string
	paramKey string
}

type flushExpect uint8

const (
	expectParseComplete flushExpect = iota
	expectBindComplete
	expectCloseComplete
	expectParamDesc
	expectRowDescOrNoData
	expectExecuteDone
)

func (p *Proxy) handleSimpleQuery(clientConn, upConn net.Conn, backend *pgproto3.Backend, frontend *pgproto3.Frontend, baseConnKey string, connID uint64, sessionEpoch *uint64, upstreamParsed map[string]string, q *pgproto3.Query, txStatus *byte) error {
	sql := q.String
	if isSessionMutatingQuery(sql) {
		*sessionEpoch++
	}
	if HasFreshMarker(sql, p.opts.FreshMarker) {
		p.bypasses.Add(1)
	}
	if IsWriteQuery(sql) {
		p.writes.Add(1)
		p.writeEpoch.Add(1)
	}

	cacheable := IsCacheableSelect(sql, p.opts.FreshMarker) && *txStatus == 'I'
	cacheKey := ""
	if cacheable {
		cacheKey = fmt.Sprintf("simple:%s:%s", scopedConnKey(baseConnKey, connID, *sessionEpoch), hashString(strings.TrimSpace(sql)))
		if wire, ok := p.lookupCache(cacheKey); ok {
			_, err := clientConn.Write(wire)
			return err
		}
		p.misses.Add(1)
	}

	raw, err := q.Encode(nil)
	if err != nil {
		return err
	}
	if _, err := upConn.Write(raw); err != nil {
		return err
	}
	// Per PG protocol, a simple Query destroys the unnamed prepared statement upstream.
	delete(upstreamParsed, "")

	wire, hadErr, hadCopy, overflow, readyTx, err := relayUntilReady(clientConn, upConn, backend, frontend)
	if err != nil {
		return err
	}
	if readyTx != 0 {
		*txStatus = readyTx
	}
	if cacheable && !hadErr && !hadCopy && !overflow && readyTx == 'I' {
		p.storeCache(cacheKey, wire)
	}
	return nil
}

func (p *Proxy) handleExtendedFlush(
	clientConn, upConn net.Conn,
	backend *pgproto3.Backend,
	frontend *pgproto3.Frontend,
	sessionEpoch *uint64,
	batch []pgproto3.FrontendMessage,
	prepared map[string]string,
	upstreamParsed map[string]string,
	portals map[string]portalInfo,
	inExtendedError *bool,
) error {
	var expected []flushExpect

	if !*inExtendedError {
		for _, raw := range batch {
			switch m := raw.(type) {
			case *pgproto3.Parse:
				prepared[m.Name] = m.Query
				expected = append(expected, expectParseComplete)
			case *pgproto3.Bind:
				sql := prepared[m.PreparedStatement]
				portals[m.DestinationPortal] = portalInfo{
					stmtName: m.PreparedStatement,
					sql:      sql,
					paramKey: hashBind(m),
				}
				expected = append(expected, expectBindComplete)
			case *pgproto3.Describe:
				if m.ObjectType == 'S' {
					expected = append(expected, expectParamDesc, expectRowDescOrNoData)
				} else {
					expected = append(expected, expectRowDescOrNoData)
				}
			case *pgproto3.Execute:
				pi := portals[m.Portal]
				if isSessionMutatingQuery(pi.sql) {
					*sessionEpoch++
				}
				if HasFreshMarker(pi.sql, p.opts.FreshMarker) {
					p.bypasses.Add(1)
				}
				if IsWriteQuery(pi.sql) {
					p.writes.Add(1)
					p.writeEpoch.Add(1)
				}
				expected = append(expected, expectExecuteDone)
			case *pgproto3.Close:
				if m.ObjectType == 'S' {
					delete(prepared, m.Name)
					delete(upstreamParsed, m.Name)
				} else if m.ObjectType == 'P' {
					delete(portals, m.Name)
				}
				expected = append(expected, expectCloseComplete)
			}
		}
	}

	var outBuf []byte
	for _, m := range batch {
		var err error
		outBuf, err = m.Encode(outBuf)
		if err != nil {
			return err
		}
	}
	if _, err := upConn.Write(outBuf); err != nil {
		return err
	}

	if *inExtendedError || len(expected) == 0 {
		return nil
	}

	hadErr, err := relayFlushResponses(clientConn, upConn, backend, frontend, expected)
	if err != nil {
		return err
	}
	if hadErr {
		*inExtendedError = true
		return nil
	}
	applyUpstreamPreparedState(batch, upstreamParsed)
	return nil
}

func (p *Proxy) handleExtendedBatch(
	clientConn, upConn net.Conn,
	backend *pgproto3.Backend,
	frontend *pgproto3.Frontend,
	baseConnKey string,
	connID uint64,
	sessionEpoch *uint64,
	batch []pgproto3.FrontendMessage,
	prepared map[string]string,
	upstreamParsed map[string]string,
	portals map[string]portalInfo,
	txStatus *byte,
	inExtendedError *bool,
) error {
	if *inExtendedError {
		var outBuf []byte
		for _, m := range batch {
			var err error
			outBuf, err = m.Encode(outBuf)
			if err != nil {
				return err
			}
		}
		if _, err := upConn.Write(outBuf); err != nil {
			return err
		}
		_, _, _, _, readyTx, err := relayUntilReady(clientConn, upConn, backend, frontend)
		if err != nil {
			return err
		}
		if readyTx != 0 {
			*txStatus = readyTx
		}
		*inExtendedError = false
		return nil
	}

	// Analyze batch for cacheability, writes, fresh markers, and prepared statements.
	cacheable := *txStatus == 'I'
	execCount := 0
	var execSQL string
	var execParamKey string
	var shapeParts []string
	needsUpstreamParse := false
	hasUnnamedParse := false
	usesUnnamedBind := false

	for _, raw := range batch {
		switch m := raw.(type) {
		case *pgproto3.Parse:
			prepared[m.Name] = m.Query
			if m.Name == "" {
				hasUnnamedParse = true
			}
			shapeParts = append(shapeParts, fmt.Sprintf("P:%s:%v", m.Name, m.ParameterOIDs))
			if m.Name != "" {
				if prev, synced := upstreamParsed[m.Name]; !synced || prev != m.Query {
					needsUpstreamParse = true
				}
			}
			if !IsCacheableSelect(m.Query, p.opts.FreshMarker) {
				cacheable = false
			}

		case *pgproto3.Bind:
			if m.PreparedStatement == "" && !hasUnnamedParse {
				usesUnnamedBind = true
			}
			sql := prepared[m.PreparedStatement]
			pk := hashBind(m)
			portals[m.DestinationPortal] = portalInfo{
				stmtName: m.PreparedStatement,
				sql:      sql,
				paramKey: pk,
			}
			shapeParts = append(shapeParts, fmt.Sprintf("B:%s", m.DestinationPortal))
			if !IsCacheableSelect(sql, p.opts.FreshMarker) {
				cacheable = false
			}

		case *pgproto3.Describe:
			shapeParts = append(shapeParts, fmt.Sprintf("D:%c:%s", m.ObjectType, m.Name))

		case *pgproto3.Execute:
			execCount++
			pi := portals[m.Portal]
			execSQL = pi.sql
			execParamKey = pi.paramKey
			shapeParts = append(shapeParts, fmt.Sprintf("E:%s:%d", m.Portal, m.MaxRows))
			if isSessionMutatingQuery(pi.sql) {
				*sessionEpoch++
				cacheable = false
			}
			if HasFreshMarker(pi.sql, p.opts.FreshMarker) {
				p.bypasses.Add(1)
			}
			if IsWriteQuery(pi.sql) {
				p.writes.Add(1)
				p.writeEpoch.Add(1)
				cacheable = false
			}

		case *pgproto3.Close:
			if m.ObjectType == 'S' {
				delete(prepared, m.Name)
				delete(upstreamParsed, m.Name)
			} else if m.ObjectType == 'P' {
				delete(portals, m.Name)
			}
			cacheable = false

		case *pgproto3.Flush:
			cacheable = false

		case *pgproto3.Sync:
			shapeParts = append(shapeParts, "S")
		}
	}

	if execCount != 1 || execSQL == "" {
		cacheable = false
	}

	canLookupCache := cacheable && !needsUpstreamParse
	cacheKey := ""
	if cacheable {
		cacheKey = fmt.Sprintf("ext:%s:%s", scopedConnKey(baseConnKey, connID, *sessionEpoch), hashString(strings.Join(shapeParts, "|")+"\x00"+strings.TrimSpace(execSQL)+"\x00"+execParamKey))
		if canLookupCache {
			if wire, ok := p.lookupCache(cacheKey); ok {
				_, err := clientConn.Write(wire)
				return err
			}
		}
		p.misses.Add(1)
	}

	// If a standalone Bind references "" and upstreamParsed[""] drifted from prepared[""]
	// (e.g. due to a prior cached Parse("") or simple Query), resync unnamed statement
	// upstream internally WITHOUT leaking an unexpected ParseComplete to the client.
	if usesUnnamedBind && prepared[""] != "" && prepared[""] != upstreamParsed[""] {
		if err := syncUnnamedStatement(upConn, frontend, prepared[""], txStatus); err != nil {
			return err
		}
		upstreamParsed[""] = prepared[""]
	}

	// Forward full batch to upstream.
	var outBuf []byte
	for _, m := range batch {
		var err error
		outBuf, err = m.Encode(outBuf)
		if err != nil {
			return err
		}
	}
	if _, err := upConn.Write(outBuf); err != nil {
		return err
	}

	wire, hadErr, hadCopy, overflow, readyTx, err := relayUntilReady(clientConn, upConn, backend, frontend)
	if err != nil {
		return err
	}
	if readyTx != 0 {
		*txStatus = readyTx
	}
	if !hadErr {
		applyUpstreamPreparedState(batch, upstreamParsed)
		if cacheable && !hadCopy && !overflow && readyTx == 'I' {
			p.storeCache(cacheKey, wire)
		}
	}
	return nil
}

func syncUnnamedStatement(upConn net.Conn, frontend *pgproto3.Frontend, query string, txStatus *byte) error {
	var buf []byte
	var err error
	buf, err = (&pgproto3.Parse{Name: "", Query: query}).Encode(buf)
	if err != nil {
		return err
	}
	buf, err = (&pgproto3.Sync{}).Encode(buf)
	if err != nil {
		return err
	}
	if _, err := upConn.Write(buf); err != nil {
		return err
	}
	var parseErr error
	for {
		msg, err := frontend.Receive()
		if err != nil {
			return err
		}
		switch m := msg.(type) {
		case *pgproto3.ErrorResponse:
			parseErr = fmt.Errorf("unnamed prepare sync error: %s", m.Message)
		case *pgproto3.ReadyForQuery:
			if m.TxStatus != 0 {
				*txStatus = m.TxStatus
			}
			return parseErr
		}
	}
}

func applyUpstreamPreparedState(batch []pgproto3.FrontendMessage, upstreamParsed map[string]string) {
	for _, raw := range batch {
		switch m := raw.(type) {
		case *pgproto3.Parse:
			upstreamParsed[m.Name] = m.Query
		case *pgproto3.Close:
			if m.ObjectType == 'S' {
				delete(upstreamParsed, m.Name)
			}
		}
	}
}

func (p *Proxy) lookupCache(key string) ([]byte, bool) {
	now := p.opts.Now()
	p.mu.Lock()
	entry, ok := p.cache[key]
	if !ok {
		p.mu.Unlock()
		return nil, false
	}
	if now.After(entry.expiresAt) {
		p.removeEntryLocked(entry)
		p.mu.Unlock()
		return nil, false
	}
	p.lru.MoveToBack(entry.elem)
	wire := entry.wireBytes
	writeEpoch := entry.writeEpoch
	p.mu.Unlock()

	p.hits.Add(1)
	if writeEpoch < p.writeEpoch.Load() {
		p.staleAfterWrite.Add(1)
	}
	return wire, true
}

func (p *Proxy) removeEntryLocked(entry *cacheEntry) {
	if entry == nil {
		return
	}
	p.cacheBytes -= int64(len(entry.wireBytes))
	if entry.elem != nil {
		p.lru.Remove(entry.elem)
		entry.elem = nil
	}
	delete(p.cache, entry.key)
}

func (p *Proxy) storeCache(key string, wire []byte) {
	if len(wire) > maxCachedResponseBytes {
		return
	}
	cp := make([]byte, len(wire))
	copy(cp, wire)
	now := p.opts.Now()

	p.mu.Lock()
	defer p.mu.Unlock()

	if prev, exists := p.cache[key]; exists {
		p.removeEntryLocked(prev)
	}

	// Evict least-recently-used entries until within entry and byte caps.
	for p.lru.Len() > 0 && (len(p.cache) >= maxCacheEntries || p.cacheBytes+int64(len(cp)) > maxCacheBytes) {
		front := p.lru.Front()
		if front == nil {
			break
		}
		p.removeEntryLocked(front.Value.(*cacheEntry))
	}
	if len(p.cache) >= maxCacheEntries || p.cacheBytes+int64(len(cp)) > maxCacheBytes {
		return
	}

	entry := &cacheEntry{
		key:        key,
		wireBytes:  cp,
		expiresAt:  now.Add(p.opts.ReadCacheTTL),
		writeEpoch: p.writeEpoch.Load(),
	}
	entry.elem = p.lru.PushBack(entry)
	p.cache[key] = entry
	p.cacheBytes += int64(len(cp))
}

func startCopyRelay(upConn net.Conn, backend *pgproto3.Backend) (chan struct{}, chan struct{}) {
	done := make(chan struct{})
	stop := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			cMsg, cErr := backend.Receive()
			if cErr != nil {
				return
			}
			raw, encErr := cMsg.Encode(nil)
			if encErr != nil {
				return
			}
			if _, wErr := upConn.Write(raw); wErr != nil {
				return
			}
			switch cMsg.(type) {
			case *pgproto3.CopyDone, *pgproto3.CopyFail, *pgproto3.Terminate:
				return
			}
		}
	}()
	return done, stop
}

func relayFlushResponses(clientConn, upConn net.Conn, backend *pgproto3.Backend, frontend *pgproto3.Frontend, expected []flushExpect) (bool, error) {
	var copyDone, copyStop chan struct{}
	waitCopyAbort := func() error {
		if copyDone == nil {
			return nil
		}
		select {
		case <-copyDone:
			copyDone = nil
			copyStop = nil
			return nil
		default:
			close(copyStop)
			_ = clientConn.SetReadDeadline(time.Now())
			<-copyDone
			copyDone = nil
			copyStop = nil
			return fmt.Errorf("copy relay aborted before completion")
		}
	}
	defer func() { _ = waitCopyAbort() }()

	idx := 0
	for idx < len(expected) {
		msg, err := frontend.Receive()
		if err != nil {
			return false, err
		}
		encoded, err := msg.Encode(nil)
		if err != nil {
			return false, err
		}
		if _, err := clientConn.Write(encoded); err != nil {
			return false, err
		}

		switch msg.(type) {
		case *pgproto3.NoticeResponse, *pgproto3.NotificationResponse, *pgproto3.ParameterStatus:
			continue
		case *pgproto3.CopyInResponse, *pgproto3.CopyBothResponse:
			if copyDone == nil && backend != nil {
				copyDone, copyStop = startCopyRelay(upConn, backend)
			}
			continue
		case *pgproto3.ErrorResponse:
			// Postgres ignores all subsequent extended-query messages until Sync.
			return true, nil
		}

		switch expected[idx] {
		case expectParseComplete:
			if _, ok := msg.(*pgproto3.ParseComplete); ok {
				idx++
			}
		case expectBindComplete:
			if _, ok := msg.(*pgproto3.BindComplete); ok {
				idx++
			}
		case expectCloseComplete:
			if _, ok := msg.(*pgproto3.CloseComplete); ok {
				idx++
			}
		case expectParamDesc:
			if _, ok := msg.(*pgproto3.ParameterDescription); ok {
				idx++
			}
		case expectRowDescOrNoData:
			switch msg.(type) {
			case *pgproto3.RowDescription, *pgproto3.NoData:
				idx++
			}
		case expectExecuteDone:
			switch msg.(type) {
			case *pgproto3.CommandComplete, *pgproto3.EmptyQueryResponse, *pgproto3.PortalSuspended:
				idx++
			}
		}
	}
	return false, nil
}

func relayUntilReady(clientConn, upConn net.Conn, backend *pgproto3.Backend, frontend *pgproto3.Frontend) ([]byte, bool, bool, bool, byte, error) {
	var wire []byte
	hadErr := false
	hadCopy := false
	cacheOverflow := false
	var copyDone, copyStop chan struct{}
	waitCopyClean := func() error {
		if copyDone == nil {
			return nil
		}
		select {
		case <-copyDone:
			copyDone = nil
			copyStop = nil
			return nil
		case <-time.After(100 * time.Millisecond):
			close(copyStop)
			_ = clientConn.SetReadDeadline(time.Now())
			<-copyDone
			copyDone = nil
			copyStop = nil
			return fmt.Errorf("copy relay aborted before completion")
		}
	}

	for {
		msg, err := frontend.Receive()
		if err != nil {
			_ = waitCopyClean()
			return wire, hadErr, hadCopy, cacheOverflow, 0, err
		}
		encoded, err := msg.Encode(nil)
		if err != nil {
			_ = waitCopyClean()
			return wire, hadErr, hadCopy, cacheOverflow, 0, err
		}
		if _, err := clientConn.Write(encoded); err != nil {
			_ = waitCopyClean()
			return wire, hadErr, hadCopy, cacheOverflow, 0, err
		}
		if !hadCopy && !cacheOverflow {
			if len(wire)+len(encoded) > maxCachedResponseBytes {
				cacheOverflow = true
				wire = nil
			} else {
				wire = append(wire, encoded...)
			}
		}
		switch msg.(type) {
		case *pgproto3.ErrorResponse:
			hadErr = true
		case *pgproto3.CopyInResponse, *pgproto3.CopyBothResponse:
			hadCopy = true
			wire = nil
			if copyDone == nil && backend != nil {
				copyDone, copyStop = startCopyRelay(upConn, backend)
			}
		case *pgproto3.ReadyForQuery:
			rfq := msg.(*pgproto3.ReadyForQuery)
			if copyErr := waitCopyClean(); copyErr != nil {
				return wire, hadErr, hadCopy, cacheOverflow, rfq.TxStatus, copyErr
			}
			return wire, hadErr, hadCopy, cacheOverflow, rfq.TxStatus, nil
		}
	}
}

func cloneParse(m *pgproto3.Parse) *pgproto3.Parse {
	oids := make([]uint32, len(m.ParameterOIDs))
	copy(oids, m.ParameterOIDs)
	return &pgproto3.Parse{
		Name:          m.Name,
		Query:         m.Query,
		ParameterOIDs: oids,
	}
}

func cloneBind(m *pgproto3.Bind) *pgproto3.Bind {
	pf := make([]int16, len(m.ParameterFormatCodes))
	copy(pf, m.ParameterFormatCodes)
	rf := make([]int16, len(m.ResultFormatCodes))
	copy(rf, m.ResultFormatCodes)
	params := make([][]byte, len(m.Parameters))
	for i, b := range m.Parameters {
		if b != nil {
			cp := make([]byte, len(b))
			copy(cp, b)
			params[i] = cp
		}
	}
	return &pgproto3.Bind{
		DestinationPortal:    m.DestinationPortal,
		PreparedStatement:    m.PreparedStatement,
		ParameterFormatCodes: pf,
		Parameters:           params,
		ResultFormatCodes:    rf,
	}
}

func hashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func hashBind(b *pgproto3.Bind) string {
	h := sha256.New()
	var buf [4]byte
	for _, fc := range b.ParameterFormatCodes {
		binary.BigEndian.PutUint16(buf[:2], uint16(fc))
		h.Write(buf[:2])
	}
	h.Write([]byte{0xff})
	for _, p := range b.Parameters {
		if p == nil {
			binary.BigEndian.PutUint32(buf[:], 0xffffffff)
			h.Write(buf[:])
		} else {
			binary.BigEndian.PutUint32(buf[:], uint32(len(p)))
			h.Write(buf[:])
			h.Write(p)
		}
	}
	h.Write([]byte{0xfe})
	for _, fc := range b.ResultFormatCodes {
		binary.BigEndian.PutUint16(buf[:2], uint16(fc))
		h.Write(buf[:2])
	}
	return hex.EncodeToString(h.Sum(nil))
}
