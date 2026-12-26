package pgproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgproto3/v2"
)

func TestClassifySQL(t *testing.T) {
	marker := "now() is not null"
	cases := []struct {
		sql       string
		cacheable bool
		write     bool
	}{
		{"SELECT id, name FROM users WHERE id = $1", true, false},
		{"  -- comment\n  /* block */ SELECT * FROM items", true, false},
		{"WITH cte AS (SELECT 1) SELECT * FROM cte", true, false},
		{"SELECT * FROM users WHERE now() is not null", false, false},
		{"SELECT * FROM users WHERE NOW() IS NOT NULL", false, false},
		{"SELECT * FROM users FOR UPDATE", false, false},
		{"INSERT INTO users (name) VALUES ('a')", false, true},
		{"UPDATE users SET name = 'b' WHERE id = 1", false, true},
		{"DELETE FROM users WHERE id = 1", false, true},
		{"WITH x AS (DELETE FROM t RETURNING *) SELECT * FROM x", false, true},
	}
	for _, tc := range cases {
		if got := IsCacheableSelect(tc.sql, marker); got != tc.cacheable {
			t.Errorf("IsCacheableSelect(%q) = %v, want %v", tc.sql, got, tc.cacheable)
		}
		if got := IsWriteQuery(tc.sql); got != tc.write {
			t.Errorf("IsWriteQuery(%q) = %v, want %v", tc.sql, got, tc.write)
		}
	}
}

// fakePGServer is an in-process wire-level Postgres mock server for testing.
type fakePGServer struct {
	ln           net.Listener
	mu           sync.Mutex
	value        string
	byParam      map[string]string
	upstreamHits atomic.Int64
}

func startFakePGServer(t *testing.T) *fakePGServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("fake pg listen: %v", err)
	}
	srv := &fakePGServer{
		ln:      ln,
		value:   "v1",
		byParam: map[string]string{},
	}
	go srv.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return srv
}

