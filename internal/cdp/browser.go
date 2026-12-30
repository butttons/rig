package cdp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const defaultRPCTimeout = 30 * time.Second

// Options configures launching a headless Chromium browser instance.
type Options struct {
	ChromeBin    string
	MaxTabs      int
	ExtraArgs    []string
	StartTimeout time.Duration
}

type rpcRequest struct {
	ID        int64  `json:"id"`
	SessionID string `json:"sessionId,omitempty"`
	Method    string `json:"method"`
	Params    any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("cdp error %d: %s", e.Code, e.Message)
}

type rpcEnvelope struct {
	ID        int64           `json:"id,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *rpcError       `json:"error,omitempty"`
}

// EventHandler handles CDP events for a specific session.
type EventHandler func(method string, params json.RawMessage)

// Browser manages a single headless Chromium process and multiplexes isolated
// incognito BrowserContexts over a single WebSocket connection.
type Browser struct {
	cmd         *exec.Cmd
	userDataDir string
	ws          *wsConn
	nextID      atomic.Int64
	tabSem      chan struct{}

	mu       sync.Mutex
	pending  map[int64]chan rpcEnvelope
	handlers map[string]EventHandler
	closed   bool
	done     chan struct{}
}

// Launch starts headless Chromium and connects over raw CDP WebSocket.
func Launch(ctx context.Context, opts Options) (*Browser, error) {
	bin := strings.TrimSpace(opts.ChromeBin)
	if bin == "" {
		var err error
		bin, err = DiscoverChrome()
		if err != nil {
			return nil, err
		}
	}

	userDataDir, err := os.MkdirTemp("", "rig-chrome-*")
	if err != nil {
		return nil, err
	}

	args := []string{
		"--headless=new",
		"--hide-scrollbars",
		"--disable-gpu",
		"--no-sandbox",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-background-timer-throttling",
		"--disable-backgrounding-occluded-windows",
		"--disable-renderer-backgrounding",
		"--disable-ipc-flooding-protection",
		"--disable-hang-monitor",
		"--disable-client-side-phishing-detection",
		"--disable-popup-blocking",
		"--disable-prompt-on-repost",
		"--disable-component-update",
		"--disable-sync",
		"--disable-extensions",
		"--disable-default-apps",
		"--disable-dev-shm-usage",
		"--disable-features=Translate,BackForwardCache,AcceptCHFrame,MediaRouter,OptimizationHints,InterestFeedContentSuggestions",
		"--metrics-recording-only",
		"--password-store=basic",
		"--use-mock-keychain",
		"--mute-audio",
		"--remote-debugging-port=0",
		"--user-data-dir=" + userDataDir,
		"about:blank",
	}
	args = append(args, opts.ExtraArgs...)

	cmd := exec.Command(bin, args...)
	setProcessGroup(cmd)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = os.RemoveAll(userDataDir)
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(userDataDir)
		return nil, fmt.Errorf("start chrome (%s): %w", bin, err)
	}

	timeout := opts.StartTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	wsURLCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		sentURL := false
		for sc.Scan() {
			line := sc.Text()
			if idx := strings.Index(line, "DevTools listening on "); idx >= 0 {
				wsURL := strings.TrimSpace(line[idx+len("DevTools listening on "):])
				sentURL = true
				select {
				case wsURLCh <- wsURL:
				default:
				}
			}
		}
		if err := sc.Err(); err != nil {
			select {
			case errCh <- err:
			default:
			}
		} else if !sentURL {
			select {
			case errCh <- io.EOF:
			default:
			}
		}
	}()

	var wsURL string
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case wsURL = <-wsURLCh:
	case err := <-errCh:
		killProcessGroup(cmd)
		_ = os.RemoveAll(userDataDir)
		return nil, fmt.Errorf("chrome failed before DevTools ready: %w", err)
	case <-timer.C:
		killProcessGroup(cmd)
		_ = os.RemoveAll(userDataDir)
		return nil, fmt.Errorf("timed out waiting for Chrome DevTools after %s", timeout)
	case <-ctx.Done():
		killProcessGroup(cmd)
		_ = os.RemoveAll(userDataDir)
		return nil, ctx.Err()
	}

	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ws, err := dialWS(dialCtx, wsURL)
	if err != nil {
		killProcessGroup(cmd)
		_ = os.RemoveAll(userDataDir)
		return nil, err
	}

	maxTabs := opts.MaxTabs
	if maxTabs <= 0 {
		maxTabs = 8
	}

	b := &Browser{
		cmd:         cmd,
		userDataDir: userDataDir,
		ws:          ws,
		tabSem:      make(chan struct{}, maxTabs),
		pending:     make(map[int64]chan rpcEnvelope),
		handlers:    make(map[string]EventHandler),
		done:        make(chan struct{}),
	}
	go b.readLoop()
	return b, nil
}

func (b *Browser) readLoop() {
	defer close(b.done)
	for {
		raw, err := b.ws.ReadMessage()
		if err != nil {
			b.failAllPending(err)
			return
		}
		var env rpcEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			continue
		}
		if env.ID != 0 {
			b.mu.Lock()
			ch, ok := b.pending[env.ID]
			if ok {
				delete(b.pending, env.ID)
			}
			b.mu.Unlock()
			if ok {
				ch <- env
			}
			continue
		}
		if env.Method != "" && env.SessionID != "" {
			b.mu.Lock()
			h := b.handlers[env.SessionID]
			b.mu.Unlock()
			if h != nil {
				h(env.Method, env.Params)
			}
		}
	}
}

func (b *Browser) failAllPending(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, ch := range b.pending {
		ch <- rpcEnvelope{ID: id, Error: &rpcError{Code: -1, Message: err.Error()}}
		close(ch)
		delete(b.pending, id)
	}
}

func (b *Browser) send(ctx context.Context, sessionID, method string, params any, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultRPCTimeout)
		defer cancel()
	}

	id := b.nextID.Add(1)
	ch := make(chan rpcEnvelope, 1)

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return fmt.Errorf("browser is closed")
	}
	b.pending[id] = ch
	b.mu.Unlock()

	req := rpcRequest{
		ID:        id,
		SessionID: sessionID,
		Method:    method,
		Params:    params,
	}
	data, err := json.Marshal(req)
	if err != nil {
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		return err
	}
	if err := b.ws.WriteTextContext(ctx, data); err != nil {
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		return err
	}

	select {
	case env := <-ch:
		if env.Error != nil {
			return env.Error
		}
		if out != nil && len(env.Result) > 0 {
			if err := json.Unmarshal(env.Result, out); err != nil {
				return fmt.Errorf("decode %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		return ctx.Err()
	}
}

func (b *Browser) setHandler(sessionID string, h EventHandler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if h == nil {
		delete(b.handlers, sessionID)
	} else {
		b.handlers[sessionID] = h
	}
}

// NewPage creates an isolated incognito BrowserContext and tab implementing driver.UIDriver.
// Closing the returned *Page disposes its BrowserContext and releases its pool slot.
func (b *Browser) NewPage(ctx context.Context) (*Page, error) {
	select {
	case b.tabSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	release := func() { <-b.tabSem }

	var bcRes struct {
		BrowserContextID string `json:"browserContextId"`
	}
	if err := b.send(ctx, "", "Target.createBrowserContext", map[string]any{
		"disposeOnDetach": true,
	}, &bcRes); err != nil {
		release()
		return nil, fmt.Errorf("createBrowserContext: %w", err)
	}

	var tRes struct {
		TargetID string `json:"targetId"`
	}
	if err := b.send(ctx, "", "Target.createTarget", map[string]any{
		"url":              "about:blank",
		"browserContextId": bcRes.BrowserContextID,
	}, &tRes); err != nil {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = b.send(cleanupCtx, "", "Target.disposeBrowserContext", map[string]any{
			"browserContextId": bcRes.BrowserContextID,
		}, nil)
		cleanupCancel()
		release()
		return nil, fmt.Errorf("createTarget: %w", err)
	}

	var aRes struct {
		SessionID string `json:"sessionId"`
	}
	if err := b.send(ctx, "", "Target.attachToTarget", map[string]any{
		"targetId": tRes.TargetID,
		"flatten":  true,
	}, &aRes); err != nil {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = b.send(cleanupCtx, "", "Target.disposeBrowserContext", map[string]any{
			"browserContextId": bcRes.BrowserContextID,
		}, nil)
		cleanupCancel()
		release()
		return nil, fmt.Errorf("attachToTarget: %w", err)
	}

	p := &Page{
		browser:          b,
		browserContextID: bcRes.BrowserContextID,
		targetID:         tRes.TargetID,
		sessionID:        aRes.SessionID,
		releaseSem:       release,
		loadCh:           make(chan struct{}, 4),
		domCh:            make(chan struct{}, 4),
	}
	b.setHandler(aRes.SessionID, p.handleEvent)

	// Pipeline domain enablement concurrently over the single CDP WebSocket.
	domains := []string{"Page.enable", "Runtime.enable", "Network.enable"}
	errs := make([]error, len(domains))
	var wg sync.WaitGroup
	wg.Add(len(domains))
	for i, domain := range domains {
		go func(idx int, method string) {
			defer wg.Done()
			errs[idx] = b.send(ctx, aRes.SessionID, method, nil, nil)
		}(i, domain)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			_ = p.Close()
			return nil, fmt.Errorf("%s: %w", domains[i], err)
		}
	}
	return p, nil
}

// Close terminates the Chromium process and cleans up its temp profile directory.
func (b *Browser) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	b.mu.Unlock()

	_ = b.ws.Close()
	killProcessGroup(b.cmd)
	if b.userDataDir != "" {
		_ = os.RemoveAll(b.userDataDir)
	}
	<-b.done
	return nil
}

// IsLoopbackURL reports whether rawURL points to a loopback address (or non-network scheme like data:/about:/blob:).
func IsLoopbackURL(rawURL string) bool {
	if rawURL == "" {
		return true
	}
	lower := strings.ToLower(rawURL)
	if strings.HasPrefix(lower, "about:") || strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "blob:") || strings.HasPrefix(lower, "chrome:") {
		return true
	}
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return false
	}
	host := strings.ToLower(req.URL.Hostname())
	if host == "" || host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	return false
}
