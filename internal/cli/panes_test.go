package cli

import (
	"context"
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
	})

	t.Run("backfillParallelSuiteBundle skips energy and metrics for remote child when !explicitLocal", func(t *testing.T) {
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
		backfillParallelSuiteBundle(&remoteMeta, remoteRes, "s1", 2, 10.0, 0.5, false, suiteEnergy, 1000, 400)
		if remoteMeta.Energy != nil || remoteRes.EnergyWh != 0 {
			t.Fatalf("expected no energy backfilled on remote child, got meta=%+v res=%+v", remoteMeta.Energy, remoteRes)
		}
		if remoteMeta.Usage != nil {
			t.Fatalf("expected no usage backfilled on remote child, got %+v", remoteMeta.Usage)
		}

		// Explicit local flag: energy, electricity cost, and metrics ARE backfilled.
		explicitMeta := runstore.RunMeta{
			ID:               "test/2_qwen_local-weights",
			Model:            "local/weights",
			IsLocal:          true,
			EndpointLocality: "local",
			WallSeconds:      10.0,
		}
		explicitRes := &paneResultSummary{Scene: "test", RunID: explicitMeta.ID}
		backfillParallelSuiteBundle(&explicitMeta, explicitRes, "s1", 2, 10.0, 0.5, true, suiteEnergy, 1000, 400)
		if explicitMeta.Energy == nil || explicitMeta.Energy.EnergyWh != 25.0 {
			t.Fatalf("expected 25.0 Wh backfilled, got %+v", explicitMeta.Energy)
		}
		if explicitMeta.Usage == nil || !explicitMeta.Usage.IsLocal || explicitMeta.Usage.CostSource != "electricity" || explicitMeta.Usage.CostUSD <= 0 {
			t.Fatalf("expected local usage with electricity cost, got %+v", explicitMeta.Usage)
		}
		if explicitMeta.Usage.InputTokens != 500 || explicitMeta.Usage.OutputTokens != 200 || explicitMeta.Usage.TotalTokens != 700 {
			t.Fatalf("expected apportioned metrics tokens (500/200/700), got %+v", explicitMeta.Usage)
		}
	})
}