func (s *fakePGServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

func mustEncode(m interface{ Encode([]byte) ([]byte, error) }) []byte {
	b, err := m.Encode(nil)
	if err != nil {
		panic(err)
	}
	return b
}

func appendEncode(dst []byte, m interface{ Encode([]byte) ([]byte, error) }) []byte {
	b, err := m.Encode(dst)
	if err != nil {
		panic(err)
	}
	return b
}

type fakePortal struct {
	sql   string
	param string
}

func (s *fakePGServer) handle(conn net.Conn) {
	defer conn.Close()
	backend := pgproto3.NewBackend(pgproto3.NewChunkReader(conn), conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	var initBuf []byte
	initBuf = appendEncode(initBuf, &pgproto3.AuthenticationOk{})
	initBuf = appendEncode(initBuf, &pgproto3.ReadyForQuery{TxStatus: 'I'})
	_, _ = conn.Write(initBuf)

	prepared := map[string]string{}
	portals := map[string]fakePortal{}
	inError := false

	for {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		if _, isSync := msg.(*pgproto3.Sync); isSync {
			inError = false
			_, _ = conn.Write(mustEncode(&pgproto3.ReadyForQuery{TxStatus: 'I'}))
			continue
		}
		if inError {
			// Postgres ignores extended-query messages until Sync after an error.
			continue
		}
		switch m := msg.(type) {
		case *pgproto3.Terminate:
			return
		case *pgproto3.Query:
			s.upstreamHits.Add(1)
			s.execSQL(conn, m.String, "", true)
		case *pgproto3.Parse:
			if strings.Contains(strings.ToUpper(m.Query), "SYNTAX_ERROR") {
				inError = true
				_, _ = conn.Write(mustEncode(&pgproto3.ErrorResponse{
					Severity: "ERROR",
					Code:     "42601",
					Message:  "syntax error at or near SYNTAX_ERROR",
				}))
				continue
			}
			prepared[m.Name] = m.Query
			_, _ = conn.Write(mustEncode(&pgproto3.ParseComplete{}))
		case *pgproto3.Bind:
			param := ""
			if len(m.Parameters) > 0 && m.Parameters[0] != nil {
				param = string(m.Parameters[0])
			}
			portals[m.DestinationPortal] = fakePortal{
				sql:   prepared[m.PreparedStatement],
				param: param,
			}
			_, _ = conn.Write(mustEncode(&pgproto3.BindComplete{}))
		case *pgproto3.Describe:
			if m.ObjectType == 'S' {
				sql := prepared[m.Name]
				var paramOIDs []uint32
				if strings.Contains(sql, "$1") {
					paramOIDs = []uint32{25}
				}
				var buf []byte
				buf = appendEncode(buf, &pgproto3.ParameterDescription{ParameterOIDs: paramOIDs})
				if IsWriteQuery(sql) {
					buf = appendEncode(buf, &pgproto3.NoData{})
				} else {
					buf = appendEncode(buf, &pgproto3.RowDescription{
						Fields: []pgproto3.FieldDescription{{Name: []byte("val"), DataTypeOID: 25, DataTypeSize: -1, Format: 0}},
					})
				}
				_, _ = conn.Write(buf)
			} else {
				fp := portals[m.Name]
				if IsWriteQuery(fp.sql) {
					_, _ = conn.Write(mustEncode(&pgproto3.NoData{}))
				} else {
					rd := &pgproto3.RowDescription{
						Fields: []pgproto3.FieldDescription{{Name: []byte("val"), DataTypeOID: 25, DataTypeSize: -1, Format: 0}},
					}
					_, _ = conn.Write(mustEncode(rd))
				}
			}
		case *pgproto3.Execute:
			s.upstreamHits.Add(1)
			fp := portals[m.Portal]
			s.execSQL(conn, fp.sql, fp.param, false)
		case *pgproto3.Close:
			if m.ObjectType == 'S' {
				delete(prepared, m.Name)
			} else if m.ObjectType == 'P' {
				delete(portals, m.Name)
			}
			_, _ = conn.Write(mustEncode(&pgproto3.CloseComplete{}))
		case *pgproto3.Flush:
			// Responses are already written synchronously above.
		}
	}
}

func (s *fakePGServer) execSQL(conn net.Conn, sql, param string, includeRowDescAndReady bool) {
	upper := strings.ToUpper(strings.TrimSpace(sql))
	var buf []byte
	if strings.HasPrefix(upper, "UPDATE") {
		s.mu.Lock()
		if param != "" {
			s.byParam[param] = param + ":v2"
		} else {
			s.value = "v2"
		}
		s.mu.Unlock()
		buf = appendEncode(buf, &pgproto3.CommandComplete{CommandTag: []byte("UPDATE 1")})
	} else {
		s.mu.Lock()
		v := s.value
		if param != "" {
			if pv, ok := s.byParam[param]; ok {
				v = pv
			}
		}
		s.mu.Unlock()
		if includeRowDescAndReady {
			buf = appendEncode(buf, &pgproto3.RowDescription{
				Fields: []pgproto3.FieldDescription{{Name: []byte("val"), DataTypeOID: 25, DataTypeSize: -1, Format: 0}},
			})
		}
		buf = appendEncode(buf, &pgproto3.DataRow{Values: [][]byte{[]byte(v)}})
		buf = appendEncode(buf, &pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	}
	if includeRowDescAndReady {
		buf = appendEncode(buf, &pgproto3.ReadyForQuery{TxStatus: 'I'})
	}
	_, _ = conn.Write(buf)
}

func dialProxyClient(t *testing.T, addr string) (net.Conn, *pgproto3.Frontend) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	fe := pgproto3.NewFrontend(pgproto3.NewChunkReader(conn), conn)

	// Test SSLRequest rejection + StartupMessage
	if _, err := conn.Write(mustEncode(&pgproto3.SSLRequest{})); err != nil {
		t.Fatalf("write ssl req: %v", err)
	}
	var resp [1]byte
	if _, err := conn.Read(resp[:]); err != nil || resp[0] != 'N' {
		t.Fatalf("expected 'N' for SSLRequest, got %q err=%v", resp[0], err)
	}
	startup := &pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersionNumber, Parameters: map[string]string{"user": "rig"}}
	if _, err := conn.Write(mustEncode(startup)); err != nil {
		t.Fatalf("write startup: %v", err)
	}
	for {
		msg, err := fe.Receive()
		if err != nil {
			t.Fatalf("startup recv: %v", err)
		}
		if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
			break
		}
	}
	return conn, fe
}

