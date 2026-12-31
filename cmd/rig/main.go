package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/butttons/rig/internal/cdp"
	"github.com/butttons/rig/internal/config"
	"github.com/butttons/rig/internal/ext"
	"github.com/butttons/rig/internal/guide"
	"github.com/butttons/rig/internal/mote"
	"github.com/butttons/rig/internal/pgproxy"
	"github.com/butttons/rig/internal/probe"
	"github.com/butttons/rig/internal/report"
	"github.com/butttons/rig/internal/runner"
	"github.com/butttons/rig/internal/sim"
	"github.com/butttons/rig/internal/visual"
	"github.com/butttons/rig/packs"
	"github.com/butttons/rig/schemas"
)

const version = "0.11.0"

func handleFlagErr(err error, fix string, next ...string) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return printCLIError(os.Stderr, err.Error(), fix, next...)
}

func hasSplitBrainConfig() bool {
	_, err1 := os.Stat("rig.jsonc")
	_, err2 := os.Stat(filepath.Join("rig", "rig.jsonc"))
	return err1 == nil && err2 == nil
}

func main() {
	os.Exit(runCLI(os.Args[1:]))
}

func runCLI(args []string) int {
	if len(args) == 0 {
		text, _ := guide.Get("overview")
		printText(os.Stdout, text, true, "rig doctor", "rig validate", "rig sim probe meta-graph GET /v25.0/me/accounts")
		return 0
	}

	switch args[0] {
	case "version", "--version", "-v":
		return cmdVersion(args[1:])
	case "guide", "help", "--help", "-h":
		return cmdGuide(args[1:])
	case "schema":
		return cmdSchema(args[1:])
	case "validate":
		return cmdValidate(args[1:])
	case "probe":
		return cmdProbe(args[1:])
	case "pack":
		return cmdPack(args[1:])
	case "doctor":
		return cmdDoctor(args[1:])
	case "sim":
		return cmdSim(args[1:])
	case "up":
		return cmdUp(args[1:])
	case "run":
		return cmdRun(args[1:])
	case "diff":
		return cmdDiff(args[1:])
	case "report":
		return cmdReport(args[1:])
	case "bless":
		return cmdBless(args[1:])
	default:
		return printCLIError(
			os.Stderr,
			fmt.Sprintf("unknown command %q", args[0]),
			"run `rig guide` to see all available commands",
			"rig guide", "rig doctor", "rig validate",
		)
	}
}

func cmdVersion(args []string) int {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return handleFlagErr(err, "rig version [--json]")
	}
	info := map[string]string{
		"name":    "rig",
		"version": version,
		"go":      runtime.Version(),
		"os":      runtime.GOOS,
		"arch":    runtime.GOARCH,
	}
	if *asJSON {
		_ = printJSON(os.Stdout, info, true)
		return 0
	}
	fmt.Fprintf(os.Stdout, "rig %s (%s %s/%s)\n", version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
	return 0
}

func cmdGuide(args []string) int {
	fs := flag.NewFlagSet("guide", flag.ContinueOnError)
	full := fs.Bool("full", false, "disable head+tail stdout bounding")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return handleFlagErr(err, "rig guide [overview|packs|flows|pg-proxy|sim]")
	}
	topic := "overview"
	if fs.NArg() > 0 {
		topic = fs.Arg(0)
	}
	text, err := guide.Get(topic)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "rig guide overview", "rig guide packs", "rig guide flows")
	}
	if *asJSON {
		_ = printJSON(os.Stdout, map[string]any{"topic": topic, "content": text, "topics": guide.Topics()}, *full)
		return 0
	}
	printText(os.Stdout, text, *full)
	return 0
}

func cmdSchema(args []string) int {
	fs := flag.NewFlagSet("schema", flag.ContinueOnError)
	full := fs.Bool("full", true, "print full JSON schema")
	if err := fs.Parse(args); err != nil {
		return handleFlagErr(err, "rig schema <config|pack|flow>")
	}
	if fs.NArg() < 1 {
		return printCLIError(
			os.Stderr,
			"missing schema name",
			"pass one of: config, pack, flow",
			"rig schema config", "rig schema pack", "rig schema flow",
		)
	}
	b, err := schemas.Get(fs.Arg(0))
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "rig schema <config|pack|flow>", "rig schema config", "rig schema pack", "rig schema flow")
	}
	printText(os.Stdout, string(b), *full)
	return 0
}

func loadConfigOrDefault(path string) (*config.Config, bool, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return config.DefaultConfig(), false, nil
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		return nil, true, err
	}
	return cfg, true, nil
}

