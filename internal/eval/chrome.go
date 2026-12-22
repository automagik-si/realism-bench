package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// chromeStartTimeout is how long Chrome may take to start. It starts on about:blank, so a slow start is a
// slow machine and never the fault of the page under test.
const chromeStartTimeout = 2 * time.Minute

// errChromeStart means that Chrome never got as far as the page under test. It says nothing about the
// submission, so Run returns it as an error and saves no verdict.
var errChromeStart = errors.New("chrome did not start")

// chromeSession is a running Chrome with its own process group and profile folder.
type chromeSession struct {
	cdp      *cdpClient
	cmd      *exec.Cmd
	userData string
	stderr   bytes.Buffer  // read it only after exited
	exited   chan struct{} // closed when Chrome and its helpers have ended

	mu   sync.Mutex
	kill func() error // nil once Chrome's process ID may belong to somebody else
}

// cdpCall is a DevTools call that prepares Chrome before it loads the submission.
type cdpCall struct {
	method string
	params any
}

func metricsOverride(width, height int) cdpCall {
	return cdpCall{"Emulation.setDeviceMetricsOverride", map[string]any{
		"width": width, "height": height, "deviceScaleFactor": 1, "mobile": false,
	}}
}

// startChrome starts Chrome on about:blank, connects to it and makes the setup calls. It gives up after
// timeout, or as soon as Chrome exits or ctx ends. Then nothing of Chrome is left, and the error wraps
// errChromeStart.
func startChrome(ctx context.Context, timeout time.Duration, flags []string, setup ...cdpCall) (_ *chromeSession, err error) {
	defer func() {
		if err != nil && !errors.Is(err, errChromeStart) {
			err = fmt.Errorf("%w: %w", errChromeStart, err)
		}
	}()
	bin, err := findChrome()
	if err != nil {
		return nil, err
	}
	port, err := pickPort()
	if err != nil {
		return nil, err
	}
	userData, err := os.MkdirTemp("", "rb-chrome-*")
	if err != nil {
		return nil, err
	}
	args := append([]string{
		"--headless=new",
		"--no-sandbox",
		"--disable-dev-shm-usage",
		"--disable-extensions",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--mute-audio",
		"--enable-unsafe-webgpu",
		"--ignore-gpu-blocklist",
		"--remote-allow-origins=*",
		fmt.Sprintf("--remote-debugging-port=%d", port),
		fmt.Sprintf("--user-data-dir=%s", userData),
	}, flags...)

	s := &chromeSession{
		cmd:      exec.CommandContext(ctx, bin, append(args, "about:blank")...),
		userData: userData,
		exited:   make(chan struct{}),
	}
	s.kill = func() error { return killProcessGroup(s.cmd) }
	s.cmd.Stderr = &s.stderr
	s.cmd.WaitDelay = time.Second // a process outside the group that keeps stderr open must not hide the exit
	s.cmd.Cancel = s.killGroup
	setProcessGroup(s.cmd)
	if err := s.cmd.Start(); err != nil {
		_ = os.RemoveAll(userData)
		return nil, err
	}
	go s.reap()

	readyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err = s.connect(readyCtx, port, setup)
	if err == nil {
		return s, nil
	}
	timedOut := readyCtx.Err() != nil
	s.Close()
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
	case errors.Is(err, errChromeExited):
		err = fmt.Errorf("%w: %v", err, s.cmd.ProcessState)
	case timedOut:
		err = fmt.Errorf("still not ready after %v: %w", timeout, err)
	}
	detail := strings.TrimSpace(s.stderr.String())
	if len(detail) > 400 {
		detail = detail[len(detail)-400:]
	}
	if detail != "" {
		err = fmt.Errorf("%w (stderr: %s)", err, detail)
	}
	return nil, err
}

// reap collects Chrome when it exits. Helpers may outlive it, so it first ends the group, while Chrome's
// process ID still names that group and no other.
func (s *chromeSession) reap() {
	defer close(s.exited)
	watchErr := waitExit(s.cmd)
	s.mu.Lock()
	if watchErr == nil {
		_ = s.kill()
		s.kill = nil
	} else {
		s.kill = s.cmd.Process.Kill // knows by itself when the process is gone
	}
	s.mu.Unlock()
	_ = s.cmd.Wait()
	waitProcessGroupGone(s.cmd)
}

func (s *chromeSession) killGroup() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kill == nil {
		return os.ErrProcessDone
	}
	return s.kill()
}

// Close ends Chrome and its helpers, and only then removes the profile folder they write to. It may be
// called twice.
func (s *chromeSession) Close() {
	if s == nil {
		return
	}
	if s.cdp != nil {
		s.cdp.Close()
	}
	_ = s.killGroup()
	<-s.exited
	_ = os.RemoveAll(s.userData)
}

func (s *chromeSession) connect(ctx context.Context, port int, setup []cdpCall) error {
	wsURL, err := s.waitDevTools(ctx, port)
	if err != nil {
		return err
	}
	if s.cdp, err = dialCDP(ctx, wsURL); err != nil {
		return err
	}
	for _, call := range append([]cdpCall{
		{"Page.enable", nil},
		{"Runtime.enable", nil},
		{"Network.enable", nil},
		{"Network.setCacheDisabled", map[string]any{"cacheDisabled": true}},
	}, setup...) {
		if _, err := s.cdp.callContext(ctx, call.method, call.params); err != nil {
			return err
		}
	}
	return nil
}

var errChromeExited = errors.New("it exited before it was ready")

// waitDevTools returns the DevTools address of Chrome's page.
func (s *chromeSession) waitDevTools(ctx context.Context, port int) (string, error) {
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/json/list", port), nil)
	if err != nil {
		return "", err
	}
	for {
		resp, err := client.Do(req)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			var targets []struct {
				Type string `json:"type"`
				WS   string `json:"webSocketDebuggerUrl"`
			}
			if json.Unmarshal(body, &targets) == nil {
				for _, t := range targets {
					if t.Type == "page" && t.WS != "" {
						return t.WS, nil
					}
				}
			}
		}
		select {
		case <-s.exited:
			return "", errChromeExited
		case <-ctx.Done():
			return "", fmt.Errorf("no DevTools endpoint on port %d: %w", port, ctx.Err())
		case <-time.After(120 * time.Millisecond):
		}
	}
}
