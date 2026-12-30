package cdp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/butttons/rig/internal/driver"
)

// blockingWriteConn blocks inside Write until Close is called.
type blockingWriteConn struct {
	net.Conn
	writing chan struct{}
	closed  chan struct{}
}

func (b *blockingWriteConn) Write(p []byte) (int, error) {
	select {
	case b.writing <- struct{}{}:
	default:
	}
	<-b.closed
	return 0, net.ErrClosed
}

func (b *blockingWriteConn) Close() error {
	select {
	case <-b.closed:
	default:
		close(b.closed)
	}
	return nil
}

func (b *blockingWriteConn) SetWriteDeadline(_ time.Time) error { return nil }
func (b *blockingWriteConn) SetDeadline(_ time.Time) error      { return nil }

func TestWSConnCloseUnblocksBlockedWrite(t *testing.T) {
	bc := &blockingWriteConn{
		writing: make(chan struct{}, 1),
		closed:  make(chan struct{}),
	}
	ws := &wsConn{
		conn:     bc,
		br:       bufio.NewReader(bytes.NewReader(nil)),
		maskSeed: 0x9e3779b97f4a7c15,
	}

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- ws.WriteTextContext(context.Background(), []byte(`{"id":1,"method":"Page.enable"}`))
	}()

	select {
	case <-bc.writing:
	case <-time.After(time.Second):
		t.Fatal("writeFrame never reached conn.Write")
	}

	// Close MUST NOT deadlock waiting for wmu.
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- ws.Close()
	}()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("ws.Close() returned unexpected error: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("ws.Close() deadlocked while writeFrame held wmu")
	}

	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("expected writeFrame to fail after Close")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("writeFrame did not unblock after ws.Close()")
	}
}

func TestWSReadMessageRejectsOversizedFrame(t *testing.T) {
	var hdr [10]byte
	hdr[0] = 0x82 // FIN=1, binary
	hdr[1] = 127  // 64-bit extended length
	binary.BigEndian.PutUint64(hdr[2:10], maxWSMessageBytes+1)

	ws := &wsConn{
		br: bufio.NewReader(bytes.NewReader(hdr[:])),
	}
	_, err := ws.ReadMessage()
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("expected oversized frame error, got %v", err)
	}
}

func TestWSReadMessageReassemblesFragments(t *testing.T) {
	var small bytes.Buffer
	small.Write([]byte{0x01, 0x02, 'h', 'i'})
	small.Write([]byte{0x80, 0x01, '!'})
	wsSmall := &wsConn{br: bufio.NewReader(&small)}
	msg, err := wsSmall.ReadMessage()
	if err != nil {
		t.Fatalf("unexpected error on small fragmented message: %v", err)
	}
	if string(msg) != "hi!" {
		t.Fatalf("got %q, want %q", string(msg), "hi!")
	}
}

func TestPageFreezeAnimationsOptionInjectsStyle(t *testing.T) {
	// Start an in-memory net.Pipe acting as a minimal CDP WebSocket endpoint.
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	ws := &wsConn{
		conn:     clientConn,
		br:       bufio.NewReader(clientConn),
		maskSeed: 0x9e3779b97f4a7c15,
	}
	b := &Browser{
		ws:       ws,
		pending:  make(map[int64]chan rpcEnvelope),
		handlers: make(map[string]EventHandler),
		done:     make(chan struct{}),
	}
	go b.readLoop()
	defer func() {
		b.mu.Lock()
		b.closed = true
		b.mu.Unlock()
		_ = ws.Close()
		<-b.done
	}()

	var capturedMethods []string
	var capturedExpr string
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		br := bufio.NewReader(serverConn)
		for {
			var h [2]byte
			if _, err := br.Read(h[:1]); err != nil {
				return
			}
			if _, err := br.Read(h[1:2]); err != nil {
				return
			}
			masked := h[1]&0x80 != 0
			length := uint64(h[1] & 0x7F)
			if length == 126 {
				var ext [2]byte
				_, _ = br.Read(ext[:])
				length = uint64(binary.BigEndian.Uint16(ext[:]))
			} else if length == 127 {
				var ext [8]byte
				_, _ = br.Read(ext[:])
				length = binary.BigEndian.Uint64(ext[:])
			}
			var mask [4]byte
			if masked {
				_, _ = br.Read(mask[:])
			}
			payload := make([]byte, length)
			for n := 0; n < int(length); {
				r, err := br.Read(payload[n:])
				if err != nil {
					return
				}
				n += r
			}
			if masked {
				for i := range payload {
					payload[i] ^= mask[i&3]
				}
			}

			var req struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
				Params struct {
					Expression string `json:"expression"`
				} `json:"params"`
			}
			if err := json.Unmarshal(payload, &req); err != nil {
				continue
			}
			capturedMethods = append(capturedMethods, req.Method)
			if req.Method == "Runtime.evaluate" {
				capturedExpr = req.Params.Expression
			}

			var result string
			if req.Method == "Page.captureScreenshot" {
				result = `{"data":"iVBORw0KGgo="}`
			} else {
				result = `{"result":{"value":true}}`
			}
			resp, _ := json.Marshal(map[string]any{
				"id":     req.ID,
				"result": json.RawMessage(result),
			})
			var frame []byte
			frame = append(frame, 0x81)
			if len(resp) <= 125 {
				frame = append(frame, byte(len(resp)))
			} else {
				frame = append(frame, 126, byte(len(resp)>>8), byte(len(resp)))
			}
			frame = append(frame, resp...)
			_, _ = serverConn.Write(frame)
		}
	}()

	p := &Page{
		browser:   b,
		sessionID: "sess-1",
		loadCh:    make(chan struct{}, 2),
		domCh:     make(chan struct{}, 2),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := p.Screenshot(ctx, driver.ScreenshotOptions{FreezeAnimations: true})
	if err != nil {
		t.Fatalf("Screenshot with FreezeAnimations failed: %v", err)
	}
	_ = serverConn.Close()
	<-serverDone

	if len(capturedMethods) != 2 || capturedMethods[0] != "Runtime.evaluate" || capturedMethods[1] != "Page.captureScreenshot" {
		t.Fatalf("expected [Runtime.evaluate, Page.captureScreenshot], got %v", capturedMethods)
	}
	if !strings.Contains(capturedExpr, "__rig_freeze") || !strings.Contains(capturedExpr, "animation-duration:0s!important") {
		t.Fatalf("freeze style JS missing expected content: %s", capturedExpr)
	}
}