func runSimple(t *testing.T, conn net.Conn, fe *pgproto3.Frontend, sql string) string {
	t.Helper()
	if _, err := conn.Write(mustEncode(&pgproto3.Query{String: sql})); err != nil {
		t.Fatalf("send query: %v", err)
	}
	var val string
	for {
		msg, err := fe.Receive()
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		switch m := msg.(type) {
		case *pgproto3.DataRow:
			if len(m.Values) > 0 {
				val = string(m.Values[0])
			}
		case *pgproto3.ReadyForQuery:
			return val
		}
	}
}

func runExtended(t *testing.T, conn net.Conn, fe *pgproto3.Frontend, stmtName, sql string, param string) string {
	t.Helper()
	var buf []byte
	buf = appendEncode(buf, &pgproto3.Parse{Name: stmtName, Query: sql})
	buf = appendEncode(buf, &pgproto3.Bind{DestinationPortal: "", PreparedStatement: stmtName, Parameters: [][]byte{[]byte(param)}})
	buf = appendEncode(buf, &pgproto3.Describe{ObjectType: 'P', Name: ""})
	buf = appendEncode(buf, &pgproto3.Execute{Portal: "", MaxRows: 0})
	buf = appendEncode(buf, &pgproto3.Sync{})
	if _, err := conn.Write(buf); err != nil {
		t.Fatalf("send extended: %v", err)
	}
	var val string
	for {
		msg, err := fe.Receive()
		if err != nil {
			t.Fatalf("recv extended: %v", err)
		}
		switch m := msg.(type) {
		case *pgproto3.DataRow:
			if len(m.Values) > 0 {
				val = string(m.Values[0])
			}
		case *pgproto3.ReadyForQuery:
			return val
		}
	}
}

func TestSimpleAndExtendedCachingWithHyperdriveStaleness(t *testing.T) {
	fake := startFakePGServer(t)

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}

	proxy := New(Options{
		ListenAddr:   "127.0.0.1:0",
		UpstreamAddr: fake.ln.Addr().String(),
		ReadCacheTTL: 60 * time.Second,
		FreshMarker:  "now() is not null",
		Now:          getNow,
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = proxy.Serve(ctx, ln) }()

	conn, fe := dialProxyClient(t, ln.Addr().String())

	// 1. Simple query miss -> v1
	if got := runSimple(t, conn, fe, "SELECT val FROM kv WHERE id = 1"); got != "v1" {
		t.Fatalf("expected v1, got %q", got)
	}
	// 2. Simple query hit -> v1 (no extra upstream hit)
	hitsBefore := fake.upstreamHits.Load()
	if got := runSimple(t, conn, fe, "SELECT val FROM kv WHERE id = 1"); got != "v1" {
		t.Fatalf("expected cached v1, got %q", got)
	}
	if fake.upstreamHits.Load() != hitsBefore {
		t.Fatalf("expected cache hit without upstream call")
	}

	// 3. Extended query miss -> v1, then hit -> v1
	if got := runExtended(t, conn, fe, "", "SELECT val FROM kv WHERE id = $1", "42"); got != "v1" {
		t.Fatalf("expected extended v1, got %q", got)
	}
	hitsBefore = fake.upstreamHits.Load()
	if got := runExtended(t, conn, fe, "", "SELECT val FROM kv WHERE id = $1", "42"); got != "v1" {
		t.Fatalf("expected cached extended v1, got %q", got)
	}
	if fake.upstreamHits.Load() != hitsBefore {
		t.Fatalf("expected extended cache hit without upstream call")
	}

	// 4. Write UPDATE mutates upstream to v2, but MUST NOT invalidate cache!
	runSimple(t, conn, fe, "UPDATE kv SET val = 'v2' WHERE id = 1")

	// 5. Subsequent cached reads STILL return stale v1 and increment StaleAfterWrite!
	if got := runSimple(t, conn, fe, "SELECT val FROM kv WHERE id = 1"); got != "v1" {
		t.Fatalf("expected stale v1 (Hyperdrive semantics), got %q", got)
	}
	if got := runExtended(t, conn, fe, "", "SELECT val FROM kv WHERE id = $1", "42"); got != "v1" {
		t.Fatalf("expected stale extended v1, got %q", got)
	}

	// 6. Query with fresh_marker bypasses cache and sees v2!
	if got := runSimple(t, conn, fe, "SELECT val FROM kv WHERE id = 1 AND NOW() IS NOT NULL"); got != "v2" {
		t.Fatalf("expected fresh v2 with fresh_marker, got %q", got)
	}

	// 7. Advance clock past TTL -> cache expires and sees v2.
	nowMu.Lock()
	now = now.Add(61 * time.Second)
	nowMu.Unlock()
	if got := runSimple(t, conn, fe, "SELECT val FROM kv WHERE id = 1"); got != "v2" {
		t.Fatalf("expected v2 after TTL expiry, got %q", got)
	}

	// 8. Verify /_pg/stats HTTP handler.
	req := httptest.NewRequest(http.MethodGet, "/_pg/stats", nil)
	rec := httptest.NewRecorder()
	proxy.StatsHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /_pg/stats, got %d", rec.Code)
	}
	var st StatsSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	if st.Hits != 4 || st.StaleAfterWrite != 2 || st.Bypasses != 1 || st.Writes != 1 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	_ = fmt.Sprintf("stats verified: %+v", st)
}

