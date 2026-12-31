package sim_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/butttons/rig/internal/config"
	"github.com/butttons/rig/internal/sim"
	"github.com/butttons/rig/packs"
)

func TestProxyCACertOnlyPublicBlock(t *testing.T) {
	eng, err := sim.NewEngine([]*config.Pack{stripeProxyTestPack()}, nil)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer eng.Close()

	caPath := filepath.Join(t.TempDir(), ".rig", "ca.pem")
	proxy, err := sim.NewProxy(eng, sim.ProxyOptions{
		ListenAddr: "127.0.0.1:0",
		CACertPath: caPath,
	})
	if err != nil {
		t.Fatalf("new proxy: %v", err)
	}
	defer proxy.Close()

	raw, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatalf("read ca.pem: %v", err)
	}
	if strings.Contains(string(raw), "PRIVATE KEY") {
		t.Fatalf("ca.pem must NEVER contain a private key block")
	}

	var blockCount int
	rest := raw
	for {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		blockCount++
		if blk.Type != "CERTIFICATE" {
			t.Fatalf("unexpected PEM block type %q, want CERTIFICATE", blk.Type)
		}
		cert, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			t.Fatalf("parse CA cert: %v", err)
		}
		if !cert.IsCA {
			t.Fatalf("expected CA certificate with IsCA=true")
		}
	}
	if blockCount != 1 {
		t.Fatalf("expected exactly 1 PEM CERTIFICATE block, got %d", blockCount)
	}
}

