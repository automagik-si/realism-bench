//go:build unix

package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// useChrome puts a shell script in the place of Chrome.
func useChrome(t *testing.T, script string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "chrome")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REALISM_BENCH_CHROME", bin)
}

// fakeDevTools is a script that runs this test binary as a Chrome that answers DevTools calls. It opens
// its port after delay, and it drops the connection after that many answers (-1: never). It refuses to load
// a page.
func fakeDevTools(delay time.Duration, answers int) string {
	return fmt.Sprintf("FAKE_CHROME_DELAY=%s FAKE_CHROME_ANSWERS=%d exec '%s' \"$@\"\n", delay, answers, os.Args[0])
}

// sceneSetupCalls is the number of calls of launchSceneChrome.
const sceneSetupCalls = 10

func init() {
	delay, err := time.ParseDuration(os.Getenv("FAKE_CHROME_DELAY"))
	if err != nil {
		return // a normal test run
	}
	answers, _ := strconv.Atoi(os.Getenv("FAKE_CHROME_ANSWERS"))
	if !slices.Contains(os.Args, "--remote-debugging-port=0") {
		fmt.Fprintln(os.Stderr, "Chrome must choose the port itself")
		os.Exit(1)
	}
	time.Sleep(delay)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	http.HandleFunc("/json/list", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `[{"type":"page","webSocketDebuggerUrl":"ws://%s/page"}]`, ln.Addr())
	})
	http.Handle("/page", websocket.Handler(func(ws *websocket.Conn) {
		for n := 0; n != answers; n++ {
			var call struct {
				ID     int    `json:"id"`
				Method string `json:"method"`
			}
			if websocket.JSON.Receive(ws, &call) != nil {
				return
			}
			answer := map[string]any{"id": call.ID, "result": map[string]any{}}
			if call.Method == "Page.navigate" {
				answer = map[string]any{"id": call.ID, "error": map[string]any{"code": -32000, "message": "refused"}}
			}
			_ = websocket.JSON.Send(ws, answer)
		}
		if os.Getenv("FAKE_CHROME_THEN_HANGS") != "" {
			_, _ = io.Copy(io.Discard, ws)
		}
	}))
	fmt.Fprintf(os.Stderr, "\nDevTools listening on ws://%s/devtools/browser/fake\n", ln.Addr())
	fmt.Fprintln(os.Stderr, http.Serve(ln, nil))
	os.Exit(1)
}

type startResult struct {
	sess *chromeSession
	err  error
}

func startInBackground(ctx context.Context, timeout time.Duration) <-chan startResult {
	done := make(chan startResult, 1)
	go func() {
		sess, err := startChrome(ctx, timeout, nil)
		done <- startResult{sess, err}
	}()
	return done
}

// waitStart fails a start that hangs. Its limit is shorter than chromeStartTimeout.
func waitStart(t *testing.T, done <-chan startResult) (*chromeSession, error) {
	t.Helper()
	select {
	case r := <-done:
		return r.sess, r.err
	case <-hangtest.TimedOut():
		hangtest.Fatalf(t, "startChrome did not return")
		return nil, nil
	}
}