func msgTypeName(m pgproto3.BackendMessage) string {
	switch m.(type) {
	case *pgproto3.ParseComplete:
		return "ParseComplete"
	case *pgproto3.ParameterDescription:
		return "ParameterDescription"
	case *pgproto3.RowDescription:
		return "RowDescription"
	case *pgproto3.NoData:
		return "NoData"
	case *pgproto3.BindComplete:
		return "BindComplete"
	case *pgproto3.DataRow:
		return "DataRow"
	case *pgproto3.CommandComplete:
		return "CommandComplete"
	case *pgproto3.CloseComplete:
		return "CloseComplete"
	case *pgproto3.ReadyForQuery:
		return "ReadyForQuery"
	case *pgproto3.ErrorResponse:
		return "ErrorResponse"
	default:
		return fmt.Sprintf("%T", m)
	}
}

func TestParameterizedExtendedQueriesAndFlush(t *testing.T) {
	fake := startFakePGServer(t)
	fake.mu.Lock()
	fake.byParam["alice@e2e.local"] = "user_alice_v1"
	fake.byParam["bob@e2e.local"] = "user_bob_v1"
	fake.mu.Unlock()

	proxy := New(Options{
		ListenAddr:   "127.0.0.1:0",
		UpstreamAddr: fake.ln.Addr().String(),
		ReadCacheTTL: 60 * time.Second,
		FreshMarker:  "now() is not null",
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = proxy.Serve(ctx, ln) }()

	conn, fe := dialProxyClient(t, ln.Addr().String())
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	const selectSQL = `SELECT id FROM auth."user" WHERE email = $1`

	// 1. postgres.js style two-phase Flush flow:
	//    Phase A: Parse + Describe('S') + Flush (NO Sync!) must NOT hang.
	var flushBuf []byte
	flushBuf = appendEncode(flushBuf, &pgproto3.Parse{Name: "", Query: selectSQL, ParameterOIDs: []uint32{25}})
	flushBuf = appendEncode(flushBuf, &pgproto3.Describe{ObjectType: 'S', Name: ""})
	flushBuf = appendEncode(flushBuf, &pgproto3.Flush{})
	if _, err := conn.Write(flushBuf); err != nil {
		t.Fatalf("write flush batch: %v", err)
	}
	var gotFlushTypes []string
	for i := 0; i < 3; i++ {
		msg, err := fe.Receive()
		if err != nil {
			t.Fatalf("recv flush response %d: %v", i, err)
		}
		gotFlushTypes = append(gotFlushTypes, msgTypeName(msg))
	}
	wantFlush := "ParseComplete,ParameterDescription,RowDescription"
	if strings.Join(gotFlushTypes, ",") != wantFlush {
		t.Fatalf("flush response sequence = %s, want %s", strings.Join(gotFlushTypes, ","), wantFlush)
	}

	//    Phase B: Bind(alice) + Describe('P') + Execute + Sync
	sendBindExec := func(param string, fmtCode int16) (string, []string) {
		var buf []byte
		buf = appendEncode(buf, &pgproto3.Bind{
			DestinationPortal:    "",
			PreparedStatement:    "",
			ParameterFormatCodes: []int16{fmtCode},
			Parameters:           [][]byte{[]byte(param)},
		})
		buf = appendEncode(buf, &pgproto3.Describe{ObjectType: 'P', Name: ""})
		buf = appendEncode(buf, &pgproto3.Execute{Portal: "", MaxRows: 0})
		buf = appendEncode(buf, &pgproto3.Sync{})
		if _, err := conn.Write(buf); err != nil {
			t.Fatalf("write bind+exec: %v", err)
		}
		var val string
		var types []string
		for {
			msg, err := fe.Receive()
			if err != nil {
				t.Fatalf("recv bind+exec: %v", err)
			}
			types = append(types, msgTypeName(msg))
			if dr, ok := msg.(*pgproto3.DataRow); ok && len(dr.Values) > 0 {
				val = string(dr.Values[0])
			}
			if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
				return val, types
			}
		}
	}

	valA, typesA := sendBindExec("alice@e2e.local", 0)
	if valA != "user_alice_v1" {
		t.Fatalf("alice = %q, want user_alice_v1", valA)
	}
	wantBindExec := "BindComplete,RowDescription,DataRow,CommandComplete,ReadyForQuery"
	if strings.Join(typesA, ",") != wantBindExec {
		t.Fatalf("bind+exec sequence = %s, want %s", strings.Join(typesA, ","), wantBindExec)
	}

	// 2. Different bound param ("bob@e2e.local") MUST NOT collide with alice in cache!
	valB, _ := sendBindExec("bob@e2e.local", 0)
	if valB != "user_bob_v1" {
		t.Fatalf("bob = %q, want user_bob_v1 (cache key collision!)", valB)
	}

	// 3. Same param with different parameter format code MUST NOT collide in cache.
	hitsBefore := fake.upstreamHits.Load()
	_, _ = sendBindExec("alice@e2e.local", 1)
	if fake.upstreamHits.Load() != hitsBefore+1 {
		t.Fatalf("expected cache miss for different ParameterFormatCode")
	}

	// 4. Single-batch Parse + Describe('S') + Bind + Describe('P') + Execute + Sync
	//    verifies exact wire sequence on both miss AND cached replay.
	runFullPipeline := func(sql, param string) (string, []string) {
		var buf []byte
		buf = appendEncode(buf, &pgproto3.Parse{Name: "", Query: sql, ParameterOIDs: []uint32{25}})
		buf = appendEncode(buf, &pgproto3.Describe{ObjectType: 'S', Name: ""})
		buf = appendEncode(buf, &pgproto3.Bind{
			DestinationPortal:    "",
			PreparedStatement:    "",
			ParameterFormatCodes: []int16{0},
			Parameters:           [][]byte{[]byte(param)},
		})
		buf = appendEncode(buf, &pgproto3.Describe{ObjectType: 'P', Name: ""})
		buf = appendEncode(buf, &pgproto3.Execute{Portal: "", MaxRows: 0})
		buf = appendEncode(buf, &pgproto3.Sync{})
		if _, err := conn.Write(buf); err != nil {
			t.Fatalf("write full pipeline: %v", err)
		}
		var val string
		var types []string
		for {
			msg, err := fe.Receive()
			if err != nil {
				t.Fatalf("recv full pipeline: %v", err)
			}
			types = append(types, msgTypeName(msg))
			if dr, ok := msg.(*pgproto3.DataRow); ok && len(dr.Values) > 0 {
				val = string(dr.Values[0])
			}
			if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
				return val, types
			}
		}
	}

	wantFull := "ParseComplete,ParameterDescription,RowDescription,BindComplete,RowDescription,DataRow,CommandComplete,ReadyForQuery"
	valMiss, typesMiss := runFullPipeline(selectSQL, "alice@e2e.local")
	if valMiss != "user_alice_v1" || strings.Join(typesMiss, ",") != wantFull {
		t.Fatalf("full pipeline miss: val=%q types=%s", valMiss, strings.Join(typesMiss, ","))
	}
	hitsBefore = fake.upstreamHits.Load()
	valHit, typesHit := runFullPipeline(selectSQL, "alice@e2e.local")
	if valHit != "user_alice_v1" || strings.Join(typesHit, ",") != wantFull {
		t.Fatalf("full pipeline hit: val=%q types=%s", valHit, strings.Join(typesHit, ","))
	}
	if fake.upstreamHits.Load() != hitsBefore {
		t.Fatalf("expected cache hit without upstream call on full pipeline")
	}

	// 5. Parameterized UPDATE (with Describe('S') -> NoData) increments Writes & writeEpoch.
	var updBuf []byte
	updBuf = appendEncode(updBuf, &pgproto3.Parse{Name: "", Query: `UPDATE auth."user" SET name = 'x' WHERE email = $1`})
	updBuf = appendEncode(updBuf, &pgproto3.Describe{ObjectType: 'S', Name: ""})
	updBuf = appendEncode(updBuf, &pgproto3.Bind{DestinationPortal: "", PreparedStatement: "", Parameters: [][]byte{[]byte("alice@e2e.local")}})
	updBuf = appendEncode(updBuf, &pgproto3.Execute{Portal: "", MaxRows: 0})
	updBuf = appendEncode(updBuf, &pgproto3.Sync{})
	if _, err := conn.Write(updBuf); err != nil {
		t.Fatalf("write update: %v", err)
	}
	var updTypes []string
	for {
		msg, err := fe.Receive()
		if err != nil {
			t.Fatalf("recv update: %v", err)
		}
		updTypes = append(updTypes, msgTypeName(msg))
		if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
			break
		}
	}
	if !strings.Contains(strings.Join(updTypes, ","), "NoData") {
		t.Fatalf("expected NoData in UPDATE describe sequence, got %v", updTypes)
	}

	// 6. Stale-after-write detection on parameterized SELECT.
	valStale, _ := runFullPipeline(selectSQL, "alice@e2e.local")
	if valStale != "user_alice_v1" {
		t.Fatalf("expected stale cached user_alice_v1 after write, got %q", valStale)
	}

	// 7. fresh_marker bypass on parameterized SELECT sees updated value.
	valFresh, _ := runFullPipeline(selectSQL+" AND now() is not null", "alice@e2e.local")
	if valFresh != "alice@e2e.local:v2" {
		t.Fatalf("expected fresh alice@e2e.local:v2 with fresh_marker, got %q", valFresh)
	}

	// 8. Close + Parse + Bind + Execute + Sync on named statement works cleanly.
	var namedBuf []byte
	namedBuf = appendEncode(namedBuf, &pgproto3.Parse{Name: "s1", Query: selectSQL})
	namedBuf = appendEncode(namedBuf, &pgproto3.Bind{DestinationPortal: "", PreparedStatement: "s1", Parameters: [][]byte{[]byte("bob@e2e.local")}})
	namedBuf = appendEncode(namedBuf, &pgproto3.Execute{Portal: "", MaxRows: 0})
	namedBuf = appendEncode(namedBuf, &pgproto3.Close{ObjectType: 'S', Name: "s1"})
	namedBuf = appendEncode(namedBuf, &pgproto3.Sync{})
	if _, err := conn.Write(namedBuf); err != nil {
		t.Fatalf("write named+close: %v", err)
	}
	for {
		msg, err := fe.Receive()
		if err != nil {
			t.Fatalf("recv named+close: %v", err)
		}
		if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
			break
		}
	}

	// 9. Error handling during Flush: Parse syntax error -> ErrorResponse immediately -> Sync recovers cleanly.
	var errFlush []byte
	errFlush = appendEncode(errFlush, &pgproto3.Parse{Name: "", Query: "SELECT SYNTAX_ERROR"})
	errFlush = appendEncode(errFlush, &pgproto3.Describe{ObjectType: 'S', Name: ""})
	errFlush = appendEncode(errFlush, &pgproto3.Flush{})
	if _, err := conn.Write(errFlush); err != nil {
		t.Fatalf("write error flush: %v", err)
	}
	msg, err := fe.Receive()
	if err != nil {
		t.Fatalf("recv error flush: %v", err)
	}
	if _, ok := msg.(*pgproto3.ErrorResponse); !ok {
		t.Fatalf("expected ErrorResponse on syntax error flush, got %T", msg)
	}
	// Send Sync to recover from error state.
	if _, err := conn.Write(mustEncode(&pgproto3.Sync{})); err != nil {
		t.Fatalf("write recovery sync: %v", err)
	}
	msg, err = fe.Receive()
	if err != nil {
		t.Fatalf("recv recovery sync: %v", err)
	}
	if _, ok := msg.(*pgproto3.ReadyForQuery); !ok {
		t.Fatalf("expected ReadyForQuery after recovery sync, got %T", msg)
	}

	// Connection remains healthy after error recovery.
	if got := runSimple(t, conn, fe, "SELECT val FROM kv"); got != "v1" {
		t.Fatalf("expected healthy connection after error recovery, got %q", got)
	}

	st := proxy.Stats()
	if st.Writes != 1 || st.Bypasses != 1 || st.StaleAfterWrite != 1 {
		t.Fatalf("unexpected stats: %+v (want writes=1 bypasses=1 stale=1)", st)
	}
}
