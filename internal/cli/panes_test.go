package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"automagik.si/lmark/internal/runstore"
)

func TestBuildPaneJobsAndQuoting(t *testing.T) {
	scenes := []string{"r-rain-window", "r-glass-counter", "r-wet-lot", "dusk-regatta", "last-call"}
	jobs := BuildPaneJobs(scenes, SuitePaneOpts{
		Harness:  "claude",
		Model:    "model-alpha",
		Effort:   "high",
		User:     "demo",
		Yolo:     true,
		Headless: true,
	})
	if len(jobs) != 5 {
		t.Fatalf("expected 5 pane jobs, got %d", len(jobs))
	}
	wantLabels := []string{"R1", "R2", "R3", "C1", "C2"}
	for i, j := range jobs {
		if j.Label != wantLabels[i] {
			t.Fatalf("job[%d] label=%q want %q", i, j.Label, wantLabels[i])
		}
		cmd := buildPaneShellCommand("/usr/local/bin/realism-bench", j, "/tmp/suite-test")
		for _, want := range []string{"REALISM_BENCH_SUITE_DIR='/tmp/suite-test'", "'run'", "'" + scenes[i] + "'", "'--harness'", "'claude'", "'--model'", "'model-alpha'", "'--headless'"} {
			if !strings.Contains(cmd, want) {
				t.Fatalf("pane command missing %s: %s", want, cmd)
			}
		}
	}

	// Verify single-quote escaping safety
	quoted := shellQuote("foo'bar baz")
	if quoted != `'foo'"'"'bar baz'` {
		t.Fatalf("unexpected shellQuote output: %s", quoted)
	}
}

func TestSplitPositionalAndFlagsDoesNotStealFlagValues(t *testing.T) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	all := fs.Bool("all", false, "")
	harness := fs.String("harness", "", "")
	model := fs.String("model", "", "")

	pos, fl := splitPositionalAndFlags(fs, []string{"--all", "--harness", "claude", "--model", "model-alpha"})
	if len(pos) != 0 {
		t.Fatalf("expected 0 positional args, got %v", pos)
	}
	if err := fs.Parse(fl); err != nil {
		t.Fatal(err)
	}
	if !*all || *harness != "claude" || *model != "model-alpha" {
		t.Fatalf("parsed wrong values: all=%v harness=%q model=%q", *all, *harness, *model)
	}

	// Also works when positional arg appears between flags
	fs2 := flag.NewFlagSet("run", flag.ContinueOnError)
	h2 := fs2.String("harness", "", "")
	pos2, fl2 := splitPositionalAndFlags(fs2, []string{"--harness", "codex", "r-glass-counter"})
	if err := fs2.Parse(fl2); err != nil {
		t.Fatal(err)
	}
	if len(pos2) != 1 || pos2[0] != "r-glass-counter" || *h2 != "codex" {
		t.Fatalf("unexpected mixed parse: pos=%v harness=%q", pos2, *h2)
	}
}

func TestBuildPaneJobsSuiteV2AndParallelFlags(t *testing.T) {
	scenes := []string{"r-rain-window", "last-call"}
	jobs := BuildPaneJobs(scenes, SuitePaneOpts{
		SuiteVersion: "2.0",
		SuiteID:      "suite-test-01",
		Concurrency:  5,
		Harness:      "omp",
		Profile:      "local-swarm",
		Model:        "qwen4-35b",
		Headless:     true,
		IsLocal:      true,
		VLLMMetrics:  "http://127.0.0.1:18000/metrics",
	})
	if len(jobs) != 2 {
		t.Fatalf("expected 2 jobs, got %d", len(jobs))
	}
	cmd := buildPaneShellCommand("/usr/local/bin/realism-bench", jobs[0], "/tmp/s")
	for _, want := range []string{
		"'--suite'", "'2.0'",
		"'--suite-id'", "'suite-test-01'",
		"'--suite-concurrency'", "'5'",
		"'--profile'", "'local-swarm'",
		"'--local'",
		"'--metrics-url'", "'http://127.0.0.1:18000/metrics'",
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("expected %s in cmd: %s", want, cmd)
		}
	}
}

