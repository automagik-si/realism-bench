package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"automagik.si/lmark/internal/runstore"
)

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestActiveRunBlockedCommand(t *testing.T) {
	activeEnvs := map[string]map[string]string{
		"REALISM_BENCH_ACTIVE_RUN": {"REALISM_BENCH_ACTIVE_RUN": "1"},
		"REALISM_BENCH_RUN_ID":     {"REALISM_BENCH_RUN_ID": "r-rain-window/20261205-120000_claude_x"},
		"LMARK_RUN_ID":             {"LMARK_RUN_ID": "r-rain-window/20261205-120000_claude_x"},
	}
	blocked := []string{"judge", "submit", "run", "eval", "serve", "view", "list", "ls", "login", "config", "frobnicate"}
	allowed := []string{"shot", "check", "-h", "--help", "help", "-v", "--version", "version"}

	for envName, env := range activeEnvs {
		getenv := envFrom(env)
		for _, cmd := range blocked {
			name, ok := activeRunBlockedCommand([]string{"realism-bench", cmd, "some-run"}, getenv)
			if !ok || !strings.Contains(name, cmd) {
				t.Errorf("%s: %q not blocked (name=%q ok=%v)", envName, cmd, name, ok)
			}
		}
		if name, ok := activeRunBlockedCommand([]string{"realism-bench"}, getenv); !ok || !strings.Contains(name, "wizard") {
			t.Errorf("%s: wizard not blocked (name=%q ok=%v)", envName, name, ok)
		}
		for _, cmd := range allowed {
			if name, ok := activeRunBlockedCommand([]string{"realism-bench", cmd}, getenv); ok {
				t.Errorf("%s: %q blocked as %q, want allowed", envName, cmd, name)
			}
		}
	}
}

func TestActiveRunBlockedCommandInactiveEnv(t *testing.T) {
	for _, env := range []map[string]string{
		{},
		{"REALISM_BENCH_ACTIVE_RUN": "  ", "REALISM_BENCH_RUN_ID": "", "LMARK_RUN_ID": "\t"},
	} {
		getenv := envFrom(env)
		for _, cmd := range []string{"judge", "run", "eval", "submit", "serve", "view", "list", "shot", "check"} {
			if name, ok := activeRunBlockedCommand([]string{"lmark", cmd}, getenv); ok {
				t.Errorf("env %v: %q blocked as %q outside an active run", env, cmd, name)
			}
		}
		if _, ok := activeRunBlockedCommand([]string{"lmark"}, getenv); ok {
			t.Errorf("env %v: wizard blocked outside an active run", env)
		}
	}
}

func TestCmdJudgeNonInteractiveRequiresHarness(t *testing.T) {
	orig := stdinIsTTY
	stdinIsTTY = func() bool { return false }
	defer func() { stdinIsTTY = orig }()
	t.Setenv("HOME", t.TempDir())

	done := make(chan error, 1)
	go func() { done <- cmdJudge(context.Background(), []string{"some-run"}) }()
	select {
	case err := <-done:
		if err == nil || err.Error() != "judge requires --harness <name> (or --cmd) in non-interactive mode" {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cmdJudge blocked without a TTY")
	}
}

func TestStdinIsTTYFalseForPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	orig := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = orig }()
	if stdinIsTTY() {
		t.Fatal("a pipe on stdin reported as a TTY")
	}
}

// TestStdinIsTTYFalseForDevNull checks that a character device that is not a terminal
// (/dev/null) is not taken for one, and that cmdJudge then refuses at once instead of reaching
// the run lookup or the interactive harness picker.
func TestStdinIsTTYFalseForDevNull(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Skipf("no %s: %v", os.DevNull, err)
	}
	defer devNull.Close()
	orig := os.Stdin
	os.Stdin = devNull
	defer func() { os.Stdin = orig }()
	if stdinIsTTY() {
		t.Fatalf("%s on stdin reported as a TTY", os.DevNull)
	}
	t.Setenv("HOME", t.TempDir())
	done := make(chan error, 1)
	go func() { done <- cmdJudge(context.Background(), nil) }()
	select {
	case err := <-done:
		if err == nil || err.Error() != "judge requires --harness <name> (or --cmd) in non-interactive mode" {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cmdJudge blocked with /dev/null on stdin")
	}
}

