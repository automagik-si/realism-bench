package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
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
	case <-hangtest.TimedOut():
		hangtest.Fatalf(t, "cmdJudge blocked without a TTY")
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
	case <-hangtest.TimedOut():
		hangtest.Fatalf(t, "cmdJudge blocked with /dev/null on stdin")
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

func TestCmdSubmitRefusesFailedUnevaluatedAndPlaceholderRuns(t *testing.T) {
	root := filepath.Join(t.TempDir(), "home")
	t.Setenv("REALISM_BENCH_HOME", root)
	t.Setenv("LMARK_HOME", "")

	store, err := runstore.Open(root)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Failed run
	failID, failDir, err := store.NewRunDir("r-rain-window", "omp", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMeta(failDir, runstore.RunMeta{
		ID: failID, Task: "r-rain-window", User: "demo", Harness: "omp", Model: "Qwen/Qwen4-35B-A3B",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveEval(failDir, runstore.EvalReport{RunID: failID, Passed: false, FailureReason: "blank frame"}); err != nil {
		t.Fatal(err)
	}

	// 2. Unevaluated run
	unevalID, unevalDir, err := store.NewRunDir("r-rain-window", "omp", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMeta(unevalDir, runstore.RunMeta{
		ID: unevalID, Task: "r-rain-window", User: "demo", Harness: "omp", Model: "Qwen/Qwen4-35B-A3B",
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Passing run with placeholder model
	phID, phDir, err := store.NewRunDir("r-rain-window", "omp", "default")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMeta(phDir, runstore.RunMeta{
		ID: phID, Task: "r-rain-window", User: "demo", Harness: "omp", Model: "default",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveEval(phDir, runstore.EvalReport{RunID: phID, Passed: true}); err != nil {
		t.Fatal(err)
	}

	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		t.Errorf("unexpected HTTP request %s %s", r.Method, r.URL.Path)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer ts.Close()

	for _, tc := range []struct {
		name    string
		runID   string
		wantSub string
	}{
		{"failed run", failID, "eval.passed=true"},
		{"unevaluated run", unevalID, "eval.passed=true"},
		{"placeholder model", phID, "placeholder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := cmdSubmit([]string{tc.runID, "--cloud", ts.URL, "--token", "tok"})
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("expected 0 HTTP requests from refused cmdSubmit calls, got %d", n)
	}

	// Verify --patch --judge flow still hits PATCH endpoint for an existing submitted run
	var patchPath string
	patchTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		patchPath = r.Method + " " + r.URL.Path
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer patchTS.Close()

	if err := store.SaveJudge(failDir, runstore.JudgeReport{
		RunID: failID, JudgeHarness: "agy", JudgeModel: "gemini-4-neon-medium", Overall: 85, Summary: "ok",
	}); err != nil {
		t.Fatal(err)
	}
	if err := cmdSubmit([]string{failID, "--patch", "--judge", "--cloud", patchTS.URL, "--token", "tok"}); err != nil {
		t.Fatalf("cmdSubmit --patch --judge failed: %v", err)
	}
	if patchPath != "PATCH /api/v1/submissions/"+failID+"/judge" {
		t.Fatalf("patch request = %q, want PATCH /api/v1/submissions/%s/judge", patchPath, failID)
	}
}

func TestCmdSubmitChecksEligibilityBeforeFetchingRecipeOrMutatingMeta(t *testing.T) {
	root := filepath.Join(t.TempDir(), "home")
	t.Setenv("REALISM_BENCH_HOME", root)
	t.Setenv("LMARK_HOME", "")

	store, err := runstore.Open(root)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Failed run
	failID, failDir, err := store.NewRunDir("r-rain-window", "omp", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMeta(failDir, runstore.RunMeta{
		ID: failID, Task: "r-rain-window", User: "demo", Harness: "omp", Model: "Qwen/Qwen4-35B-A3B",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveEval(failDir, runstore.EvalReport{RunID: failID, Passed: false, FailureReason: "blank frame"}); err != nil {
		t.Fatal(err)
	}
	failMetaBefore, err := os.ReadFile(filepath.Join(failDir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}

	// 2. Unevaluated run
	unevalID, unevalDir, err := store.NewRunDir("r-rain-window", "omp", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMeta(unevalDir, runstore.RunMeta{
		ID: unevalID, Task: "r-rain-window", User: "demo", Harness: "omp", Model: "Qwen/Qwen4-35B-A3B",
	}); err != nil {
		t.Fatal(err)
	}
	unevalMetaBefore, err := os.ReadFile(filepath.Join(unevalDir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}

	// 3. Passing run with concrete model (used to verify placeholder recipe does not mutate meta.json)
	passID, passDir, err := store.NewRunDir("r-rain-window", "omp", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMeta(passDir, runstore.RunMeta{
		ID: passID, Task: "r-rain-window", User: "demo", Harness: "omp", Model: "Qwen/Qwen4-35B-A3B",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveEval(passDir, runstore.EvalReport{RunID: passID, Passed: true}); err != nil {
		t.Fatal(err)
	}
	passMetaBefore, err := os.ReadFile(filepath.Join(passDir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}

	var recipeHits atomic.Int32
	recipeTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recipeHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"r/bad","model":"local/n/a-high","hardware_gpus":"RTX 5090"}`))
	}))
	defer recipeTS.Close()

	var cloudHits atomic.Int32
	cloudTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cloudHits.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer cloudTS.Close()

	// Failed run with --recipe <url>: must fail before hitting recipe server or mutating meta.json.
	err = cmdSubmit([]string{failID, "--recipe", recipeTS.URL + "/recipe.json", "--cloud", cloudTS.URL, "--token", "tok"})
	if err == nil || !strings.Contains(err.Error(), "eval.passed=true") {
		t.Fatalf("failed run with --recipe: err = %v, want eval.passed=true error", err)
	}
	if got := recipeHits.Load(); got != 0 {
		t.Fatalf("failed run fetched recipe URL %d times, want 0", got)
	}
	failMetaAfter, err := os.ReadFile(filepath.Join(failDir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(failMetaAfter) != string(failMetaBefore) {
		t.Fatalf("failed run meta.json was mutated:\nbefore:\n%s\nafter:\n%s", failMetaBefore, failMetaAfter)
	}

	// Unevaluated run with --recipe <url>: must also fail with 0 recipe requests and unchanged meta.json.
	err = cmdSubmit([]string{unevalID, "--recipe", recipeTS.URL + "/recipe.json", "--cloud", cloudTS.URL, "--token", "tok"})
	if err == nil || !strings.Contains(err.Error(), "eval.passed=true") {
		t.Fatalf("unevaluated run with --recipe: err = %v, want eval.passed=true error", err)
	}
	if got := recipeHits.Load(); got != 0 {
		t.Fatalf("unevaluated run fetched recipe URL %d times, want 0", got)
	}
	unevalMetaAfter, err := os.ReadFile(filepath.Join(unevalDir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(unevalMetaAfter) != string(unevalMetaBefore) {
		t.Fatalf("unevaluated run meta.json was mutated")
	}

	// Passing run with a placeholder-model recipe: must fail ValidatePublishable BEFORE saving meta.json or hitting cloud.
	err = cmdSubmit([]string{passID, "--recipe", recipeTS.URL + "/recipe.json", "--cloud", cloudTS.URL, "--token", "tok"})
	if err == nil || !strings.Contains(err.Error(), "placeholder") {
		t.Fatalf("passing run with placeholder recipe: err = %v, want placeholder error", err)
	}
	passMetaAfter, err := os.ReadFile(filepath.Join(passDir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(passMetaAfter) != string(passMetaBefore) {
		t.Fatalf("passing run meta.json was mutated despite rejected placeholder recipe:\nbefore:\n%s\nafter:\n%s", passMetaBefore, passMetaAfter)
	}
	// A recipe that holds a private name is refused on every path, before the store or the cloud sees it.
	private := filepath.Join(t.TempDir(), "recipe.json")
	if err := os.WriteFile(private, []byte(`{"id":"r/private","engine":"vllm","weights_repo":"/srv/alice-secret/qwen4"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// The run is remote, so the host in this name is not cleaned away.
	host := filepath.Join(t.TempDir(), "recipe.json")
	if err := os.WriteFile(host, []byte(`{"id":"r/host","engine":"vllm","model":"alice-secret:8000/qwen4"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	refused := func(args ...string) {
		t.Helper()
		err := cmdSubmit(append(args, "--cloud", cloudTS.URL, "--token", "tok"))
		if err == nil || !strings.Contains(err.Error(), " holds a ") || strings.Contains(err.Error(), "secret") {
			t.Errorf("%v: %v", args, err)
		}
	}
	refused(passID, "--recipe", private)
	refused(passID, "--patch", "--recipe", private)
	refused(passID, "--recipe", host)
	refused(passID, "--patch", "--recipe", host)
	refused("--patch", "--cloud-run", "r-rain-window/x", "--recipe", private)
	if after, err := os.ReadFile(filepath.Join(passDir, "meta.json")); err != nil || string(after) != string(passMetaBefore) {
		t.Errorf("a refused recipe was stamped onto the local run (%v)", err)
	}
	// The run already has the recipe.
	b, err := store.Load(passID)
	if err != nil {
		t.Fatal(err)
	}
	b.Meta.Recipe = &runstore.RecipeInfo{ID: "r/private", WeightsRepo: "/srv/alice-secret/qwen4"}
	if err := store.SaveMeta(passDir, b.Meta); err != nil {
		t.Fatal(err)
	}
	refused(passID, "--patch", "--cloud-run", "r-rain-window/x")
	refused(passID)
	if got := cloudHits.Load(); got != 0 {
		t.Fatalf("expected 0 cloud requests across all rejected submits, got %d", got)
	}
}

// The runner makes a run's ID and folder from the model's name. No line about an upload may show them
// when that name is private.
func TestSubmitShowsNoPrivateRunID(t *testing.T) {
	st, id := seedScoredRun(t)
	b, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	b.Meta.ID = b.Meta.Task + "/20260101-000000_custom_local-alice-secret-qwen4"
	b.Meta.Model, b.Meta.ProducingRoute, b.Meta.IsLocal = "local/alice-secret/qwen4", "/home/alice-secret/qwen4", true
	b.Meta.Orchestration = &runstore.OrchestrationInfo{ToolCallsTotal: 3}
	dir := filepath.Join(st.RunsDir(), filepath.FromSlash(b.Meta.ID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(st.SaveMeta(dir, b.Meta), st.SaveEval(dir, runstore.EvalReport{RunID: b.Meta.ID, Passed: true})); err != nil {
		t.Fatal(err)
	}
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"ok":true}`)) }))
	defer cloud.Close()
	for _, tc := range []struct {
		refused bool
		args    []string
	}{{true, []string{b.Meta.ID}}, {false, []string{b.Meta.ID, "--patch", "--orchestration"}}} {
		var submitErr error
		shown := ""
		shown = stdoutOf(t, func() error {
			shown = captureOf(t, &os.Stderr, func() error {
				submitErr = cmdSubmit(append(tc.args, "--cloud", cloud.URL, "--token", "tok"))
				return nil
			})
			return nil
		}) + shown
		if (submitErr != nil) != tc.refused || strings.Contains(shown+fmt.Sprint(submitErr), "secret") || strings.Contains(shown+fmt.Sprint(submitErr), st.Root) {
			t.Errorf("%v: %v, shown %q", tc.args[1:], submitErr, shown)
		}
		if !tc.refused && !strings.Contains(shown, "this run") {
			t.Errorf("%v shows %q", tc.args[1:], shown)
		}
	}
	// A run with a public name keeps its ID.
	if got := runLabel(runstore.RunMeta{ID: "r-wet-lot/20260101-000000_omp_qwen4", Task: "r-wet-lot", Harness: "omp", Model: "qwen4"}); got != "r-wet-lot/20260101-000000_omp_qwen4" {
		t.Errorf("a public run is shown as %s", got)
	}
}

func TestBuildServeOptionsValidRunsOnly(t *testing.T) {
	serveOpts := buildServeOptions(nil, nil, "tok", false, nil, serveAuthConfig{}, nil)
	if !serveOpts.ValidRunsOnly {
		t.Fatalf("public serve mode must set ValidRunsOnly=true, got %+v", serveOpts)
	}
	if serveOpts.EnableLive {
		t.Fatalf("public serve mode must set EnableLive=false, got %+v", serveOpts)
	}

	viewOpts := buildServeOptions(nil, nil, "tok", true, nil, serveAuthConfig{}, nil)
	if viewOpts.ValidRunsOnly {
		t.Fatalf("local view mode must set ValidRunsOnly=false, got %+v", viewOpts)
	}
	if !viewOpts.EnableLive {
		t.Fatalf("local view mode must set EnableLive=true, got %+v", viewOpts)
	}
}

func TestRecomputeMissingOrchestrationAndPatchPreservation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALEX_SESSIONS_DIR", "")
	t.Setenv("ALEX_HOME", "")

	storeRoot := filepath.Join(home, ".realism-bench")
	t.Setenv("REALISM_BENCH_HOME", storeRoot)
	t.Setenv("LMARK_HOME", "")

	store, err := runstore.Open(storeRoot)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	runID, runDir, err := store.NewRunDir("r-rain-window", "alex", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	slug := filepath.Base(runDir)
	sessDir := filepath.Join(home, ".alex", "sessions", "--realism-bench--staging-r-rain-window-"+slug+"-workspace")
	subDir := filepath.Join(sessDir, "alex-050")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "alex-050.jsonl"), []byte(
		`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"task","arguments":{"tasks":[{"id":"a"},{"id":"b"}]}}]}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "a.jsonl"), []byte(
		`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"write","arguments":{}}]}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	meta := runstore.RunMeta{
		ID:           runID,
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		User:         "demo",
		Harness:      "alex",
		Model:        "Qwen/Qwen4-35B-A3B",
		StartedAt:    now.Add(-time.Minute),
		EndedAt:      now,
		WallSeconds:  60,
		Orchestration: &runstore.OrchestrationInfo{
			SuiteID:          "suite-1",
			SuiteConcurrency: 5,
			SuiteWallSeconds: 120,
			Source:           "workspace",
		},
	}
	if err := store.SaveMeta(runDir, meta); err != nil {
		t.Fatal(err)
	}

	bundle, err := store.Load(runID)
	if err != nil {
		t.Fatal(err)
	}
	if !recomputeMissingOrchestration(store, &bundle) {
		t.Fatal("expected recomputeMissingOrchestration to recover alex 0.5.0 orchestration")
	}
	reloaded, err := store.Load(runID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Meta.Orchestration == nil || reloaded.Meta.Orchestration.Source != "alex" ||
		reloaded.Meta.Orchestration.SubagentsSpawned != 2 || reloaded.Meta.Orchestration.MaxParallelSubagents != 2 ||
		reloaded.Meta.Orchestration.SuiteID != "suite-1" || reloaded.Meta.Orchestration.SuiteWallSeconds != 120 {
		t.Fatalf("unexpected recomputed orchestration: %+v", reloaded.Meta.Orchestration)
	}

	// Subsequent call must preserve existing harness orchestration without overwriting.
	reloaded.Meta.Orchestration.SubagentsSpawned = 99
	if err := store.SaveMeta(runDir, reloaded.Meta); err != nil {
		t.Fatal(err)
	}
	reloaded2, _ := store.Load(runID)
	if recomputeMissingOrchestration(store, &reloaded2) {
		t.Fatal("expected recomputeMissingOrchestration to preserve existing harness orchestration")
	}
	if reloaded2.Meta.Orchestration.SubagentsSpawned != 99 {
		t.Fatalf("existing orchestration overwritten: %+v", reloaded2.Meta.Orchestration)
	}

	// cmdSubmit --patch --recipe preserves local Orchestration in meta.json.
	recPath := filepath.Join(t.TempDir(), "recipe.json")
	if err := os.WriteFile(recPath, []byte(`{"id":"r/test","engine":"vLLM","model":"Qwen/Qwen4-35B-A3B"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()
	if err := cmdSubmit([]string{runID, "--patch", "--recipe", recPath, "--cloud", ts.URL, "--token", "tok"}); err != nil {
		t.Fatalf("cmdSubmit --patch --recipe failed: %v", err)
	}
	afterPatch, err := store.Load(runID)
	if err != nil {
		t.Fatal(err)
	}
	if afterPatch.Meta.Orchestration == nil || afterPatch.Meta.Orchestration.SubagentsSpawned != 99 || afterPatch.Meta.Recipe == nil || afterPatch.Meta.Recipe.ID != "r/test" {
		t.Fatalf("cmdSubmit --patch failed to preserve orchestration alongside recipe: %+v", afterPatch.Meta)
	}

	// Standalone v2.0 run with nil Orchestration must backfill with empty SuiteID (never "2.0").
	standaloneID, standaloneDir, err := store.NewRunDir("r-rain-window", "alex", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	standaloneSlug := filepath.Base(standaloneDir)
	standaloneSessDir := filepath.Join(home, ".alex", "sessions", "--realism-bench--staging-r-rain-window-"+standaloneSlug+"-workspace")
	if err := os.MkdirAll(standaloneSessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(standaloneSessDir, "standalone.jsonl"), []byte(
		`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"task","arguments":{"tasks":[{"id":"w1"}]}}]}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMeta(standaloneDir, runstore.RunMeta{
		ID:           standaloneID,
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		User:         "demo",
		Harness:      "alex",
		Model:        "Qwen/Qwen4-35B-A3B",
		StartedAt:    now.Add(-time.Minute),
		EndedAt:      now,
		WallSeconds:  60,
	}); err != nil {
		t.Fatal(err)
	}
	standaloneBundle, err := store.Load(standaloneID)
	if err != nil {
		t.Fatal(err)
	}
	if !recomputeMissingOrchestration(store, &standaloneBundle) {
		t.Fatal("expected recomputeMissingOrchestration to backfill standalone v2.0 run")
	}
	standaloneReloaded, err := store.Load(standaloneID)
	if err != nil {
		t.Fatal(err)
	}
	if standaloneReloaded.Meta.Orchestration == nil || standaloneReloaded.Meta.Orchestration.SuiteID != "" {
		t.Fatalf("standalone run must keep empty SuiteID after backfill, got %+v", standaloneReloaded.Meta.Orchestration)
	}

	// Late backfill preserves existing WorkerModel, VerifierModel, and OrchestratorModel across reload.
	roleID, roleDir, err := store.NewRunDir("r-rain-window", "alex", "anthropic/claude-opus-4-6")
	if err != nil {
		t.Fatal(err)
	}
	roleSlug := filepath.Base(roleDir)
	roleSessDir := filepath.Join(home, ".alex", "sessions", "--realism-bench--staging-r-rain-window-"+roleSlug+"-workspace")
	if err := os.MkdirAll(roleSessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roleSessDir, "late.jsonl"), []byte(
		`{"type":"worker_outcome","task_id":"t1","attempt_id":"a1","status":"failed"}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMeta(roleDir, runstore.RunMeta{
		ID:           roleID,
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		User:         "demo",
		Harness:      "alex",
		Model:        "anthropic/claude-opus-4-6",
		StartedAt:    now.Add(-time.Minute),
		EndedAt:      now,
		WallSeconds:  45,
		Orchestration: &runstore.OrchestrationInfo{
			OrchestratorModel: "anthropic/claude-opus-4-6",
			WorkerModel:       "Qwen/Qwen4-35B-A3B",
			VerifierModel:     "openai/gpt-5.1-codex",
			Source:            "workspace",
		},
	}); err != nil {
		t.Fatal(err)
	}
	roleBundle, err := store.Load(roleID)
	if err != nil {
		t.Fatal(err)
	}
	if !recomputeMissingOrchestration(store, &roleBundle) {
		t.Fatal("expected recomputeMissingOrchestration to backfill late alex outcome")
	}
	roleReloaded, err := store.Load(roleID)
	if err != nil {
		t.Fatal(err)
	}
	o := roleReloaded.Meta.Orchestration
	if o == nil || o.Source != "alex" || o.SubagentsFailed != 1 ||
		o.OrchestratorModel != "anthropic/claude-opus-4-6" ||
		o.WorkerModel != "Qwen/Qwen4-35B-A3B" ||
		o.VerifierModel != "openai/gpt-5.1-codex" {
		t.Fatalf("late backfill altered role provenance or missed failure: %+v", o)
	}
}

func TestRecomputeAndSubmitPatchRejectLongerRunNeighbors(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALEX_SESSIONS_DIR", "")
	t.Setenv("ALEX_HOME", "")

	storeRoot := filepath.Join(home, ".realism-bench")
	t.Setenv("REALISM_BENCH_HOME", storeRoot)
	t.Setenv("LMARK_HOME", "")

	store, err := runstore.Open(storeRoot)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	recPath := filepath.Join(t.TempDir(), "recipe.json")
	if err := os.WriteFile(recPath, []byte(`{"id":"r/test","engine":"API","model":"gpt-5.1-codex"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()

	for _, tc := range []struct {
		name      string
		model     string
		neighbors []string
	}{
		{
			name:      "collision -2 neighbor",
			model:     "family-1.2",
			neighbors: []string{"-2"},
		},
		{
			name:      "longer -max model neighbor",
			model:     "gpt-5.1-codex",
			neighbors: []string{"-max"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID, runDir, err := store.NewRunDir("r-rain-window", "alex", tc.model)
			if err != nil {
				t.Fatal(err)
			}
			normSlug := strings.ReplaceAll(filepath.Base(runDir), ".", "-")
			for _, suf := range tc.neighbors {
				sessDir := filepath.Join(home, ".alex", "sessions", "--realism-bench--staging-r-rain-window-"+normSlug+suf+"-workspace")
				subDir := filepath.Join(sessDir, "neighbor")
				if err := os.MkdirAll(subDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(sessDir, "neighbor.jsonl"), []byte(
					`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"task","arguments":{"tasks":[{"id":"n1"},{"id":"n2"}]}}]}}`+"\n",
				), 0o644); err != nil {
					t.Fatal(err)
				}
				for _, wid := range []string{"n1", "n2"} {
					if err := os.WriteFile(filepath.Join(subDir, wid+".jsonl"), []byte(
						`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"write","arguments":{}}]}}`+"\n",
					), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}

			if err := store.SaveMeta(runDir, runstore.RunMeta{
				ID:           runID,
				Task:         "r-rain-window",
				SuiteVersion: "2.0",
				User:         "demo",
				Harness:      "alex",
				Model:        tc.model,
				StartedAt:    now.Add(-time.Minute),
				EndedAt:      now,
				WallSeconds:  60,
			}); err != nil {
				t.Fatal(err)
			}

			bundle, err := store.Load(runID)
			if err != nil {
				t.Fatal(err)
			}
			if recomputeMissingOrchestration(store, &bundle) {
				t.Fatalf("expected recomputeMissingOrchestration to ignore %s", tc.name)
			}
			if err := cmdSubmit([]string{runID, "--patch", "--recipe", recPath, "--cloud", ts.URL, "--token", "tok"}); err != nil {
				t.Fatalf("cmdSubmit --patch --recipe failed: %v", err)
			}
			reloaded, err := store.Load(runID)
			if err != nil {
				t.Fatal(err)
			}
			if reloaded.Meta.Orchestration != nil {
				t.Fatalf("expected nil Orchestration after reload, got %+v", reloaded.Meta.Orchestration)
			}
		})
	}
}

func TestRecomputeMissingOrchestrationProvenanceAndRecipePatch(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name       string
		initModel  string
		initSource string
		patchModel string
		wantModel  string
		wantSource string
	}{
		{"explicit_equals_public", "primary", "explicit", "", "primary", "explicit"},
		{"fallback_source_then_recipe", "primary", "fallback", "recipe-model", "parsed", "parsed"},
		{"legacy_fallback_then_recipe", "primary", "", "recipe-model", "parsed", "parsed"},
		{"explicit_equals_replacement_recipe", "recipe-model", "explicit", "recipe-model", "recipe-model", "explicit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("LMARK_HOME", root)
			t.Setenv("REALISM_BENCH_HOME", root)
			sessions := t.TempDir()
			t.Setenv("ALEX_SESSIONS_DIR", sessions)

			store, err := runstore.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			id, dir, err := store.NewRunDir("r-rain-window", "alex", "primary")
			if err != nil {
				t.Fatal(err)
			}
			work := filepath.Join(dir, "workspace")
			sessDir := filepath.Join(sessions, strings.ReplaceAll(strings.TrimPrefix(work, "/"), "/", "-"))
			if err := os.MkdirAll(sessDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sessDir, "late.jsonl"), []byte(
				`{"type":"role_config","orchestrator_model":"parsed","worker_model":"parsed-worker","verifier_model":"parsed-verifier"}`+"\n"+
					`{"type":"worker_outcome","task_id":"t1","attempt_id":"a1","status":"failed"}`+"\n",
			), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := store.SaveMeta(dir, runstore.RunMeta{
				ID:           id,
				Task:         "r-rain-window",
				SuiteVersion: "2.0",
				User:         "demo",
				Harness:      "alex",
				Model:        "primary",
				StartedAt:    now.Add(-time.Minute),
				EndedAt:      now,
				WallSeconds:  60,
				Orchestration: &runstore.OrchestrationInfo{
					OrchestratorModel:       tc.initModel,
					OrchestratorModelSource: tc.initSource,
					WorkerModel:             "explicit-worker",
					VerifierModel:           "explicit-verifier",
					Source:                  "workspace",
				},
			}); err != nil {
				t.Fatal(err)
			}
			if tc.patchModel == "" {
				b, err := store.Load(id)
				if err != nil {
					t.Fatal(err)
				}
				if !recomputeMissingOrchestration(store, &b) {
					t.Fatal("expected recomputeMissingOrchestration to backfill")
				}
			} else {
				recPath := filepath.Join(root, "recipe.json")
				if err := os.WriteFile(recPath, []byte(`{"id":"r/test","engine":"vLLM","model":"`+tc.patchModel+`"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = w.Write([]byte(`{"ok":true}`))
				}))
				defer srv.Close()
				if err := cmdSubmit([]string{id, "--patch", "--recipe", recPath, "--cloud", srv.URL, "--token", "tok"}); err != nil {
					t.Fatalf("cmdSubmit --patch --recipe failed: %v", err)
				}
			}
			reloaded, err := store.Load(id)
			if err != nil {
				t.Fatal(err)
			}
			o := reloaded.Meta.Orchestration
			if o == nil || o.Source != "alex" || o.SubagentsFailed != 1 ||
				o.WorkerModel != "explicit-worker" || o.VerifierModel != "explicit-verifier" ||
				o.OrchestratorModel != tc.wantModel || o.OrchestratorModelSource != tc.wantSource {
				t.Fatalf("got %+v, want orchestrator=%q source=%q", o, tc.wantModel, tc.wantSource)
			}
		})
	}
}

func TestCmdSubmitPatchOrchestrationBackfillsClobberedAlexRun(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALEX_SESSIONS_DIR", "")
	t.Setenv("ALEX_HOME", "")
	storeRoot := filepath.Join(home, ".realism-bench")
	t.Setenv("REALISM_BENCH_HOME", storeRoot)
	t.Setenv("LMARK_HOME", "")

	store, err := runstore.Open(storeRoot)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	runID, runDir, err := store.NewRunDir("r-rain-window", "alex", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	slug := filepath.Base(runDir)
	sessDir := filepath.Join(home, ".alex", "sessions", "--realism-bench--staging-r-rain-window-"+slug+"-workspace")
	subDir := filepath.Join(sessDir, "parent")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "parent.jsonl"), []byte(
		`{"type":"run_summary","orchestration":{"subagents_spawned":4,"max_parallel_subagents":4,"parallel_tool_batches":8,"tool_calls_total":81}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "worker.jsonl"), []byte(
		`{"type":"run_summary","orchestration":{"subagents_spawned":0,"max_parallel_subagents":0,"parallel_tool_batches":3,"tool_calls_total":11}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := store.SaveMeta(runDir, runstore.RunMeta{
		ID:           runID,
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		User:         "demo",
		Harness:      "alex",
		Model:        "Qwen/Qwen4-35B-A3B",
		StartedAt:    now.Add(-time.Minute),
		EndedAt:      now,
		WallSeconds:  60,
		Orchestration: &runstore.OrchestrationInfo{
			SuiteID:              "suite-dec12",
			SuiteConcurrency:     5,
			SubagentsSpawned:     0,
			MaxParallelSubagents: 0,
			ParallelToolBatches:  3,
			ToolCallsTotal:       11,
			Source:               "alex",
		},
	}); err != nil {
		t.Fatal(err)
	}

	var gotPath string
	var gotOrch runstore.OrchestrationInfo
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&gotOrch); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()

	if err := cmdSubmit([]string{runID, "--patch", "--orchestration", "--cloud", ts.URL, "--token", "tok"}); err != nil {
		t.Fatalf("cmdSubmit --patch --orchestration failed: %v", err)
	}
	if !strings.HasSuffix(gotPath, "/orchestration") {
		t.Fatalf("expected /orchestration PATCH, got %q", gotPath)
	}
	if gotOrch.SubagentsSpawned != 4 || gotOrch.MaxParallelSubagents != 4 || gotOrch.ParallelToolBatches != 8 || gotOrch.ToolCallsTotal != 81 {
		t.Fatalf("patched orchestration = %+v, want spawned=4 max_par=4 batches=8 calls=81", gotOrch)
	}
	reloaded, err := store.Load(runID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Meta.Orchestration == nil || reloaded.Meta.Orchestration.SubagentsSpawned != 4 || reloaded.Meta.Orchestration.SuiteID != "suite-dec12" {
		t.Fatalf("local meta orchestration not repaired cleanly: %+v", reloaded.Meta.Orchestration)
	}
}

func TestCmdSubmitPatchOrchestrationSanitizesWireAndKeepsLocalIntact(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALEX_SESSIONS_DIR", filepath.Join(home, "empty-sessions"))
	t.Setenv("ALEX_HOME", "")
	storeRoot := filepath.Join(home, ".realism-bench")
	t.Setenv("REALISM_BENCH_HOME", storeRoot)
	t.Setenv("LMARK_HOME", "")

	store, err := runstore.Open(storeRoot)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	runID, runDir, err := store.NewRunDir("r-rain-window", "alex", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMeta(runDir, runstore.RunMeta{
		ID:           runID,
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		User:         "demo",
		Harness:      "alex",
		Model:        "Qwen/Qwen4-35B-A3B",
		StartedAt:    now.Add(-time.Minute),
		EndedAt:      now,
		WallSeconds:  60,
		Orchestration: &runstore.OrchestrationInfo{
			SubagentsSpawned:        4,
			MaxParallelSubagents:    4,
			ParallelToolBatches:     8,
			ToolCallsTotal:          81,
			ModularFilesCreated:     4,
			OrchestratorModel:       "anthropic/claude-opus-4-6",
			OrchestratorModelSource: "parsed",
			WorkerModel:             "/home/synth-worker/models/qwen4-35b",
			Source:                  "alex",
		},
	}); err != nil {
		t.Fatal(err)
	}

	var wireRaw string
	var hits int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		b, _ := io.ReadAll(r.Body)
		wireRaw = string(b)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()

	if err := cmdSubmit([]string{runID, "--patch", "--orchestration", "--cloud", ts.URL, "--token", "tok"}); err != nil {
		t.Fatalf("cmdSubmit --patch --orchestration failed: %v", err)
	}
	if hits != 1 {
		t.Fatalf("expected 1 PATCH request, got %d", hits)
	}
	for _, secret := range []string{"synth-worker", "/home/", "orchestrator_model_source"} {
		if strings.Contains(wireRaw, secret) {
			t.Fatalf("wire PATCH body leaked %q: %s", secret, wireRaw)
		}
	}
	var got runstore.OrchestrationInfo
	if err := json.Unmarshal([]byte(wireRaw), &got); err != nil {
		t.Fatalf("decode wire JSON: %v", err)
	}
	if got.WorkerModel != "local/qwen4-35b" {
		t.Fatalf("wire WorkerModel = %q, want local/qwen4-35b", got.WorkerModel)
	}
	// Local meta.json must stay completely intact.
	reloaded, err := store.Load(runID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Meta.Orchestration == nil || reloaded.Meta.Orchestration.WorkerModel != "/home/synth-worker/models/qwen4-35b" {
		t.Fatalf("local meta WorkerModel was mutated: %+v", reloaded.Meta.Orchestration)
	}

	// Unrepresentable nonempty private role must fail before upload.
	badID, badDir, err := store.NewRunDir("r-rain-window", "alex", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMeta(badDir, runstore.RunMeta{
		ID:           badID,
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		User:         "demo",
		Harness:      "alex",
		Model:        "Qwen/Qwen4-35B-A3B",
		StartedAt:    now.Add(-time.Minute),
		EndedAt:      now,
		WallSeconds:  60,
		Orchestration: &runstore.OrchestrationInfo{
			SubagentsSpawned: 4,
			WorkerModel:      "/opt/private-bin/secret",
			Source:           "alex",
		},
	}); err != nil {
		t.Fatal(err)
	}
	hits = 0
	if err := cmdSubmit([]string{badID, "--patch", "--orchestration", "--cloud", ts.URL, "--token", "tok"}); err == nil {
		t.Fatal("expected error for unrepresentable private role model")
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP requests on unrepresentable role, got %d", hits)
	}
}

func TestForcedRecollectionPreservesHistoricalMeasurementsAndSkipsHeaderOnlyLogs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ALEX_SESSIONS_DIR", "")
	t.Setenv("ALEX_HOME", "")
	storeRoot := filepath.Join(home, ".realism-bench")
	t.Setenv("REALISM_BENCH_HOME", storeRoot)
	t.Setenv("LMARK_HOME", "")

	store, err := runstore.Open(storeRoot)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()

	// (a) 4 modular files + parsed orchestrator distinct from public model + missing workspace/src
	// + counts-only Alex summary (4 workers, 4 parallel, 8 batches, 81 calls)
	// -> preserves ModularFiles=4, preserves parsed orchestrator, yields score_orch=600 in reloaded record & PATCH.
	runID, runDir, err := store.NewRunDir("r-rain-window", "alex", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	slug := filepath.Base(runDir)
	sessDir := filepath.Join(home, ".alex", "sessions", "--realism-bench--staging-r-rain-window-"+slug+"-workspace")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "counts-only.jsonl"), []byte(
		`{"type":"run_summary","orchestration":{"subagents_spawned":4,"max_parallel_subagents":4,"parallel_tool_batches":8,"tool_calls_total":81}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	// Notice: no workspace/src directory exists under runDir!
	if err := store.SaveMeta(runDir, runstore.RunMeta{
		ID:           runID,
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		User:         "demo",
		Harness:      "alex",
		Model:        "Qwen/Qwen4-35B-A3B",
		StartedAt:    now.Add(-time.Minute),
		EndedAt:      now,
		WallSeconds:  60,
		Orchestration: &runstore.OrchestrationInfo{
			SuiteID:                 "suite-hist",
			SubagentsSpawned:        0,
			MaxParallelSubagents:    0,
			ParallelToolBatches:     3,
			ToolCallsTotal:          11,
			ModularFilesCreated:     4,
			OrchestratorModel:       "anthropic/claude-opus-4-6",
			OrchestratorModelSource: "parsed",
			WorkerModel:             "Qwen/Qwen4-35B-A3B",
			Source:                  "alex",
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Capture PATCH on a real Realism-Bench server so we verify actual score_orch == 600 too.
	cloudStore, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true
	cloudRunID, cloudRunDir, err := cloudStore.NewRunDir("r-rain-window", "alex", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	if err := cloudStore.SaveMeta(cloudRunDir, runstore.RunMeta{
		ID:           cloudRunID,
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		User:         "demo",
		Harness:      "alex",
		Model:        "Qwen/Qwen4-35B-A3B",
		StartedAt:    now.Add(-time.Minute),
		EndedAt:      now,
		WallSeconds:  60,
		Orchestration: &runstore.OrchestrationInfo{
			ModularFilesCreated: 4,
			ParallelToolBatches: 3,
			Source:              "alex",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := cloudStore.SaveEval(cloudRunDir, runstore.EvalReport{
		RunID:    cloudRunID,
		Passed:   true,
		AvgFPS:   60,
		Realtime: &rt,
	}); err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: cloudStore, AllowSubmit: true, SubmitToken: "tok"})
	defer srv.Close()

	var capturedPatch runstore.OrchestrationInfo
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/orchestration") {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &capturedPatch)
			r.Body = io.NopCloser(strings.NewReader(string(raw)))
		}
		srv.Handler().ServeHTTP(w, r)
	}))
	defer ts.Close()

	if err := cmdSubmit([]string{runID, "--patch", "--orchestration", "--cloud-run", cloudRunID, "--cloud", ts.URL, "--token", "tok"}); err != nil {
		t.Fatalf("cmdSubmit --patch --orchestration failed: %v", err)
	}

	reloaded, err := store.Load(runID)
	if err != nil {
		t.Fatal(err)
	}
	o := reloaded.Meta.Orchestration
	if o == nil || o.SubagentsSpawned != 4 || o.MaxParallelSubagents != 4 ||
		o.ParallelToolBatches != 8 || o.ToolCallsTotal != 81 ||
		o.ModularFilesCreated != 4 ||
		o.OrchestratorModel != "anthropic/claude-opus-4-6" ||
		o.OrchestratorModelSource != "parsed" ||
		o.WorkerModel != "Qwen/Qwen4-35B-A3B" {
		t.Fatalf("reloaded local orchestration lost historical data: %+v", o)
	}
	if capturedPatch.ModularFilesCreated != 4 || capturedPatch.SubagentsSpawned != 4 ||
		capturedPatch.MaxParallelSubagents != 4 || capturedPatch.ParallelToolBatches != 8 ||
		capturedPatch.OrchestratorModel != "anthropic/claude-opus-4-6" {
		t.Fatalf("captured PATCH lost historical data: %+v", capturedPatch)
	}
	detailResp, err := http.Get(ts.URL + "/api/v1/runs/" + cloudRunID)
	if err != nil {
		t.Fatal(err)
	}
	defer detailResp.Body.Close()
	var detail struct {
		Meta struct {
			Orchestration *runstore.OrchestrationInfo `json:"orchestration"`
		} `json:"meta"`
		Score struct {
			Orch int `json:"orch"`
		} `json:"score"`
	}
	if err := json.NewDecoder(detailResp.Body).Decode(&detail); err != nil {
		t.Fatal(err)
	}
	if detail.Score.Orch != 0 {
		t.Fatalf("server score_orch = %d, want 0 under RFC v2.2", detail.Score.Orch)
	}
	if detail.Meta.Orchestration == nil ||
		detail.Meta.Orchestration.SubagentsSpawned != 4 ||
		detail.Meta.Orchestration.MaxParallelSubagents != 4 ||
		detail.Meta.Orchestration.ParallelToolBatches != 8 ||
		detail.Meta.Orchestration.ModularFilesCreated != 4 {
		t.Fatalf("server orchestration telemetry not persisted: %+v", detail.Meta.Orchestration)
	}

	// (b) Header-only session log + existing saved SubagentsSpawned=2 & worker model
	// -> preserves SubagentsSpawned=2 and worker model without zeroing.
	hdrID, hdrDir, err := store.NewRunDir("r-rain-window", "alex", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	hdrSlug := filepath.Base(hdrDir)
	hdrSessDir := filepath.Join(home, ".alex", "sessions", "--realism-bench--staging-r-rain-window-"+hdrSlug+"-workspace")
	if err := os.MkdirAll(hdrSessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hdrSessDir, "header-only.jsonl"), []byte(
		`{"type":"session","id":"sess-hdr","cwd":"/tmp/work"}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMeta(hdrDir, runstore.RunMeta{
		ID:           hdrID,
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		User:         "demo",
		Harness:      "alex",
		Model:        "Qwen/Qwen4-35B-A3B",
		StartedAt:    now.Add(-time.Minute),
		EndedAt:      now,
		WallSeconds:  60,
		Orchestration: &runstore.OrchestrationInfo{
			SubagentsSpawned:     2,
			MaxParallelSubagents: 2,
			WorkerModel:          "Qwen/Qwen4-35B-A3B",
			Source:               "alex",
		},
	}); err != nil {
		t.Fatal(err)
	}
	hdrBundle, err := store.Load(hdrID)
	if err != nil {
		t.Fatal(err)
	}
	if recomputeOrchestrationWithPublic(store, &hdrBundle, hdrBundle.Meta.PublicModel(), true) {
		t.Fatalf("expected header-only session log NOT to overwrite existing orchestration: %+v", hdrBundle.Meta.Orchestration)
	}
	hdrReloaded, err := store.Load(hdrID)
	if err != nil {
		t.Fatal(err)
	}
	if hdrReloaded.Meta.Orchestration == nil || hdrReloaded.Meta.Orchestration.SubagentsSpawned != 2 ||
		hdrReloaded.Meta.Orchestration.MaxParallelSubagents != 2 ||
		hdrReloaded.Meta.Orchestration.WorkerModel != "Qwen/Qwen4-35B-A3B" {
		t.Fatalf("header-only log clobbered existing orchestration: %+v", hdrReloaded.Meta.Orchestration)
	}
}
