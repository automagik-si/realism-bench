//go:build unix

package eval

import (
	"context"
	"errors"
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
		noPlay = `
const benchPlay = window.realismBench.play;
window.realismBench.play = (t) => {
  if (t === 0) for (const end = performance.now() + 7000; performance.now() < end;);
  return benchPlay(t);
};
`
	)
	cases := []struct {
		name       string
		add        string        // code added to the scene
		frame      time.Duration // of the trivial page
		noVerdict  bool
		noCheck    bool
		wantReason string
	}{
		{name: "scene hangs on a good machine", add: hangs, frame: trivialFrameLimit, wantReason: "timeout"},
		{name: "scene hangs on a slow machine", add: hangs, frame: trivialFrameLimit + 1, noVerdict: true},
		{name: "scene breaks a rule and hangs", add: hangs + "fetch('/x.png');\n", frame: time.Minute, noCheck: true},
		{name: "good scene without a frame rate on a slow machine", add: noPlay, frame: time.Minute, noVerdict: true},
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
			if tc.add != noPlay {
				pol.SeekRandomTimeout = 300 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			rep, err := Run(ctx, st, id, Options{SkipVideo: true, SkipFPS: tc.add != noPlay, CaptureWidth: 640, CaptureHeight: 360, Policy: &pol})
			if want := !tc.noCheck; (checks == 1) != want || checks > 1 {
				t.Errorf("%d checks of the machine, want one: %v", checks, want)
			}
			if tc.noVerdict {
				if !errors.Is(err, errMachineSlow) || !strings.Contains(err.Error(), "realism-bench eval "+id) || hasVerdict(t, dir) {
					t.Fatalf("want errMachineSlow and no verdict, got err=%v verdict=%v report=%+v", err, hasVerdict(t, dir), rep)
				}
				return
			}
			if err != nil || rep.Passed || !hasVerdict(t, dir) || !strings.Contains(rep.FailureReason, tc.wantReason) {
				t.Fatalf("want a failed verdict with %q, got err=%v report=%+v", tc.wantReason, err, rep)
			}
		})
	}
}