func TestResolveJudgeRequestHeadlessNonTTY(t *testing.T) {
	pick := func(context.Context) (string, error) {
		t.Fatal("interactive picker called for --headless")
		return "", nil
	}
	// --headless never implies --yolo: omitted and --yolo=false both parse to Yolo false.
	for _, tc := range []struct {
		name string
		yolo bool
	}{
		{"--headless", false},
		{"--headless --yolo=false", false},
		{"--headless --yolo", true},
	} {
		req, err := resolveJudgeRequest(context.Background(), "run-1", judgeFlags{Headless: true, Yolo: tc.yolo}, false, pick)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if req.RunID != "run-1" || req.JudgeHarness != "agy" || req.JudgeModel != "gemini-4-neon-medium" ||
			req.Effort != "medium" || !req.Headless || req.Yolo != tc.yolo {
			t.Fatalf("%s: req = %+v, want Yolo %v", tc.name, req, tc.yolo)
		}
	}

	req, err := resolveJudgeRequest(context.Background(), "run-1", judgeFlags{Headless: true, Harness: "claude"}, false, pick)
	if err != nil {
		t.Fatal(err)
	}
	if req.JudgeHarness != "claude" || req.JudgeModel != "" || req.Effort != "" || !req.Headless {
		t.Fatalf("explicit harness req = %+v", req)
	}
}

func TestResolveJudgeRequestBareNonTTY(t *testing.T) {
	pick := func(context.Context) (string, error) {
		t.Fatal("interactive picker called without a TTY")
		return "", nil
	}
	_, err := resolveJudgeRequest(context.Background(), "run-1", judgeFlags{}, false, pick)
	if !errors.Is(err, errJudgeNonInteractive) || err.Error() != "judge requires --harness <name> (or --cmd) in non-interactive mode" {
		t.Fatalf("err = %v", err)
	}
}

func TestResolveJudgeRequestInteractivePick(t *testing.T) {
	req, err := resolveJudgeRequest(context.Background(), "run-1", judgeFlags{}, true,
		func(context.Context) (string, error) { return "agy", nil })
	if err != nil {
		t.Fatal(err)
	}
	if req.JudgeHarness != "agy" || req.JudgeModel != "gemini-4-neon-medium" || req.Effort != "medium" || req.Headless || req.Yolo {
		t.Fatalf("req = %+v", req)
	}
}

const dshHeadlessProfileErr = `dsh headless judge uses the "headless" profile; omit --model or pass --model headless`

