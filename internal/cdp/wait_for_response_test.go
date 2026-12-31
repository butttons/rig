package cdp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/butttons/rig/internal/driver"
)

func emitNetEvent(p *Page, method string, payload any) {
	b, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	p.handleEvent(method, b)
}

func TestMatchURLPattern(t *testing.T) {
	cases := []struct {
		pattern string
		rawURL  string
		want    bool
	}{
		{"/v1/profiles/*", "http://127.0.0.1:8080/v1/profiles/prof_123", true},
		{"/v1/profiles/*", "http://127.0.0.1:8080/v1/profiles/prof_123/details", true},
		{"/v1/profiles/*", "http://127.0.0.1:8080/v1/items/1", false},
		{"/api/users", "http://127.0.0.1:8080/api/users?page=2", true},
		{"/api/users", "http://127.0.0.1:8080/api/teams", false},
		{"http://127.0.0.1:*/v1/profiles/*", "http://127.0.0.1:3000/v1/profiles/abc", true},
		{"/v1/items/?", "http://127.0.0.1:8080/v1/items/7", true},
		{"/v1/items/?", "http://127.0.0.1:8080/v1/items/77", false},
		{"*/v1/profiles/*", "http://127.0.0.1:8080/v1/profiles/xyz", true},
		{"/v1/profiles?*", "http://127.0.0.1:8080/v1/profiles?limit=10", true},
	}
	for _, tc := range cases {
		got := matchURLPattern(tc.pattern, tc.rawURL)
		if got != tc.want {
			t.Errorf("matchURLPattern(%q, %q) = %v, want %v", tc.pattern, tc.rawURL, got, tc.want)
		}
	}
}

func TestWaitForResponseBufferedBeforeStart(t *testing.T) {
	p := &Page{}
	// Stale response before action.
	emitNetEvent(p, "Network.requestWillBeSent", map[string]any{
		"requestId": "req-old",
		"request":   map[string]any{"method": "GET", "url": "http://127.0.0.1:8080/v1/profiles/old"},
	})
	emitNetEvent(p, "Network.responseReceived", map[string]any{
		"requestId": "req-old",
		"response":  map[string]any{"url": "http://127.0.0.1:8080/v1/profiles/old", "status": 200},
	})
	emitNetEvent(p, "Network.loadingFinished", map[string]any{"requestId": "req-old"})

	p.markAction()

	// New response finishes 1ms before WaitForResponse starts.
	emitNetEvent(p, "Network.requestWillBeSent", map[string]any{
		"requestId": "req-new",
		"request":   map[string]any{"method": "POST", "url": "http://127.0.0.1:8080/v1/profiles/new"},
	})
	emitNetEvent(p, "Network.responseReceived", map[string]any{
		"requestId": "req-new",
		"response":  map[string]any{"url": "http://127.0.0.1:8080/v1/profiles/new", "status": 201},
	})
	emitNetEvent(p, "Network.loadingFinished", map[string]any{"requestId": "req-new"})

	// Method filter must ignore POST when waiting for GET (even though old GET exists before action).
	err := p.WaitForResponse(context.Background(), driver.WaitForResponseOptions{
		URLPattern: "/v1/profiles/*",
		Method:     "GET",
		TimeoutMS:  60,
	})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout when only stale GET before action exists, got %v", err)
	}

	// since: "navigation" should find the stale GET.
	if err := p.WaitForResponse(context.Background(), driver.WaitForResponseOptions{
		URLPattern: "/v1/profiles/*",
		Method:     "GET",
		Status:     200,
		Since:      "navigation",
		TimeoutMS:  100,
	}); err != nil {
		t.Fatalf("expected since=navigation to match earlier GET, got %v", err)
	}

	// Default since="step" should immediately match the buffered POST 201.
	if err := p.WaitForResponse(context.Background(), driver.WaitForResponseOptions{
		URLPattern: "/v1/profiles/*",
		Method:     "post",
		Status:     201,
		TimeoutMS:  100,
	}); err != nil {
		t.Fatalf("expected buffered POST 201 to match immediately, got %v", err)
	}
}

