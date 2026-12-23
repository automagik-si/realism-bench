package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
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
	stderr   lockedBuffer
	exited   chan struct{} // closed when Chrome and its helpers have ended

	mu   sync.Mutex
	kill func() error // nil once Chrome's process ID may belong to somebody else
}

// maxOutput is how much of the output of a program is kept at least.
const maxOutput = 8 << 20

// lockedBuffer can be read while a program still writes to it. It keeps the end, because the program of a scene
// can write without one.
type lockedBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if over := len(b.buf) - maxOutput; over > maxOutput {
		b.buf = b.buf[:copy(b.buf, b.buf[over:])]
	}
	return len(p), nil
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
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
		"--remote-debugging-port=0", // Chrome takes a free port and prints it, see waitDevTools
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
	err = s.connect(readyCtx, setup)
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

func (s *chromeSession) connect(ctx context.Context, setup []cdpCall) error {
	wsURL, err := s.waitDevTools(ctx)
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

// devToolsLine is what Chrome prints to stderr once its DevTools port is open.
var devToolsLine = regexp.MustCompile(`(?m)^DevTools listening on ws://(127\.0\.0\.1:\d+)/`)

// waitDevTools returns the DevTools address of Chrome's page.
func (s *chromeSession) waitDevTools(ctx context.Context) (string, error) {
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
	}
	for {
		if m := devToolsLine.FindStringSubmatch(s.stderr.String()); m != nil {
			if wsURL := pageTarget(ctx, client, m[1]); wsURL != "" {
				return wsURL, nil
			}
		}
		select {
		case <-s.exited:
			return "", errChromeExited
		case <-ctx.Done():
			return "", fmt.Errorf("no DevTools endpoint: %w", ctx.Err())
		case <-time.After(120 * time.Millisecond):
		}
	}
}

// pageTarget returns "" while Chrome has no page yet.
func pageTarget(ctx context.Context, client *http.Client, addr string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/json/list", nil)
	if err != nil {
		return ""
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var targets []struct {
		Type string `json:"type"`
		WS   string `json:"webSocketDebuggerUrl"`
	}
	if json.NewDecoder(resp.Body).Decode(&targets) != nil {
		return ""
	}
	for _, t := range targets {
		if t.Type == "page" && t.WS != "" {
			return t.WS
		}
	}
	return ""
}
