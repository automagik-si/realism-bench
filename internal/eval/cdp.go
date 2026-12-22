package eval

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/tasks"
	"golang.org/x/net/websocket"
)

type cdpResult struct {
	ConsoleErrors []string
	PageErrors    []string
	NonBlankRatio float64
	DesktopOvfPx  int
	MobileOvfPx   int
	TransferKiB   float64
	AvgFPS        float64
	P95FrameMs    float64
	StepModeOK    *bool
	Screenshots   []string
	VideoRecorded bool
}

func jsonUnmarshal(raw []byte, dst any) error {
	return json.Unmarshal(raw, dst)
}

func findChrome() (string, error) {
	cands := []string{
		os.Getenv("REALISM_BENCH_CHROME"),
		os.Getenv("LMARK_CHROME"),
		"google-chrome",
		"chromium",
		"chromium-browser",
	}
	if runtime.GOOS == "darwin" {
		cands = append(cands,
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		)
	}
	for _, c := range cands {
		if c == "" {
			continue
		}
		if p, err := exec.LookPath(c); err == nil {
			return p, nil
		}
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("Chrome/Chromium not found (install Chrome or set REALISM_BENCH_CHROME)")
}

type cdpClient struct {
	ws      *websocket.Conn
	mu      sync.Mutex
	seq     int
	pending map[int]chan cdpMsg

	eventMu          sync.Mutex
	consoleErrors    []string
	consoleWarnings  []string
	pageErrors       []string
	disallowedReqs   []string
	enforceNetPolicy bool
	transferBytes    int64
	countingXfer     bool
	frameCh          chan []byte
}

type cdpMsg struct {
	ID     int             `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func dialCDP(wsURL string) (*cdpClient, error) {
	ws, err := websocket.Dial(wsURL, "", "http://127.0.0.1/")
	if err != nil {
		return nil, err
	}
	c := &cdpClient{
		ws:      ws,
		pending: make(map[int]chan cdpMsg),
	}
	go c.readLoop()
	return c, nil
}

func (c *cdpClient) Close() { _ = c.ws.Close() }

func (c *cdpClient) readLoop() {
	for {
		var raw string
		if err := websocket.Message.Receive(c.ws, &raw); err != nil {
			return
		}
		var m cdpMsg
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			continue
		}
		if m.ID != 0 {
			c.mu.Lock()
			ch := c.pending[m.ID]
			delete(c.pending, m.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
			continue
		}
		c.handleEvent(m)
	}
}

func (c *cdpClient) handleEvent(m cdpMsg) {
	switch m.Method {
	case "Runtime.exceptionThrown":
		var p struct {
			ExceptionDetails struct {
				Text       string `json:"text"`
				URL        string `json:"url"`
				LineNumber int    `json:"lineNumber"`
				ColNumber  int    `json:"columnNumber"`
				Exception  *struct {
					Description string `json:"description"`
					Value       any    `json:"value"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		_ = json.Unmarshal(m.Params, &p)
		ed := p.ExceptionDetails
		msg := ed.Text
		if ed.Exception != nil {
			if ed.Exception.Description != "" {
				msg = ed.Exception.Description
			} else if ed.Exception.Value != nil {
				msg = fmt.Sprint(ed.Exception.Value)
			}
		}
		if ed.URL != "" {
			msg = fmt.Sprintf("%s (%s:%d:%d)", msg, ed.URL, ed.LineNumber+1, ed.ColNumber+1)
		}
		c.eventMu.Lock()
		c.pageErrors = append(c.pageErrors, msg)
		c.eventMu.Unlock()

	case "Runtime.consoleAPICalled":
		var p struct {
			Type string `json:"type"`
			Args []struct {
				Value       any    `json:"value"`
				Description string `json:"description"`
			} `json:"args"`
		}
		if json.Unmarshal(m.Params, &p) == nil && (p.Type == "error" || p.Type == "warning") {
			var parts []string
			for _, a := range p.Args {
				if a.Description != "" {
					parts = append(parts, a.Description)
				} else if a.Value != nil {
					parts = append(parts, fmt.Sprint(a.Value))
				}
			}
			line := strings.Join(parts, " ")
			c.eventMu.Lock()
			if p.Type == "error" {
				c.consoleErrors = append(c.consoleErrors, line)
			} else {
				c.consoleWarnings = append(c.consoleWarnings, line)
			}
			c.eventMu.Unlock()
		}

	case "Network.requestWillBeSent":
		var p struct {
			Type    string `json:"type"`
			Request struct {
				URL string `json:"url"`
			} `json:"request"`
		}
		if json.Unmarshal(m.Params, &p) == nil {
			c.eventMu.Lock()
			enforce := c.enforceNetPolicy
			c.eventMu.Unlock()
			if enforce {
				if reason := checkSceneNetworkRequest(p.Request.URL, p.Type); reason != "" {
					c.eventMu.Lock()
					c.disallowedReqs = append(c.disallowedReqs, reason)
					c.eventMu.Unlock()
				}
			}
		}

	case "Network.loadingFinished":
		var p struct {
			EncodedDataLength float64 `json:"encodedDataLength"`
		}
		if json.Unmarshal(m.Params, &p) == nil {
			c.eventMu.Lock()
			if c.countingXfer {
				c.transferBytes += int64(p.EncodedDataLength)
			}
			c.eventMu.Unlock()
		}

	case "Page.screencastFrame":
		var p struct {
			Data      string `json:"data"`
			SessionID int    `json:"sessionId"`
		}
		if json.Unmarshal(m.Params, &p) == nil {
			go func(sid int) {
				_, _ = c.call("Page.screencastFrameAck", map[string]any{"sessionId": sid})
			}(p.SessionID)
			if raw, err := base64.StdEncoding.DecodeString(p.Data); err == nil {
				c.eventMu.Lock()
				ch := c.frameCh
				c.eventMu.Unlock()
				if ch != nil {
					select {
					case ch <- raw:
					default:
					}
				}
			}
		}
	}
}

