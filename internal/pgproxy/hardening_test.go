package pgproxy

import (
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgproto3/v2"
)

func TestPgProxyCrossDBCacheIsolation(t *testing.T) {
	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upLn.Close()

	var upQueries atomic.Int32
	go func() {
		for {
			c, err := upLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				be := pgproto3.NewBackend(pgproto3.NewChunkReader(conn), conn)
				sm, err := be.ReceiveStartupMessage()
				if err != nil {
					return
				}
				db := ""
				if s, ok := sm.(*pgproto3.StartupMessage); ok {
					db = s.Parameters["database"]
				}
				writeMsg(conn, &pgproto3.AuthenticationOk{})
				writeMsg(conn, &pgproto3.ReadyForQuery{TxStatus: 'I'})
				for {
					msg, err := be.Receive()
					if err != nil {
						return
					}
					switch msg.(type) {
					case *pgproto3.Query:
						upQueries.Add(1)
						writeMsg(conn, &pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("db"), DataTypeOID: 25, DataTypeSize: -1, Format: 0}}})
						writeMsg(conn, &pgproto3.DataRow{Values: [][]byte{[]byte(db)}})
						writeMsg(conn, &pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
						writeMsg(conn, &pgproto3.ReadyForQuery{TxStatus: 'I'})
					case *pgproto3.Terminate:
						return
					}
				}
			}(c)
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	proxy := New(Options{ListenAddr: "127.0.0.1:0", UpstreamAddr: upLn.Addr().String(), ReadCacheTTL: time.Minute})
	pxLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	go func() { _ = proxy.Serve(ctx, pxLn) }()

	runQuery := func(db string) string {
		c, err := net.Dial("tcp", pxLn.Addr().String())
		if err != nil {
			t.Fatalf("dial proxy: %v", err)
		}
		defer c.Close()
		writeMsg(c, &pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersionNumber, Parameters: map[string]string{"user": "u1", "database": db}})
		fe := pgproto3.NewFrontend(pgproto3.NewChunkReader(c), c)
		for {
			m, err := fe.Receive()
			if err != nil {
				t.Fatalf("startup recv: %v", err)
			}
			if _, ok := m.(*pgproto3.ReadyForQuery); ok {
				break
			}
		}
		writeMsg(c, &pgproto3.Query{String: "SELECT current_database()"})
		val := ""
		for {
			m, err := fe.Receive()
			if err != nil {
				t.Fatalf("query recv: %v", err)
			}
			if dr, ok := m.(*pgproto3.DataRow); ok && len(dr.Values) > 0 {
				val = string(dr.Values[0])
			}
			if _, ok := m.(*pgproto3.ReadyForQuery); ok {
				break
			}
		}
		writeMsg(c, &pgproto3.Terminate{})
		return val
	}

	if got := runQuery("db_alpha"); got != "db_alpha" {
		t.Fatalf("expected db_alpha, got %q", got)
	}
	if got := runQuery("db_beta"); got != "db_beta" {
		t.Fatalf("cross-DB cache leak: expected db_beta, got %q", got)
	}
	if got := runQuery("db_alpha"); got != "db_alpha" {
		t.Fatalf("expected cached db_alpha, got %q", got)
	}
	if upQueries.Load() != 2 {
		t.Fatalf("expected 2 upstream queries (one per DB), got %d", upQueries.Load())
	}
}

func TestPgProxyCacheCapsAndOversizedSkip(t *testing.T) {
	proxy := New(Options{ReadCacheTTL: time.Minute})
	// Oversized response (>4 MiB) is skipped.
	big := make([]byte, maxCachedResponseBytes+1)
	proxy.storeCache("big", big)
	if _, ok := proxy.lookupCache("big"); ok {
		t.Fatalf("expected >4 MiB response to be skipped")
	}
	// Entry cap eviction.
	for i := 0; i < maxCacheEntries+50; i++ {
		proxy.storeCache(fmt.Sprintf("k_%d", i), []byte("ok"))
	}
	if st := proxy.Stats(); st.Entries > maxCacheEntries {
		t.Fatalf("expected <= %d entries, got %d", maxCacheEntries, st.Entries)
	}
}

func TestPgProxyCopyInDoesNotDeadlock(t *testing.T) {
	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upLn.Close()

	var gotCopyData atomic.Int32
	go func() {
		c, err := upLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		be := pgproto3.NewBackend(pgproto3.NewChunkReader(c), c)
		_, _ = be.ReceiveStartupMessage()
		writeMsg(c, &pgproto3.AuthenticationOk{})
		writeMsg(c, &pgproto3.ReadyForQuery{TxStatus: 'I'})
		_, _ = be.Receive() // Query: COPY ...
		writeMsg(c, &pgproto3.CopyInResponse{OverallFormat: 0, ColumnFormatCodes: []uint16{0}})
		for {
			m, err := be.Receive()
			if err != nil {
				return
			}
			if _, ok := m.(*pgproto3.CopyData); ok {
				gotCopyData.Add(1)
			}
			if _, ok := m.(*pgproto3.CopyDone); ok {
				break
			}
		}
		writeMsg(c, &pgproto3.CommandComplete{CommandTag: []byte("COPY 1")})
		writeMsg(c, &pgproto3.ReadyForQuery{TxStatus: 'I'})
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	proxy := New(Options{ListenAddr: "127.0.0.1:0", UpstreamAddr: upLn.Addr().String(), ReadCacheTTL: time.Minute})
	pxLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	go func() { _ = proxy.Serve(ctx, pxLn) }()

	c, err := net.Dial("tcp", pxLn.Addr().String())
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))

	writeMsg(c, &pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersionNumber, Parameters: map[string]string{"user": "u1", "database": "d1"}})
	fe := pgproto3.NewFrontend(pgproto3.NewChunkReader(c), c)
	for {
		m, err := fe.Receive()
		if err != nil {
			t.Fatalf("startup: %v", err)
		}
		if _, ok := m.(*pgproto3.ReadyForQuery); ok {
			break
		}
	}
	writeMsg(c, &pgproto3.Query{String: "COPY t FROM STDIN"})
	m, err := fe.Receive()
	if err != nil {
		t.Fatalf("copyin resp: %v", err)
	}
	if _, ok := m.(*pgproto3.CopyInResponse); !ok {
		t.Fatalf("expected CopyInResponse, got %T", m)
	}
	writeMsg(c, &pgproto3.CopyData{Data: []byte("row1\n")})
	writeMsg(c, &pgproto3.CopyDone{})
	for {
		m, err := fe.Receive()
		if err != nil {
			t.Fatalf("copy finish: %v", err)
		}
		if _, ok := m.(*pgproto3.ReadyForQuery); ok {
			break
		}
	}
	if gotCopyData.Load() != 1 {
		t.Fatalf("expected 1 CopyData relayed, got %d", gotCopyData.Load())
	}
}

func writeMsg(c net.Conn, m pgproto3.Message) {
	if raw, err := m.Encode(nil); err == nil {
		_, _ = c.Write(raw)
	}
}
