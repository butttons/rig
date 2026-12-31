package sim

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/butttons/rig/internal/config"
)

const (
	// DefaultProxyAddr is the default loopback listen address for the MITM proxy.
	DefaultProxyAddr = "127.0.0.1:18081"
	// DefaultCACertPath is the default path where the public ephemeral CA certificate PEM is written.
	DefaultCACertPath = ".rig/ca.pem"

	proxyHandshakeTimeout = 5 * time.Second
	proxyIdleTimeout      = 30 * time.Second
	proxyWriteTimeout     = 15 * time.Second
)

// ProxyOptions configures the local HTTPS MITM proxy.
type ProxyOptions struct {
	ListenAddr string
	CACertPath string
	Packs      []*config.Pack
}

// Proxy is a loopback-only HTTP/HTTPS MITM proxy that intercepts requests for
// hostnames declared in pack "hosts" arrays and routes them directly into Engine
// without ever dialing out to the network.
type Proxy struct {
	engine     *Engine
	listenAddr string
	caCertPath string
	hostToPack map[string]string

	caKey   *ecdsa.PrivateKey
	caCert  *x509.Certificate
	certMu  sync.RWMutex
	certs   map[string]*tls.Certificate
	srv     *http.Server
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	connMu  sync.Mutex
	conns   map[net.Conn]struct{}
	addrMu  sync.RWMutex
	addr    string
	closeMu sync.Mutex
	closed  bool
}

// NewProxy initializes an ephemeral ECDSA P-256 Root CA in memory, writes ONLY
// the public CA certificate PEM to CACertPath (0644), builds the hostname-to-pack
// routing map (rejecting duplicates), and validates that ListenAddr is loopback.
func NewProxy(eng *Engine, opts ProxyOptions) (*Proxy, error) {
	if eng == nil {
		return nil, fmt.Errorf("sim proxy requires a non-nil engine")
	}

	listenAddr := strings.TrimSpace(opts.ListenAddr)
	if listenAddr == "" {
		listenAddr = DefaultProxyAddr
	}
	if err := config.ValidateLoopbackAddr(listenAddr); err != nil {
		return nil, err
	}

	caCertPath := strings.TrimSpace(opts.CACertPath)
	if caCertPath == "" {
		caCertPath = DefaultCACertPath
	}

	packs := opts.Packs
	if packs == nil {
		packs = eng.Packs()
	}

	hostToPack, err := buildHostPackMap(packs)
	if err != nil {
		return nil, err
	}

	caKey, caCert, caPEM, err := generateEphemeralCA()
	if err != nil {
		return nil, fmt.Errorf("generate ephemeral CA: %w", err)
	}
	if err := writeCACertPEM(caCertPath, caPEM); err != nil {
		return nil, fmt.Errorf("write CA certificate %s: %w", caCertPath, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	p := &Proxy{
		engine:     eng,
		listenAddr: listenAddr,
		caCertPath: caCertPath,
		hostToPack: hostToPack,
		caKey:      caKey,
		caCert:     caCert,
		certs:      make(map[string]*tls.Certificate),
		ctx:        ctx,
		cancel:     cancel,
		conns:      make(map[net.Conn]struct{}),
	}
	p.srv = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	return p, nil
}

// ListenAddr returns the configured listen address.
func (p *Proxy) ListenAddr() string { return p.listenAddr }

// Addr returns the bound listener address once Serve has started, or ListenAddr otherwise.
func (p *Proxy) Addr() string {
	p.addrMu.RLock()
	defer p.addrMu.RUnlock()
	if p.addr != "" {
		return p.addr
	}
	return p.listenAddr
}

// CACertPath returns the filesystem path containing the public CA certificate PEM.
func (p *Proxy) CACertPath() string { return p.caCertPath }

// HostPackMap returns a copy of the normalized hostname -> pack name routing table.
func (p *Proxy) HostPackMap() map[string]string {
	out := make(map[string]string, len(p.hostToPack))
	for k, v := range p.hostToPack {
		out[k] = v
	}
	return out
}

// Serve accepts connections on ln (which must be loopback) until Shutdown/Close.
func (p *Proxy) Serve(ln net.Listener) error {
	if err := config.ValidateLoopbackAddr(ln.Addr().String()); err != nil {
		_ = ln.Close()
		return err
	}
	p.addrMu.Lock()
	p.addr = ln.Addr().String()
	p.addrMu.Unlock()

	err := p.srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown gracefully stops accepting new connections, closes active MITM
// tunnels, and waits for all tunnel goroutines to exit.
func (p *Proxy) Shutdown(ctx context.Context) error {
	p.closeMu.Lock()
	if p.closed {
		p.closeMu.Unlock()
		return nil
	}
	p.closed = true
	p.closeMu.Unlock()

	p.cancel()
	srvErr := p.srv.Shutdown(ctx)

	// Force-close any hijacked TLS connections so tunnel goroutines unblock immediately.
	p.connMu.Lock()
	active := make([]net.Conn, 0, len(p.conns))
	for c := range p.conns {
		active = append(active, c)
	}
	p.connMu.Unlock()
	for _, c := range active {
		_ = c.Close()
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		p.wg.Wait()
	}()

	select {
	case <-done:
	case <-ctx.Done():
		if srvErr == nil {
			srvErr = ctx.Err()
		}
	}
	return srvErr
}

// Close stops the proxy with a 3-second shutdown timeout.
func (p *Proxy) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return p.Shutdown(ctx)
}

// ServeHTTP handles both HTTPS CONNECT tunneling and plain HTTP proxy requests.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	p.handleHTTPProxy(w, r)
}

func (p *Proxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	host := normalizeProxyHost(r.Host)
	if host == "" {
		host = normalizeProxyHost(r.URL.Host)
	}
	packName, ok := p.hostToPack[host]
	if !ok {
		writeBlockedHostJSON(w, host)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error":   "rig_proxy_hijack_unsupported",
			"message": "HTTP server does not support connection hijacking",
		})
		return
	}

	rawConn, brw, err := hj.Hijack()
	if err != nil {
		return
	}

	if _, err := io.WriteString(rawConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = rawConn.Close()
		return
	}

	var conn net.Conn = rawConn
	if brw != nil && brw.Reader.Buffered() > 0 {
		conn = &bufferedConn{Conn: rawConn, r: brw.Reader}
	}

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if hello.ServerName != "" && normalizeProxyHost(hello.ServerName) != host {
				return nil, fmt.Errorf("TLS SNI %q does not match CONNECT host %q", hello.ServerName, host)
			}
			return p.leafCertificate(host)
		},
	}

	tlsConn := tls.Server(conn, tlsCfg)
	p.trackConn(tlsConn)
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer p.untrackConn(tlsConn)
		defer tlsConn.Close()
		p.serveTunnel(tlsConn, host, packName)
	}()
}

