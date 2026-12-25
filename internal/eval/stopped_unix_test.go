//go:build unix

package eval

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// runWithCommands saves a run whose commands are given, with the results of an earlier evaluation.
func runWithCommands(t *testing.T, scene bool, commands map[string]string) (*runstore.Store, string, string) {
	t.Helper()
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	task := tasks.Task{ID: "some-app", SuiteVersion: "1.0"}
	if scene {
		if task, err = tasks.Load("r-rain-window"); err != nil {
			t.Fatal(err)
		}
	}
	id, dir, err := st.NewRunDir(task.ID, "starter", "test")
	if err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(dir, "workspace")
	if scene {
		if err := task.CopyStarter(workDir); err != nil {
			t.Fatal(err)
		}
	}
	meta := runstore.RunMeta{ID: id, Task: task.ID, SuiteVersion: task.SuiteVersion, TaskVersion: task.TaskVersion, ProtocolVersion: task.ProtocolVersion, Harness: "starter", Model: "baseline"}
	if err := st.SaveMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`{"name":"x","install":%q,"build":%q,"test":%q,"serve":%q,"port":0,"entry":"/"}`, commands["install"], commands["build"], commands["test"], commands["serve"])
	for name, text := range map[string]string{"workspace/realism.json": config, "eval.json": `{"passed":true,"video_file":"showcase.mp4"}`, "showcase.mp4": "film", "screenshots/cp_0.png": "picture"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return st, id, dir
}

// noStagingLeft checks that the folder where the results of dir waited is gone.
func noStagingLeft(t *testing.T, dir string) {
	t.Helper()
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(dir), resultsPrefix+"*")); len(left) != 0 {
		t.Errorf("left behind: %q", left)
	}
}

// stopAt evaluates the run in dir, stops that when the file mark appears, and checks that there is no verdict and
// that nothing changed. mark can be a pattern.
func stopAt(t *testing.T, dir, mark, want string, evaluate func(context.Context) (runstore.EvalReport, error)) {
	t.Helper()
	before := folderState(t, dir)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type result struct {
		rep runstore.EvalReport
		err error
	}
	done := make(chan result, 1)
	go func() {
		rep, err := evaluate(ctx)
		done <- result{rep, err}
	}()
	waitForFile(t, mark)
	cancel()
	select {
	case r := <-done:
		if !errors.Is(r.err, context.Canceled) || !strings.Contains(r.err.Error(), want) {
			t.Errorf("got err=%v, reason %q", r.err, r.rep.FailureReason)
		}
	case <-hangtest.TimedOut():
		hangtest.Fatalf(t, "the evaluation goes on")
	}
	if after := folderState(t, dir); !maps.Equal(before, after) {
		t.Errorf("the earlier results changed:\n%v\n%v", before, after)
	}
	noStagingLeft(t, dir)
}

// The same goes for the check of a scene that has no run yet.
func TestStoppedEvaluationSavesNoVerdict(t *testing.T) {
	// The server is ended with SIGTERM, which its shell would not survive long enough to show that it had
	// started. Programs inherit that a signal is ignored.
	signal.Ignore(syscall.SIGTERM)
	defer signal.Reset(syscall.SIGTERM)
	for _, tc := range []struct {
		kind  string
		gate  int
		steps []string
	}{
		{"scene", runstore.FirstGate, []string{"install", "build", "test", "serve"}},
		{"season scene", runstore.SeasonGate, []string{"build", "vite", "test", "serve"}}, // our own build comes second
		{"app", 0, []string{"install", "build", "test", "serve"}},
		{"check", runstore.FirstGate, []string{"install", "build", "serve"}},
		{"season check", runstore.SeasonGate, []string{"build", "vite", "serve"}},
	} {
		for i, step := range tc.steps {
			t.Run(tc.kind+" "+step, func(t *testing.T) {
				if _, err := exec.LookPath("node"); tc.gate == runstore.SeasonGate && err != nil {
					t.Skip("no node here")
				}
				marks := t.TempDir()
				commands := map[string]string{}
				for _, name := range []string{"install", "build", "test", "serve"} {
					commands[name] = "touch '" + filepath.Join(marks, name) + "'"
				}
				commands["build"] += "; mkdir -p dist; echo x > dist/index.html"
				commands[step] += "; exec sleep 100"
				st, id, dir := runWithCommands(t, tc.kind != "app", commands)
				workDir := filepath.Join(dir, "workspace")
				if tc.gate == runstore.SeasonGate {
					vite := "fs.writeFileSync('" + filepath.Join(marks, "vite") + "', '');"
					if step == "vite" {
						vite += " await new Promise((done) => setTimeout(done, 1e5));"
					}
					writeTexts(t, workDir, map[string]string{
						"node_modules/vite/package.json": `{"type":"module","main":"i.js"}`,
						"node_modules/vite/i.js":         strings.NewReplacer("BREAK", vite, "SCENE", "{}", "IDS", "[process.cwd() + '/package.json']").Replace(standInVite),
					})
				}
				pol := DefaultPolicy()
				pol.Gate = tc.gate
				want, evaluate := "was not evaluated", func(ctx context.Context) (runstore.EvalReport, error) {
					return Run(ctx, st, id, Options{SkipVideo: true, SkipFPS: true, Policy: &pol})
				}
				if strings.HasSuffix(tc.kind, "check") {
					want, evaluate = "could not be checked", func(ctx context.Context) (runstore.EvalReport, error) {
						return Check(ctx, workDir, CheckOptions{AllowStarter: true, Policy: &pol})
					}
				}
				stopAt(t, dir, filepath.Join(marks, step), want, evaluate)
				for _, later := range tc.steps[i+1:] {
					if _, err := os.Stat(filepath.Join(marks, later)); err == nil {
						t.Errorf("%s ran after the stop", later)
					}
				}
			})
		}
	}
}