func TestWaitForResponseWaitsForLoadingFinished(t *testing.T) {
	p := &Page{}
	p.markAction()

	done := make(chan error, 1)
	go func() {
		done <- p.WaitForResponse(context.Background(), driver.WaitForResponseOptions{
			URLPattern: "/v1/profiles/*",
			Method:     "GET",
			Status:     200,
			TimeoutMS:  1500,
		})
	}()

	time.Sleep(25 * time.Millisecond)
	emitNetEvent(p, "Network.requestWillBeSent", map[string]any{
		"requestId": "req-1",
		"request":   map[string]any{"method": "GET", "url": "http://127.0.0.1:8080/v1/profiles/42"},
	})
	emitNetEvent(p, "Network.responseReceived", map[string]any{
		"requestId": "req-1",
		"response":  map[string]any{"url": "http://127.0.0.1:8080/v1/profiles/42", "status": 200},
	})

	// Must NOT return before Network.loadingFinished arrives.
	select {
	case err := <-done:
		t.Fatalf("WaitForResponse returned before loadingFinished: %v", err)
	case <-time.After(40 * time.Millisecond):
	}

	emitNetEvent(p, "Network.loadingFinished", map[string]any{"requestId": "req-1"})

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected nil error after loadingFinished, got %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("WaitForResponse did not unblock after loadingFinished")
	}
}

func TestWaitForResponseConcurrentActionMultipleEndpoints(t *testing.T) {
	p := &Page{}
	p.markAction()

	for _, ep := range []struct {
		id, path string
	}{
		{"r1", "/api/a"},
		{"r2", "/api/b"},
	} {
		emitNetEvent(p, "Network.requestWillBeSent", map[string]any{
			"requestId": ep.id,
			"request":   map[string]any{"method": "GET", "url": "http://127.0.0.1:8080" + ep.path},
		})
		emitNetEvent(p, "Network.responseReceived", map[string]any{
			"requestId": ep.id,
			"response":  map[string]any{"url": "http://127.0.0.1:8080" + ep.path, "status": 200},
		})
		emitNetEvent(p, "Network.loadingFinished", map[string]any{"requestId": ep.id})
	}

	if err := p.WaitForResponse(context.Background(), driver.WaitForResponseOptions{URLPattern: "/api/a", TimeoutMS: 100}); err != nil {
		t.Fatalf("wait /api/a: %v", err)
	}
	if err := p.WaitForResponse(context.Background(), driver.WaitForResponseOptions{URLPattern: "/api/b", TimeoutMS: 100}); err != nil {
		t.Fatalf("wait /api/b: %v", err)
	}
}