func flagWasSet(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

func loadConfigForCLI(fs *flag.FlagSet, path string) (*config.Config, bool, error) {
	if flagWasSet(fs, "config") {
		if _, err := os.Stat(path); err != nil {
			return nil, false, err
		}
		cfg, err := config.LoadConfig(path)
		if err != nil {
			return nil, true, err
		}
		return cfg, true, nil
	}
	return loadConfigOrDefault(path)
}

func cmdValidate(args []string) int {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	cfgPath := fs.String("config", "rig.jsonc", "path to rig.jsonc")
	asJSON := fs.Bool("json", false, "output JSON")
	full := fs.Bool("full", false, "disable head+tail bounding")
	if err := fs.Parse(args); err != nil {
		return handleFlagErr(err, "rig validate [--config rig.jsonc] [--json]")
	}

	var allErrs []config.ValidationError
	if !flagWasSet(fs, "config") && hasSplitBrainConfig() {
		allErrs = append(allErrs, config.ValidationError{
			File:    "rig.jsonc",
			Pointer: "/",
			Message: "split-brain config detected: both ./rig.jsonc and ./rig/rig.jsonc exist",
			Hint:    "keep a single canonical rig.jsonc at repo root and remove the duplicate",
		})
	}
	cfg, hasCfg, err := loadConfigForCLI(fs, *cfgPath)
	if err != nil {
		allErrs = append(allErrs, config.ValidationError{
			File:    *cfgPath,
			Pointer: "/",
			Message: err.Error(),
			Hint:    "fix JSONC syntax or run `rig schema config`",
		})
		cfg = config.DefaultConfig()
	} else if hasCfg {
		allErrs = append(allErrs, config.ValidateConfig(*cfgPath, cfg)...)
	}

	_, loadedPacks, err := packs.LoadAll(cfg.Sim.PacksDir)
	if err != nil {
		allErrs = append(allErrs, config.ValidationError{
			File:    cfg.Sim.PacksDir,
			Pointer: "/",
			Message: err.Error(),
			Hint:    "fix pack JSONC syntax or run `rig schema pack`",
		})
	} else {
		packEntries := make([]config.PackEntry, 0, len(loadedPacks))
		for _, lp := range loadedPacks {
			allErrs = append(allErrs, config.ValidatePack(lp.Source, lp.Pack)...)
			packEntries = append(packEntries, config.PackEntry{Source: lp.Source, Pack: lp.Pack})
		}
		allErrs = append(allErrs, config.ValidatePackHosts(packEntries)...)
	}

	flowFiles, err := config.DiscoverJSONC(cfg.FlowsDir)
	if err != nil {
		allErrs = append(allErrs, config.ValidationError{
			File:    cfg.FlowsDir,
			Pointer: "/",
			Message: err.Error(),
			Hint:    "ensure flows_dir is readable",
		})
	}
	for _, ff := range flowFiles {
		fl, err := config.LoadFlow(ff)
		if err != nil {
			allErrs = append(allErrs, config.ValidationError{
				File:    ff,
				Pointer: "/",
				Message: err.Error(),
				Hint:    "fix flow JSONC syntax or run `rig schema flow`",
			})
			continue
		}
		allErrs = append(allErrs, config.ValidateFlow(ff, fl, cfg)...)
	}

	summary := map[string]any{
		"ok":          len(allErrs) == 0,
		"config_file": *cfgPath,
		"config_used": hasCfg,
		"packs":       len(loadedPacks),
		"flows":       len(flowFiles),
		"errors":      allErrs,
	}
	if *asJSON {
		_ = printJSON(os.Stdout, summary, *full)
		if len(allErrs) > 0 {
			return 1
		}
		return 0
	}

	if len(allErrs) == 0 {
		msg := fmt.Sprintf("OK  validated config=%v packs=%d flows=%d errors=0", hasCfg, len(loadedPacks), len(flowFiles))
		printText(os.Stdout, msg, *full, "rig doctor", "rig sim probe meta-graph GET /v25.0/me/accounts")
		return 0
	}

	var b strings.Builder
	fmt.Fprintf(&b, "FAIL  %d validation error(s):\n", len(allErrs))
	for _, e := range allErrs {
		fmt.Fprintf(&b, "  - %s\n", e.Error())
	}
	printText(os.Stdout, b.String(), *full, "rig schema config", "rig schema pack", "rig schema flow")
	return 1
}

func cmdDoctor(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	cfgPath := fs.String("config", "rig.jsonc", "path to rig.jsonc")
	asJSON := fs.Bool("json", false, "output JSON")
	full := fs.Bool("full", false, "disable head+tail bounding")
	if err := fs.Parse(args); err != nil {
		return handleFlagErr(err, "rig doctor [--config rig.jsonc] [--json]")
	}

	type check struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Detail string `json:"detail"`
	}
	var checks []check
	allOK := true

	checks = append(checks, check{Name: "binary", Status: "ok", Detail: fmt.Sprintf("rig %s (%s)", version, runtime.Version())})
	checks = append(checks, check{Name: "schemas", Status: "ok", Detail: strings.Join(schemas.Names(), ", ")})
	if !flagWasSet(fs, "config") && hasSplitBrainConfig() {
		checks = append(checks, check{Name: "split_brain", Status: "warn", Detail: "both ./rig.jsonc and ./rig/rig.jsonc exist; remove the duplicate to avoid drift"})
	}

	cfg, hasCfg, err := loadConfigForCLI(fs, *cfgPath)
	if err != nil {
		allOK = false
		checks = append(checks, check{Name: "config", Status: "fail", Detail: err.Error()})
		cfg = config.DefaultConfig()
	} else if hasCfg {
		checks = append(checks, check{Name: "config", Status: "ok", Detail: *cfgPath})
	} else {
		checks = append(checks, check{Name: "config", Status: "warn", Detail: fmt.Sprintf("%s not found (using defaults)", *cfgPath)})
	}

	packList, _, err := packs.LoadAll(cfg.Sim.PacksDir)
	if err != nil {
		allOK = false
		checks = append(checks, check{Name: "packs", Status: "fail", Detail: err.Error()})
	} else {
		names := make([]string, len(packList))
		for i, p := range packList {
			names[i] = p.Name
		}
		checks = append(checks, check{Name: "packs", Status: "ok", Detail: fmt.Sprintf("%d loaded (%s)", len(packList), strings.Join(names, ", "))})
	}

	// Quick local port bind check for sim.listen (zero external network calls).
	if ln, err := net.Listen("tcp", cfg.Sim.Listen); err == nil {
		_ = ln.Close()
		checks = append(checks, check{Name: "sim_port", Status: "ok", Detail: cfg.Sim.Listen + " available"})
	} else {
		checks = append(checks, check{Name: "sim_port", Status: "warn", Detail: cfg.Sim.Listen + " in use (sim may already be running)"})
	}

	// Local Chrome/Chromium discovery for Phase 2 CDP flows (zero downloads).
	if chromeBin, err := cdp.DiscoverChrome(); err == nil {
		checks = append(checks, check{Name: "chrome", Status: "ok", Detail: chromeBin})
	} else {
		checks = append(checks, check{Name: "chrome", Status: "warn", Detail: err.Error()})
	}

	// Optional mote mobile simulator driver check (required only when driver == "mote").
	moteConfigured := cfg.Driver == "mote"
	if cfg.Mote != nil && strings.TrimSpace(cfg.Mote.Bin) != "" {
		if info, err := os.Stat(cfg.Mote.Bin); err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
			checks = append(checks, check{Name: "mote", Status: "ok", Detail: cfg.Mote.Bin})
		} else {
			if moteConfigured {
				allOK = false
				checks = append(checks, check{Name: "mote", Status: "fail", Detail: fmt.Sprintf("configured mote.bin %q is not executable", cfg.Mote.Bin)})
			} else {
				checks = append(checks, check{Name: "mote", Status: "info", Detail: fmt.Sprintf("configured mote.bin %q is not executable (optional)", cfg.Mote.Bin)})
			}
		}
	} else if moteBin, err := mote.DiscoverMote(); err == nil {
		checks = append(checks, check{Name: "mote", Status: "ok", Detail: moteBin})
	} else if moteConfigured {
		allOK = false
		checks = append(checks, check{Name: "mote", Status: "fail", Detail: err.Error()})
	} else {
		checks = append(checks, check{Name: "mote", Status: "info", Detail: "not installed (optional; needed only for driver: \"mote\")"})
	}

	if *asJSON {
		_ = printJSON(os.Stdout, map[string]any{"ok": allOK, "checks": checks}, *full)
		if !allOK {
			return 1
		}
		return 0
	}

	var b strings.Builder
	for _, c := range checks {
		fmt.Fprintf(&b, "%-4s  %-10s  %s\n", strings.ToUpper(c.Status), c.Name, c.Detail)
	}
	printText(os.Stdout, b.String(), *full, "rig validate", "rig sim probe meta-graph GET /v25.0/me/accounts")
	if !allOK {
		return 1
	}
	return 0
}

