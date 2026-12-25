// Package eval builds, tests, launches, and visually evaluates a submission with Chrome CDP + ffmpeg.
package eval

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/app"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

type Options struct {
	VideoSeconds  int          // override task default video duration (useful for quick tests)
	SkipVideo     bool         // skip ffmpeg mp4 recording if requested
	SkipFPS       bool         // skip separate uncapped real-time FPS measurement pass
	FastEncode    bool         // use veryfast x264 preset instead of slow (tests only)
	CaptureWidth  int          // override capture width (tests only; default task spec 1920)
	CaptureHeight int          // override capture height (tests only; default task spec 1080)
	Policy        *Policy      // optional policy override
	OnProgress    func(string) // optional live phase progress callback
}

// Run executes install/build/test, starts the submission, runs conformance probes + visual eval,
// records showcase.mp4, measures FPS, and writes eval.json.
func Run(ctx context.Context, store *runstore.Store, runID string, opts Options) (runstore.EvalReport, error) {
	releaseLock, err := acquireEvalLock(ctx, store.Root, opts.OnProgress)
	if err != nil {
		return runstore.EvalReport{}, err
	}
	defer releaseLock()

	bundle, err := store.Load(runID)
	if err != nil {
		return runstore.EvalReport{}, err
	}
	suiteVer := bundle.Meta.SuiteVersion
	if suiteVer == "" || suiteVer == "legacy-0.1" {
		suiteVer = tasks.DefaultSuiteVersion
	}
	task, _ := tasks.LoadForSuite(bundle.Meta.Task, suiteVer)
	if task.ID == "" {
		task = tasks.Task{
			ID:           bundle.Meta.Task,
			Kind:         "app",
			SuiteVersion: suiteVer,
			Video:        tasks.VideoSpec{Mode: "walkthrough", DurationS: 12, FPS: 20, Width: 1280, Height: 720},
		}
	}
	if task.IsScene() {
		return evalScene(ctx, store, bundle, task, opts)
	}
	if opts.VideoSeconds > 0 {
		task.Video.DurationS = opts.VideoSeconds
	}

	workDir := filepath.Join(bundle.Dir, "workspace")
	rep := runstore.EvalReport{
		RunID:         bundle.Meta.ID,
		Task:          bundle.Meta.Task,
		EvaluatedAt:   time.Now().UTC(),
		ConsoleErrors: []string{},
		PageErrors:    []string{},
	}

	res, err := stageResults(bundle, opts)
	if err != nil {
		return runstore.EvalReport{}, err
	}
	defer res.discard()
	finish := func() (runstore.EvalReport, error) {
		if err := stopped(ctx, bundle); err != nil {
			return runstore.EvalReport{}, err
		}
		return rep, res.save(store, rep)
	}

	cfg, _, _, cfgErr := loadSceneConfigBounded(workDir)
	if cfgErr != nil {
		rep.Passed = false
		rep.FailureReason = fmt.Sprintf("invalid lmark.json: %v", cfgErr)
		return finish()
	}

	// 1. Install (skip if empty or node_modules already present)
	if strings.TrimSpace(cfg.Install) != "" {
		if _, err := os.Stat(filepath.Join(workDir, "node_modules")); err != nil {
			code, out := runShell(ctx, workDir, cfg.Install, 3*time.Minute, nil)
			rep.InstallExit = code
			if code != 0 {
				rep.Passed = false
				rep.FailureReason = fmt.Sprintf("install failed (exit %d): %s", code, tailLine(out))
				return finish()
			}
		}
	}

	if err := stopped(ctx, bundle); err != nil {
		return runstore.EvalReport{}, err
	}

	// 2. Build
	if strings.TrimSpace(cfg.Build) != "" {
		t0 := time.Now()
		code, out := runShell(ctx, workDir, cfg.Build, 3*time.Minute, nil)
		rep.BuildExit = code
		rep.BuildSeconds = round2(time.Since(t0).Seconds())
		if code != 0 {
			rep.Passed = false
			rep.FailureReason = fmt.Sprintf("build failed (exit %d): %s", code, tailLine(out))
			return finish()
		}
	}

	if err := stopped(ctx, bundle); err != nil {
		return runstore.EvalReport{}, err
	}

	// 3. Tests
	if strings.TrimSpace(cfg.Test) != "" {
		code, out := runShell(ctx, workDir, cfg.Test, 2*time.Minute, nil)
		rep.TestExit = code
		rep.TestsPassed, rep.TestsFailed = parseTestCounts(out)
	}

	if err := stopped(ctx, bundle); err != nil {
		return runstore.EvalReport{}, err
	}

	// 4. Serve submission on an ephemeral port
	port := cfg.Port
	if port == 0 {
		p, err := pickPort()
		if err != nil {
			rep.FailureReason = fmt.Sprintf("pick port: %v", err)
			return finish()
		}
		port = p
	}
	srvCmd := exec.Command("sh", "-c", cfg.Serve)
	srvCmd.Dir = workDir
	setProcessGroup(srvCmd)
	srvCmd.Env = append(os.Environ(), fmt.Sprintf("PORT=%d", port))
	var srvLog lockedBuffer
	srvCmd.Stdout = &srvLog
	srvCmd.Stderr = &srvLog
	srvCmd.WaitDelay = time.Second // a program that left the group can keep the output open
	if err := srvCmd.Start(); err != nil {
		rep.FailureReason = fmt.Sprintf("start serve: %v", err)
		return finish()
	}
	defer func() {
		stopProcessGroupWithGrace(srvCmd, 250*time.Millisecond)
	}()

	entry := cfg.Entry
	if entry == "" {
		entry = "/"
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d%s", port, entry)
	status, err := waitHTTP(ctx, baseURL, 30*time.Second)
	rep.HTTPStatus = status
	if err != nil || status >= 400 {
		rep.FailureReason = fmt.Sprintf("serve did not reach HTTP 200 (status=%d, err=%v): %s", status, err, tailLine(srvLog.String()))
		return finish()
	}

	// 5. Real Chrome CDP visual audit + showcase.mp4 capture
	videoOut := ""
	if !opts.SkipVideo {
		videoOut = filepath.Join(res.dir, "showcase.mp4")
	}
	cdpRes, cdpErr := inspectWithChrome(ctx, baseURL, task, filepath.Join(res.dir, "screenshots"), videoOut)
	if err := stopped(ctx, bundle); err != nil {
		return runstore.EvalReport{}, err
	}
	if errors.Is(cdpErr, errChromeStart) {
		return runstore.EvalReport{}, notEvaluated(bundle, cdpErr)
	}
	if cdpErr != nil {
		rep.FailureReason = fmt.Sprintf("browser eval error: %v", cdpErr)
		return finish()
	}

	rep.ConsoleErrors = cdpRes.ConsoleErrors
	rep.PageErrors = cdpRes.PageErrors
	rep.NonBlankRatio = round3(cdpRes.NonBlankRatio)
	rep.DesktopOvfPx = cdpRes.DesktopOvfPx
	rep.MobileOvfPx = cdpRes.MobileOvfPx
	rep.TransferKiB = round1(cdpRes.TransferKiB)
	rep.AvgFPS = round1(cdpRes.AvgFPS)
	rep.P95FrameMs = round2(cdpRes.P95FrameMs)
	rep.StepModeOK = cdpRes.StepModeOK
	rep.Screenshots = cdpRes.Screenshots
	if cdpRes.VideoRecorded {
		rep.VideoFile = "showcase.mp4"
	} else if videoOut != "" {
		_ = os.Remove(videoOut) // a part of a film
	}

	// Pass criteria: build OK, tests OK (if declared), HTTP 200, non-blank (>1% non-modal pixels), zero page errors
	rep.Passed = rep.BuildExit == 0 &&
		rep.TestExit == 0 &&
		rep.HTTPStatus == 200 &&
		rep.NonBlankRatio >= 0.01 &&
		len(rep.PageErrors) == 0
	if !rep.Passed && rep.FailureReason == "" {
		switch {
		case rep.TestExit != 0:
			rep.FailureReason = fmt.Sprintf("tests failed (exit %d)", rep.TestExit)
		case rep.NonBlankRatio < 0.01:
			rep.FailureReason = "rendered page appears blank"
		case len(rep.PageErrors) > 0:
			rep.FailureReason = fmt.Sprintf("uncaught page error: %s", rep.PageErrors[0])
		}
	}

	return finish()
}

func parseLenientConfig(raw []byte) (app.Config, error) {
	type rawCfg struct {
		Install string `json:"install"`
		Build   string `json:"build"`
		Test    string `json:"test"`
		Serve   string `json:"serve"`
		Port    int    `json:"port"`
		Entry   string `json:"entry"`
	}
	var rc rawCfg
	if err := jsonUnmarshal(raw, &rc); err != nil {
		return app.Config{}, err
	}
	if strings.TrimSpace(rc.Serve) == "" {
		return app.Config{}, fmt.Errorf("lmark.json missing serve command")
	}
	if rc.Entry == "" {
		rc.Entry = "/"
	}
	return app.Config{
		Install: rc.Install,
		Build:   rc.Build,
		Test:    rc.Test,
		Serve:   rc.Serve,
		Port:    rc.Port,
		Entry:   rc.Entry,
	}, nil
}

// runShell runs a command of a scene and gives its exit code and output. Programs that the command leaves behind
// may write until the timeout. Then they are ended, and the exit code of the command still counts. If the caller
// gives up in the meantime, the command has not succeeded.
func runShell(ctx context.Context, dir, script string, timeout time.Duration, extraEnv []string) (int, string) {
	code, out, _ := runShellTimed(ctx, dir, script, timeout, extraEnv)
	return code, out
}

var closeOutput = (*os.File).Close // a variable only for the tests

// runShellTimed also gives the time of the command itself, without the wait for what it left behind.
func runShellTimed(caller context.Context, dir, script string, timeout time.Duration, extraEnv []string) (int, string, time.Duration) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(caller, timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return -1, "not started: " + err.Error(), 0
	}
	r, w, err := os.Pipe()
	if err != nil {
		return 1, err.Error(), 0
	}
	cmd := exec.Command("sh", "-c", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), extraEnv...)
	cmd.Stdout, cmd.Stderr = w, w
	var group processGroup
	group.lead(cmd)
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		_ = closeOutput(r)
		return 1, err.Error(), 0
	}

	var out lockedBuffer
	written, exited := make(chan struct{}), make(chan struct{})
	go func() {
		_, _ = io.Copy(&out, r) // ends when no program has the output open
		close(written)
	}()
	defer func() {
		select {
		case <-written:
			_ = closeOutput(r)
		default:
			go closeOutput(r) // on Windows it can wait for the read above, and so for any program that is left
		}
	}()
	go func() {
		group.awaitExit()
		close(exited)
	}()
	select {
	case <-exited:
	case <-ctx.Done():
	}
	took := time.Since(start)
	select {
	case <-written:
	case <-ctx.Done():
	}
	stopped := caller.Err()
	select {
	case <-exited:
	default:
		_ = group.killGroup()
		<-exited
	}
	err = group.collect()
	select {
	case <-written:
	case <-time.After(time.Second): // a program that is out of our reach can keep the output open
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), out.String(), took
	}
	if err != nil {
		return 1, out.String() + "\n" + err.Error(), took
	}
	if stopped != nil {
		return -1, out.String() + "\n" + stopped.Error(), took
	}
	return 0, out.String(), took
}

func pickPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func waitHTTP(ctx context.Context, url string, timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 2 * time.Second}
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		default:
		}
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			return resp.StatusCode, nil
		}
		lastErr = err
		time.Sleep(150 * time.Millisecond)
	}
	return 0, lastErr
}

var (
	rePassNode   = regexp.MustCompile(`(?i)#\s*pass\s+(\d+)`)
	reFailNode   = regexp.MustCompile(`(?i)#\s*fail\s+(\d+)`)
	rePassedWord = regexp.MustCompile(`(?i)(\d+)\s+passed`)
	reFailedWord = regexp.MustCompile(`(?i)(\d+)\s+failed`)
	reTapOK      = regexp.MustCompile(`(?m)^ok\s+\d+`)
	reTapNotOK   = regexp.MustCompile(`(?m)^not ok\s+\d+`)
)

func parseTestCounts(output string) (passed, failed int) {
	if m := rePassNode.FindAllStringSubmatch(output, -1); len(m) > 0 {
		passed, _ = strconv.Atoi(m[len(m)-1][1])
	} else if m := rePassedWord.FindAllStringSubmatch(output, -1); len(m) > 0 {
		passed, _ = strconv.Atoi(m[len(m)-1][1])
	} else {
		passed = len(reTapOK.FindAllString(output, -1))
	}
	if m := reFailNode.FindAllStringSubmatch(output, -1); len(m) > 0 {
		failed, _ = strconv.Atoi(m[len(m)-1][1])
	} else if m := reFailedWord.FindAllStringSubmatch(output, -1); len(m) > 0 {
		failed, _ = strconv.Atoi(m[len(m)-1][1])
	} else {
		failed = len(reTapNotOK.FindAllString(output, -1))
	}
	return passed, failed
}

func tailLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) == 0 {
		return ""
	}
	last := strings.TrimSpace(lines[len(lines)-1])
	if len(last) > 160 {
		return last[:160]
	}
	return last
}

func round1(v float64) float64 { return float64(int(v*10+0.5)) / 10 }
func round2(v float64) float64 { return float64(int(v*100+0.5)) / 100 }
func round3(v float64) float64 { return float64(int(v*1000+0.5)) / 1000 }

// notEvaluated reports a cancel or a fault of this machine, not of the submission. The run stays saved
// without a new verdict, so it can be evaluated again.
func notEvaluated(bundle runstore.RunBundle, err error) error {
	return fmt.Errorf("run %s was not evaluated (evaluate it again with `realism-bench eval %s`): %w", bundle.Meta.ID, bundle.Meta.ID, err)
}

// stopped is checked before each step and before a verdict is saved: after a stop from outside nothing of the
// submission starts any more, and what a program looks like that was ended by the stop is no verdict.
func stopped(ctx context.Context, bundle runstore.RunBundle) error {
	if err := ctx.Err(); err != nil {
		return notEvaluated(bundle, err)
	}
	return nil
}

// stageResults makes the folder where pictures and films wait next to the run until there is a verdict.
func stageResults(bundle runstore.RunBundle, opts Options) (*results, error) {
	res, err := newResults(bundle.Dir)
	if err != nil {
		return nil, notEvaluated(bundle, err)
	}
	if opts.OnProgress != nil {
		for _, left := range res.interrupted {
			opts.OnProgress("WARN: an earlier evaluation of this run was stopped while it saved. The results that it did not move are still in " + left)
		}
	}
	return res, nil
}