// TestParallelSuiteCLIHelper is invoked in a subprocess by TestRunHeadlessParallelSuiteLocalityAndBackfill
// to execute real `cli.Run` child workers with isolated environment variables.
func TestParallelSuiteCLIHelper(t *testing.T) {
	if os.Getenv("LMARK_TEST_PARALLEL_HELPER") != "1" {
		return
	}
	sep := -1
	for i, arg := range os.Args {
		if arg == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep+1 >= len(os.Args) {
		t.Fatalf("helper missing -- args: %v", os.Args)
	}
	childArgs := os.Args[sep+1:]
	if len(childArgs) == 0 || childArgs[0] != "run" {
		t.Fatalf("unexpected child args: %v", childArgs)
	}
	if err := cmdRun(context.Background(), childArgs[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "helper cmdRun failed: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestRunHeadlessParallelSuiteLocalityAndBackfill(t *testing.T) {
	clearSuiteEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME", "QWEN_RUNTIME_DIR", "QWEN_AUTH_TYPE",
			"OPENAI_BASE_URL", "OPENAI_MODEL", "QWEN_MODEL",
			"REALISM_BENCH_POWER_CMD", "REALISM_BENCH_METRICS_URL",
			"REALISM_BENCH_VLLM_METRICS", "REALISM_BENCH_SUITE_DIR",
			"REALISM_BENCH_SKIP_POWER", "REALISM_BENCH_SKIP_METRICS",
			"REALISM_BENCH_SUITE_METRICS_URL", "LMARK_VLLM_METRICS", "REALISM_VLLM_METRICS",
			"REALISM_BENCH_ACTIVE_RUN", "REALISM_BENCH_RUN_ID", "LMARK_RUN_ID",
		} {
			t.Setenv(k, "")
		}
	}

	makeTaskDir := func(t *testing.T, sceneID, wsSettingsJSON string) string {
		t.Helper()
		tasksRoot := t.TempDir()
		sceneDir := filepath.Join(tasksRoot, sceneID)
		starterDir := filepath.Join(sceneDir, "starter")
		if err := os.MkdirAll(starterDir, 0o755); err != nil {
			t.Fatal(err)
		}
		taskJSON := fmt.Sprintf(`{"id":%q,"title":"Test Scene","starter_dir":"starter"}`, sceneID)
		if err := os.WriteFile(filepath.Join(sceneDir, "task.json"), []byte(taskJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sceneDir, "PROMPT.md"), []byte("build a scene\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if wsSettingsJSON != "" {
			qwenDir := filepath.Join(starterDir, ".qwen")
			if err := os.MkdirAll(qwenDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qwenDir, "settings.json"), []byte(wsSettingsJSON), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return tasksRoot
	}

	installChildHelper := func(t *testing.T) *[][]string {
		t.Helper()
		var mu sync.Mutex
		var captured [][]string
		orig := runParallelChild
		runParallelChild = func(ctx context.Context, exe string, args, env []string, logFile *os.File) error {
			mu.Lock()
			captured = append(captured, append([]string(nil), args...))
			mu.Unlock()
			helperArgs := append([]string{"-test.run=^TestParallelSuiteCLIHelper$", "--"}, args...)
			cmd := exec.CommandContext(ctx, exe, helperArgs...)
			cmd.Env = append(env, "LMARK_TEST_PARALLEL_HELPER=1")
			if logFile != nil {
				cmd.Stdout = logFile
				cmd.Stderr = logFile
			}
			return cmd.Run()
		}
		t.Cleanup(func() { runParallelChild = orig })
		return &captured
	}

	t.Run("explicit --watts 200 with remote Qwen endpoint preserves --local, local/weights, and energy/usage", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		settingsJSON := `{
  "modelProviders": {
    "openai": [
      {"id": "station/weights", "baseUrl": "https://api.example.com/v1"}
    ]
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(settingsJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		tasksRoot := makeTaskDir(t, "test-scene-watts", "")

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)

		captured := installChildHelper(t)

		err := RunHeadlessParallelSuite(context.Background(), []string{"test-scene-watts"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-explicit-watts",
			Concurrency:  1,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
			Watts:        200,
		})
		if err != nil {
			t.Fatalf("RunHeadlessParallelSuite: %v", err)
		}

		if len(*captured) != 1 {
			t.Fatalf("expected 1 child invocation, got %d", len(*captured))
		}
		if !slices.Contains((*captured)[0], "--local") {
			t.Fatalf("expected child args to include --local when parent has --watts 200, got %v", (*captured)[0])
		}

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		bundles, err := store.List("test-scene-watts")
		if err != nil || len(bundles) != 1 {
			t.Fatalf("store.List = (%d bundles, err=%v), want 1", len(bundles), err)
		}
		meta := bundles[0].Meta
		if meta.Model != "local/weights" {
			t.Fatalf("meta.Model = %q, want local/weights", meta.Model)
		}
		if !strings.Contains(meta.ID, "_qwen_local-weights") || strings.Contains(meta.ID, "station") {
			t.Fatalf("meta.ID = %q, want local run ID containing _qwen_local-weights without station", meta.ID)
		}
		if !meta.IsLocal {
			t.Fatalf("expected meta.IsLocal=true, got false")
		}
		if meta.Energy == nil || meta.Energy.EnergyWh <= 0 || meta.Energy.AvgWatts != 200 {
			t.Fatalf("expected backfilled local EnergyInfo (EnergyWh>0, AvgWatts=200), got %+v", meta.Energy)
		}
		if meta.Usage == nil || !meta.Usage.IsLocal {
			t.Fatalf("expected local UsageInfo (IsLocal=true), got %+v", meta.Usage)
		}
	})

	t.Run("without explicit local flags, remote child is not promoted or backfilled with inferred local parent telemetry", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}

		var scrapes atomic.Int64
		metricsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := scrapes.Add(1)
			fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", n*1000, n*250)
		}))
		defer metricsSrv.Close()

		// Global user settings point to local inference server (parent infers isLocal=true + /metrics),
		// while trusted starter workspace .qwen/settings.json overrides endpoint to remote!
		userSettings := fmt.Sprintf(`{
  "modelProviders": {
    "openai": [
      {"id": "station/weights", "baseUrl": %q}
    ]
  }
}`, metricsSrv.URL+"/v1")
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userSettings), 0o644); err != nil {
			t.Fatal(err)
		}
		wsSettings := `{
  "modelProviders": {
    "openai": [
      {"id": "station/weights", "baseUrl": "https://api.example.com/v1"}
    ]
  }
}`
		tasksRoot := makeTaskDir(t, "test-scene-remote", wsSettings)

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)

		captured := installChildHelper(t)

		err := RunHeadlessParallelSuite(context.Background(), []string{"test-scene-remote"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-inferred-local-remote-child",
			Concurrency:  1,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
		})
		if err != nil {
			t.Fatalf("RunHeadlessParallelSuite: %v", err)
		}

		if len(*captured) != 1 {
			t.Fatalf("expected 1 child invocation, got %d", len(*captured))
		}
		if slices.Contains((*captured)[0], "--local") {
			t.Fatalf("inferred non-explicit local must NOT promote --local into child args: %v", (*captured)[0])
		}
		if scrapes.Load() < 2 {
			t.Fatalf("expected parent to scrape local /metrics before & after (>=2 scrapes), got %d", scrapes.Load())
		}

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		bundles, err := store.List("test-scene-remote")
		if err != nil || len(bundles) != 1 {
			t.Fatalf("store.List = (%d bundles, err=%v), want 1", len(bundles), err)
		}
		meta := bundles[0].Meta
		if meta.EndpointLocality != "remote" || meta.IsLocal {
			t.Fatalf("expected remote child meta (EndpointLocality=remote, IsLocal=false), got (%q, %v)", meta.EndpointLocality, meta.IsLocal)
		}
		if meta.Energy != nil {
			t.Fatalf("remote child must NOT be backfilled with parent energy, got %+v", meta.Energy)
		}
		if meta.Usage != nil && (meta.Usage.IsLocal || meta.Usage.InputTokens > 0 || meta.Usage.OutputTokens > 0 || meta.Usage.TotalTokens > 0) {
			t.Fatalf("remote child must NOT be backfilled with local parent /metrics usage, got %+v", meta.Usage)
		}

		// Finding 5: read back suite.json and verify remote-only suite does NOT report
		// unrelated local /metrics generation tokens (250) or local rig energy.
		suiteRaw, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-inferred-local-remote-child", "suite.json"))
		if err != nil {
			t.Fatalf("read suite.json: %v", err)
		}
		var suiteRep SuiteRunReport
		if err := json.Unmarshal(suiteRaw, &suiteRep); err != nil {
			t.Fatalf("unmarshal suite.json: %v", err)
		}
		if suiteRep.AggregateGenTokens != 0 {
			t.Fatalf("remote-only suite.json AggregateGenTokens = %d, want 0 (must not leak local /metrics delta)", suiteRep.AggregateGenTokens)
		}
		if suiteRep.AggregateTokPerSec != 0 {
			t.Fatalf("remote-only suite.json AggregateTokPerSec = %v, want 0", suiteRep.AggregateTokPerSec)
		}
		if suiteRep.TotalEnergyWh != 0 || suiteRep.AvgWatts != 0 || suiteRep.PeakWatts != 0 || suiteRep.EnergySource != "" {
			t.Fatalf("remote-only suite.json must not report local rig energy, got Wh=%v avg=%v peak=%v src=%q",
				suiteRep.TotalEnergyWh, suiteRep.AvgWatts, suiteRep.PeakWatts, suiteRep.EnergySource)
		}
	})

	t.Run("all-local suite reports local metrics delta and rig energy in suite.json", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}

		var scrapes atomic.Int64
		metricsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := scrapes.Add(1)
			fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", n*1000, n*250)
		}))
		defer metricsSrv.Close()

		userSettings := fmt.Sprintf(`{
  "modelProviders": {
    "openai": [
      {"id": "station/weights", "baseUrl": %q}
    ]
  }
}`, metricsSrv.URL+"/v1")
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userSettings), 0o644); err != nil {
			t.Fatal(err)
		}
		tasksRoot := makeTaskDir(t, "test-scene-local", "")

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		err := RunHeadlessParallelSuite(context.Background(), []string{"test-scene-local"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-all-local-metrics",
			Concurrency:  1,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
			Watts:        200,
			VLLMMetrics:  metricsSrv.URL + "/metrics",
		})
		if err != nil {
			t.Fatalf("RunHeadlessParallelSuite: %v", err)
		}

		suiteRaw, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-all-local-metrics", "suite.json"))
		if err != nil {
			t.Fatalf("read suite.json: %v", err)
		}
		var suiteRep SuiteRunReport
		if err := json.Unmarshal(suiteRaw, &suiteRep); err != nil {
			t.Fatalf("unmarshal suite.json: %v", err)
		}
		if suiteRep.AggregateGenTokens != 250 {
			t.Fatalf("all-local suite.json AggregateGenTokens = %d, want 250", suiteRep.AggregateGenTokens)
		}
		if suiteRep.AggregateTokPerSec <= 0 {
			t.Fatalf("all-local suite.json AggregateTokPerSec = %v, want > 0", suiteRep.AggregateTokPerSec)
		}
		if suiteRep.TotalEnergyWh <= 0 || suiteRep.AvgWatts != 200 || suiteRep.EnergySource == "" {
			t.Fatalf("all-local suite.json energy = (Wh=%v, avg=%v, src=%q), want >0 / 200 / non-empty",
				suiteRep.TotalEnergyWh, suiteRep.AvgWatts, suiteRep.EnergySource)
		}
	})

	t.Run("mixed local and remote suite attributes local metrics solely to local child without remote dilution", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}

		var scrapes atomic.Int64
		metricsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := scrapes.Add(1)
			fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", n*1000, n*250)
		}))
		defer metricsSrv.Close()

		userSettings := fmt.Sprintf(`{
  "modelProviders": {
    "openai": [
      {"id": "station/weights", "baseUrl": %q}
    ]
  }
}`, metricsSrv.URL+"/v1")
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userSettings), 0o644); err != nil {
			t.Fatal(err)
		}

		// Create two scenes in one tasksRoot: scene-local (inherits local user settings)
		// and scene-remote (workspace .qwen/settings.json overrides endpoint to remote).
		tasksRoot := t.TempDir()
		addScene := func(sceneID, wsSettingsJSON string) {
			sceneDir := filepath.Join(tasksRoot, sceneID)
			starterDir := filepath.Join(sceneDir, "starter")
			if err := os.MkdirAll(starterDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sceneDir, "task.json"), []byte(fmt.Sprintf(`{"id":%q,"title":%q,"starter_dir":"starter"}`, sceneID, sceneID)), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sceneDir, "PROMPT.md"), []byte("build a scene\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if wsSettingsJSON != "" {
				qwenDir := filepath.Join(starterDir, ".qwen")
				if err := os.MkdirAll(qwenDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(qwenDir, "settings.json"), []byte(wsSettingsJSON), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		addScene("scene-local", "")
		addScene("scene-remote", `{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"https://api.example.com/v1"}]}}`)

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		err := RunHeadlessParallelSuite(context.Background(), []string{"scene-local", "scene-remote"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-mixed-local-remote",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
		})
		if err != nil {
			t.Fatalf("RunHeadlessParallelSuite: %v", err)
		}

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		localBundles, err := store.List("scene-local")
		if err != nil || len(localBundles) != 1 {
			t.Fatalf("scene-local bundles = (%d, %v), want 1", len(localBundles), err)
		}
		remoteBundles, err := store.List("scene-remote")
		if err != nil || len(remoteBundles) != 1 {
			t.Fatalf("scene-remote bundles = (%d, %v), want 1", len(remoteBundles), err)
		}

		// Local child must receive 100% of the local /metrics delta (1000 prompt, 250 gen), NOT diluted by remote child!
		lm := localBundles[0].Meta
		if !lm.EffectiveIsLocal() {
			t.Fatalf("expected scene-local to be local, got %+v", lm)
		}
		if lm.Usage == nil || lm.Usage.InputTokens != 1000 || lm.Usage.OutputTokens != 250 {
			t.Fatalf("mixed suite local child should get full share (1000/250), got %+v", lm.Usage)
		}

		// Remote child must NOT receive local backfill.
		rm := remoteBundles[0].Meta
		if rm.EffectiveIsLocal() {
			t.Fatalf("expected scene-remote to be remote, got %+v", rm)
		}
		if rm.Energy != nil || (rm.Usage != nil && (rm.Usage.InputTokens > 0 || rm.Usage.OutputTokens > 0)) {
			t.Fatalf("mixed suite remote child must not receive local backfill: energy=%+v usage=%+v", rm.Energy, rm.Usage)
		}

		// suite.json reports the 250 local delta tokens.
		suiteRaw, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-mixed-local-remote", "suite.json"))
		if err != nil {
			t.Fatalf("read suite.json: %v", err)
		}
		var suiteRep SuiteRunReport
		if err := json.Unmarshal(suiteRaw, &suiteRep); err != nil {
			t.Fatalf("unmarshal suite.json: %v", err)
		}
		if suiteRep.AggregateGenTokens != 250 {
			t.Fatalf("mixed suite.json AggregateGenTokens = %d, want 250", suiteRep.AggregateGenTokens)
		}
	})

	t.Run("computeSuiteAggregateTelemetry handles remote-only, all-local, matched, unmatched-local, and mixed suites", func(t *testing.T) {
		energy := &runstore.EnergyInfo{EnergyWh: 12.5, AvgWatts: 180, PeakWatts: 210, Source: "manual"}

		// Remote-only: ignores deltaGen and suiteEnergy, uses remoteHarnessOutTokens only.
		gen, tokS, repE := computeSuiteAggregateTelemetry(0, 0, 250, 0, 0, 90, 10.0, energy)
		if gen != 90 || tokS != 9.0 || repE != nil {
			t.Fatalf("remote-only got (%d, %v, %+v), want (90, 9.0, nil)", gen, tokS, repE)
		}
		gen, tokS, repE = computeSuiteAggregateTelemetry(0, 0, 250, 0, 0, 0, 10.0, energy)
		if gen != 0 || tokS != 0 || repE != nil {
			t.Fatalf("remote-only zero tokens got (%d, %v, %+v), want (0, 0, nil)", gen, tokS, repE)
		}

		// Local child on DIFFERENT counter (localCount=1, matchedCount=0): excludes parent deltaGen (250), keeps unmatchedLocalOutTokens!
		gen, tokS, repE = computeSuiteAggregateTelemetry(1, 0, 250, 0, 0, 0, 10.0, energy)
		if gen != 0 || tokS != 0 || repE != energy {
			t.Fatalf("unmatched-local zero got (%d, %v, %+v), want (0, 0, energy)", gen, tokS, repE)
		}
		gen, tokS, repE = computeSuiteAggregateTelemetry(1, 0, 250, 0, 80, 40, 10.0, energy)
		if gen != 120 || tokS != 12.0 || repE != energy {
			t.Fatalf("unmatched-local+remote got (%d, %v, %+v), want (120, 12.0, energy)", gen, tokS, repE)
		}

		// All-local matched: prefers deltaGen when > 0, falls back to matchedHarnessOutTokens when 0, preserves energy.
		gen, tokS, repE = computeSuiteAggregateTelemetry(2, 2, 500, 300, 0, 0, 10.0, energy)
		if gen != 500 || tokS != 50.0 || repE != energy {
			t.Fatalf("all-local deltaGen got (%d, %v, %+v), want (500, 50.0, energy)", gen, tokS, repE)
		}
		gen, tokS, repE = computeSuiteAggregateTelemetry(2, 2, 0, 300, 0, 0, 10.0, energy)
		if gen != 300 || tokS != 30.0 || repE != energy {
			t.Fatalf("all-local fallback got (%d, %v, %+v), want (300, 30.0, energy)", gen, tokS, repE)
		}

		// Mixed: matchedGen + unmatchedLocalOutTokens + remoteHarnessOutTokens, preserves energy.
		gen, tokS, repE = computeSuiteAggregateTelemetry(2, 1, 250, 100, 80, 400, 10.0, energy)
		if gen != 730 || tokS != 73.0 || repE != energy {
			t.Fatalf("mixed matched+unmatched+remote got (%d, %v, %+v), want (730, 73.0, energy)", gen, tokS, repE)
		}
		gen, tokS, repE = computeSuiteAggregateTelemetry(1, 1, 0, 100, 0, 400, 10.0, energy)
		if gen != 500 || tokS != 50.0 || repE != energy {
			t.Fatalf("mixed local+remote fallback got (%d, %v, %+v), want (500, 50.0, energy)", gen, tokS, repE)
		}
	})

	t.Run("backfillParallelSuiteBundle skips remote/unmatched tokens and copies zero-wall OutputTokens to scene summary", func(t *testing.T) {
		suiteEnergy := &runstore.EnergyInfo{
			EnergyWh:       50.0,
			AvgWatts:       200.0,
			PeakWatts:      220.0,
			Samples:        4,
			KWhRateUSD:     0.15,
			ElectricityUSD: 0.0075,
			Source:         "manual",
		}

		// Remote child with !explicitLocal: NO energy or metrics attached.
		remoteMeta := runstore.RunMeta{
			ID:               "test/1_qwen_remote",
			Model:            "station/weights",
			IsLocal:          false,
			EndpointLocality: "remote",
			WallSeconds:      10.0,
		}
		remoteRes := &paneResultSummary{Scene: "test", RunID: remoteMeta.ID}
		backfillParallelSuiteBundle(&remoteMeta, remoteRes, "s1", 2, 10.0, false, false, suiteEnergy, 25000, 500, 200)
		if remoteMeta.Energy != nil || remoteRes.EnergyWh != 0 {
			t.Fatalf("expected no energy backfilled on remote child, got meta=%+v res=%+v", remoteMeta.Energy, remoteRes)
		}
		if remoteMeta.Usage != nil {
			t.Fatalf("expected no usage backfilled on remote child, got %+v", remoteMeta.Usage)
		}

		// Explicit local flag + metricsMatched: energy, electricity cost, and metrics ARE backfilled.
		explicitMeta := runstore.RunMeta{
			ID:               "test/2_qwen_local-weights",
			Model:            "local/weights",
			IsLocal:          true,
			EndpointLocality: "local",
			WallSeconds:      10.0,
		}
		explicitRes := &paneResultSummary{Scene: "test", RunID: explicitMeta.ID}
		backfillParallelSuiteBundle(&explicitMeta, explicitRes, "s1", 2, 10.0, true, true, suiteEnergy, 25000, 500, 200)
		if explicitMeta.Energy == nil || explicitMeta.Energy.EnergyWh != 25.0 {
			t.Fatalf("expected 25.0 Wh backfilled, got %+v", explicitMeta.Energy)
		}
		if explicitMeta.Usage == nil || !explicitMeta.Usage.IsLocal || explicitMeta.Usage.CostSource != "electricity" || explicitMeta.Usage.CostUSD <= 0 {
			t.Fatalf("expected local usage with electricity cost, got %+v", explicitMeta.Usage)
		}
		if explicitMeta.Usage.InputTokens != 500 || explicitMeta.Usage.OutputTokens != 200 || explicitMeta.Usage.TotalTokens != 700 {
			t.Fatalf("expected apportioned metrics tokens (500/200/700), got %+v", explicitMeta.Usage)
		}
		if explicitRes.OutputTokens != 200 || explicitRes.EffectiveTokPerSec != 20.0 {
			t.Fatalf("expected summary OutputTokens=200 EffectiveTokPerSec=20.0, got %+v", explicitRes)
		}

		// Zero-wall-time local child: OutputTokens MUST be copied to summary even when WallSeconds==0 (EffectiveTokPerSec stays 0).
		zeroWallMeta := runstore.RunMeta{
			ID:               "test/3_qwen_local-zero",
			Model:            "local/weights",
			IsLocal:          true,
			EndpointLocality: "local",
			WallSeconds:      0.0,
		}
		zeroWallRes := &paneResultSummary{Scene: "test-zero", RunID: zeroWallMeta.ID}
		backfillParallelSuiteBundle(&zeroWallMeta, zeroWallRes, "s1", 1, 0.2, false, true, nil, 0, 1000, 250)
		if zeroWallMeta.Usage == nil || zeroWallMeta.Usage.OutputTokens != 250 {
			t.Fatalf("expected zero-wall meta OutputTokens=250, got %+v", zeroWallMeta.Usage)
		}
		if zeroWallRes.OutputTokens != 250 || zeroWallRes.EffectiveTokPerSec != 0 {
			t.Fatalf("expected zero-wall summary OutputTokens=250 and EffectiveTokPerSec=0, got %+v", zeroWallRes)
		}
	})

	t.Run("Fix7 Finding 2 unit: single-denominator shares and largest-remainder apportionment", func(t *testing.T) {
		// Mixed 0.0s + 0.6s -> shares [0.0, 1.0] -> exact [0, 250] tokens and [0, 23] mWh (0.000 + 0.023 = 0.023 Wh).
		mixedShares := computeApportionmentShares([]float64{0.0, 0.6})
		if mixedShares[0] != 0 || mixedShares[1] != 1.0 {
			t.Fatalf("mixed shares = %v, want [0 1]", mixedShares)
		}
		if got := apportionLargestRemainder(250, mixedShares); !slices.Equal(got, []int64{0, 250}) {
			t.Fatalf("mixed tokens = %v, want [0 250]", got)
		}
		if got := apportionLargestRemainder(23, mixedShares); !slices.Equal(got, []int64{0, 23}) {
			t.Fatalf("mixed mWh = %v, want [0 23]", got)
		}

		// Two zero-duration children -> uniform [0.5, 0.5] -> [125, 125] tokens and [12, 11] mWh (0.012 + 0.011 = 0.023 Wh).
		zeroShares := computeApportionmentShares([]float64{0.0, 0.0})
		if got := apportionLargestRemainder(250, zeroShares); !slices.Equal(got, []int64{125, 125}) {
			t.Fatalf("zero-duration tokens = %v, want [125 125]", got)
		}
		if got := apportionLargestRemainder(23, zeroShares); !slices.Equal(got, []int64{12, 11}) {
			t.Fatalf("zero-duration mWh = %v, want [12 11]", got)
		}

		// Three equal children with odd total 250 -> [84, 83, 83], sum == 250 exactly.
		threeShares := computeApportionmentShares([]float64{1.0, 1.0, 1.0})
		if got := apportionLargestRemainder(250, threeShares); !slices.Equal(got, []int64{84, 83, 83}) {
			t.Fatalf("three equal tokens = %v, want [84 83 83]", got)
		}
	})

	t.Run("Fix7 Finding 1 integration: local child on independent counter B scrapes B and excludes parent counter A", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}

		// Counter A (referenced by user settings) advances by +250 on every scrape.
		var scrapesA atomic.Int64
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := scrapesA.Add(1)
			fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", n*1000, n*250)
		}))
		defer srvA.Close()

		// Counter B (referenced by child 1's workspace) stays at 0 tokens.
		var scrapesB atomic.Int64
		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			scrapesB.Add(1)
			fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 0\n")
		}))
		defer srvB.Close()

		userSettings := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvA.URL+"/v1")
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userSettings), 0o644); err != nil {
			t.Fatal(err)
		}

		tasksRoot := t.TempDir()
		addScene := func(sceneID, wsSettingsJSON string) {
			sceneDir := filepath.Join(tasksRoot, sceneID)
			starterDir := filepath.Join(sceneDir, "starter")
			if err := os.MkdirAll(starterDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sceneDir, "task.json"), []byte(fmt.Sprintf(`{"id":%q,"title":%q,"starter_dir":"starter"}`, sceneID, sceneID)), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sceneDir, "PROMPT.md"), []byte("build a scene\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if wsSettingsJSON != "" {
				qwenDir := filepath.Join(starterDir, ".qwen")
				if err := os.MkdirAll(qwenDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(qwenDir, "settings.json"), []byte(wsSettingsJSON), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		addScene("scene-local-b", fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvB.URL+"/v1"))
		addScene("scene-remote", `{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"https://api.example.com/v1"}]}}`)

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		err := RunHeadlessParallelSuite(context.Background(), []string{"scene-local-b", "scene-remote"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-independent-counter-b",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
		})
		if err != nil {
			t.Fatalf("RunHeadlessParallelSuite: %v", err)
		}

		// Counter B MUST be scraped by child 1 (before & after).
		if scrapesB.Load() < 2 {
			t.Fatalf("expected child 1 to scrape independent counter B (>=2 scrapes), got %d", scrapesB.Load())
		}
		// Counter A was scraped only by parent (2 scrapes, not duplicated by children).
		if scrapesA.Load() != 2 {
			t.Fatalf("expected parent-only 2 scrapes on counter A, got %d", scrapesA.Load())
		}

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		bBundles, err := store.List("scene-local-b")
		if err != nil || len(bBundles) != 1 {
			t.Fatalf("scene-local-b bundles = (%d, %v), want 1", len(bBundles), err)
		}
		if bBundles[0].Meta.Usage != nil && (bBundles[0].Meta.Usage.OutputTokens != 0 || bBundles[0].Meta.Usage.InputTokens != 0) {
			t.Fatalf("child 1 on counter B must record 0 tokens (not counter A's 250), got %+v", bBundles[0].Meta.Usage)
		}
		// Ensure public meta.json never contains private endpoint URLs.
		metaBytes, err := os.ReadFile(filepath.Join(bBundles[0].Dir, "meta.json"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(metaBytes), srvA.URL) || strings.Contains(string(metaBytes), srvB.URL) {
			t.Fatalf("meta.json leaked private metrics/endpoint URL: %s", string(metaBytes))
		}

		suiteRaw, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-independent-counter-b", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var suiteRep SuiteRunReport
		if err := json.Unmarshal(suiteRaw, &suiteRep); err != nil {
			t.Fatal(err)
		}
		if suiteRep.AggregateGenTokens != 0 || suiteRep.AggregateTokPerSec != 0 {
			t.Fatalf("suite.json must exclude unrelated counter A delta, got gen=%d tok/s=%v",
				suiteRep.AggregateGenTokens, suiteRep.AggregateTokPerSec)
		}
	})

	t.Run("Fix7 Finding 1 integration: matched local child skips duplicate scrape and receives counter A delta", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		var scrapesA atomic.Int64
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := scrapesA.Add(1)
			fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", n*1000, n*250)
		}))
		defer srvA.Close()

		userSettings := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvA.URL+"/v1")
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userSettings), 0o644); err != nil {
			t.Fatal(err)
		}
		tasksRoot := t.TempDir()
		addScene := func(sceneID, wsSettingsJSON string) {
			sceneDir := filepath.Join(tasksRoot, sceneID)
			starterDir := filepath.Join(sceneDir, "starter")
			if err := os.MkdirAll(starterDir, 0o755); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(sceneDir, "task.json"), []byte(fmt.Sprintf(`{"id":%q,"title":%q,"starter_dir":"starter"}`, sceneID, sceneID)), 0o644)
			_ = os.WriteFile(filepath.Join(sceneDir, "PROMPT.md"), []byte("build a scene\n"), 0o644)
			_ = os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644)
			if wsSettingsJSON != "" {
				_ = os.MkdirAll(filepath.Join(starterDir, ".qwen"), 0o755)
				_ = os.WriteFile(filepath.Join(starterDir, ".qwen", "settings.json"), []byte(wsSettingsJSON), 0o644)
			}
		}
		addScene("scene-match-a", "")
		addScene("scene-remote", `{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"https://api.example.com/v1"}]}}`)

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		err := RunHeadlessParallelSuite(context.Background(), []string{"scene-match-a", "scene-remote"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-matched-counter-a",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
		})
		if err != nil {
			t.Fatalf("RunHeadlessParallelSuite: %v", err)
		}
		if scrapesA.Load() != 2 {
			t.Fatalf("matched local child should skip duplicate scrape on counter A: got %d scrapes, want 2", scrapesA.Load())
		}

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		aBundles, err := store.List("scene-match-a")
		if err != nil || len(aBundles) != 1 {
			t.Fatalf("scene-match-a bundles = (%d, %v), want 1", len(aBundles), err)
		}
		if aBundles[0].Meta.Usage == nil || aBundles[0].Meta.Usage.OutputTokens != 250 {
			t.Fatalf("matched local child expected OutputTokens=250, got %+v", aBundles[0].Meta.Usage)
		}
		// Finding 2 zero-duration summary parity: persisted <scene>.json must also record OutputTokens == 250!
		sceneSumRaw, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-matched-counter-a", "scene-match-a.json"))
		if err != nil {
			t.Fatal(err)
		}
		var sceneSum paneResultSummary
		if err := json.Unmarshal(sceneSumRaw, &sceneSum); err != nil {
			t.Fatal(err)
		}
		if sceneSum.OutputTokens != 250 {
			t.Fatalf("scene-match-a.json OutputTokens = %d, want 250 (even when wall_s == 0)", sceneSum.OutputTokens)
		}
		if aBundles[0].Meta.WallSeconds == 0 && sceneSum.EffectiveTokPerSec != 0 {
			t.Fatalf("scene-match-a.json EffectiveTokPerSec = %v, want 0 when wall_s == 0", sceneSum.EffectiveTokPerSec)
		}
	})

	t.Run("Fix7 Finding 2 integration: 3-scene mixed 0.0s + 0.6s local + remote never overallocates tokens or energy", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		var scrapes atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := scrapes.Add(1)
			fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", n*1000, n*250)
		}))
		defer srv.Close()

		userSettings := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srv.URL+"/v1")
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userSettings), 0o644); err != nil {
			t.Fatal(err)
		}
		tasksRoot := t.TempDir()
		addScene := func(sceneID, wsSettingsJSON string) {
			sceneDir := filepath.Join(tasksRoot, sceneID)
			starterDir := filepath.Join(sceneDir, "starter")
			if err := os.MkdirAll(starterDir, 0o755); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(sceneDir, "task.json"), []byte(fmt.Sprintf(`{"id":%q,"title":%q,"starter_dir":"starter"}`, sceneID, sceneID)), 0o644)
			_ = os.WriteFile(filepath.Join(sceneDir, "PROMPT.md"), []byte("build a scene\n"), 0o644)
			_ = os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644)
			if wsSettingsJSON != "" {
				_ = os.MkdirAll(filepath.Join(starterDir, ".qwen"), 0o755)
				_ = os.WriteFile(filepath.Join(starterDir, ".qwen", "settings.json"), []byte(wsSettingsJSON), 0o644)
			}
		}
		addScene("scene-fast-local", "")
		addScene("scene-slow-local", "")
		addScene("scene-remote", `{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"https://api.example.com/v1"}]}}`)

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		// scene-slow-local sleeps 0.6s so it gets positive wall_s while scene-fast-local completes in ~0.0s.
		err := RunHeadlessParallelSuite(context.Background(), []string{"scene-fast-local", "scene-slow-local", "scene-remote"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-mixed-duration-apportion",
			Concurrency:  3,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    `case "$LMARK_RUN_ID" in *scene-slow-local*) sleep 0.6 ;; *) true ;; esac`,
			NoEval:       true,
			NoSubmit:     true,
		})
		if err != nil {
			t.Fatalf("RunHeadlessParallelSuite: %v", err)
		}

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		fastB, err := store.List("scene-fast-local")
		if err != nil || len(fastB) != 1 {
			t.Fatalf("scene-fast-local bundles = (%d, %v), want 1", len(fastB), err)
		}
		slowB, err := store.List("scene-slow-local")
		if err != nil || len(slowB) != 1 {
			t.Fatalf("scene-slow-local bundles = (%d, %v), want 1", len(slowB), err)
		}
		remB, err := store.List("scene-remote")
		if err != nil || len(remB) != 1 {
			t.Fatalf("scene-remote bundles = (%d, %v), want 1", len(remB), err)
		}

		var fastOut, slowOut int64
		if fastB[0].Meta.Usage != nil {
			fastOut = fastB[0].Meta.Usage.OutputTokens
		}
		if slowB[0].Meta.Usage != nil {
			slowOut = slowB[0].Meta.Usage.OutputTokens
		}
		if fastOut+slowOut != 250 {
			t.Fatalf("local OutputTokens sum = %d (%d + %d), want exact 250 (no overallocation)", fastOut+slowOut, fastOut, slowOut)
		}
		if remB[0].Meta.Usage != nil && remB[0].Meta.Usage.OutputTokens != 0 {
			t.Fatalf("remote child must have 0 backfilled tokens, got %+v", remB[0].Meta.Usage)
		}

		suiteRaw, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-mixed-duration-apportion", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var suiteRep SuiteRunReport
		if err := json.Unmarshal(suiteRaw, &suiteRep); err != nil {
			t.Fatal(err)
		}
		if suiteRep.AggregateGenTokens != 250 {
			t.Fatalf("suite.json AggregateGenTokens = %d, want 250", suiteRep.AggregateGenTokens)
		}
		if suiteRep.TotalEnergyWh > 0 {
			var fastWh, slowWh float64
			if fastB[0].Meta.Energy != nil {
				fastWh = fastB[0].Meta.Energy.EnergyWh
			}
			if slowB[0].Meta.Energy != nil {
				slowWh = slowB[0].Meta.Energy.EnergyWh
			}
			sumMilliWh := int64(fastWh*1000+0.5) + int64(slowWh*1000+0.5)
			suiteMilliWh := int64(suiteRep.TotalEnergyWh*1000 + 0.5)
			if sumMilliWh != suiteMilliWh {
				t.Fatalf("local EnergyWh sum = %.3f (%.3f + %.3f) != suite TotalEnergyWh %.3f", fastWh+slowWh, fastWh, slowWh, suiteRep.TotalEnergyWh)
			}
		}
	})
}