func TestProxyEndToEndHTTPSAndHTTP(t *testing.T) {
	eng, err := sim.NewEngine([]*config.Pack{
		stripeProxyTestPack(),
		resendProxyTestPack(),
	}, nil)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer eng.Close()

	caPath := filepath.Join(t.TempDir(), ".rig", "ca.pem")
	proxy, err := sim.NewProxy(eng, sim.ProxyOptions{
		ListenAddr: "127.0.0.1:0",
		CACertPath: caPath,
	})
	if err != nil {
		t.Fatalf("new proxy: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := proxy.Serve(ln); err != nil {
			t.Errorf("proxy serve: %v", err)
		}
	}()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = proxy.Shutdown(ctx)
		<-done
	}()

	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatalf("read ca.pem: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatalf("append CA cert to pool failed")
	}

	proxyURL, err := url.Parse("http://" + ln.Addr().String())
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{RootCAs: pool},
		},
	}

	// 1. HTTPS POST https://api.stripe.com/v1/customers (form-urlencoded) -> 201
	formResp, err := client.Post(
		"https://api.stripe.com/v1/customers",
		"application/x-www-form-urlencoded",
		strings.NewReader("email=alice%40example.com&name=Alice"),
	)
	if err != nil {
		t.Fatalf("HTTPS stripe form POST: %v", err)
	}
	formBody, _ := io.ReadAll(formResp.Body)
	_ = formResp.Body.Close()
	if formResp.StatusCode != http.StatusCreated {
		t.Fatalf("stripe form POST status=%d body=%s, want 201", formResp.StatusCode, formBody)
	}
	var cus1 map[string]any
	if err := json.Unmarshal(formBody, &cus1); err != nil {
		t.Fatalf("unmarshal stripe customer: %v", err)
	}
	if cus1["email"] != "alice@example.com" {
		t.Fatalf("expected email alice@example.com, got %v", cus1["email"])
	}

	// 2. HTTPS POST https://api.stripe.com/v1/customers (JSON) -> 201
	jsonResp, err := client.Post(
		"https://api.stripe.com/v1/customers",
		"application/json",
		strings.NewReader(`{"email":"bob@example.com","name":"Bob"}`),
	)
	if err != nil {
		t.Fatalf("HTTPS stripe JSON POST: %v", err)
	}
	jsonBody, _ := io.ReadAll(jsonResp.Body)
	_ = jsonResp.Body.Close()
	if jsonResp.StatusCode != http.StatusCreated {
		t.Fatalf("stripe JSON POST status=%d body=%s, want 201", jsonResp.StatusCode, jsonBody)
	}

	// 3. Stateful HTTPS GET https://api.stripe.com/v1/customers?limit=10 -> sees both
	getResp, err := client.Get("https://api.stripe.com/v1/customers?limit=10")
	if err != nil {
		t.Fatalf("HTTPS stripe GET: %v", err)
	}
	getBody, _ := io.ReadAll(getResp.Body)
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("stripe GET status=%d body=%s, want 200", getResp.StatusCode, getBody)
	}
	var listResp struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(getBody, &listResp); err != nil {
		t.Fatalf("unmarshal stripe list: %v", err)
	}
	if len(listResp.Data) != 2 {
		t.Fatalf("expected 2 persisted customers, got %d (%s)", len(listResp.Data), getBody)
	}

	// 4. Schema rejection (missing required email) -> 422, recorded in ledger
	badResp, err := client.Post(
		"https://api.stripe.com/v1/customers",
		"application/json",
		strings.NewReader(`{"name":"NoEmail"}`),
	)
	if err != nil {
		t.Fatalf("HTTPS stripe bad POST: %v", err)
	}
	badBody, _ := io.ReadAll(badResp.Body)
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 schema rejection, got %d body=%s", badResp.StatusCode, badBody)
	}
	if !strings.Contains(string(badBody), "rig_request_schema_violation") {
		t.Fatalf("expected rig_request_schema_violation body, got %s", badBody)
	}

	// 5. Fault injection via /_sim/fault applies through MITM proxy
	ctrlSrv := httptest.NewServer(eng)
	defer ctrlSrv.Close()
	faultResp, err := http.Post(
		ctrlSrv.URL+"/_sim/fault",
		"application/json",
		bytes.NewReader([]byte(`{"pack":"stripe","fault":"rate-limit"}`)),
	)
	if err != nil {
		t.Fatalf("POST /_sim/fault: %v", err)
	}
	_ = faultResp.Body.Close()
	if faultResp.StatusCode != http.StatusOK {
		t.Fatalf("/_sim/fault status=%d, want 200", faultResp.StatusCode)
	}
	fResp, err := client.Post(
		"https://api.stripe.com/v1/customers",
		"application/json",
		strings.NewReader(`{"email":"faulted@example.com"}`),
	)
	if err != nil {
		t.Fatalf("HTTPS stripe faulted POST: %v", err)
	}
	_, _ = io.ReadAll(fResp.Body)
	_ = fResp.Body.Close()
	if fResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected faulted 429, got %d", fResp.StatusCode)
	}

	// 6. Namespace isolation preserved over MITM proxy
	nsReq, _ := http.NewRequest(http.MethodGet, "https://api.stripe.com/v1/customers", nil)
	nsReq.Header.Set("X-Rig-Namespace", "isolated-ns")
	nsResp, err := client.Do(nsReq)
	if err != nil {
		t.Fatalf("HTTPS stripe namespaced GET: %v", err)
	}
	nsBody, _ := io.ReadAll(nsResp.Body)
	_ = nsResp.Body.Close()
	var nsList struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(nsBody, &nsList); err != nil {
		t.Fatalf("unmarshal namespaced list: %v", err)
	}
	if len(nsList.Data) != 0 {
		t.Fatalf("expected 0 customers in isolated namespace, got %d", len(nsList.Data))
	}

	// 7. HTTPS POST https://api.resend.com/emails -> 201 + ledger assertion
	resendResp, err := client.Post(
		"https://api.resend.com/emails",
		"application/json",
		strings.NewReader(`{"from":"noreply@example.com","to":["user@example.com"],"subject":"Hello"}`),
	)
	if err != nil {
		t.Fatalf("HTTPS resend POST: %v", err)
	}
	resendBody, _ := io.ReadAll(resendResp.Body)
	_ = resendResp.Body.Close()
	if resendResp.StatusCode != http.StatusCreated {
		t.Fatalf("resend POST status=%d body=%s, want 201", resendResp.StatusCode, resendBody)
	}
	resendLedger := eng.Ledger("resend", "POST", "/emails")
	if len(resendLedger) != 1 {
		t.Fatalf("expected 1 resend ledger entry, got %d", len(resendLedger))
	}

	// Confirm 422 schema rejection was recorded in stripe ledger.
	stripeLedger := eng.Ledger("stripe", "POST", "/v1/customers")
	var saw422 bool
	for _, entry := range stripeLedger {
		if entry.Status == http.StatusUnprocessableEntity {
			saw422 = true
		}
	}
	if !saw422 {
		t.Fatalf("expected 422 schema rejection to be recorded in stripe ledger")
	}

	// 8. Unknown HTTPS host -> blocked (CONNECT returns 403, never dials out)
	unknownHTTPSResp, err := client.Get("https://unknown.example.com/test")
	if err == nil {
		_ = unknownHTTPSResp.Body.Close()
		t.Fatalf("expected CONNECT error for unknown HTTPS host, got status %d", unknownHTTPSResp.StatusCode)
	}
	if !strings.Contains(err.Error(), "Forbidden") && !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected 403 Forbidden for unknown HTTPS host, got %v", err)
	}

	// 9. Plain HTTP proxy request to matched host -> 200
	plainOK, err := client.Get("http://api.stripe.com/v1/customers")
	if err != nil {
		t.Fatalf("plain HTTP stripe GET: %v", err)
	}
	plainOKBody, _ := io.ReadAll(plainOK.Body)
	_ = plainOK.Body.Close()
	if plainOK.StatusCode != http.StatusOK {
		t.Fatalf("plain HTTP stripe GET status=%d body=%s, want 200", plainOK.StatusCode, plainOKBody)
	}

	// 10. Plain HTTP proxy request to unknown host -> 403 JSON
	plainBlocked, err := client.Get("http://unknown.example.com/")
	if err != nil {
		t.Fatalf("plain HTTP unknown GET: %v", err)
	}
	plainBlockedBody, _ := io.ReadAll(plainBlocked.Body)
	_ = plainBlocked.Body.Close()
	if plainBlocked.StatusCode != http.StatusForbidden {
		t.Fatalf("plain HTTP unknown GET status=%d body=%s, want 403", plainBlocked.StatusCode, plainBlockedBody)
	}
	if !strings.Contains(string(plainBlockedBody), "rig_proxy_blocked_host") {
		t.Fatalf("expected rig_proxy_blocked_host, got %s", plainBlockedBody)
	}
}