func (p *Proxy) serveTunnel(conn *tls.Conn, host, packName string) {
	hsCtx, hsCancel := context.WithTimeout(p.ctx, proxyHandshakeTimeout)
	err := conn.HandshakeContext(hsCtx)
	hsCancel()
	if err != nil {
		return
	}

	br := bufio.NewReader(conn)
	for {
		if p.ctx.Err() != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(proxyIdleTimeout))
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}

		// Reject mismatched Host headers inside a CONNECT tunnel rather than re-routing.
		if req.Host != "" {
			if reqHost := normalizeProxyHost(req.Host); reqHost != host {
				rw := newBufferedResponseWriter()
				writeHostMismatchJSON(rw, host, reqHost)
				rw.closeConn = true
				_ = conn.SetWriteDeadline(time.Now().Add(proxyWriteTimeout))
				_ = rw.writeTo(conn, req)
				_ = req.Body.Close()
				return
			}
		}

		rewritten := req.Clone(p.ctx)
		rewritten.URL.Scheme = ""
		rewritten.URL.Host = ""
		rewritten.URL.Path = "/" + packName + ensureLeadingSlash(req.URL.Path)
		rewritten.RequestURI = rewritten.URL.RequestURI()
		rewritten.Body = req.Body

		rw := newBufferedResponseWriter()
		p.engine.ServeHTTP(rw, rewritten)
		_ = req.Body.Close()

		closeAfter := req.Close || strings.EqualFold(rw.header.Get("Connection"), "close")
		rw.closeConn = closeAfter

		_ = conn.SetWriteDeadline(time.Now().Add(proxyWriteTimeout))
		if err := rw.writeTo(conn, req); err != nil {
			return
		}
		if closeAfter {
			return
		}
	}
}

func (p *Proxy) handleHTTPProxy(w http.ResponseWriter, r *http.Request) {
	host := normalizeProxyHost(r.URL.Host)
	if host == "" {
		host = normalizeProxyHost(r.Host)
	}
	packName, ok := p.hostToPack[host]
	if !ok {
		writeBlockedHostJSON(w, host)
		return
	}

	r2 := r.Clone(r.Context())
	r2.URL.Scheme = ""
	r2.URL.Host = ""
	r2.URL.Path = "/" + packName + ensureLeadingSlash(r.URL.Path)
	r2.RequestURI = r2.URL.RequestURI()
	p.engine.ServeHTTP(w, r2)
}

func (p *Proxy) trackConn(c net.Conn) {
	p.connMu.Lock()
	p.conns[c] = struct{}{}
	p.connMu.Unlock()
}

func (p *Proxy) untrackConn(c net.Conn) {
	p.connMu.Lock()
	delete(p.conns, c)
	p.connMu.Unlock()
}