// TestCmdJudgeRejectsDshHeadlessProfileBeforeStore omits the run ID with an invalid headless dsh
// profile. The profile error must win over the run lookup: an empty store must not answer "no runs
// found", and a populated store must not be listed, even when its runs or meta.json are unreadable.
func TestCmdJudgeRejectsDshHeadlessProfileBeforeStore(t *testing.T) {
	orig := stdinIsTTY
	defer func() { stdinIsTTY = orig }()

	stores := []struct {
		name  string
		setup func(t *testing.T, root string)
	}{
		{"missing store", func(*testing.T, string) {}},
		{"empty store", func(t *testing.T, root string) {
			if _, err := runstore.Open(root); err != nil {
				t.Fatal(err)
			}
		}},
		{"populated store", func(t *testing.T, root string) { populateStore(t, root) }},
		{"unreadable runs dir", func(t *testing.T, root string) {
			populateStore(t, root)
			lockPath(t, filepath.Join(root, "runs"))
		}},
		{"unreadable meta.json", func(t *testing.T, root string) {
			lockPath(t, filepath.Join(populateStore(t, root), "meta.json"))
		}},
	}
	for _, model := range []string{"HEADLESS", "named-profile"} {
		for _, tty := range []bool{false, true} {
			for _, st := range stores {
				name := model + "/" + st.name
				if tty {
					name += "/tty"
				}
				t.Run(name, func(t *testing.T) {
					stdinIsTTY = func() bool { return tty }
					root := filepath.Join(t.TempDir(), "home")
					t.Setenv("REALISM_BENCH_HOME", "")
					t.Setenv("LMARK_HOME", root)
					st.setup(t, root)

					// A dsh on PATH would record a launch; none may happen.
					bin := t.TempDir()
					marker := filepath.Join(bin, "launched")
					if err := os.WriteFile(filepath.Join(bin, "dsh"), []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755); err != nil {
						t.Fatal(err)
					}
					t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

					err := cmdJudge(context.Background(), []string{"--headless", "--harness", "dsh", "--model", model})
					if err == nil || err.Error() != dshHeadlessProfileErr {
						t.Fatalf("tty=%v: err = %v, want %q", tty, err, dshHeadlessProfileErr)
					}
					if st.name == "missing store" {
						if _, err := os.Stat(root); !os.IsNotExist(err) {
							t.Fatalf("tty=%v: run store opened before validation (stat err %v)", tty, err)
						}
					}
					if _, err := os.Stat(marker); !os.IsNotExist(err) {
						t.Fatalf("tty=%v: dsh was launched (stat err %v)", tty, err)
					}
				})
			}
		}
	}
}

// populateStore creates one run with meta.json in a store at root and returns its directory.
func populateStore(t *testing.T, root string) string {
	t.Helper()
	store, err := runstore.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID, dir, err := store.NewRunDir("task", "agent", "model")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMeta(dir, runstore.RunMeta{ID: runID, Task: "task"}); err != nil {
		t.Fatal(err)
	}
	runs, err := store.List("")
	if err != nil || len(runs) != 1 {
		t.Fatalf("populated store lists %d runs (err %v), want 1", len(runs), err)
	}
	return dir
}

// lockPath removes all permissions from path and restores them on cleanup, before t.TempDir
// removal runs, so no broken permissions are left behind.
func lockPath(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(path, info.Mode().Perm()); err != nil {
			t.Errorf("restore %s: %v", path, err)
		}
	})
}

// TestFinishEvalReportsOnlyRealInterruptions checks the wizard's post-eval check: a completed
// evaluation is not an interruption even though finishEval cancels its context, while a context
// already cancelled by Ctrl+C is reported as context.Canceled. Both leave the context cancelled.
func TestFinishEvalReportsOnlyRealInterruptions(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	if err := finishEval(ctx, cancel); err != nil {
		t.Fatalf("completed eval: finishEval = %v, want nil", err)
	}
	if ctx.Err() == nil {
		t.Fatal("completed eval: finishEval did not release the context")
	}

	ctx, cancel = context.WithCancel(context.Background())
	cancel() // the interrupt arrived during evaluation
	if err := finishEval(ctx, cancel); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted eval: finishEval = %v, want context.Canceled", err)
	}
}

// TestWizardJudgeDefaults checks the wizard's judge model prompt: the default agy judge shows
// and uses gemini-4-neon-medium at medium effort; any other harness shows "default" and passes
// no effort, so it keeps its own defaults.
func TestWizardJudgeDefaults(t *testing.T) {
	agy := wizardJudgeDefaultsFor("agy")
	if agy.placeholder != "gemini-4-neon-medium" || agy.effort != "medium" {
		t.Fatalf("agy defaults = %+v, want gemini-4-neon-medium / medium", agy)
	}
	if !strings.Contains(agy.description, "gemini-4-neon-medium") {
		t.Fatalf("agy description %q does not name the default model", agy.description)
	}
	for _, jh := range []string{"claude", "codex", "dsh", "omp", ""} {
		d := wizardJudgeDefaultsFor(jh)
		if d.placeholder != "default" || d.effort != "" || d.description != "Leave blank for harness default" {
			t.Fatalf("%q defaults = %+v, want default placeholder, empty effort", jh, d)
		}
	}
}
