package cdp

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"net"
	"strings"
	"testing"
	"time"
)

type capturedMouseEvent struct {
	Type       string  `json:"type"`
	Button     string  `json:"button"`
	Buttons    int     `json:"buttons"`
	ClickCount int     `json:"clickCount"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
}

func newMockCDPPage(t *testing.T, evalResult string) (*Page, func() []capturedMouseEvent, func()) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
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

	var events []capturedMouseEvent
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
				ID     int64           `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(payload, &req); err != nil {
				continue
			}

			result := `{}`
			switch req.Method {
			case "Runtime.evaluate":
				result = `{"result":{"value":` + evalResult + `}}`
			case "Input.dispatchMouseEvent":
				var ev capturedMouseEvent
				if err := json.Unmarshal(req.Params, &ev); err == nil {
					events = append(events, ev)
				}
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
		sessionID: "sess-drag",
		loadCh:    make(chan struct{}, 2),
		domCh:     make(chan struct{}, 2),
	}
	getEvents := func() []capturedMouseEvent {
		_ = serverConn.Close()
		<-serverDone
		return events
	}
	cleanup := func() {
		b.mu.Lock()
		b.closed = true
		b.mu.Unlock()
		_ = ws.Close()
		<-b.done
		_ = clientConn.Close()
		_ = serverConn.Close()
	}
	return p, getEvents, cleanup
}

func approxEq(a, b float64) bool {
	return math.Abs(a-b) < 1e-6
}

func TestPageDragDispatchSequence(t *testing.T) {
	p, getEvents, cleanup := newMockCDPPage(t, `{"ok":true,"x":100,"y":50}`)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := p.Drag(ctx, "#slider", 80, -20, 4, 20); err != nil {
		t.Fatalf("Drag failed: %v", err)
	}
	events := getEvents()

	// Expect 1 mousePressed + 4 mouseMoved + 1 mouseReleased = 6 events.
	if len(events) != 6 {
		t.Fatalf("expected 6 mouse events, got %d: %+v", len(events), events)
	}
	if events[0].Type != "mousePressed" || events[0].Button != "left" || events[0].ClickCount != 1 || !approxEq(events[0].X, 100) || !approxEq(events[0].Y, 50) {
		t.Fatalf("unexpected mousePressed event: %+v", events[0])
	}
	for i := 1; i <= 4; i++ {
		wantX := 100 + 80*(float64(i)/4)
		wantY := 50 - 20*(float64(i)/4)
		ev := events[i]
		if ev.Type != "mouseMoved" || ev.Button != "left" || ev.Buttons != 1 || !approxEq(ev.X, wantX) || !approxEq(ev.Y, wantY) {
			t.Fatalf("step %d: got %+v, want mouseMoved at (%.1f, %.1f)", i, ev, wantX, wantY)
		}
	}
	last := events[5]
	if last.Type != "mouseReleased" || last.Button != "left" || last.ClickCount != 1 || !approxEq(last.X, 180) || !approxEq(last.Y, 30) {
		t.Fatalf("unexpected mouseReleased event: %+v", last)
	}
}

func TestPageDragDefaultsAndClamping(t *testing.T) {
	t.Run("default steps=10", func(t *testing.T) {
		p, getEvents, cleanup := newMockCDPPage(t, `{"ok":true,"x":10,"y":10}`)
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		// durationMs=1 keeps test fast while steps=0 triggers default 10.
		if err := p.Drag(ctx, "#box", 50, 0, 0, 1); err != nil {
			t.Fatalf("Drag failed: %v", err)
		}
		events := getEvents()
		if len(events) != 12 {
			t.Fatalf("expected 12 events (1 press + 10 moves + 1 release), got %d", len(events))
		}
	})

	t.Run("clamp steps=60", func(t *testing.T) {
		p, getEvents, cleanup := newMockCDPPage(t, `{"ok":true,"x":10,"y":10}`)
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		if err := p.Drag(ctx, "#box", 60, 0, 200, 1); err != nil {
			t.Fatalf("Drag failed: %v", err)
		}
		events := getEvents()
		if len(events) != 62 {
			t.Fatalf("expected 62 events (1 press + 60 moves + 1 release), got %d", len(events))
		}
	})
}

func TestPageDragErrors(t *testing.T) {
	t.Run("empty selector", func(t *testing.T) {
		p := &Page{}
		if err := p.Drag(context.Background(), "", 10, 0, 2, 10); err == nil || !strings.Contains(err.Error(), "selector is required") {
			t.Fatalf("expected selector required error, got %v", err)
		}
	})

	t.Run("element not found", func(t *testing.T) {
		p, _, cleanup := newMockCDPPage(t, `{"ok":false,"error":"element not found"}`)
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := p.Drag(ctx, "#missing", 10, 0, 2, 10); err == nil || !strings.Contains(err.Error(), "element not found") {
			t.Fatalf("expected element not found error, got %v", err)
		}
	})

	t.Run("zero bounding box", func(t *testing.T) {
		p, _, cleanup := newMockCDPPage(t, `{"ok":false,"error":"element has zero bounding box"}`)
		defer cleanup()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := p.Drag(ctx, "#hidden", 10, 0, 2, 10); err == nil || !strings.Contains(err.Error(), "zero bounding box") {
			t.Fatalf("expected zero bounding box error, got %v", err)
		}
	})
}