func TestProxyRejectsSNIMismatchAndInnerHostMismatch(t *testing.T) {
	eng, err := sim.NewEngine([]*config.Pack{
		stripeProxyTestPack(),
		resendProxyTestPack(),
	}, nil)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer eng.Close()

	caPath := filepath.Join(t.TempDir(), ".rig", "ca.pem")
	proxy, err := sim.NewProxy(eng, sim.ProxyOptions{
		ListenAddr: "127.0.0.1:0",
		CACertPath: caPath,
	})
	if err != nil {
		t.Fatalf("new proxy: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := proxy.Serve(ln); err != nil {
			t.Errorf("proxy serve: %v", err)
		}
	}()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = proxy.Shutdown(ctx)
		<-done
	}()

	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatalf("read ca.pem: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatalf("append CA cert to pool failed")
	}

	// 1. SNI mismatch during CONNECT must fail the TLS handshake.
	raw1, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy for SNI test: %v", err)
	}
	defer raw1.Close()
	if _, err := io.WriteString(raw1, "CONNECT api.stripe.com:443 HTTP/1.1\r\nHost: api.stripe.com:443\r\n\r\n"); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	br1 := bufio.NewReader(raw1)
	resp1, err := http.ReadResponse(br1, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("read CONNECT response: %v", err)
	}
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status=%d, want 200", resp1.StatusCode)
	}
	sniConn := tls.Client(raw1, &tls.Config{
		ServerName: "evil.example.com",
		RootCAs:    pool,
	})
	_ = sniConn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := sniConn.Handshake(); err == nil {
		_ = sniConn.Close()
		t.Fatalf("expected TLS handshake failure when SNI evil.example.com != CONNECT host api.stripe.com")
	}
	_ = sniConn.Close()

	// 2. Inner HTTP Host mismatch inside a CONNECT tunnel must return 403 rig_proxy_host_mismatch.
	raw2, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy for host mismatch test: %v", err)
	}
	defer raw2.Close()
	if _, err := io.WriteString(raw2, "CONNECT api.stripe.com:443 HTTP/1.1\r\nHost: api.stripe.com:443\r\n\r\n"); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	br2 := bufio.NewReader(raw2)
	resp2, err := http.ReadResponse(br2, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("read CONNECT response: %v", err)
	}
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status=%d, want 200", resp2.StatusCode)
	}
	tlsConn := tls.Client(raw2, &tls.Config{
		ServerName: "api.stripe.com",
		RootCAs:    pool,
	})
	defer tlsConn.Close()
	_ = tlsConn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := tlsConn.Handshake(); err != nil {
		t.Fatalf("TLS handshake for valid CONNECT host failed: %v", err)
	}
	if _, err := io.WriteString(tlsConn, "GET /v1/customers HTTP/1.1\r\nHost: api.resend.com\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatalf("write mismatched inner request: %v", err)
	}
	innerResp, err := http.ReadResponse(bufio.NewReader(tlsConn), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read mismatched inner response: %v", err)
	}
	innerBody, _ := io.ReadAll(innerResp.Body)
	_ = innerResp.Body.Close()
	if innerResp.StatusCode != http.StatusForbidden {
		t.Fatalf("inner host mismatch status=%d body=%s, want 403", innerResp.StatusCode, innerBody)
	}
	if !strings.Contains(string(innerBody), "rig_proxy_host_mismatch") {
		t.Fatalf("expected rig_proxy_host_mismatch in body, got %s", innerBody)
	}
}