func TestChromeLeavesNoHelperAndNoProfile(t *testing.T) {
	cases := []struct {
		name    string
		script  string // runs once the helper is up
		timeout time.Duration
		cancel  bool
		want    string // "" for a start that succeeds
	}{
		{name: "exit", script: "echo no usable sandbox >&2\nexit 3\n", want: "exit status 3 (stderr: no usable sandbox)"},
		{name: "cancel", script: "exec sleep 90\n", cancel: true, want: "context canceled"},
		{name: "timeout", script: "exec sleep 90\n", timeout: 5 * time.Second, want: "still not ready after 5s"},
		{name: "connection lost", script: fakeDevTools(0, 1), want: "connection lost"},
		{name: "normal stop", script: fakeDevTools(0, -1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pidFile, dirFile := filepath.Join(t.TempDir(), "pid"), filepath.Join(t.TempDir(), "dir")
			// The helper keeps stderr open, outlives its parent, and puts the profile folder back
			// whenever it is gone. It ends by itself after a minute or more, for a test that fails.
			useChrome(t, `for a; do case "$a" in --user-data-dir=*) dir="${a#*=}";; esac; done
echo "$dir" >'`+dirFile+`'
(n=0; while [ $((n += 1)) -lt 6000 ]; do mkdir -p "$dir/helper"; sleep 0.01; done) &
echo $! >'`+pidFile+`.tmp' && mv '`+pidFile+`.tmp' '`+pidFile+`'
`+tc.script)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			timeout := tc.timeout
			if timeout == 0 {
				timeout = chromeStartTimeout
			}
			done := startInBackground(ctx, timeout)
			if tc.cancel {
				waitForFile(t, pidFile)
				cancel()
			}
			sess, err := waitStart(t, done)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if err := syscall.Kill(readPID(t, pidFile), 0); err != nil {
					t.Fatalf("the helper must run until Close: %v", err)
				}
				folderGoneEarly := watchProfile(t, sess)
				sess.Close()
				if folderGoneEarly() {
					t.Fatal("the profile folder was removed before Chrome had ended")
				}
				if err := sess.killGroup(); !errors.Is(err, os.ErrProcessDone) {
					t.Fatalf("a collected Chrome must not be signalled again, got %v", err)
				}
				sess.Close() // a second Close does nothing
			} else if !errors.Is(err, errChromeStart) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want errChromeStart with %q, got: %v", tc.want, err)
			}

			if err := syscall.Kill(readPID(t, pidFile), 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("the helper is still there: %v", err)
			}
			dir, err := os.ReadFile(dirFile)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(strings.TrimSpace(string(dir))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the profile folder is still there: %v", err)
			}
		})
	}
}