// The stop comes when the install or the build has just succeeded. The next step must not begin.
func TestCheckStoppedBetweenItsSteps(t *testing.T) {
	signal.Ignore(syscall.SIGTERM) // see TestStoppedEvaluationSavesNoVerdict
	defer signal.Reset(syscall.SIGTERM)
	old := closeOutput
	t.Cleanup(func() { closeOutput = old })
	for _, tc := range []struct {
		step, install, build string
		gate                 int
	}{
		{"install", "true", "npm run build", runstore.SeasonGate}, // our own build begins with removing dist/
		{"build", "", "true", runstore.FirstGate},
	} {
		t.Run(tc.step, func(t *testing.T) {
			served := filepath.Join(t.TempDir(), "served")
			_, _, dir := runWithCommands(t, true, map[string]string{"install": tc.install, "build": tc.build, "serve": "touch '" + served + "'; exec sleep 100"})
			workDir := filepath.Join(dir, "workspace")
			writeTexts(t, workDir, map[string]string{
				"package.json":    `{"scripts":{"build":"vite build"}}`,
				"dist/index.html": "earlier build",
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			closeOutput = func(f *os.File) error { // the last thing that a step does
				cancel()
				return old(f)
			}
			pol := DefaultPolicy()
			pol.Gate = tc.gate
			rep, err := Check(ctx, workDir, CheckOptions{AllowStarter: true, Policy: &pol})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("got err=%v, reason %q", err, rep.FailureReason)
			}
			if _, err := os.Stat(filepath.Join(workDir, "dist", "index.html")); err != nil {
				t.Errorf("the build began: %v", err)
			}
			if _, err := os.Stat(served); err == nil {
				t.Error("the server was started")
			}
		})
	}
}

// The page of an app run is loaded for the wide picture, for the narrow one and for the film.
func TestLiveChromeStoppedAppRunKeepsItsPictures(t *testing.T) {
	if _, err := findChrome(); err != nil {
		t.Skip("Chrome not installed:", err)
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("needs ffmpeg")
	}
	for _, step := range []string{"narrow", "film"} {
		t.Run(step, func(t *testing.T) {
			mark := filepath.Join(t.TempDir(), step)
			st, id, dir := runWithCommands(t, false, map[string]string{"serve": "exec node server.mjs"})
			server := `import { createServer } from 'node:http';
import { writeFileSync } from 'node:fs';
let loads = 0;
createServer((req, res) => {
  if (req.url === '/' && ++loads === 2) writeFileSync('` + mark + `', '');
  res.setHeader('Content-Type', 'text/html');
  res.end('<body style="background:linear-gradient(red,blue);height:100vh">x</body>');
}).listen(process.env.PORT, '127.0.0.1');
`
			// waitHTTP loads the page as well, once.
			server = strings.Replace(server, "let loads = 0", "let loads = -1", 1)
			if err := os.WriteFile(filepath.Join(dir, "workspace", "server.mjs"), []byte(server), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "screenshots", "desktop-1440.png"), []byte("old picture"), 0o644); err != nil {
				t.Fatal(err)
			}
			if step == "film" { // ffmpeg opens it only after 5 s of the film
				mark = filepath.Join(filepath.Dir(dir), resultsPrefix+"*", runstore.MasterFilmFile)
			}
			stopAt(t, dir, mark, "was not evaluated", func(ctx context.Context) (runstore.EvalReport, error) {
				return Run(ctx, st, id, Options{})
			})
		})
	}
}