func startSimProxy(eng *sim.Engine, cfg *config.Config, proxyFlag bool, proxyListenFlag, caCertFlag string) (*sim.Proxy, func(), error) {
	if !proxyFlag && strings.TrimSpace(proxyListenFlag) == "" {
		return nil, func() {}, nil
	}
	listenAddr := strings.TrimSpace(proxyListenFlag)
	if listenAddr == "" && cfg != nil && cfg.Sim != nil {
		listenAddr = strings.TrimSpace(cfg.Sim.Proxy)
	}
	if listenAddr == "" {
		listenAddr = sim.DefaultProxyAddr
	}
	caCertPath := strings.TrimSpace(caCertFlag)
	if caCertPath == "" && cfg != nil && cfg.Sim != nil {
		caCertPath = strings.TrimSpace(cfg.Sim.CACert)
	}
	if caCertPath == "" {
		caCertPath = sim.DefaultCACertPath
	}

	proxy, err := sim.NewProxy(eng, sim.ProxyOptions{
		ListenAddr: listenAddr,
		CACertPath: caCertPath,
	})
	if err != nil {
		return nil, nil, err
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		_ = proxy.Close()
		return nil, nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := proxy.Serve(ln); err != nil {
			fmt.Fprintf(os.Stderr, "rig sim proxy error: %v\n", err)
		}
	}()
	addr := ln.Addr().String()
	fmt.Fprintf(os.Stdout, "rig sim proxy listening on http://%s (ca_cert=%s)\n", addr, caCertPath)
	fmt.Fprintf(os.Stdout, "  export HTTPS_PROXY=http://%s\n", addr)
	fmt.Fprintf(os.Stdout, "  export NODE_EXTRA_CA_CERTS=%s\n", caCertPath)
	fmt.Fprintf(os.Stdout, "  export NODE_USE_ENV_PROXY=1\n")
	fmt.Fprintf(os.Stdout, "  export SSL_CERT_FILE=%s\n", caCertPath)

	cleanup := func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = proxy.Shutdown(shutCtx)
		<-done
	}
	return proxy, cleanup, nil
}

func cmdSim(args []string) int {
	if len(args) > 0 && args[0] == "probe" {
		return cmdSimProbe(args[1:])
	}

	fs := flag.NewFlagSet("sim", flag.ContinueOnError)
	cfgPath := fs.String("config", "rig.jsonc", "path to rig.jsonc")
	listen := fs.String("listen", "", "listen address (default from rig.jsonc or 127.0.0.1:18080)")
	packsDir := fs.String("packs-dir", "", "local override packs directory")
	proxyEnabled := fs.Bool("proxy", false, "start local HTTPS MITM proxy for pack hosts")
	proxyListen := fs.String("proxy-listen", "", "explicit loopback MITM proxy listen address (implies --proxy)")
	caCert := fs.String("ca-cert", "", "path to write public ephemeral CA cert PEM (default from rig.jsonc or .rig/ca.pem)")
	if err := fs.Parse(args); err != nil {
		return handleFlagErr(err, "rig sim [--listen 127.0.0.1:18080] [--proxy] [--proxy-listen 127.0.0.1:18081] [--ca-cert .rig/ca.pem] | rig sim probe <pack> <METHOD> <path>")
	}

	cfg, _, err := loadConfigForCLI(fs, *cfgPath)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "run `rig validate` to inspect config errors", "rig validate")
	}
	if *listen != "" {
		cfg.Sim.Listen = *listen
	}
	if *packsDir != "" {
		cfg.Sim.PacksDir = *packsDir
	}

	packList, _, err := packs.LoadAll(cfg.Sim.PacksDir)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "run `rig validate` to inspect pack errors", "rig validate")
	}
	eng, err := sim.NewEngine(packList, cfg.Sim.Secrets)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "check pack table/route definitions", "rig validate")
	}
	defer eng.Close()

	_, stopProxy, err := startSimProxy(eng, cfg, *proxyEnabled, *proxyListen, *caCert)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "rig sim --proxy --proxy-listen 127.0.0.1:18081", "rig validate")
	}
	defer stopProxy()

	ln, err := net.Listen("tcp", cfg.Sim.Listen)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "rig sim --listen 127.0.0.1:18081")
	}

	srv := &http.Server{Handler: eng}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	fmt.Fprintf(os.Stdout, "rig sim listening on http://%s (%d packs loaded)\n", ln.Addr().String(), len(packList))
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		stop()
		<-shutdownDone
		return printCLIError(os.Stderr, err.Error(), "rig sim --listen 127.0.0.1:18081")
	}
	<-shutdownDone
	return 0
}

