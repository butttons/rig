package ext

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/butttons/rig/internal/config"
)

const (
	startupTimeout      = 10 * time.Second
	maxControlRespBytes = 4 << 20 // 4 MiB
)

// ReadyInfo is the single JSON line emitted by an extension on stdout after startup.
type ReadyInfo struct {
	Status     string `json:"status"`
	Listen     string `json:"listen,omitempty"`
	URL        string `json:"url,omitempty"`
	ControlURL string `json:"control_url,omitempty"`
	Error      string `json:"error,omitempty"`
}

// StepResponse is the JSON envelope returned by POST <control_url>/step.
type StepResponse struct {
	OK      bool              `json:"ok"`
	Extract map[string]string `json:"extract,omitempty"`
	Error   string            `json:"error,omitempty"`
}

type runningExt struct {
	name  string
	cmd   *exec.Cmd
	ready ReadyInfo
}

// Manager supervises `rig-ext-*` child processes and proxies step invocations.
type Manager struct {
	mu     sync.Mutex
	exts   map[string]*runningExt
	order  []string
	client *http.Client
}

// StartAll discovers, spawns, and awaits ready handshakes for all configured extensions.
func StartAll(ctx context.Context, baseDir string, cfgs map[string]config.ExtensionConfig) (*Manager, error) {
	m := &Manager{
		exts: make(map[string]*runningExt, len(cfgs)),
		client: &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return fmt.Errorf("Law #1 violation: extension control request must not redirect")
			},
		},
	}
	if len(cfgs) == 0 {
		return m, nil
	}

	names := make([]string, 0, len(cfgs))
	for n := range cfgs {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, name := range names {
		if err := m.startOne(ctx, baseDir, name, cfgs[name]); err != nil {
			_ = m.Close()
			return nil, err
		}
	}
	return m, nil
}

func (m *Manager) startOne(ctx context.Context, baseDir, name string, ec config.ExtensionConfig) error {
	binPath, err := discoverBinary(baseDir, name, ec.Command)
	if err != nil {
		return fmt.Errorf("extension %q: %w", name, err)
	}

	args := append([]string{"serve"}, ec.Args...)
	cmd := exec.Command(binPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr = os.Stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("extension %q stdin pipe: %w", name, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("extension %q stdout pipe: %w", name, err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("extension %q start %s: %w", name, binPath, err)
	}

	cfgBytes, err := json.Marshal(ec.Config)
	if err != nil || len(ec.Config) == 0 {
		cfgBytes = []byte("{}")
	}
	_, _ = stdin.Write(append(cfgBytes, '\n'))
	_ = stdin.Close()

	readyCh := make(chan struct {
		info ReadyInfo
		err  error
	}, 1)
	go func() {
		scanner := bufio.NewScanner(io.LimitReader(stdout, 1<<20))
		if !scanner.Scan() {
			if serr := scanner.Err(); serr != nil {
				readyCh <- struct {
					info ReadyInfo
					err  error
				}{err: fmt.Errorf("read ready line: %w", serr)}
				return
			}
			readyCh <- struct {
				info ReadyInfo
				err  error
			}{err: fmt.Errorf("extension exited before emitting ready JSON line")}
			return
		}
		var info ReadyInfo
		if jerr := json.Unmarshal(scanner.Bytes(), &info); jerr != nil {
			readyCh <- struct {
				info ReadyInfo
				err  error
			}{err: fmt.Errorf("invalid ready JSON %q: %w", scanner.Text(), jerr)}
			return
		}
		readyCh <- struct {
			info ReadyInfo
			err  error
		}{info: info}
	}()

	var ready ReadyInfo
	timer := time.NewTimer(startupTimeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		killProcessGroupAndWait(cmd)
		return ctx.Err()
	case <-timer.C:
		killProcessGroupAndWait(cmd)
		return fmt.Errorf("extension %q timed out after %s waiting for ready line", name, startupTimeout)
	case res := <-readyCh:
		if res.err != nil {
			killProcessGroupAndWait(cmd)
			return fmt.Errorf("extension %q: %w", name, res.err)
		}
		ready = res.info
	}

	if ready.Status != "ready" {
		killProcessGroupAndWait(cmd)
		return fmt.Errorf("extension %q failed to start: status=%q error=%q", name, ready.Status, ready.Error)
	}
	if err := validateLoopbackAddr("listen", ready.Listen); err != nil {
		killProcessGroupAndWait(cmd)
		return fmt.Errorf("extension %q: %w", name, err)
	}
	if err := validateLoopbackURL("url", ready.URL); err != nil {
		killProcessGroupAndWait(cmd)
		return fmt.Errorf("extension %q: %w", name, err)
	}
	if err := validateLoopbackURL("control_url", ready.ControlURL); err != nil {
		killProcessGroupAndWait(cmd)
		return fmt.Errorf("extension %q: %w", name, err)
	}

	m.mu.Lock()
	m.exts[name] = &runningExt{name: name, cmd: cmd, ready: ready}
	m.order = append(m.order, name)
	m.mu.Unlock()
	return nil
}

// Vars returns template variables (ext.<name>.listen, ext.<name>.url, ext.<name>.control_url).
func (m *Manager) Vars() map[string]string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.exts)*3)
	for name, rx := range m.exts {
		if rx.ready.Listen != "" {
			out["ext."+name+".listen"] = rx.ready.Listen
		}
		if rx.ready.URL != "" {
			out["ext."+name+".url"] = rx.ready.URL
		}
		if rx.ready.ControlURL != "" {
			out["ext."+name+".control_url"] = rx.ready.ControlURL
		}
	}
	return out
}

