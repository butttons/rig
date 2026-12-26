package cdp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// wsConn is a minimal, zero-dependency RFC 6455 WebSocket client tailored for
// local Chrome DevTools Protocol (ws:// loopback, masked text frames, ping/pong,
// fragmented frame reassembly, and 64-bit extended lengths for PNG screenshots).
type wsConn struct {
	conn     net.Conn
	br       *bufio.Reader
	wmu      sync.Mutex
	maskSeed uint64
	writeBuf []byte
	closed   bool
}

func dialWS(ctx context.Context, rawURL string) (*wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid ws url %q: %w", rawURL, err)
	}
	if u.Scheme != "ws" {
		return nil, fmt.Errorf("unsupported ws scheme %q (expected ws://)", u.Scheme)
	}
	host := u.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(u.Hostname(), "80")
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", host, err)
	}

	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		_ = conn.Close()
		return nil, err
	}
	secKey := base64.StdEncoding.EncodeToString(keyBytes)

	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	req := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, u.Host, secKey,
	)
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReaderSize(conn, 64*1024)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket handshake: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("websocket handshake failed: HTTP %d", resp.StatusCode)
	}
	h := sha1.Sum([]byte(secKey + wsGUID))
	wantAccept := base64.StdEncoding.EncodeToString(h[:])
	if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")), wantAccept) {
		_ = conn.Close()
		return nil, errors.New("websocket handshake: invalid Sec-WebSocket-Accept")
	}

	var seedBytes [8]byte
	_, _ = rand.Read(seedBytes[:])
	seed := binary.LittleEndian.Uint64(seedBytes[:])
	if seed == 0 {
		seed = 0x9e3779b97f4a7c15
	}
	return &wsConn{conn: conn, br: br, maskSeed: seed}, nil
}

func (c *wsConn) nextMask() [4]byte {
	x := c.maskSeed
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	c.maskSeed = x
	v := uint32((x * 2685821657736338717) >> 32)
	var m [4]byte
	binary.LittleEndian.PutUint32(m[:], v)
	return m
}

func (c *wsConn) WriteText(payload []byte) error {
	return c.writeFrame(0x1, payload)
}

func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closed {
		return net.ErrClosed
	}

	n := len(payload)
	hdrLen := 6
	if n > 125 && n <= 65535 {
		hdrLen = 8
	} else if n > 65535 {
		hdrLen = 14
	}
	total := hdrLen + n
	if cap(c.writeBuf) < total {
		c.writeBuf = make([]byte, total)
	}
	buf := c.writeBuf[:total]
	buf[0] = 0x80 | opcode // FIN=1

	off := 2
	switch {
	case n <= 125:
		buf[1] = 0x80 | byte(n)
	case n <= 65535:
		buf[1] = 0x80 | 126
		binary.BigEndian.PutUint16(buf[2:4], uint16(n))
		off = 4
	default:
		buf[1] = 0x80 | 127
		binary.BigEndian.PutUint64(buf[2:10], uint64(n))
		off = 10
	}

	mask := c.nextMask()
	copy(buf[off:off+4], mask[:])
	off += 4

	for i := 0; i < n; i++ {
		buf[off+i] = payload[i] ^ mask[i&3]
	}

	_, err := c.conn.Write(buf)
	return err
}

func (c *wsConn) ReadMessage() ([]byte, error) {
	var msgBuf bytes.Buffer
	var msgStarted bool

	for {
		var hdr [2]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return nil, err
		}
		fin := hdr[0]&0x80 != 0
		opcode := hdr[0] & 0x0F
		masked := hdr[1]&0x80 != 0
		length := uint64(hdr[1] & 0x7F)

		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			length = binary.BigEndian.Uint64(ext[:])
		}

		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(c.br, mask[:]); err != nil {
				return nil, err
			}
		}

		payload := make([]byte, length)
		if length > 0 {
			if _, err := io.ReadFull(c.br, payload); err != nil {
				return nil, err
			}
			if masked {
				for i := range payload {
					payload[i] ^= mask[i&3]
				}
			}
		}

		switch opcode {
		case 0x8: // Close
			_ = c.writeFrame(0x8, nil)
			return nil, io.EOF
		case 0x9: // Ping
			_ = c.writeFrame(0xA, payload)
			continue
		case 0xA: // Pong
			continue
		case 0x0: // Continuation
			msgBuf.Write(payload)
			if fin {
				return msgBuf.Bytes(), nil
			}
		case 0x1, 0x2: // Text / Binary
			if fin && !msgStarted {
				return payload, nil
			}
			msgStarted = true
			msgBuf.Write(payload)
			if fin {
				return msgBuf.Bytes(), nil
			}
		}
	}
}

func (c *wsConn) Close() error {
	c.wmu.Lock()
	if c.closed {
		c.wmu.Unlock()
		return nil
	}
	c.closed = true
	c.wmu.Unlock()
	return c.conn.Close()
}