type headerList []string

func (h *headerList) String() string { return strings.Join(*h, ", ") }
func (h *headerList) Set(v string) error {
	*h = append(*h, v)
	return nil
}

func cmdSimProbe(args []string) int {
	fs := flag.NewFlagSet("sim probe", flag.ContinueOnError)
	packsDir := fs.String("packs-dir", "rig/packs", "local override packs directory")
	bodyStr := fs.String("body", "", "request JSON body")
	asJSON := fs.Bool("json", false, "output structured JSON envelope")
	full := fs.Bool("full", false, "disable head+tail stdout bounding")
	var hdrFlags headerList
	fs.Var(&hdrFlags, "header", "request header in Key:Value format (repeatable)")

	// Allow flags both before and after positional args by separating them cleanly.
	var flagArgs, posArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
			if !strings.Contains(a, "=") && a != "--json" && a != "-json" && a != "--full" && a != "-full" && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
		} else {
			posArgs = append(posArgs, a)
		}
	}
	if err := fs.Parse(flagArgs); err != nil {
		return handleFlagErr(err, "rig sim probe <pack> <METHOD> <path>")
	}
	if len(posArgs) < 3 {
		return printCLIError(
			os.Stderr,
			"usage: rig sim probe <pack> <METHOD> <path>",
			"example: rig sim probe meta-graph GET /v25.0/me/accounts",
			"rig sim probe meta-graph GET /v25.0/me/accounts",
			"rig sim probe stripe GET /v1/customers",
		)
	}

	packName, method, reqPath := posArgs[0], strings.ToUpper(posArgs[1]), posArgs[2]
	packList, _, err := packs.LoadAll(*packsDir)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "run `rig validate` to inspect packs", "rig validate")
	}
	eng, err := sim.NewEngine(packList, nil)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "run `rig validate`", "rig validate")
	}
	defer eng.Close()

	hdrs := map[string]string{}
	for _, h := range hdrFlags {
		k, v, ok := strings.Cut(h, ":")
		if ok {
			hdrs[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}

	code, respHdrs, respBody, err := eng.Probe(packName, method, reqPath, []byte(*bodyStr), hdrs)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "rig sim probe meta-graph GET /v25.0/me/accounts")
	}

	if *asJSON {
		var parsed any
		if err := json.Unmarshal(respBody, &parsed); err != nil {
			parsed = string(respBody)
		}
		_ = printJSON(os.Stdout, map[string]any{
			"pack":    packName,
			"method":  method,
			"path":    reqPath,
			"status":  code,
			"headers": respHdrs,
			"body":    parsed,
		}, *full)
		if code >= 400 {
			return 1
		}
		return 0
	}

	if !isTTY(os.Stdout) {
		fmt.Fprintf(os.Stdout, "%d %s %s/%s %s\n", code, method, packName, strings.TrimPrefix(reqPath, "/"), strings.TrimSpace(string(respBody)))
	} else {
		var pretty any
		bodyOut := string(respBody)
		if err := json.Unmarshal(respBody, &pretty); err == nil {
			if pb, err := json.MarshalIndent(pretty, "", "  "); err == nil {
				bodyOut = string(pb)
			}
		}
		header := fmt.Sprintf("HTTP %d  %s /%s%s\n%s", code, method, packName, reqPath, bodyOut)
		printText(os.Stdout, header, *full, fmt.Sprintf("rig sim probe %s %s %s --json", packName, method, reqPath))
	}
	if code >= 400 {
		return 1
	}
	return 0
}