// InvokeStep POSTs { verb, step, actor, vars } to the extension's loopback control_url/step.
func (m *Manager) InvokeStep(ctx context.Context, extName, verb string, payload map[string]any) (*StepResponse, error) {
	if m == nil {
		return nil, fmt.Errorf("extension manager is not initialized")
	}
	m.mu.Lock()
	rx, ok := m.exts[extName]
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown extension %q", extName)
	}
	if rx.ready.ControlURL == "" {
		return nil, fmt.Errorf("extension %q does not expose a control_url", extName)
	}

	body := map[string]any{"verb": verb}
	for k, v := range payload {
		body[k] = v
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	endpoint := strings.TrimRight(rx.ready.ControlURL, "/") + "/step"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("extension %q step %q: %w", extName, verb, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxControlRespBytes))
	if err != nil {
		return nil, fmt.Errorf("extension %q read step response: %w", extName, err)
	}

	var sr StepResponse
	if err := json.Unmarshal(respBody, &sr); err != nil {
		return nil, fmt.Errorf("extension %q invalid step response JSON (HTTP %d)", extName, resp.StatusCode)
	}
	if resp.StatusCode >= 400 || !sr.OK {
		msg := sr.Error
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return &sr, fmt.Errorf("extension %q verb %q failed: %s", extName, verb, msg)
	}
	return &sr, nil
}

// Close terminates all running extension process groups and waits for them to exit.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	order := append([]string(nil), m.order...)
	exts := m.exts
	m.exts = map[string]*runningExt{}
	m.order = nil
	m.mu.Unlock()

	for i := len(order) - 1; i >= 0; i-- {
		rx := exts[order[i]]
		if rx == nil || rx.cmd == nil || rx.cmd.Process == nil {
			continue
		}
		killProcessGroupAndWait(rx.cmd)
	}
	return nil
}

func discoverBinary(baseDir, name, command string) (string, error) {
	cmdName := strings.TrimSpace(command)
	if cmdName == "" {
		cmdName = "rig-ext-" + name
	}
	if strings.Contains(cmdName, "..") {
		return "", fmt.Errorf("extension command %q must not contain path traversal '..'", cmdName)
	}
	if filepath.IsAbs(cmdName) {
		return "", fmt.Errorf("extension command %q must not be an absolute path; place binary in rig/extensions/ or PATH", cmdName)
	}

	if baseDir != "" {
		extDir := filepath.Join(baseDir, "rig", "extensions")
		cand := filepath.Join(extDir, cmdName)
		if info, err := os.Lstat(cand); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("refusing to execute symlinked extension binary %q", cand)
			}
			realExtDir, err1 := filepath.EvalSymlinks(extDir)
			realCand, err2 := filepath.EvalSymlinks(cand)
			if err1 != nil || err2 != nil {
				return "", fmt.Errorf("resolve extension binary %q failed", cand)
			}
			rel, err := filepath.Rel(realExtDir, realCand)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				return "", fmt.Errorf("extension binary %q escapes rig/extensions/", cand)
			}
			if info.Mode().IsRegular() && info.Mode()&0111 != 0 {
				return realCand, nil
			}
		}
	}
	if strings.ContainsRune(cmdName, filepath.Separator) {
		return "", fmt.Errorf("extension binary %q not found in rig/extensions/", cmdName)
	}
	if p, err := exec.LookPath(cmdName); err == nil {
		if info, statErr := os.Lstat(p); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("refusing to execute symlinked extension binary %q from PATH", p)
		}
		return p, nil
	}
	return "", fmt.Errorf("extension binary %q not found in rig/extensions/ or PATH", cmdName)
}

func validateLoopbackAddr(field, addr string) error {
	if strings.TrimSpace(addr) == "" {
		return nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid %s address %q: %w", field, addr, err)
	}
	if !isLoopbackHost(host) {
		return fmt.Errorf("Law #1 violation: %s host %q must be loopback (127.0.0.1, localhost, or ::1)", field, host)
	}
	return nil
}

func validateLoopbackURL(field, rawURL string) error {
	if strings.TrimSpace(rawURL) == "" {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("invalid %s URL %q", field, rawURL)
	}
	if !isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("Law #1 violation: %s host %q must be loopback (127.0.0.1, localhost, or ::1)", field, u.Hostname())
	}
	return nil
}

func isLoopbackHost(host string) bool {
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func killProcessGroupAndWait(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pgid := cmd.Process.Pid
	_ = syscall.Kill(-pgid, syscall.SIGTERM)

	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		_ = cmd.Wait()
	}()

	timer := time.NewTimer(150 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-waitDone:
	case <-timer.C:
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-waitDone
	}
}