// A new verdict replaces everything of the old one, and a verdict that cannot be saved changes nothing.
func TestAppRunReplacesItsResults(t *testing.T) {
	st, id, dir := runWithCommands(t, false, map[string]string{"build": "exit 4", "serve": "exit 1"})
	before := folderState(t, dir)
	rename = func(from, to string) error {
		if filepath.Base(to) == "eval.json" && filepath.Dir(to) == dir && filepath.Dir(from) != filepath.Dir(to) && filepath.Base(filepath.Dir(from)) != oldResults {
			return errors.New("the disk is full")
		}
		return os.Rename(from, to)
	}
	t.Cleanup(func() { rename = os.Rename })
	if _, err := Run(t.Context(), st, id, Options{}); err == nil || !strings.Contains(err.Error(), "save the results: the disk is full") {
		t.Errorf("got %v", err)
	}
	if after := folderState(t, dir); !maps.Equal(before, after) {
		t.Errorf("the earlier results changed:\n%v\n%v", before, after)
	}
	noStagingLeft(t, dir)

	rename = os.Rename
	rep, err := Run(t.Context(), st, id, Options{})
	if err != nil || rep.BuildExit != 4 {
		t.Fatalf("got err=%v, %+v", err, rep)
	}
	if got, want := slices.Sorted(maps.Keys(folderState(t, dir))), []string{".", "eval.json", "meta.json", "offrail", "screenshots", "segments"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if b, err := st.Load(id); err != nil || b.Eval == nil || b.Eval.BuildExit != 4 {
		t.Errorf("not saved: %v %+v", err, b.Eval)
	}
	noStagingLeft(t, dir)
}

// The time limit of a command is not a stop from outside.
func TestSlowBuildStaysAFailure(t *testing.T) {
	old := buildTimeout
	t.Cleanup(func() { buildTimeout = old })
	buildTimeout = time.Second
	for name, gate := range map[string]int{"first gate": runstore.FirstGate, "season gate": runstore.SeasonGate} {
		t.Run(name, func(t *testing.T) {
			st, id, dir := runWithCommands(t, true, map[string]string{"build": "sleep 100; true", "serve": "exit 1"})
			pol := DefaultPolicy()
			pol.Gate = gate
			rep, err := Run(t.Context(), st, id, Options{SkipVideo: true, SkipFPS: true, Policy: &pol})
			if err != nil || rep.Passed || rep.GateVersion != gate || !strings.HasPrefix(rep.FailureReason, "build failed (exit -1)") {
				t.Fatalf("got err=%v, gate %d, reason %q", err, rep.GateVersion, rep.FailureReason)
			}
			b, err := st.Load(id)
			if err != nil || b.Eval == nil || b.Eval.FailureReason != rep.FailureReason {
				t.Errorf("not saved: %v %+v", err, b.Eval)
			}
			noStagingLeft(t, dir)
		})
	}
}

// A build that signals its whole process group does not reach the evaluator, so it still fails.
func TestBuildThatSignalsItsGroupFails(t *testing.T) {
	const job = "RB_SIGNAL_JOB"
	if kind := os.Getenv(job); kind != "" { // in a process of its own, because a signal could end the tests
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
		defer stop()
		st, id, _ := runWithCommands(t, strings.HasPrefix(kind, "scene"), map[string]string{"build": "trap '' TERM; kill -TERM 0; sleep 1; exit 7", "serve": "exit 1"})
		pol := DefaultPolicy()
		if pol.Gate = runstore.FirstGate; strings.HasSuffix(kind, "season") {
			pol.Gate = runstore.SeasonGate
		}
		rep, err := Run(ctx, st, id, Options{SkipVideo: true, SkipFPS: true, Policy: &pol})
		fmt.Printf("RESULT err=%v reason=%q\n", err, rep.FailureReason)
		return
	}
	for _, kind := range []string{"scene", "scene season", "app"} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
		cmd.Env = append(os.Environ(), job+"="+kind)
		setProcessGroup(cmd)
		cmd.Cancel = func() error { return killProcessGroup(cmd) }
		out, err := cmd.CombinedOutput()
		if want := `RESULT err=<nil> reason="build failed (exit 7): `; err != nil || !strings.Contains(string(out), want) {
			t.Errorf("%s: %v, want %s, got %.2000s", kind, err, want, out)
		}
	}
}
