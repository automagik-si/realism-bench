//go:build unix

package eval

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// A timeout costs a run its verdict only when a trivial page is slow too, timed after everything of the
// submission has ended. So a scene cannot avoid its verdict by hanging or by loading the machine.
func TestLiveChromeTimeoutOnASlowMachine(t *testing.T) {
	realChrome, err := findChrome()
	if err != nil {
		t.Skip("Chrome not installed:", err)
	}
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	const (
		hangs  = "\nwindow.realismBench.seek = () => new Promise(() => {});\n"
		blocks = "\nwindow.realismBench.seek = () => { for (;;); };\n"
		// No slow machine changes what the sign lights up.
		noSign    = "\nObject.defineProperty(signLight, 'intensity', { get: () => 6.5, set() {} });\n"
		slowStart = "\nfor (const end = performance.now() + 3500; performance.now() < end;);\n"
		play0     = `
const benchPlay = window.realismBench.play;
window.realismBench.play = (t) => {
  if (t === 0) { %s }
  return benchPlay(t);
};
`
	)
	noPlay := fmt.Sprintf(play0, "for (const end = performance.now() + 7000; performance.now() < end;);")
	cases := []struct {
		name      string
		add       string        // code added to the scene
		frame     time.Duration // of the trivial page
		film, fps bool
		checks    int // of the machine
		// noVerdict: the run is not evaluated, and its folder stays as it was.
		noVerdict  bool
		passed     bool
		wantReason string
	}{
		{name: "scene hangs on a good machine", add: hangs, frame: trivialFrameLimit, checks: 1, wantReason: "timeout"},
		{name: "scene hangs on a slow machine", add: hangs, frame: trivialFrameLimit + 1, checks: 1, noVerdict: true},
		{name: "scene blocks its thread on a slow machine", add: blocks, frame: time.Minute, checks: 1, noVerdict: true},
		{name: "scene breaks a rule and hangs", add: hangs + "fetch('/x.png');\n", frame: time.Minute, wantReason: "forbidden runtime API called: fetch:/x.png"},
		{name: "scene breaks a rule and blocks its thread", add: blocks + "document.createElement('canvas').getContext('2d').fillText('x', 0, 0);\n",
			frame: time.Minute, wantReason: "forbidden runtime API called: Canvas2D.fillText"},
		{name: "check fails after a slow start", add: noSign + slowStart, frame: time.Minute, wantReason: `counterfactual intervention "openSignE" failed: after the flip`},
		{name: "check fails before a film that times out", add: noSign, film: true, frame: time.Minute, wantReason: `counterfactual intervention "openSignE" failed: after the flip`},
		{name: "check fails before a step that hangs", frame: time.Minute, wantReason: "camera pose did not follow rail.json", add: `
const api = window.realismBench;
const { seek, getCamera } = api;
let seeks = 0;
api.getCamera = () => ({ ...getCamera(), vfovDeg: 1 });
api.seek = (...args) => (++seeks > 1 ? new Promise(() => {}) : seek(...args));
`},
		{name: "film times out on a slow machine", film: true, frame: time.Minute, checks: 1, noVerdict: true},
		{name: "film times out on a good machine", film: true, checks: 1, passed: true, wantReason: "video capture failed: seek step frame 1"},
		{name: "good scene without a frame rate on a slow machine", add: noPlay, fps: true, frame: time.Minute, checks: 1, noVerdict: true},
		{name: "too few frames on a slow machine", add: fmt.Sprintf(play0, "benchPlay(t); window.realismBench.pause(); return;"), fps: true, frame: time.Minute, checks: 1, noVerdict: true},
		{name: "too few frames on a good machine", add: fmt.Sprintf(play0, "benchPlay(t); window.realismBench.pause(); return;"), fps: true, checks: 1, passed: true},
		{name: "playback throws after a slow start", add: slowStart + fmt.Sprintf(play0, "throw new Error('no playback');"), fps: true, frame: time.Minute, passed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Every Chrome and the server of the submission write down their process ID.
			pids := filepath.Join(t.TempDir(), "pids")
			useChrome(t, `echo $$ >>'`+pids+`'; exec '`+realChrome+`' "$@"`)
			st, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			id, dir, err := st.NewRunDir(task.ID, "starter", "test")
			if err != nil {
				t.Fatal(err)
			}
			workDir := filepath.Join(dir, "workspace")
			if err := task.CopyStarter(workDir); err != nil {
				t.Fatal(err)
			}
			if err := st.SaveMeta(dir, runstore.RunMeta{
				ID: id, Task: task.ID, SuiteVersion: task.SuiteVersion, TaskVersion: task.TaskVersion,
				ProtocolVersion: task.ProtocolVersion, Harness: "starter", Model: "baseline",
			}); err != nil {
				t.Fatal(err)
			}
			main := filepath.Join(workDir, "src", "main.js")
			code, err := os.ReadFile(main)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(main, append(code, tc.add...), 0o644); err != nil {
				t.Fatal(err)
			}
			// The server of the submission also keeps a processor busy.
			config := filepath.Join(workDir, "realism.json")
			raw, err := os.ReadFile(config)
			if err != nil {
				t.Fatal(err)
			}
			const serve = `"serve": "`
			if strings.Count(string(raw), serve) != 1 {
				t.Fatalf("realism.json no longer has one %s", serve)
			}
			raw = []byte(strings.Replace(string(raw), serve, serve+`(while :; do :; done) & echo $! >>`+pids+`; `, 1))
			if err := os.WriteFile(config, raw, 0o644); err != nil {
				t.Fatal(err)
			}

			// An earlier evaluation of the same run.
			for name, text := range map[string]string{"eval.json": `{"passed":true,"video_file":"showcase.mp4"}`, "showcase.mp4": "film", "screenshots/cp_0.png": "picture", "offrail/cp_0_left.png": "picture"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			before := folderState(t, dir)

			checks := 0
			original := timeTrivialPage
			defer func() { timeTrivialPage = original }()
			timeTrivialPage = func(ctx context.Context, width, height int) (time.Duration, error) {
				checks++
				raw, err := os.ReadFile(pids)
				if err != nil {
					t.Error(err)
				}
				started := strings.Fields(string(raw))
				if len(started) < 2 {
					t.Errorf("want a server and a Chrome, got %q", started)
				}
				for _, pid := range started {
					if n, err := strconv.Atoi(pid); err != nil || !errors.Is(syscall.Kill(n, 0), syscall.ESRCH) {
						t.Errorf("process %q of the submission still runs, all: %q", pid, started)
					}
				}
				took, err := original(ctx, width, height)
				t.Logf("one frame of the trivial page: %v, %v", took, err)
				return tc.frame, err
			}

			pol := DefaultPolicy()
			switch {
			case strings.Contains(tc.add, hangs), strings.Contains(tc.add, blocks):
				pol.SeekRandomTimeout = time.Second // the first seek hangs, so nothing else needs time
			case strings.Contains(tc.add, "new Promise"):
				pol.SeekRandomTimeout = 5 * time.Second
			}
			if tc.film {
				pol.SeekStepTimeout = time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			rep, err := Run(ctx, st, id, Options{VideoSeconds: 2, SkipVideo: !tc.film, SkipFPS: !tc.fps, CaptureWidth: 640, CaptureHeight: 360, Policy: &pol})
			if checks != tc.checks {
				t.Errorf("%d checks of the machine, want %d", checks, tc.checks)
			}
			after := folderState(t, dir)
			if left, _ := os.ReadDir(filepath.Dir(dir)); len(left) != 1 {
				t.Errorf("left next to the run: %v", left)
			}
			if tc.noVerdict {
				if !errors.Is(err, errMachineSlow) || !strings.Contains(err.Error(), "realism-bench eval "+id) {
					t.Errorf("want errMachineSlow, got err=%v report=%+v", err, rep)
				}
				if !maps.Equal(before, after) {
					t.Errorf("the folder of the run changed from %v to %v", before, after)
				}
				return
			}
			if err != nil || rep.Passed != tc.passed || !strings.Contains(rep.FailureReason, tc.wantReason) || (rep.FailureReason == "") != (tc.wantReason == "") {
				t.Errorf("want passed=%v with %q, got err=%v report=%+v", tc.passed, tc.wantReason, err, rep)
			}
			if tc.fps && rep.AvgFPS != 0 {
				t.Errorf("got %.1f frames a second", rep.AvgFPS)
			}
			if before["eval.json"] == after["eval.json"] || before["screenshots/cp_0.png"] == after["screenshots/cp_0.png"] && rep.RailOK != nil {
				t.Errorf("the new results are not in the folder of the run: %v", after)
			}
		})
	}
}

// folderState describes every file of a run outside its workspace, where the evaluation builds the scene.
func folderState(t *testing.T, dir string) map[string]string {
	t.Helper()
	state := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "workspace" {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil || d.IsDir() {
			state[rel] = "folder"
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		state[rel] = fmt.Sprintf("%x %v", sha256.Sum256(raw), info.ModTime())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// A trivial page that hangs shows a slow machine within seconds, and a canceled evaluation ends at once.
func TestTrivialPageThatHangs(t *testing.T) {
	const setup = 8 // calls before the first frame
	useChrome(t, "export FAKE_CHROME_THEN_HANGS=1; "+fakeDevTools(0, setup))
	quiet := func(string) {}
	start := time.Now()
	if err := checkMachine(context.Background(), 640, 360, quiet); !errors.Is(err, errMachineSlow) || !isTimeout(err) {
		t.Errorf("want errMachineSlow for a step that got no answer, got: %v", err)
	}
	if took := time.Since(start); took < trivialStepLimit || took > 3*trivialStepLimit {
		t.Errorf("took %v, want about %v", took, trivialStepLimit)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start = time.Now()
	if err := checkMachine(ctx, 640, 360, quiet); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errMachineSlow) {
		t.Errorf("want the end of the context, got: %v", err)
	}
	if took := time.Since(start); took >= trivialStepLimit {
		t.Errorf("a canceled check took %v", took)
	}
}

// What is left when the results could not be moved, or the program was killed while it moved them: no
// verdict in the folder of the run, and all results in one place or the other.
func TestResultsThatCouldNotBeMoved(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id, dir, err := st.NewRunDir("r-rain-window", "starter", "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(dir, runstore.RunMeta{ID: id, Task: "r-rain-window", Harness: "starter", Model: "baseline"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(dir, runstore.EvalReport{Passed: true}); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(filepath.Dir(dir), resultsPrefix+filepath.Base(dir)+"-1")
	if err := os.Mkdir(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	res, err := newResults(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the folder of a killed evaluation is still there: %v", err)
	}
	if err := os.WriteFile(filepath.Join(res.dir, "offrail", "cp_0_left.png"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A folder in the place of the picture stops the move.
	if err := os.MkdirAll(filepath.Join(dir, "offrail", "cp_0_left.png", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	kept := res.dir
	if err := res.save(st, runstore.EvalReport{RunID: id}); err == nil || !strings.Contains(err.Error(), kept) {
		t.Fatalf("want an error that names %s, got: %v", kept, err)
	}
	res.discard()
	if hasVerdict(t, dir) || !hasVerdict(t, kept) {
		t.Errorf("verdict in the run: %v, next to it: %v; want only the second", hasVerdict(t, dir), hasVerdict(t, kept))
	}
	runs, err := st.List("")
	if err != nil || len(runs) != 1 || runs[0].Meta.ID != id || runs[0].Eval != nil {
		t.Errorf("want one run that is not evaluated, got %+v, %v", runs, err)
	}
}