func cmdUp(args []string) int {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	cfgPath := fs.String("config", "rig.jsonc", "path to rig.jsonc")
	proxyEnabled := fs.Bool("proxy", false, "start local HTTPS MITM proxy for pack hosts")
	proxyListen := fs.String("proxy-listen", "", "explicit loopback MITM proxy listen address (implies --proxy)")
	caCert := fs.String("ca-cert", "", "path to write public ephemeral CA cert PEM (default from rig.jsonc or .rig/ca.pem)")
	if err := fs.Parse(args); err != nil {
		return handleFlagErr(err, "rig up [--config rig.jsonc] [--proxy] [--proxy-listen 127.0.0.1:18081] [--ca-cert .rig/ca.pem]")
	}

	cfg, _, err := loadConfigForCLI(fs, *cfgPath)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "run `rig validate`", "rig validate")
	}
	if errs := config.ValidateConfig(*cfgPath, cfg); len(errs) > 0 {
		return printCLIError(os.Stderr, errs[0].Error(), errs[0].Hint, "rig validate")
	}

	packList, _, err := packs.LoadAll(cfg.Sim.PacksDir)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "run `rig validate`", "rig validate")
	}
	eng, err := sim.NewEngine(packList, cfg.Sim.Secrets)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "run `rig validate`", "rig validate")
	}
	defer eng.Close()

	_, stopProxy, err := startSimProxy(eng, cfg, *proxyEnabled, *proxyListen, *caCert)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "rig up --proxy --proxy-listen 127.0.0.1:18081", "rig validate")
	}
	defer stopProxy()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	extMgr, err := ext.StartAll(ctx, filepath.Dir(*cfgPath), cfg.Extensions)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "check extensions configuration in rig.jsonc", "rig validate")
	}
	defer extMgr.Close()

	mux := http.NewServeMux()
	if cfg.PgProxy != nil && cfg.PgProxy.Enabled {
		ttl, _ := cfg.PgProxy.ParsedTTL()
		proxy := pgproxy.New(pgproxy.Options{
			ListenAddr:   cfg.PgProxy.Listen,
			UpstreamAddr: cfg.PgProxy.Upstream,
			ReadCacheTTL: ttl,
			FreshMarker:  cfg.PgProxy.FreshMarker,
		})
		mux.Handle("/_pg/", proxy.StatsHandler())
		pgLn, err := net.Listen("tcp", cfg.PgProxy.Listen)
		if err != nil {
			return printCLIError(os.Stderr, err.Error(), "check pg_proxy.listen availability with `rig doctor`", "rig doctor")
		}
		go func() {
			if err := proxy.Serve(ctx, pgLn); err != nil {
				fmt.Fprintf(os.Stderr, "pgproxy error: %v\n", err)
			}
		}()
		fmt.Fprintf(os.Stdout, "rig pg-proxy listening on %s -> %s (ttl=%s fresh_marker=%q)\n",
			pgLn.Addr().String(), cfg.PgProxy.Upstream, ttl, cfg.PgProxy.FreshMarker)
	}
	mux.Handle("/", eng)

	ln, err := net.Listen("tcp", cfg.Sim.Listen)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "check port availability with `rig doctor`", "rig doctor")
	}

	srv := &http.Server{Handler: mux}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	fmt.Fprintf(os.Stdout, "rig sim listening on http://%s (%d packs loaded)\n", ln.Addr().String(), len(packList))
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		stop()
		<-shutdownDone
		return printCLIError(os.Stderr, err.Error(), "check port availability with `rig doctor`", "rig doctor")
	}
	<-shutdownDone
	return 0
}

func cmdRun(args []string) int {
	// Support bare --record (implies --record=auto) alongside --record <fmt> and --record=<fmt>.
	normArgs := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--record" || a == "-record" {
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				normArgs = append(normArgs, "--record=auto")
				continue
			}
		}
		normArgs = append(normArgs, a)
	}

	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	cfgPath := fs.String("config", "rig.jsonc", "path to rig.jsonc")
	flowFilter := fs.String("flow", "", "run only a specific flow ID")
	actorFilter := fs.String("actor", "", "run only a specific actor name")
	concurrency := fs.Int("concurrency", 0, "parallel worker count (default from rig.jsonc)")
	recordFmt := fs.String("record", "", "record CDP flows to video/GIF (auto|mp4|gif; env RIG_RECORD)")
	noStitch := fs.Bool("no-stitch", false, "disable automatic stitched suite.<ext> reel when recording")
	perFlowVideos := fs.Bool("per-flow-videos", false, "also encode individual per-flow <flow>--<actor>.<ext> clips")
	slowmo := fs.Int("slowmo", 0, "optional per-step delay in ms for UI/CDP steps (default 0)")
	asJSON := fs.Bool("json", false, "output JSON report")
	full := fs.Bool("full", false, "disable head+tail stdout bounding")
	if err := fs.Parse(normArgs); err != nil {
		return handleFlagErr(err, "rig run [--flow <id>] [--actor <actor>] [--record auto|mp4|gif] [--no-stitch] [--per-flow-videos] [--slowmo <ms>] [--json]")
	}

	recordVal := strings.TrimSpace(*recordFmt)
	if recordVal == "" {
		recordVal = strings.TrimSpace(os.Getenv("RIG_RECORD"))
	}

	cfg, _, err := loadConfigForCLI(fs, *cfgPath)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "run `rig validate`", "rig validate")
	}
	flowFiles, err := config.DiscoverJSONC(cfg.FlowsDir)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "check flows_dir in rig.jsonc", "rig validate")
	}
	var flows []*config.Flow
	for _, f := range flowFiles {
		fl, err := config.LoadFlow(f)
		if err != nil {
			return printCLIError(os.Stderr, err.Error(), "run `rig validate`", "rig validate")
		}
		flows = append(flows, fl)
	}

	runOpts := runner.Options{
		Config:       cfg,
		Flows:        flows,
		FlowFilter:   *flowFilter,
		ActorFilter:  *actorFilter,
		Concurrency:  *concurrency,
		BaseDir:      filepath.Dir(*cfgPath),
		RecordFormat:  recordVal,
		NoStitch:      *noStitch,
		PerFlowVideos: *perFlowVideos,
		SlowMoMS:      *slowmo,
		OutDir:        visual.DefaultOutDir,
	}

	// Avoid split-brain simulator state: if an external `rig sim` is already
	// listening on cfg.Sim.Listen, route sim.* steps via /_sim/* HTTP calls to it.
	// Otherwise, run an in-process sim.Engine (and runner clones + serves it per worker).
	simBaseURL := ""
	if cfg.Sim != nil && strings.TrimSpace(cfg.Sim.Listen) != "" {
		candidate := "http://" + strings.TrimSpace(cfg.Sim.Listen)
		probeClient := &http.Client{Timeout: 150 * time.Millisecond}
		if resp, err := probeClient.Get(candidate + "/_sim/packs"); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				simBaseURL = candidate
			}
		}
	}

	if simBaseURL != "" {
		runOpts.SimBaseURL = simBaseURL
	} else {
		packList, _, err := packs.LoadAll(cfg.Sim.PacksDir)
		if err != nil {
			return printCLIError(os.Stderr, err.Error(), "run `rig validate`", "rig validate")
		}
		eng, err := sim.NewEngine(packList, cfg.Sim.Secrets)
		if err != nil {
			return printCLIError(os.Stderr, err.Error(), "run `rig validate`", "rig validate")
		}
		defer eng.Close()
		runOpts.Sim = eng
	}

	runCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	extMgr, err := ext.StartAll(runCtx, filepath.Dir(*cfgPath), cfg.Extensions)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "check extensions configuration in rig.jsonc", "rig validate")
	}
	defer extMgr.Close()
	runOpts.Extensions = extMgr

	rep, err := runner.Run(runCtx, runOpts)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "rig validate")
	}
	if (*flowFilter != "" || *actorFilter != "") && rep.Total == 0 {
		return printCLIError(
			os.Stderr,
			fmt.Sprintf("no matrix cases matched --flow=%q --actor=%q", *flowFilter, *actorFilter),
			"check available flow IDs and actor names in rig.jsonc / flows_dir",
			"rig validate",
		)
	}

	if *asJSON {
		_ = printJSON(os.Stdout, rep, *full)
		if rep.Failed > 0 {
			return 1
		}
		return 0
	}

	var b strings.Builder
	fmt.Fprintf(&b, "RIG MATRIX  total=%d passed=%d failed=%d duration=%dms\n", rep.Total, rep.Passed, rep.Failed, rep.DurationMS)
	if rep.Visual != nil {
		if rep.Visual.TotalFrames > 0 {
			fmt.Fprintf(&b, "VISUAL      frames=%d matched=%d changed=%d new=%d invariants=%d filmstrip=%s\n",
				rep.Visual.TotalFrames, rep.Visual.Matched, rep.Visual.Changed, rep.Visual.NewFrames, rep.Visual.InvariantErrs, rep.Visual.FilmstripPath)
		}
		if len(rep.Visual.Videos) > 0 {
			perFlow := 0
			for _, v := range rep.Visual.Videos {
				if v.Path != "" {
					perFlow++
				}
			}
			if perFlow > 0 {
				fmt.Fprintf(&b, "VIDEOS      count=%d dir=%s format=%s\n",
					perFlow, filepath.Join(rep.Visual.OutDir, "videos"), rep.Visual.Videos[0].Format)
			}
		}
		if rep.Visual.SuiteVideo != nil && rep.Visual.SuiteVideo.Path != "" {
			sv := rep.Visual.SuiteVideo
			fmt.Fprintf(&b, "SUITE VIDEO path=%s format=%s frames=%d duration=%dms bytes=%d\n",
				sv.Path, sv.Format, sv.Frames, sv.DurationMS, sv.Bytes)
		}
	}
	if len(rep.Clusters) > 0 {
		b.WriteString("\nFailure Clusters:\n")
		for i, cl := range rep.Clusters {
			fmt.Fprintf(&b, "  %d) [%dx] %s\n     repro: %s\n", i+1, cl.Count, cl.Signature, cl.Repro)
		}
	}
	var next []string
	hasConnRefused := false
	for _, cl := range rep.Clusters {
		if strings.Contains(cl.Signature, "connection refused") || strings.Contains(cl.Signature, "ECONNREFUSED") {
			hasConnRefused = true
			break
		}
	}
	if rep.Visual != nil && (rep.Visual.Changed > 0 || rep.Visual.NewFrames > 0 || rep.Visual.InvariantErrs > 0) {
		next = append(next, "rig diff --open", "rig bless")
	} else if len(rep.Clusters) > 0 {
		if hasConnRefused {
			next = append(next, "rig up", rep.Clusters[0].Repro)
		} else {
			next = append(next, rep.Clusters[0].Repro)
		}
	} else {
		next = append(next, "rig validate", "rig guide flows")
	}
	printText(os.Stdout, b.String(), *full, next...)
	if rep.Failed > 0 {
		return 1
	}
	return 0
}