func checkSceneNetworkRequest(rawURL, resType string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" || strings.HasPrefix(rawURL, "about:") {
		return ""
	}
	lower := strings.ToLower(rawURL)
	if strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "blob:") {
		return fmt.Sprintf("disallowed %s request (%s)", strings.SplitN(lower, ":", 2)[0], resType)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Sprintf("malformed request URL %q", rawURL)
	}
	host := u.Hostname()
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return fmt.Sprintf("non-loopback request %s (%s)", rawURL, resType)
	}
	// Chrome may automatically request /favicon.ico on navigation; allow harmless 404 favicon probe
	if u.Path == "/favicon.ico" {
		return ""
	}
	switch resType {
	case "Document", "Script", "Stylesheet":
		return ""
	default:
		return fmt.Sprintf("disallowed loopback resource type %q for %s", resType, u.Path)
	}
}

func (c *cdpClient) call(method string, params any) (json.RawMessage, error) {
	return c.callTimeout(method, params, 25*time.Second)
}

func (c *cdpClient) callTimeout(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	c.mu.Lock()
	c.seq++
	id := c.seq
	ch := make(chan cdpMsg, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	payload := map[string]any{"id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if err := websocket.Message.Send(c.ws, string(raw)); err != nil {
		return nil, err
	}
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, fmt.Errorf("cdp %s: %s", method, resp.Error.Message)
		}
		return resp.Result, nil
	case <-time.After(timeout):
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("cdp %s timeout (%v)", method, timeout)
	}
}

func (c *cdpClient) evalJSONTimeout(expr string, out any, timeout time.Duration) error {
	raw, err := c.callTimeout("Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  true,
	}, timeout)
	if err != nil {
		return err
	}
	var env struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}
	if env.ExceptionDetails != nil {
		msg := env.ExceptionDetails.Text
		if env.ExceptionDetails.Exception != nil && env.ExceptionDetails.Exception.Description != "" {
			msg = env.ExceptionDetails.Exception.Description
		}
		return fmt.Errorf("js exception: %s", msg)
	}
	if out == nil || len(env.Result.Value) == 0 {
		return nil
	}
	return json.Unmarshal(env.Result.Value, out)
}

func (c *cdpClient) evalJSON(expr string, out any) error {
	return c.evalJSONTimeout(expr, out, 25*time.Second)
}

