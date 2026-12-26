package cdp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/butttons/rig/internal/driver"
)

func BenchmarkLaunchAndClose(b *testing.B) {
	if _, err := DiscoverChrome(); err != nil {
		b.Skipf("no local Chrome: %v", err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		br, err := Launch(ctx, Options{MaxTabs: 4})
		cancel()
		if err != nil {
			b.Fatalf("Launch: %v", err)
		}
		_ = br.Close()
	}
}

func BenchmarkNewPageVisitClose(b *testing.B) {
	if _, err := DiscoverChrome(); err != nil {
		b.Skipf("no local Chrome: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Bench</title></head><body><h1>OK</h1></body></html>`))
	}))
	defer srv.Close()

	ctx := context.Background()
	br, err := Launch(ctx, Options{MaxTabs: 4})
	if err != nil {
		b.Fatalf("Launch: %v", err)
	}
	defer br.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pg, err := br.NewPage(ctx)
		if err != nil {
			b.Fatalf("NewPage: %v", err)
		}
		if _, err := pg.Visit(ctx, srv.URL+"/", driver.VisitOptions{
			Viewport:    &driver.Viewport{Width: 1280, Height: 800},
			ColorScheme: "light",
		}); err != nil {
			_ = pg.Close()
			b.Fatalf("Visit: %v", err)
		}
		_ = pg.Close()
	}
}