// watchProfile puts a file into the profile folder that the helper does not put back, and looks for it when
// Close signals Chrome and for a second before the exit counts as complete. Close is the only code that
// removes the folder.
func watchProfile(t *testing.T, s *chromeSession) (goneEarly func() bool) {
	t.Helper()
	mark := filepath.Join(s.userData, "mark")
	if err := os.WriteFile(mark, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var gone atomic.Bool
	look := func() {
		if _, err := os.Stat(mark); err != nil {
			gone.Store(true)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kill, calls := s.kill, 0
	s.kill = func() error { // called with s.mu held: first by Close, then by collect
		look()
		if calls++; calls == 2 {
			for end := time.Now().Add(time.Second); time.Now().Before(end) && !gone.Load(); time.Sleep(10 * time.Millisecond) {
				look()
			}
		}
		return kill()
	}
	return gone.Load
}

// waitForFile waits until there is a file that matches the pattern.
func waitForFile(t *testing.T, pattern string) {
	t.Helper()
	for timedOut := hangtest.TimedOut(); ; time.Sleep(10 * time.Millisecond) {
		if found, err := filepath.Glob(pattern); err != nil {
			t.Fatal(err)
		} else if len(found) > 0 {
			return
		}
		select {
		case <-timedOut:
			hangtest.Fatalf(t, "%s never appeared", pattern)
		default:
		}
	}
}

func readPID(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func TestStartChromeWaitsForASlowStart(t *testing.T) {
	useChrome(t, fakeDevTools(2*time.Second, -1))
	sess, err := waitStart(t, startInBackground(context.Background(), chromeStartTimeout))
	if err != nil {
		t.Fatal(err)
	}
	sess.Close()
}

// Until the page is loaded, a lost connection is Chrome's fault, also after the last setup call.
func TestConnectionLostBeforeThePageIsLoaded(t *testing.T) {
	setup := []cdpCall{metricsOverride(640, 360)}
	useChrome(t, fakeDevTools(0, 4+len(setup))) // connect makes 4 calls of its own
	sess, err := startChrome(context.Background(), chromeStartTimeout, nil, setup...)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	select {
	case <-sess.cdp.closed:
	case <-hangtest.TimedOut():
		hangtest.Fatalf(t, "the connection is still open")
	}
	if _, _, err := navigateAndWaitContract(sess.cdp, "about:blank", time.Second); !errors.Is(err, errChromeStart) {
		t.Fatalf("want errChromeStart, got: %v", err)
	}
}

// Signal 0 only asks whether the target exists, so this test is harmless even without the guard.
func TestSignalProcessGroupRefusesOtherGroups(t *testing.T) {
	for _, pid := range []int{-1, 0, 1} {
		cmd := &exec.Cmd{Process: &os.Process{Pid: pid}}
		if err := signalProcessGroup(cmd, 0); !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("pid %d: got %v, want ErrProcessDone", pid, err)
		}
	}
}

func hasVerdict(t *testing.T, runDir string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(runDir, "eval.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// A Chrome that does not start says nothing about the submission: Run must return an error and leave the
// run without a verdict, not save a failed one.
func TestRunSavesNoVerdictWhenChromeDoesNotStart(t *testing.T) {
	faults := map[string]func(t *testing.T){
		"exits at once":                         func(t *testing.T) { useChrome(t, "exit 3\n") },
		"connection lost":                       func(t *testing.T) { useChrome(t, fakeDevTools(0, 2)) },
		"connection lost before the page loads": func(t *testing.T) { useChrome(t, fakeDevTools(0, sceneSetupCalls)) },
		"refuses to load the page":              func(t *testing.T) { useChrome(t, fakeDevTools(0, -1)) },
		"not installed": func(t *testing.T) {
			path := t.TempDir()
			for _, tool := range []string{"sh", "bash", "python3"} {
				if bin, err := exec.LookPath(tool); err == nil {
					if err := os.Symlink(bin, filepath.Join(path, tool)); err != nil {
						t.Fatal(err)
					}
				}
			}
			t.Setenv("PATH", path)
			t.Setenv("REALISM_BENCH_CHROME", "")
			t.Setenv("LMARK_CHROME", "")
			if bin, err := findChrome(); err == nil {
				t.Skip("Chrome is installed outside PATH:", bin)
			}
		},
	}
	scene, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	for name, fault := range faults {
		for _, task := range []string{"viewer", scene.ID} { // an app task and a scene
			if task != scene.ID && strings.HasSuffix(name, "the page loads") {
				continue // it makes another number of calls
			}
			t.Run(name+"/"+task, func(t *testing.T) {
				fault(t)
				st, err := runstore.Open(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				id, dir, err := st.NewRunDir(task, "agy", "neon")
				if err != nil {
					t.Fatal(err)
				}
				if err := st.SaveMeta(dir, runstore.RunMeta{ID: id, Task: task, Harness: "agy", Model: "neon"}); err != nil {
					t.Fatal(err)
				}
				workDir := filepath.Join(dir, "workspace")
				for name, body := range map[string]string{
					"index.html": "<!doctype html><canvas></canvas>",
					"lmark.json": `{"serve": "python3 -m http.server $PORT --bind 127.0.0.1", "entry": "/"}`,
					"rail.json":  string(scene.RailBytes),
				} {
					if err := os.WriteFile(filepath.Join(workDir, name), []byte(body), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				rep, err := Run(context.Background(), st, id, Options{})
				if !errors.Is(err, errChromeStart) || !strings.Contains(err.Error(), "realism-bench eval "+id) {
					t.Fatalf("want errChromeStart and how to evaluate again, got err=%v report=%+v", err, rep)
				}
				if hasVerdict(t, dir) {
					t.Fatal("a verdict was saved")
				}
				release, err := acquireEvalLock(context.Background(), st.Root, func(string) {
					t.Error("the failed evaluation still holds the lock")
				})
				if err != nil {
					t.Fatal(err)
				}
				release()

				if task == scene.ID {
					rep, err := Check(context.Background(), workDir, CheckOptions{TaskID: task, NoBuild: true})
					if !errors.Is(err, errChromeStart) || !strings.Contains(err.Error(), "could not be checked") {
						t.Fatalf("Check: want an error that it could not check, got err=%v report=%+v", err, rep)
					}
				}
			})
		}
	}
}

// The frame-rate pass starts a second Chrome after the gate. When that one does not start, a good
// submission must not get 0 points for performance. Nothing that the submission does may avoid a verdict.
func TestLiveChromeFrameRatePassWithoutChrome(t *testing.T) {
	realChrome, err := findChrome()
	if err != nil {
		t.Skip("Chrome not installed:", err)
	}
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	const (
		neverStarts    = "exit 3"
		startsOnlyOnce = `[ "$(wc -l <"$0.starts")" -eq 1 ] || exit 3`
	)
	lostBeforeLoad := strings.TrimSpace(fakeDevTools(0, sceneSetupCalls))
	cases := []struct {
		name        string
		fpsChrome   string                   // what Chrome does when it starts for the frame-rate pass
		edit        func(main string) string // changes the submission
		editFirst   string                   // code for lossyMain, only for the first evaluation
		cancel      bool
		wantErr     error // no verdict
		wantVerdict bool  // Passed in the saved verdict
		wantRate    bool  // the pass measured a frame rate
		checks      int   // of the machine, which is slow in every case
	}{
		{name: "good submission", fpsChrome: neverStarts, wantErr: errChromeStart},
		{name: "connection lost before the page loads", fpsChrome: lostBeforeLoad, wantErr: errChromeStart},
		{
			// The picture stays old in the first evaluation, as on a machine without a graphics card now and then.
			name: "a lost frame of the playback, then a Chrome that does not start", fpsChrome: neverStarts, wantErr: errChromeStart,
			editFirst: `
const cover = document.createElement('div');
cover.style.cssText = 'position:fixed;inset:0;background:#fff;z-index:9999;display:none';
document.body.append(cover);
api.play = (from) => { cover.style.display = 'block'; return play(from); };
api.pause = () => { pause(); lostFrame(); };
api.seek = (...args) => { cover.style.display = 'none'; return seek(...args); };
`,
		},
		{
			name: "connection lost before the page loads, once", wantVerdict: true, wantRate: true,
			fpsChrome: `if [ "$(wc -l <"$0.starts")" -eq 1 ]; then ` + lostBeforeLoad + "; fi",
		},
		{
			// The first attempt draws too few frames. The second one, which says nothing, must not hide that.
			name: "too few frames, then connection lost before the page loads", wantErr: errMachineSlow, checks: 1,
			fpsChrome: `if [ "$(wc -l <"$0.starts")" -eq 2 ]; then ` + lostBeforeLoad + "; fi",
			edit: func(main string) string {
				return main + `
const benchPlay = window.realismBench.play;
window.realismBench.play = (t) => { benchPlay(t); if (t === 0) window.realismBench.pause(); };
`
			},
		},
		{name: "cancelled", fpsChrome: "exec sleep 90", cancel: true, wantErr: context.Canceled},
		{
			name: "submission failed the gate", fpsChrome: neverStarts, wantVerdict: false,
			edit: func(main string) string {
				return strings.ReplaceAll(main, "signLight.intensity = 6.5 * ePower;", "signLight.intensity = 6.5;")
			},
		},
		{
			// The first attempt loads the submission, which breaks it. The second one cannot start.
			name: "submission breaks the pass", fpsChrome: startsOnlyOnce, wantVerdict: true,
			edit: func(main string) string {
				return main + `
const benchPlay = window.realismBench.play;
window.realismBench.play = (t) => { if (t === 0) throw new Error("no playback from the start"); return benchPlay(t); };
`
			},
		},
	}
	for _, tc := range cases {
		// evaluate makes a new run and evaluates it.
		evaluate := func(t *testing.T, edit func(main string) string) (rep runstore.EvalReport, dir string, checks int, err error) {
			t.Helper()
			useChrome(t, `for a; do if [ "$a" = --disable-gpu-vsync ]; then
echo start >>"$0.starts"
`+tc.fpsChrome+`
fi; done
exec '`+realChrome+`' "$@"
`)
			st, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			id, dir, err := st.NewRunDir(task.ID, "starter", "test")
			if err != nil {
				t.Fatal(err)
			}
			if err := task.CopyStarter(filepath.Join(dir, "workspace")); err != nil {
				t.Fatal(err)
			}
			if err := st.SaveMeta(dir, runstore.RunMeta{
				ID: id, Task: task.ID, SuiteVersion: task.SuiteVersion, TaskVersion: task.TaskVersion,
				ProtocolVersion: task.ProtocolVersion, Harness: "starter", Model: "baseline",
			}); err != nil {
				t.Fatal(err)
			}
			if edit != nil {
				path := filepath.Join(dir, "workspace", "src", "main.js")
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				after := edit(string(before))
				if after == string(before) {
					t.Fatal("the edit changed nothing")
				}
				if err := os.WriteFile(path, []byte(after), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			starts := os.Getenv("REALISM_BENCH_CHROME") + ".starts"
			if tc.cancel {
				go func() {
					for ctx.Err() == nil {
						if _, err := os.Stat(starts); err == nil {
							cancel()
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
			}
			original := timeTrivialPage
			defer func() { timeTrivialPage = original }()
			timeTrivialPage = func(context.Context, int, int) (time.Duration, error) { checks++; return time.Minute, nil }
			rep, err = Run(ctx, st, id, Options{SkipVideo: true, CaptureWidth: 640, CaptureHeight: 360})
			if _, serr := os.Stat(starts); serr != nil {
				t.Fatalf("Chrome was never started for the frame-rate pass: err=%v report=%+v", err, rep)
			}
			return rep, dir, checks, err
		}
		t.Run(tc.name, func(t *testing.T) {
			first := tc.edit
			if tc.editFirst != "" {
				first = func(main string) string { return lossyMain(t, main, tc.editFirst) }
			}
			rep, dir, checks, err := evaluate(t, first)
			// Without a graphics card Chrome loses a frame of the playback now and then. That fails the gate, and a
			// failed run keeps its verdict, so such an evaluation says nothing about the frame-rate pass.
			again := 0
			for ; again < 2 && err == nil && !rep.Passed && strings.HasSuffix(rep.FailureReason, lostPlaybackFrame); again++ {
				t.Logf("evaluated again: %s", rep.FailureReason)
				if checks != 0 || !hasVerdict(t, dir) {
					t.Fatalf("a failed gate: %d checks of the machine and verdict=%v, want 0 and a verdict", checks, hasVerdict(t, dir))
				}
				rep, dir, checks, err = evaluate(t, tc.edit)
			}
			if tc.editFirst != "" && again == 0 {
				t.Error("the first evaluation lost no frame of the playback, so nothing was evaluated again")
			}
			if checks != tc.checks {
				t.Errorf("%d checks of the machine, want %d", checks, tc.checks)
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || hasVerdict(t, dir) {
					t.Fatalf("want %v and no verdict, got err=%v verdict=%v passed=%v reason=%q",
						tc.wantErr, err, hasVerdict(t, dir), rep.Passed, rep.FailureReason)
				}
				return
			}
			if err != nil {
				t.Fatalf("want a verdict, got: %v", err)
			}
			raw, err := os.ReadFile(filepath.Join(dir, "eval.json"))
			if err != nil {
				t.Fatal(err)
			}
			var saved runstore.EvalReport
			if err := json.Unmarshal(raw, &saved); err != nil {
				t.Fatal(err)
			}
			if saved.Passed != tc.wantVerdict || (saved.AvgFPS > 0) != tc.wantRate {
				t.Fatalf("saved verdict: passed=%v avg_fps=%v reason=%q, want passed=%v, with a frame rate: %v",
					saved.Passed, saved.AvgFPS, saved.FailureReason, tc.wantVerdict, tc.wantRate)
			}
		})
	}
}