func cmdDiff(args []string) int {
	fs := flag.NewFlagSet("diff", flag.ContinueOnError)
	outDir := fs.String("dir", visual.DefaultOutDir, "visual output directory")
	openHTML := fs.Bool("open", false, "open diff.html in default browser")
	asJSON := fs.Bool("json", false, "output JSON report")
	full := fs.Bool("full", false, "disable head+tail stdout bounding")
	if err := fs.Parse(args); err != nil {
		return handleFlagErr(err, "rig diff [--dir .rig/out] [--open] [--json]")
	}

	rep, err := visual.LoadReport(*outDir)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "run `rig run` with a flow containing cdp.screenshot steps first", "rig guide cdp")
	}

	filmPath := rep.FilmstripPath
	if filmPath == "" {
		filmPath = filepath.Join(*outDir, "diff.html")
	}

	if *openHTML {
		if _, err := os.Stat(filmPath); err != nil {
			filmPath, err = visual.GenerateFilmstrip(rep)
			if err != nil {
				return printCLIError(os.Stderr, err.Error(), "rig run")
			}
		}
		opener := "open"
		if runtime.GOOS == "linux" {
			opener = "xdg-open"
		}
		if err := exec.Command(opener, filmPath).Start(); err != nil {
			return printCLIError(os.Stderr, fmt.Sprintf("failed to open %s: %v", filmPath, err), "open "+filmPath+" manually in your browser")
		}
	}

	if *asJSON {
		_ = printJSON(os.Stdout, rep, *full)
		if rep.Changed > 0 || rep.InvariantErrs > 0 {
			return 1
		}
		return 0
	}

	var b strings.Builder
	fmt.Fprintf(&b, "RIG DIFF  frames=%d matched=%d changed=%d new=%d invariants=%d\n",
		rep.TotalFrames, rep.Matched, rep.Changed, rep.NewFrames, rep.InvariantErrs)
	for _, f := range rep.Frames {
		if f.Status == "match" && len(f.Invariants) == 0 {
			continue
		}
		extra := ""
		if f.Status == "changed" {
			extra = fmt.Sprintf(" (%.2f%%, %d px)", f.ChangedPercent, f.ChangedPixels)
		}
		fmt.Fprintf(&b, "  %-8s  %s/%s%s\n", strings.ToUpper(f.Status), f.Flow, f.State, extra)
		for _, inv := range f.Invariants {
			fmt.Fprintf(&b, "            invariant %s: %s\n", inv.Rule, inv.Message)
		}
	}
	fmt.Fprintf(&b, "Filmstrip: %s\n", filmPath)
	next := []string{"rig bless"}
	if !*openHTML {
		next = append([]string{"rig diff --open"}, next...)
	}
	printText(os.Stdout, b.String(), *full, next...)
	if rep.Changed > 0 || rep.InvariantErrs > 0 {
		return 1
	}
	return 0
}

