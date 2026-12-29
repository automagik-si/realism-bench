package eval

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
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
	closed  chan struct{} // closed when the connection has ended

	navigated atomic.Bool // Chrome began to load a page, so code of the submission may have run

	samplerEvent string // see hooksFor
	ownWorld     int    // a JavaScript world for the evaluator in the current page, or 0

	// The last change that the evaluator made to the scene, for capturePNG: redraw makes it again, or is
	// nil if it must not be repeated; stepTook is its time with all redraws; lostBefore is the number of
	// lost frames before it.
	redraw     func() error
	stepTook   time.Duration
	lostBefore int64
	lostFrames atomic.Int64

	redrawsLeft  int // see allowRedraws
	redraws      int // made so far
	outOfRedraws bool

	eventMu          sync.Mutex
	consoleErrors    []string
	consoleWarnings  []string
	pageErrors       []string
	disallowedReqs   []string
	hookHits         []string // see hooks.js
	contextLosses    []string
	hooksReady       bool   // hooks.js runs in the page of the last navigation
	glRenderer       string // of that page
	gpuAdapter       string
	frameSamples     []float64 // three for each frame, see endFrameSamples
	framesEnd        string
	framesFailed     string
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

func dialCDP(ctx context.Context, wsURL string) (*cdpClient, error) {
	cfg, err := websocket.NewConfig(wsURL, "http://127.0.0.1/")
	if err != nil {
		return nil, err
	}
	ws, err := cfg.DialContext(ctx)
	if err != nil {
		return nil, err
	}
	c := &cdpClient{
		ws:      ws,
		pending: make(map[int]chan cdpMsg),
		closed:  make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

func (c *cdpClient) Close() { _ = c.ws.Close() }

func (c *cdpClient) readLoop() {
	defer close(c.closed)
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
		if m.Method == "Inspector.targetCrashed" {
			// Chrome still runs, but the page never answers again. What follows is about Chrome's own error page.
			c.Close()
			return
		}
		c.handleEvent(m)
	}
}

func (c *cdpClient) handleEvent(m cdpMsg) {
	switch m.Method {
	case "Runtime.bindingCalled":
		var p struct {
			Name    string `json:"name"`
			Payload string `json:"payload"`
		}
		if json.Unmarshal(m.Params, &p) != nil || p.Name != hookBinding {
			return
		}
		c.hookReport(p.Payload)

	// hooks.js runs in frames too, but a frame can live in another process, which this session does not see.
	case "Page.frameAttached":
		c.hookReport("hit iframe")
	case "Page.windowOpen":
		c.hookReport("hit window.open")
	case "Media.playerCreated": // also for a data: URL in HTML, which is no request and calls no hook
		c.hookReport("hit HTMLMediaElement")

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

	case "Log.entryAdded":
		var p struct {
			Entry struct {
				Source string `json:"source"`
				Text   string `json:"text"`
			} `json:"entry"`
		}
		if json.Unmarshal(m.Params, &p) == nil && p.Entry.Source == "rendering" && strings.HasSuffix(p.Entry.Text, lostFrameError) {
			c.lostFrames.Add(1)
		}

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
		c.navigated.Store(true) // comes before the server of the submission gets the request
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

// timeoutError is a step of the evaluation that did not finish in time.
type timeoutError string

func (e timeoutError) Error() string { return string(e) }

func isTimeout(err error) bool {
	var timeout timeoutError
	return errors.As(err, &timeout)
}

func (c *cdpClient) callTimeout(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	raw, err := c.callContext(ctx, method, params)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, timeoutError(fmt.Sprintf("cdp %s timeout (%v)", method, timeout))
	}
	return raw, err
}

func (c *cdpClient) callContext(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	c.seq++
	id := c.seq
	ch := make(chan cdpMsg, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	payload := map[string]any{"id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	select {
	case <-c.closed:
		return nil, c.lost(method)
	default:
	}
	if err := websocket.Message.Send(c.ws, string(raw)); err != nil {
		return nil, fmt.Errorf("%w: %w", c.lost(method), err)
	}
	var resp cdpMsg
	select {
	case resp = <-ch:
	case <-ctx.Done():
		return nil, fmt.Errorf("cdp %s: %w", method, ctx.Err())
	case <-c.closed:
		select {
		case resp = <-ch: // the answer came just before the connection ended
		default:
			return nil, c.lost(method)
		}
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("cdp %s: %s", method, resp.Error.Message)
	}
	if method == "Page.navigate" {
		c.navigated.Store(true)
	}
	return resp.Result, nil
}

// errChromeLost means that Chrome or its page crashed, or that the connection to it ended.
var errChromeLost = errors.New("connection lost")

// lost is the error of a call that has no connection to Chrome. Before Chrome began to load the first page it
// holds nothing of the submission, so the loss is a failed start.
func (c *cdpClient) lost(method string) error {
	if !c.navigated.Load() {
		return fmt.Errorf("%w: cdp %s: connection lost", errChromeStart, method)
	}
	return fmt.Errorf("cdp %s: %w", method, errChromeLost)
}

// navigate opens a page. If Chrome does not even begin to load its first one, that is a failed start too.
func (c *cdpClient) navigate(url string) error {
	_, err := c.call("Page.navigate", map[string]any{"url": url})
	if err != nil && !c.navigated.Load() && !errors.Is(err, errChromeStart) {
		err = fmt.Errorf("%w: %w", errChromeStart, err)
	}
	return err
}

func (c *cdpClient) evalJSONTimeout(expr string, out any, timeout time.Duration) error {
	return c.evalIn(0, expr, out, timeout)
}

// evalIn evaluates in one JavaScript world of the page, or in that of its scripts if world is 0.
func (c *cdpClient) evalIn(world int, expr string, out any, timeout time.Duration) error {
	params := map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  true,
	}
	if world != 0 {
		params["contextId"] = world
	}
	raw, err := c.callTimeout("Runtime.evaluate", params, timeout)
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
	sess, err := startChrome(ctx, chromeStartTimeout, nil, metricsOverride(1440, 900))
	if err != nil {
		return cdpResult{}, err
	}
	defer sess.Close()
	cdp := sess.cdp

	res := cdpResult{ConsoleErrors: []string{}, PageErrors: []string{}}

	// 1. Desktop 1440x900, set when Chrome started
	cdp.eventMu.Lock()
	cdp.transferBytes = 0
	cdp.countingXfer = true
	cdp.eventMu.Unlock()

	if err := cdp.navigate(baseURL); err != nil {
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

// lostFrameError ends Chrome's message when it could not copy the multisampled picture of a WebGL canvas
// into the buffer that it shows. The canvas then keeps its previous picture until the page draws again,
// however long one waits.
const lostFrameError = "GL_INVALID_OPERATION: glBlitFramebuffer: Blit feedback loop: the read and draw framebuffers are the same."

// checkRedraws and filmRedraws are how many lost frames may be drawn again in all checks of a scene together
// (or in one shot) and in one film. A page can cause the same message itself, so the numbers are small, but
// a good scene must not run out of them. On a busy software renderer 110 runs of the checks lost 0.3 frames
// on average and never more than 2, nearly all with the free camera, which draws all the time. Of drawn
// frames it lost about one in 800; the longest film has about 1,400. A graphics card lost none.
const (
	checkRedraws = 5
	filmRedraws  = 8
)

var errLostFrames = errors.New("could not be measured: Chrome lost too many frames")

func (c *cdpClient) allowRedraws(n int) { c.redrawsLeft, c.outOfRedraws = n, false }

// changeScene makes a change to the scene. All repeats of it by capturePNG share its limit, so that a page
// cannot get more time by losing frames.
func (c *cdpClient) changeScene(limit time.Duration, change func(limit time.Duration) error) (time.Duration, error) {
	c.stepTook, c.redraw = 0, nil
	if c.outOfRedraws {
		return 0, errLostFrames
	}
	again := func() error {
		if c.stepTook >= limit {
			return timeoutError(fmt.Sprintf("timeout: the step with its lost frames took longer than %v", limit))
		}
		c.lostBefore = c.lostFrames.Load()
		start := time.Now()
		err := change(limit - c.stepTook)
		c.stepTook += time.Since(start)
		return err
	}
	if err := again(); err != nil {
		return c.stepTook, err
	}
	c.redraw = again
	return c.stepTook, nil
}

// capturePNG takes a picture of the page. If Chrome reports that it lost a frame since the last change to
// the scene, the picture may show the state before that change. Then the change is made again, for a new
// frame. What the picture shows plays no part in this. With no redraw left it returns errLostFrames.
//
// The report comes from another process of Chrome than the answer to "true", so nothing guarantees that it
// comes first. A later report is missed, and the old picture then counts as it would without this check.
func capturePNG(cdp *cdpClient) ([]byte, error) {
	for {
		raw, err := captureOnce(cdp)
		if err != nil || cdp.redraw == nil {
			return raw, err
		}
		if err := cdp.evalJSON("true", nil); err != nil {
			return nil, fmt.Errorf("check for lost frames: %w", err)
		}
		if cdp.lostFrames.Load() == cdp.lostBefore {
			return raw, nil
		}
		if cdp.redrawsLeft == 0 {
			cdp.outOfRedraws = true
			return nil, errLostFrames
		}
		cdp.redrawsLeft--
		cdp.redraws++
		if err := cdp.redraw(); err != nil {
			return nil, fmt.Errorf("draw a lost frame again: %w", err)
		}
	}
}

func captureOnce(cdp *cdpClient) ([]byte, error) { return captureTimeout(cdp, 25*time.Second) }

func captureTimeout(cdp *cdpClient, timeout time.Duration) ([]byte, error) {
	raw, err := cdp.callTimeout("Page.captureScreenshot", map[string]any{"format": "png"}, timeout)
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
