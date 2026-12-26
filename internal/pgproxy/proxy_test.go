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
	upstreamHits atomic.Int64
}

func startFakePGServer(t *testing.T) *fakePGServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("fake pg listen: %v", err)
	}
	srv := &fakePGServer{ln: ln, value: "v1"}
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
	portals := map[string]string{}

	for {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		switch m := msg.(type) {
		case *pgproto3.Terminate:
			return
		case *pgproto3.Query:
			s.upstreamHits.Add(1)
			s.execSQL(conn, m.String, true)
		case *pgproto3.Parse:
			prepared[m.Name] = m.Query
			_, _ = conn.Write(mustEncode(&pgproto3.ParseComplete{}))
		case *pgproto3.Bind:
			portals[m.DestinationPortal] = prepared[m.PreparedStatement]
			_, _ = conn.Write(mustEncode(&pgproto3.BindComplete{}))
		case *pgproto3.Describe:
			rd := &pgproto3.RowDescription{
				Fields: []pgproto3.FieldDescription{{Name: []byte("val"), DataTypeOID: 25, DataTypeSize: -1, Format: 0}},
			}
			_, _ = conn.Write(mustEncode(rd))
		case *pgproto3.Execute:
			s.upstreamHits.Add(1)
			s.execSQL(conn, portals[m.Portal], false)
		case *pgproto3.Sync:
			_, _ = conn.Write(mustEncode(&pgproto3.ReadyForQuery{TxStatus: 'I'}))
		}
	}
}

func (s *fakePGServer) execSQL(conn net.Conn, sql string, includeRowDescAndReady bool) {
	upper := strings.ToUpper(strings.TrimSpace(sql))
	var buf []byte
	if strings.HasPrefix(upper, "UPDATE") {
		s.mu.Lock()
		s.value = "v2"
		s.mu.Unlock()
		buf = appendEncode(buf, &pgproto3.CommandComplete{CommandTag: []byte("UPDATE 1")})
	} else {
		s.mu.Lock()
		v := s.value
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
