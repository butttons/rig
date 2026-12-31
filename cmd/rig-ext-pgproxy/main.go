package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/butttons/rig/internal/pgproxy"
)

type extConfig struct {
	Listen       string `json:"listen"`
	Upstream     string `json:"upstream"`
	ReadCacheTTL string `json:"read_cache_ttl"`
	FreshMarker  string `json:"fresh_marker"`
}

func main() {
	if len(os.Args) < 2 || os.Args[1] != "serve" {
		fmt.Fprintf(os.Stderr, "usage: rig-ext-pgproxy serve\n")
		os.Exit(2)
	}

	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if err != nil {
		emitError(fmt.Errorf("read config stdin: %w", err))
		os.Exit(1)
	}
	var cfg extConfig
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			emitError(fmt.Errorf("parse config JSON: %w", err))
			os.Exit(1)
		}
	}
	if strings.TrimSpace(cfg.Listen) == "" {
		cfg.Listen = "127.0.0.1:0"
	}
	if err := validateLoopbackAddr("listen", cfg.Listen); err != nil {
		emitError(err)
		os.Exit(1)
	}
	if strings.TrimSpace(cfg.Upstream) == "" {
		emitError(fmt.Errorf("upstream address is required"))
		os.Exit(1)
	}
	if err := validateLoopbackAddr("upstream", cfg.Upstream); err != nil {
		emitError(err)
		os.Exit(1)
	}
	ttl := 60 * time.Second
	if strings.TrimSpace(cfg.ReadCacheTTL) != "" {
		parsed, err := time.ParseDuration(cfg.ReadCacheTTL)
		if err != nil {
			emitError(fmt.Errorf("invalid read_cache_ttl %q: %w", cfg.ReadCacheTTL, err))
			os.Exit(1)
		}
		ttl = parsed
	}

	proxy := pgproxy.New(pgproxy.Options{
		ListenAddr:   cfg.Listen,
		UpstreamAddr: cfg.Upstream,
		ReadCacheTTL: ttl,
		FreshMarker:  cfg.FreshMarker,
	})

	pgLn, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		emitError(fmt.Errorf("listen pgproxy %s: %w", cfg.Listen, err))
		os.Exit(1)
	}
	ctrlLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = pgLn.Close()
		emitError(fmt.Errorf("listen control: %w", err))
		os.Exit(1)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/stats", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(proxy.Stats())
	})
	mux.HandleFunc("/reset", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		proxy.ClearCache()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"cleared": true})
	})
	mux.HandleFunc("/step", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Verb string `json:"verb"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Verb {
		case "clear_cache", "reset":
			proxy.ClearCache()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "stats":
			st := proxy.Stats()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"extract": map[string]string{
					"hits":              fmt.Sprintf("%d", st.Hits),
					"misses":            fmt.Sprintf("%d", st.Misses),
					"bypasses":          fmt.Sprintf("%d", st.Bypasses),
					"writes":            fmt.Sprintf("%d", st.Writes),
					"stale_after_write": fmt.Sprintf("%d", st.StaleAfterWrite),
				},
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": fmt.Sprintf("unknown verb %q", req.Verb)})
		}
	})

	ctrlSrv := &http.Server{Handler: mux}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() { _ = proxy.Serve(ctx, pgLn) }()
	go func() { _ = ctrlSrv.Serve(ctrlLn) }()

	ready := map[string]any{
		"status":      "ready",
		"listen":      pgLn.Addr().String(),
		"control_url": "http://" + ctrlLn.Addr().String(),
	}
	_ = json.NewEncoder(os.Stdout).Encode(ready)

	<-ctx.Done()
	shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = ctrlSrv.Shutdown(shutCtx)
	_ = pgLn.Close()
}

func validateLoopbackAddr(field, addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid %s address %q: %w", field, addr, err)
	}
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return fmt.Errorf("Law #1 violation: %s host %q must be loopback (127.0.0.1, localhost, or ::1)", field, host)
	}
	return nil
}

func emitError(err error) {
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"status": "error",
		"error":  err.Error(),
	})
}