func inspectWithChrome(ctx context.Context, baseURL string, task tasks.Task, shotDir, videoPath string) (cdpResult, error) {
	chromeBin, err := findChrome()
	if err != nil {
		return cdpResult{}, err
	}
	dbgPort, err := pickPort()
	if err != nil {
		return cdpResult{}, err
	}
	userData, err := os.MkdirTemp("", "lmark-chrome-*")
	if err != nil {
		return cdpResult{}, err
	}
	defer os.RemoveAll(userData)

	args := []string{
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
		fmt.Sprintf("--remote-debugging-port=%d", dbgPort),
		fmt.Sprintf("--user-data-dir=%s", userData),
		"about:blank",
	}
	chrome, wsURL, err := startChrome(ctx, chromeBin, args, dbgPort)
	if err != nil {
		return cdpResult{}, err
	}
	defer chrome.stop()
	cdp, err := dialCDP(wsURL)
	if err != nil {
		return cdpResult{}, err
	}
	defer cdp.Close()

	_, _ = cdp.call("Page.enable", nil)
	_, _ = cdp.call("Runtime.enable", nil)
	_, _ = cdp.call("Network.enable", nil)
	_, _ = cdp.call("Network.setCacheDisabled", map[string]any{"cacheDisabled": true})

	res := cdpResult{ConsoleErrors: []string{}, PageErrors: []string{}}

	// 1. Desktop 1440x900
	_, _ = cdp.call("Emulation.setDeviceMetricsOverride", map[string]any{
		"width": 1440, "height": 900, "deviceScaleFactor": 1, "mobile": false,
	})
	cdp.eventMu.Lock()
	cdp.transferBytes = 0
	cdp.countingXfer = true
	cdp.eventMu.Unlock()

	if _, err := cdp.call("Page.navigate", map[string]any{"url": baseURL}); err != nil {
		return res, err
	}
	time.Sleep(1500 * time.Millisecond)
	cdp.eventMu.Lock()
	cdp.countingXfer = false
	res.TransferKiB = float64(cdp.transferBytes) / 1024.0
	cdp.eventMu.Unlock()

	var deskMetrics struct {
		OverflowPx int      `json:"overflowPx"`
		NavHrefs   []string `json:"navHrefs"`
	}
	_ = cdp.evalJSON(`(() => {
		const ovf = Math.max(0, document.documentElement.scrollWidth - document.documentElement.clientWidth);
		const hrefs = Array.from(document.querySelectorAll("nav a, header a"))
			.map(a => a.getAttribute("href") || "")
			.filter(h => h && !h.startsWith("http://") && !h.startsWith("https://"));
		return { overflowPx: ovf, navHrefs: Array.from(new Set(hrefs)).slice(0, 6) };
	})()`, &deskMetrics)
	res.DesktopOvfPx = deskMetrics.OverflowPx

	if pngBytes, err := capturePNG(cdp); err == nil {
		dst := filepath.Join(shotDir, "desktop-1440.png")
		_ = os.WriteFile(dst, pngBytes, 0o644)
		res.Screenshots = append(res.Screenshots, "screenshots/desktop-1440.png")
		res.NonBlankRatio = nonBlankPixelRatio(pngBytes)
	}

	// 2. Mobile 390x844
	_, _ = cdp.call("Emulation.setDeviceMetricsOverride", map[string]any{
		"width": 390, "height": 844, "deviceScaleFactor": 1, "mobile": true,
	})
	_, _ = cdp.call("Page.navigate", map[string]any{"url": baseURL})
	time.Sleep(900 * time.Millisecond)
	var mobMetrics struct {
		OverflowPx int `json:"overflowPx"`
	}
	_ = cdp.evalJSON(`({ overflowPx: Math.max(0, document.documentElement.scrollWidth - document.documentElement.clientWidth) })`, &mobMetrics)
	res.MobileOvfPx = mobMetrics.OverflowPx
	if pngBytes, err := capturePNG(cdp); err == nil {
		dst := filepath.Join(shotDir, "mobile-390.png")
		_ = os.WriteFile(dst, pngBytes, 0o644)
		res.Screenshots = append(res.Screenshots, "screenshots/mobile-390.png")
	}

	// 3. Full showcase video capture (1280x720 -> showcase.mp4 via ffmpeg) + FPS measurement
	if videoPath != "" {
		if _, ferr := exec.LookPath("ffmpeg"); ferr == nil {
			vidURL := joinQuery(baseURL, task.Video.Query)
			fps, p95, ok := recordShowcaseVideo(ctx, cdp, vidURL, deskMetrics.NavHrefs, task, videoPath)
			res.AvgFPS = fps
			res.P95FrameMs = p95
			res.VideoRecorded = ok
		}
	}

	// 4. Game step-mode verification if configured
	if task.StepQuery != "" {
		stepURL := joinQuery(baseURL, task.StepQuery)
		_, _ = cdp.call("Page.navigate", map[string]any{"url": stepURL})
		time.Sleep(1200 * time.Millisecond)
		var stepOK bool
		_ = cdp.evalJSON(`(() => {
			if (!window.lmark || typeof window.lmark.step !== "function") return false;
			try {
				const st = window.lmark.step(5, { rudder: 0.1, sheet: 0.5 });
				return st != null && typeof st === "object";
			} catch (e) { return false; }
		})()`, &stepOK)
		res.StepModeOK = &stepOK
	}

	cdp.eventMu.Lock()
	res.ConsoleErrors = append(res.ConsoleErrors, cdp.consoleErrors...)
	res.PageErrors = append(res.PageErrors, cdp.pageErrors...)
	cdp.eventMu.Unlock()
	return res, nil
}