func (p *Proxy) leafCertificate(host string) (*tls.Certificate, error) {
	p.certMu.RLock()
	if cert, ok := p.certs[host]; ok {
		p.certMu.RUnlock()
		return cert, nil
	}
	p.certMu.RUnlock()

	// Generate key and sign leaf certificate outside certMu so concurrent handshakes do not serialize on keygen.
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate leaf key for %s: %w", host, err)
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   host,
			Organization: []string{"rig"},
		},
		NotBefore:   now.Add(-1 * time.Hour),
		NotAfter:    now.Add(7 * 24 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(host); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{host}
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.caCert, &leafKey.PublicKey, p.caKey)
	if err != nil {
		return nil, fmt.Errorf("sign leaf cert for %s: %w", host, err)
	}
	cert := &tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  leafKey,
	}

	p.certMu.Lock()
	defer p.certMu.Unlock()
	if existing, ok := p.certs[host]; ok {
		return existing, nil
	}
	p.certs[host] = cert
	return cert, nil
}

func buildHostPackMap(packs []*config.Pack) (map[string]string, error) {
	out := make(map[string]string)
	for _, p := range packs {
		if p == nil {
			continue
		}
		for _, raw := range p.Hosts {
			h := normalizeProxyHost(raw)
			if h == "" {
				continue
			}
			if prev, exists := out[h]; exists && prev != p.Name {
				return nil, fmt.Errorf("duplicate host %q claimed by both pack %q and pack %q (fix: remove %q from one pack's \"hosts\" array)", h, prev, p.Name, h)
			}
			out[h] = p.Name
		}
	}
	return out, nil
}

func generateEphemeralCA() (*ecdsa.PrivateKey, *x509.Certificate, []byte, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, nil, nil, err
	}
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "rig local MITM CA",
			Organization: []string{"rig"},
		},
		NotBefore:             now.Add(-1 * time.Hour),
		NotAfter:              now.Add(365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	caCert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, nil, err
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return caKey, caCert, pemBytes, nil
}

func writeCACertPEM(path string, pemBytes []byte) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, pemBytes, 0o644)
}

func randomSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	return rand.Int(rand.Reader, limit)
}

func normalizeProxyHost(raw string) string {
	h := strings.TrimSpace(raw)
	if h == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	} else {
		h = strings.TrimPrefix(h, "[")
		h = strings.TrimSuffix(h, "]")
	}
	h = strings.TrimSuffix(h, ".")
	return strings.ToLower(strings.TrimSpace(h))
}

func ensureLeadingSlash(p string) string {
	if p == "" {
		return "/"
	}
	if strings.HasPrefix(p, "/") {
		return p
	}
	return "/" + p
}

func writeBlockedHostJSON(w http.ResponseWriter, host string) {
	body, _ := json.Marshal(map[string]any{
		"error":   "rig_proxy_blocked_host",
		"host":    host,
		"message": fmt.Sprintf("host %q is not claimed by any loaded simulator pack (zero external network)", host),
	})
	body = append(body, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Connection", "close")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write(body)
}

func writeHostMismatchJSON(w http.ResponseWriter, connectHost, reqHost string) {
	body, _ := json.Marshal(map[string]any{
		"error":        "rig_proxy_host_mismatch",
		"connect_host": connectHost,
		"request_host": reqHost,
		"message":      fmt.Sprintf("inner HTTP Host %q does not match CONNECT host %q", reqHost, connectHost),
	})
	body = append(body, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Connection", "close")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write(body)
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

type bufferedResponseWriter struct {
	header      http.Header
	body        bytes.Buffer
	status      int
	wroteHeader bool
	closeConn   bool
}

func newBufferedResponseWriter() *bufferedResponseWriter {
	return &bufferedResponseWriter{
		header: make(http.Header),
		status: http.StatusOK,
	}
}

func (rw *bufferedResponseWriter) Header() http.Header { return rw.header }

func (rw *bufferedResponseWriter) WriteHeader(code int) {
	if rw.wroteHeader {
		return
	}
	rw.status = code
	rw.wroteHeader = true
}

func (rw *bufferedResponseWriter) Write(p []byte) (int, error) {
	if !rw.wroteHeader {
		rw.WriteHeader(http.StatusOK)
	}
	return rw.body.Write(p)
}

func (rw *bufferedResponseWriter) writeTo(conn net.Conn, req *http.Request) error {
	hdr := rw.header.Clone()
	data := rw.body.Bytes()
	if hdr.Get("Content-Length") == "" {
		hdr.Set("Content-Length", fmt.Sprintf("%d", len(data)))
	}
	if rw.closeConn {
		hdr.Set("Connection", "close")
	}
	resp := &http.Response{
		StatusCode:    rw.status,
		Status:        fmt.Sprintf("%d %s", rw.status, http.StatusText(rw.status)),
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        hdr,
		ContentLength: int64(len(data)),
		Body:          io.NopCloser(bytes.NewReader(data)),
		Close:         rw.closeConn,
		Request:       req,
	}
	if req != nil && req.Method == http.MethodHead {
		resp.Body = http.NoBody
	}
	return resp.Write(conn)
}