func TestProxyRejectsDuplicateHostsAndNonLoopback(t *testing.T) {
	p1 := &config.Pack{
		Name:   "pack-a",
		Hosts:  []string{"api.shared.example.com"},
		Routes: []config.RouteSpec{{Method: "GET", Path: "/ping", Op: "static", Response: map[string]any{"ok": true}}},
	}
	p2 := &config.Pack{
		Name:   "pack-b",
		Hosts:  []string{"api.shared.example.com"},
		Routes: []config.RouteSpec{{Method: "GET", Path: "/ping", Op: "static", Response: map[string]any{"ok": true}}},
	}

	errs := config.ValidatePackHosts([]config.PackEntry{
		{Source: "pack-a.jsonc", Pack: p1},
		{Source: "pack-b.jsonc", Pack: p2},
	})
	if len(errs) == 0 {
		t.Fatalf("expected duplicate host validation error")
	}
	if !strings.Contains(errs[0].Error(), "api.shared.example.com") {
		t.Fatalf("expected host name in error, got %s", errs[0].Error())
	}

	eng, err := sim.NewEngine([]*config.Pack{p1, p2}, nil)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer eng.Close()

	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if _, err := sim.NewProxy(eng, sim.ProxyOptions{ListenAddr: "127.0.0.1:0", CACertPath: caPath}); err == nil {
		t.Fatalf("expected NewProxy to reject duplicate host claims")
	}

	engSingle, err := sim.NewEngine([]*config.Pack{p1}, nil)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	defer engSingle.Close()

	if _, err := sim.NewProxy(engSingle, sim.ProxyOptions{ListenAddr: "0.0.0.0:18081", CACertPath: caPath}); err == nil {
		t.Fatalf("expected NewProxy to reject non-loopback listen address")
	}

	cfgErrs := config.ValidateConfig("rig.jsonc", &config.Config{
		Sim: &config.SimConfig{Proxy: "0.0.0.0:18081"},
	})
	if len(cfgErrs) == 0 {
		t.Fatalf("expected ValidateConfig to reject non-loopback sim.proxy")
	}
}