func recordShowcaseVideo(ctx context.Context, cdp *cdpClient, vidURL string, navHrefs []string, task tasks.Task, videoPath string) (avgFPS, p95Ms float64, ok bool) {
	w, h, fps, dur := task.Video.Width, task.Video.Height, task.Video.FPS, task.Video.DurationS
	if w <= 0 {
		w = 1280
	}
	if h <= 0 {
		h = 720
	}
	if fps <= 0 {
		fps = 20
	}
	if dur <= 0 {
		dur = 12
	}

	_, _ = cdp.call("Emulation.setDeviceMetricsOverride", map[string]any{
		"width": w, "height": h, "deviceScaleFactor": 1, "mobile": false,
	})
	_, _ = cdp.call("Page.navigate", map[string]any{"url": vidURL})
	time.Sleep(800 * time.Millisecond)

	// Start rAF frame-time sampler inside the page
	_ = cdp.evalJSON(`(() => {
		window.__lmarkFrames = [];
		let last = performance.now();
		function tick(now) {
			window.__lmarkFrames.push(now - last);
			last = now;
			if (window.__lmarkFrames.length < 2400) requestAnimationFrame(tick);
		}
		requestAnimationFrame(tick);
		return true;
	})()`, nil)

	// Start ffmpeg receiving JPEG frames over stdin
	ff := exec.CommandContext(ctx, "ffmpeg",
		"-y", "-loglevel", "error",
		"-f", "image2pipe", "-vcodec", "mjpeg", "-framerate", fmt.Sprintf("%d", fps), "-i", "-",
		"-vf", "scale=trunc(iw/2)*2:trunc(ih/2)*2",
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "23", "-pix_fmt", "yuv420p", "-movflags", "+faststart",
		videoPath,
	)
	stdin, err := ff.StdinPipe()
	if err != nil {
		return 0, 0, false
	}
	if err := ff.Start(); err != nil {
		return 0, 0, false
	}

	// Capture deterministic steady-cadence JPEG frames via Page.captureScreenshot
	// (works identically for both static web apps and animated WebGPU canvases!)
	interval := time.Second / time.Duration(fps)
	totalFrames := dur * fps
	if totalFrames < 12 {
		totalFrames = 12
	}

	// For app walkthroughs, cycle across discovered nav routes cleanly during the video
	routeStep := 0
	if task.Video.Mode == "walkthrough" && len(navHrefs) > 1 {
		routeStep = totalFrames / len(navHrefs)
		if routeStep < 15 {
			routeStep = 15
		}
	}

	written := 0
	for i := 0; i < totalFrames; i++ {
		if ctx.Err() != nil {
			break
		}
		if routeStep > 0 && i > 0 && i%routeStep == 0 {
			idx := (i / routeStep) % len(navHrefs)
			if u, err := resolveURL(vidURL, navHrefs[idx]); err == nil {
				_, _ = cdp.call("Page.navigate", map[string]any{"url": u})
				time.Sleep(250 * time.Millisecond)
			}
		}
		t0 := time.Now()
		if jpg, err := captureJPEG(cdp); err == nil && len(jpg) > 0 {
			if _, werr := stdin.Write(jpg); werr == nil {
				written++
			}
		}
		if sleep := interval - time.Since(t0); sleep > 0 {
			time.Sleep(sleep)
		}
	}
	_ = stdin.Close()
	ferr := ff.Wait()

	// Collect rAF frame timings
	var frames []float64
	_ = cdp.evalJSON(`window.__lmarkFrames || []`, &frames)
	if len(frames) > 3 {
		frames = frames[2:]
		sort.Float64s(frames)
		var sum float64
		for _, dt := range frames {
			sum += dt
		}
		meanMs := sum / float64(len(frames))
		if meanMs > 0 {
			avgFPS = 1000.0 / meanMs
		}
		p95Idx := int(float64(len(frames)-1) * 0.95)
		p95Ms = frames[p95Idx]
	}

	if ferr == nil && written > 0 {
		if st, err := os.Stat(videoPath); err == nil && st.Size() > 1024 {
			ok = true
		}
	}
	return avgFPS, p95Ms, ok
}