func cmdReport(args []string) int {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	inPath := fs.String("in", visual.DefaultOutDir, "input directory or trace.json path")
	outPath := fs.String("out", "", "output path (default <in>/report.html or <in>/trace.zip)")
	format := fs.String("format", "html", "report format: html or playwright")
	openHTML := fs.Bool("open", false, "open generated report in default browser")
	embedImages := fs.Bool("embed-images", true, "embed PNG screenshots as base64 data URIs up to size cap")
	if err := fs.Parse(args); err != nil {
		return handleFlagErr(err, "rig report [--in .rig/out] [--format html|playwright] [--out <path>] [--embed-images=true] [--open]")
	}

	fmtMode := strings.ToLower(strings.TrimSpace(*format))
	if fmtMode == "" {
		fmtMode = "html"
	}
	if fmtMode != "html" && fmtMode != "playwright" {
		return printCLIError(os.Stderr, fmt.Sprintf("unsupported report format %q", fmtMode), "use --format html or --format playwright", "rig report --format html", "rig report --format playwright")
	}

	resolvedOut := strings.TrimSpace(*outPath)
	if resolvedOut == "" {
		base := strings.TrimSpace(*inPath)
		if base == "" {
			base = visual.DefaultOutDir
		}
		if info, err := os.Stat(base); err == nil && !info.IsDir() {
			base = filepath.Dir(base)
		} else if strings.HasSuffix(strings.ToLower(base), ".json") {
			base = filepath.Dir(base)
		}
		if fmtMode == "playwright" {
			resolvedOut = filepath.Join(base, report.DefaultPlaywrightTraceFileName)
		} else {
			resolvedOut = filepath.Join(base, report.DefaultReportFileName)
		}
	}

	var genErr error
	if fmtMode == "playwright" {
		genErr = report.GeneratePlaywrightTrace(*inPath, resolvedOut)
	} else {
		genErr = report.GenerateWithOptions(*inPath, resolvedOut, report.Options{EmbedImages: *embedImages})
	}
	if genErr != nil {
		return printCLIError(os.Stderr, genErr.Error(), "run `rig run` first to generate trace.json", "rig run", "rig guide flows")
	}

	if *openHTML && fmtMode == "html" {
		opener := "open"
		if runtime.GOOS == "linux" {
			opener = "xdg-open"
		}
		if err := exec.Command(opener, resolvedOut).Start(); err != nil {
			return printCLIError(os.Stderr, fmt.Sprintf("failed to open %s: %v", resolvedOut, err), "open "+resolvedOut+" manually in your browser")
		}
	}

	fmt.Fprintf(os.Stdout, "%s\n", resolvedOut)
	return 0
}

func cmdBless(args []string) int {
	fs := flag.NewFlagSet("bless", flag.ContinueOnError)
	outDir := fs.String("out", visual.DefaultOutDir, "visual output directory")
	baselinesDir := fs.String("baselines", visual.DefaultBaselinesDir, "baselines destination directory")
	asJSON := fs.Bool("json", false, "output JSON summary")
	full := fs.Bool("full", false, "disable head+tail stdout bounding")

	// Allow flags before or after optional filter arg.
	var flagArgs, posArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
			if !strings.Contains(a, "=") && a != "--json" && a != "-json" && a != "--full" && a != "-full" && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
		} else {
			posArgs = append(posArgs, a)
		}
	}
	if err := fs.Parse(flagArgs); err != nil {
		return handleFlagErr(err, "rig bless [filter] [--out .rig/out] [--baselines rig/baselines] [--json]")
	}
	filter := ""
	if len(posArgs) > 0 {
		filter = posArgs[0]
	}

	blessed, err := visual.Bless(*outDir, *baselinesDir, filter)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "run `rig run` first to generate actual screenshots", "rig diff")
	}
	if *asJSON {
		_ = printJSON(os.Stdout, map[string]any{"blessed": len(blessed), "filter": filter, "files": blessed}, *full)
		return 0
	}
	var b strings.Builder
	fmt.Fprintf(&b, "BLESSED  %d baseline(s)", len(blessed))
	if filter != "" {
		fmt.Fprintf(&b, " (filter=%q)", filter)
	}
	b.WriteByte('\n')
	for _, p := range blessed {
		fmt.Fprintf(&b, "  + %s\n", p)
	}
	printText(os.Stdout, b.String(), *full, "rig run", "rig diff")
	return 0
}