func TestBuiltinPacksDeclareUniqueHosts(t *testing.T) {
	list, loaded, err := packs.LoadAll("")
	if err != nil {
		t.Fatalf("load builtin packs: %v", err)
	}
	entries := make([]config.PackEntry, 0, len(loaded))
	got := map[string][]string{}
	for _, lp := range loaded {
		entries = append(entries, config.PackEntry{Source: lp.Source, Pack: lp.Pack})
		got[lp.Pack.Name] = lp.Pack.Hosts
	}
	if errs := config.ValidatePackHosts(entries); len(errs) > 0 {
		t.Fatalf("builtin packs have host conflicts: %v", errs)
	}
	if len(list) < 4 {
		t.Fatalf("expected at least 4 builtin packs, got %d", len(list))
	}
	want := map[string]string{
		"stripe":              "api.stripe.com",
		"resend":              "api.resend.com",
		"meta-graph":          "graph.facebook.com",
		"cf-analytics-engine": "api.cloudflare.com",
	}
	for name, host := range want {
		found := false
		for _, h := range got[name] {
			if h == host {
				found = true
			}
		}
		if !found {
			t.Fatalf("pack %q hosts %v missing %q", name, got[name], host)
		}
	}
}

func stripeProxyTestPack() *config.Pack {
	return &config.Pack{
		Name:  "stripe",
		Hosts: []string{"api.stripe.com"},
		Tables: []config.TableSpec{
			{
				Name: "customers",
				Columns: []config.ColumnSpec{
					{Name: "id", Type: "TEXT", PrimaryKey: true},
					{Name: "email", Type: "TEXT"},
					{Name: "name", Type: "TEXT"},
				},
			},
		},
		Routes: []config.RouteSpec{
			{
				Method: "GET",
				Path:   "/v1/customers",
				Op:     "select",
				Table:  "customers",
				Response: map[string]any{
					"object": "list",
					"data":   "{{rows}}",
				},
			},
			{
				Method: "POST",
				Path:   "/v1/customers",
				Op:     "insert",
				Table:  "customers",
				Status: http.StatusCreated,
				RequestSchema: map[string]any{
					"type":     "object",
					"required": []any{"email"},
					"properties": map[string]any{
						"email": map[string]any{"type": "string"},
						"name":  map[string]any{"type": "string"},
					},
				},
				Values: map[string]any{
					"id":    "cus_{{uuid}}",
					"email": "{{body.email}}",
					"name":  "{{body.name}}",
				},
				Response: map[string]any{
					"id":     "{{row.id}}",
					"object": "customer",
					"email":  "{{row.email}}",
					"name":   "{{row.name}}",
				},
			},
		},
		Faults: map[string]config.FaultSpec{
			"rate-limit": {
				Match:  config.FaultMatch{Method: "POST", Path: "/v1/customers"},
				Status: http.StatusTooManyRequests,
				Once:   true,
				Body:   map[string]any{"error": "rate_limited"},
			},
		},
	}
}

func resendProxyTestPack() *config.Pack {
	return &config.Pack{
		Name:  "resend",
		Hosts: []string{"api.resend.com"},
		Tables: []config.TableSpec{
			{
				Name: "emails",
				Columns: []config.ColumnSpec{
					{Name: "id", Type: "TEXT", PrimaryKey: true},
					{Name: "from_addr", Type: "TEXT"},
					{Name: "to_addr", Type: "JSON"},
					{Name: "subject", Type: "TEXT"},
				},
			},
		},
		Routes: []config.RouteSpec{
			{
				Method: "POST",
				Path:   "/emails",
				Op:     "insert",
				Table:  "emails",
				Status: http.StatusCreated,
				RequestSchema: map[string]any{
					"type":     "object",
					"required": []any{"from", "to", "subject"},
					"properties": map[string]any{
						"from":    map[string]any{"type": "string"},
						"to":      map[string]any{"type": "array"},
						"subject": map[string]any{"type": "string"},
					},
				},
				Values: map[string]any{
					"id":        "re_{{uuid}}",
					"from_addr": "{{body.from}}",
					"to_addr":   "{{body.to}}",
					"subject":   "{{body.subject}}",
				},
				Response: map[string]any{
					"id": "{{row.id}}",
				},
			},
		},
	}
}