func capturePNG(cdp *cdpClient) ([]byte, error) {
	raw, err := cdp.call("Page.captureScreenshot", map[string]any{"format": "png"})
	if err != nil {
		return nil, err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(out.Data)
}

func captureJPEG(cdp *cdpClient) ([]byte, error) {
	raw, err := cdp.call("Page.captureScreenshot", map[string]any{"format": "jpeg", "quality": 82})
	if err != nil {
		return nil, err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(out.Data)
}

// nonBlankPixelRatio returns the fraction of pixels outside the single most frequent 4-bit RGB bucket.
func nonBlankPixelRatio(pngBytes []byte) float64 {
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return 0
	}
	b := img.Bounds()
	buckets := make(map[uint16]int, 256)
	total := 0
	// Sample every 2nd pixel for speed
	for y := b.Min.Y; y < b.Max.Y; y += 2 {
		for x := b.Min.X; x < b.Max.X; x += 2 {
			r, g, bl, _ := img.At(x, y).RGBA()
			key := uint16(((r >> 12) << 8) | ((g >> 12) << 4) | (bl >> 12))
			buckets[key]++
			total++
		}
	}
	if total == 0 {
		return 0
	}
	maxBucket := 0
	for _, c := range buckets {
		if c > maxBucket {
			maxBucket = c
		}
	}
	return 1.0 - float64(maxBucket)/float64(total)
}

// chromeStartTimeout is how long Chrome may take to open its DevTools endpoint. Chrome starts on
// about:blank, so a slow start is a slow machine and never the fault of the page under test.
const chromeStartTimeout = 2 * time.Minute

// chromeProcess is a started Chrome. exited is closed when it has ended; only then may stderr be read.
type chromeProcess struct {
	cmd    *exec.Cmd
	stderr bytes.Buffer
	exited chan struct{}
}

// errChromeStart means that Chrome never got as far as the page under test. It says nothing about the
// submission, so Run returns it as an error and saves no verdict.
var errChromeStart = errors.New("chrome did not start")

// startChrome starts Chrome and returns the DevTools address of its page. It gives up after
// chromeStartTimeout, or as soon as Chrome exits. Its errors wrap errChromeStart.
func startChrome(ctx context.Context, bin string, args []string, port int) (*chromeProcess, string, error) {
	c := &chromeProcess{cmd: exec.CommandContext(ctx, bin, args...), exited: make(chan struct{})}
	c.cmd.Stderr = &c.stderr
	c.cmd.WaitDelay = time.Second // a helper process that keeps stderr open must not hide the exit
	if err := c.cmd.Start(); err != nil {
		return nil, "", fmt.Errorf("%w: %w", errChromeStart, err)
	}
	go func() {
		_ = c.cmd.Wait()
		close(c.exited)
	}()

	wsURL, err := waitDevToolsWS(port, chromeStartTimeout, c.exited)
	if err == nil {
		return c, wsURL, nil
	}
	c.stop()
	switch {
	case ctx.Err() != nil:
		err = fmt.Errorf("stopped before its DevTools endpoint was ready: %w", ctx.Err())
	case errors.Is(err, errChromeExited):
		err = fmt.Errorf("%w: %v", err, c.cmd.ProcessState)
	}
	detail := strings.TrimSpace(c.stderr.String())
	if len(detail) > 400 {
		detail = detail[len(detail)-400:]
	}
	if detail != "" {
		err = fmt.Errorf("%w (stderr: %s)", err, detail)
	}
	return nil, "", fmt.Errorf("%w: %w", errChromeStart, err)
}

func (c *chromeProcess) stop() {
	_ = c.cmd.Process.Kill()
	<-c.exited
}

var errChromeExited = errors.New("it exited before its DevTools endpoint was ready")

func waitDevToolsWS(port int, timeout time.Duration, exited <-chan struct{}) (string, error) {
	deadline := time.Now().Add(timeout)
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
	for time.Now().Before(deadline) {
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/json/list", port))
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
		case <-exited:
			return "", errChromeExited
		case <-time.After(120 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("still running after %v, but its DevTools endpoint did not become ready on port %d", timeout, port)
}

func joinQuery(baseURL, q string) string {
	q = strings.TrimSpace(q)
	if q == "" {
		return baseURL
	}
	if !strings.HasPrefix(q, "?") {
		q = "?" + q
	}
	if strings.Contains(baseURL, "?") {
		return baseURL + "&" + strings.TrimPrefix(q, "?")
	}
	return baseURL + q
}

func resolveURL(baseStr, rel string) (string, error) {
	b, err := url.Parse(baseStr)
	if err != nil {
		return "", err
	}
	r, err := url.Parse(rel)
	if err != nil {
		return "", err
	}
	return b.ResolveReference(r).String(), nil
}