func cmdProbe(args []string) int {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	cfgPath := fs.String("config", "rig.jsonc", "path to rig.jsonc")
	offline := fs.Bool("offline", false, "run offline structural & schema pack checks (default)")
	spec := fs.Bool("spec", false, "verify packs against their declared OpenAPI 3.0/3.1 spec.source (offline)")
	live := fs.Bool("live", false, "run read-only live upstream drift checks against simulated packs")
	asJSON := fs.Bool("json", false, "output structured JSON report")
	full := fs.Bool("full", false, "disable head+tail stdout bounding")
	if err := fs.Parse(args); err != nil {
		return handleFlagErr(err, "rig probe [--config rig.jsonc] [--offline | --spec | --live] [--json]")
	}
	if (*offline || *spec) && *live {
		return printCLIError(os.Stderr, "--live cannot be combined with --offline or --spec", "pass one of --offline (default), --spec, or --live", "rig probe --offline", "rig probe --spec", "rig probe --live")
	}

	cfg, _, err := loadConfigForCLI(fs, *cfgPath)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "run `rig validate` to inspect config errors", "rig validate")
	}

	_, loadedPacks, err := packs.LoadAll(cfg.Sim.PacksDir)
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "run `rig validate` to inspect pack errors", "rig validate")
	}

	probeCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rep, err := probe.Run(probeCtx, probe.Options{
		Config:  cfg,
		Packs:   loadedPacks,
		Live:    *live,
		Spec:    *spec && !*offline,
		BaseDir: filepath.Dir(*cfgPath),
	})
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "run `rig validate` and check probe configuration", "rig validate", "rig guide probe")
	}

	if *asJSON {
		_ = printJSON(os.Stdout, rep, *full)
		if !rep.OK {
			return 1
		}
		return 0
	}

	var b strings.Builder
	statusWord := "OK"
	if !rep.OK {
		statusWord = "DRIFT"
		if rep.Errors > 0 && rep.Drifted == 0 {
			statusWord = "FAIL"
		}
	}
	fmt.Fprintf(&b, "RIG PROBE [%s]  %s  total=%d passed=%d drifted=%d errors=%d duration=%dms\n",
		strings.ToUpper(rep.Mode), statusWord, rep.Total, rep.Passed, rep.Drifted, rep.Errors, rep.DurationMS)
	for _, c := range rep.Checks {
		if c.Status == "ok" && !isTTY(os.Stdout) {
			continue
		}
		fmt.Fprintf(&b, "  %-5s  %s", strings.ToUpper(c.Status), c.Name)
		if c.StatusClass != "" {
			fmt.Fprintf(&b, " (%s %s)", c.StatusClass, c.ContentType)
		}
		b.WriteByte('\n')
		for _, f := range c.Findings {
			if f.Path != "" {
				fmt.Fprintf(&b, "         [%s] %s: %s\n", f.Kind, f.Path, f.Message)
			} else {
				fmt.Fprintf(&b, "         [%s] %s\n", f.Kind, f.Message)
			}
		}
	}

	var next []string
	switch rep.Mode {
	case "offline":
		if rep.OK {
			next = []string{"rig probe --spec", "rig probe --live", "rig validate"}
		} else {
			next = []string{"rig validate", "rig schema pack", "rig guide probe"}
		}
	case "spec":
		if rep.OK {
			next = []string{"rig validate", "rig probe --offline"}
		} else {
			next = []string{"rig probe --spec --json", "rig pack sync", "rig guide probe"}
		}
	default:
		if rep.OK {
			next = []string{"rig run", "rig probe --offline"}
		} else {
			next = []string{"rig probe --live --json", "rig guide probe"}
		}
	}
	printText(os.Stdout, b.String(), *full, next...)
	if !rep.OK {
		return 1
	}
	return 0
}

func cmdPack(args []string) int {
	if len(args) == 0 {
		return printCLIError(
			os.Stderr,
			"missing pack subcommand",
			"usage: rig pack sync --from-openapi <spec.json> --name <pack-name> --out <path.jsonc>",
			"rig pack sync --from-openapi openapi.json --name my-api --out rig/packs/my-api.jsonc",
			"rig guide packs",
		)
	}
	switch args[0] {
	case "sync", "generate":
		return cmdPackSync(args[1:])
	default:
		return printCLIError(
			os.Stderr,
			fmt.Sprintf("unknown pack subcommand %q", args[0]),
			"use `rig pack sync` (or `rig pack generate`)",
			"rig guide packs",
		)
	}
}

func cmdPackSync(args []string) int {
	fs := flag.NewFlagSet("pack sync", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "optional path to rig.jsonc (defaults to nearest rig.jsonc walking up from --out)")
	fromOpenAPI := fs.String("from-openapi", "", "path to local OpenAPI 3.0/3.1 JSON spec")
	name := fs.String("name", "", "generated pack name (lowercase slug)")
	out := fs.String("out", "", "output .jsonc pack file path")
	basePath := fs.String("base-path", "", "optional pack base_path prefix to strip from route paths")
	asJSON := fs.Bool("json", false, "output structured JSON summary")
	full := fs.Bool("full", false, "disable head+tail stdout bounding")
	if err := fs.Parse(args); err != nil {
		return handleFlagErr(err, "rig pack sync --from-openapi <spec.json> --name <pack-name> --out <path.jsonc> [--config rig.jsonc]")
	}
	if strings.TrimSpace(*fromOpenAPI) == "" || strings.TrimSpace(*name) == "" || strings.TrimSpace(*out) == "" {
		return printCLIError(
			os.Stderr,
			"missing required flags: --from-openapi, --name, and --out are all required",
			"example: rig pack sync --from-openapi openapi.json --name my-api --out rig/packs/my-api.jsonc",
			"rig guide packs",
		)
	}

	configDir := ""
	if strings.TrimSpace(*cfgPath) != "" {
		configDir = filepath.Dir(*cfgPath)
	}
	res, err := probe.SyncPack(probe.SyncPackOptions{
		SpecPath:  *fromOpenAPI,
		PackName:  *name,
		OutPath:   *out,
		BasePath:  *basePath,
		ConfigDir: configDir,
	})
	if err != nil {
		return printCLIError(os.Stderr, err.Error(), "check the OpenAPI JSON path, pack name slug, and output path", "rig guide packs")
	}

	if *asJSON {
		_ = printJSON(os.Stdout, res, *full)
		return 0
	}

	msg := fmt.Sprintf("SYNCED  pack=%s routes=%d sha256=%s out=%s", res.PackName, res.Routes, res.SHA256, res.OutPath)
	printText(os.Stdout, msg, *full, "rig validate", "rig probe --spec")
	return 0
}