func TestWaitForResponseStatusAndErrors(t *testing.T) {
	p := &Page{}
	emitNetEvent(p, "Network.requestWillBeSent", map[string]any{
		"requestId": "req-500",
		"request":   map[string]any{"method": "GET", "url": "http://127.0.0.1:8080/api/boom"},
	})
	emitNetEvent(p, "Network.responseReceived", map[string]any{
		"requestId": "req-500",
		"response":  map[string]any{"url": "http://127.0.0.1:8080/api/boom", "status": 500},
	})
	emitNetEvent(p, "Network.loadingFinished", map[string]any{"requestId": "req-500"})

	// Default fails on 4xx/5xx.
	err := p.WaitForResponse(context.Background(), driver.WaitForResponseOptions{
		URLPattern: "/api/boom",
		TimeoutMS:  100,
	})
	if err == nil || !strings.Contains(err.Error(), "unexpected error status 500") {
		t.Fatalf("expected unexpected error status 500, got %v", err)
	}

	// allow_error_status lets 500 pass.
	if err := p.WaitForResponse(context.Background(), driver.WaitForResponseOptions{
		URLPattern:       "/api/boom",
		AllowErrorStatus: true,
		TimeoutMS:        100,
	}); err != nil {
		t.Fatalf("expected allow_error_status to accept 500, got %v", err)
	}

	// Explicit status=500 passes.
	if err := p.WaitForResponse(context.Background(), driver.WaitForResponseOptions{
		URLPattern: "/api/boom",
		Status:     500,
		TimeoutMS:  100,
	}); err != nil {
		t.Fatalf("expected explicit status=500 to pass, got %v", err)
	}

	// Explicit status=200 fails.
	err = p.WaitForResponse(context.Background(), driver.WaitForResponseOptions{
		URLPattern: "/api/boom",
		Status:     200,
		TimeoutMS:  100,
	})
	if err == nil || !strings.Contains(err.Error(), "returned status 500, want 200") {
		t.Fatalf("expected status mismatch error, got %v", err)
	}

	// Timeout lists recent URLs seen.
	err = p.WaitForResponse(context.Background(), driver.WaitForResponseOptions{
		URLPattern: "/api/missing/*",
		Method:     "GET",
		Status:     200,
		TimeoutMS:  50,
	})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "timed out") || !strings.Contains(msg, "http://127.0.0.1:8080/api/boom") || !strings.Contains(msg, "GET /api/missing/* (status=200)") {
		t.Fatalf("unexpected timeout error message:\n%s", msg)
	}
}

func TestWaitForResponseNetworkFailure(t *testing.T) {
	p := &Page{}
	emitNetEvent(p, "Network.requestWillBeSent", map[string]any{
		"requestId": "req-fail",
		"request":   map[string]any{"method": "GET", "url": "http://127.0.0.1:8080/api/down"},
	})
	emitNetEvent(p, "Network.loadingFailed", map[string]any{
		"requestId": "req-fail",
		"errorText": "net::ERR_CONNECTION_REFUSED",
	})

	err := p.WaitForResponse(context.Background(), driver.WaitForResponseOptions{
		URLPattern: "/api/down",
		TimeoutMS:  100,
	})
	if err == nil || !strings.Contains(err.Error(), "ERR_CONNECTION_REFUSED") {
		t.Fatalf("expected ERR_CONNECTION_REFUSED failure, got %v", err)
	}
}

func TestWaitForResponseEmptyTimeoutMessage(t *testing.T) {
	p := &Page{}
	err := p.WaitForResponse(context.Background(), driver.WaitForResponseOptions{
		URLPattern: "/api/none",
		TimeoutMS:  30,
	})
	if err == nil || !strings.Contains(err.Error(), "recent responses: none") {
		t.Fatalf("expected recent responses: none, got %v", err)
	}
}

func TestWaitForResponseCanceledFails(t *testing.T) {
	p := &Page{}
	p.markAction()
	emitNetEvent(p, "Network.requestWillBeSent", map[string]any{
		"requestId": "req-cancel",
		"request":   map[string]any{"method": "GET", "url": "http://127.0.0.1:8080/api/abort"},
	})
	emitNetEvent(p, "Network.responseReceived", map[string]any{
		"requestId": "req-cancel",
		"response":  map[string]any{"url": "http://127.0.0.1:8080/api/abort", "status": 200},
	})
	emitNetEvent(p, "Network.loadingFailed", map[string]any{
		"requestId": "req-cancel",
		"errorText": "net::ERR_ABORTED",
		"canceled":  true,
	})

	err := p.WaitForResponse(context.Background(), driver.WaitForResponseOptions{
		URLPattern: "/api/abort",
		TimeoutMS:  100,
	})
	if err == nil || !strings.Contains(err.Error(), "ERR_ABORTED") {
		t.Fatalf("expected ERR_ABORTED failure for canceled response, got %v", err)
	}
	// Completed/failed request ID must be removed from p.requests.
	p.mu.Lock()
	_, stillTracked := p.requests["req-cancel"]
	p.mu.Unlock()
	if stillTracked {
		t.Fatal("expected req-cancel to be deleted from p.requests after loadingFailed")
	}
}
