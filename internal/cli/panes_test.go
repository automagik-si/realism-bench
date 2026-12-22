package cli

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runner"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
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
			"REALISM_BENCH_SUITE_METRICS_URL", "REALISM_BENCH_SUITE_METRICS_SOURCE_ID", "LMARK_VLLM_METRICS", "REALISM_VLLM_METRICS",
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
		if !explicitMeta.Energy.SharedBatch || explicitMeta.Energy.SuiteEnergyWh != 50.0 {
			t.Fatalf("expected shared_batch=true and suite_energy_wh=50.0, got %+v", explicitMeta.Energy)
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

	t.Run("Fix8 Finding 1 & 9 integration: two overlapping children on independent counter B count B once and keep sidecar local", func(t *testing.T) {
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

		// Counter B returns 0 for the first 2 scrapes (both children's before-reads) and 100 thereafter
		// (both children's after-reads), matching Astra's exact overlapping B reproduction.
		var scrapesB atomic.Int64
		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := scrapesB.Add(1)
			if n <= 2 {
				fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 0\n")
			} else {
				fmt.Fprint(w, "vllm:prompt_tokens_total 400\nvllm:generation_tokens_total 100\n")
			}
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
			_ = os.MkdirAll(starterDir, 0o755)
			_ = os.WriteFile(filepath.Join(sceneDir, "task.json"), []byte(fmt.Sprintf(`{"id":%q,"title":%q,"starter_dir":"starter"}`, sceneID, sceneID)), 0o644)
			_ = os.WriteFile(filepath.Join(sceneDir, "PROMPT.md"), []byte("build a scene\n"), 0o644)
			_ = os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644)
			if wsSettingsJSON != "" {
				_ = os.MkdirAll(filepath.Join(starterDir, ".qwen"), 0o755)
				_ = os.WriteFile(filepath.Join(starterDir, ".qwen", "settings.json"), []byte(wsSettingsJSON), 0o644)
			}
		}
		wsB := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvB.URL+"/v1")
		addScene("scene-b-1", wsB)
		addScene("scene-b-2", wsB)

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		// Synchronize both children so both baseline scrapes strictly precede either final scrape.
		customCmd := twoChildBarrierCmd(t, "scene-b-1", "scene-b-2", "", "", "")
		err := RunHeadlessParallelSuite(context.Background(), []string{"scene-b-1", "scene-b-2"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-overlap-b",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    customCmd,
			NoEval:       true,
			NoSubmit:     true,
		})
		if err != nil {
			t.Fatalf("RunHeadlessParallelSuite: %v", err)
		}
		assertTwoChildScrapePhases(t, filepath.Join(storeRoot, "suites", "suite-overlap-b"), "scene-b-1", "scene-b-2", false, false)
		if scrapesA.Load() != 2 {
			t.Fatalf("counter A scrapes = %d, want 2", scrapesA.Load())
		}
		if scrapesB.Load() != 4 {
			t.Fatalf("counter B scrapes = %d, want 4", scrapesB.Load())
		}

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		b1, err := store.List("scene-b-1")
		if err != nil || len(b1) != 1 {
			t.Fatalf("scene-b-1 bundles = (%d, %v)", len(b1), err)
		}
		b2, err := store.List("scene-b-2")
		if err != nil || len(b2) != 1 {
			t.Fatalf("scene-b-2 bundles = (%d, %v)", len(b2), err)
		}
		var out1, out2 int64
		if b1[0].Meta.Usage != nil {
			out1 = b1[0].Meta.Usage.OutputTokens
		}
		if b2[0].Meta.Usage != nil {
			out2 = b2[0].Meta.Usage.OutputTokens
		}
		if out1+out2 != 100 {
			t.Fatalf("overlapping B bundles sum = %d (%d + %d), want exact 100 (NOT 200)", out1+out2, out1, out2)
		}

		suiteDir := filepath.Join(storeRoot, "suites", "suite-overlap-b")
		suiteRaw, err := os.ReadFile(filepath.Join(suiteDir, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(suiteRaw), "suite_metrics_matched") || strings.Contains(string(suiteRaw), srvA.URL) || strings.Contains(string(suiteRaw), srvB.URL) {
			t.Fatalf("suite.json leaked internal field or private URL: %s", string(suiteRaw))
		}
		var suiteRep SuiteRunReport
		if err := json.Unmarshal(suiteRaw, &suiteRep); err != nil {
			t.Fatal(err)
		}
		if suiteRep.AggregateGenTokens != 100 {
			t.Fatalf("suite.json AggregateGenTokens = %d, want 100", suiteRep.AggregateGenTokens)
		}
		for _, scene := range []string{"scene-b-1", "scene-b-2"} {
			sRaw, err := os.ReadFile(filepath.Join(suiteDir, scene+".json"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(sRaw), "suite_metrics_matched") || strings.Contains(string(sRaw), srvA.URL) || strings.Contains(string(sRaw), srvB.URL) {
				t.Fatalf("%s.json leaked internal field or private URL: %s", scene, string(sRaw))
			}
			if _, err := os.Stat(filepath.Join(suiteDir, scene+".telemetry.json")); err != nil {
				t.Fatalf("expected local coordination sidecar %s.telemetry.json: %v", scene, err)
			}
		}
		for _, b := range []runstore.RunBundle{b1[0], b2[0]} {
			mRaw, err := os.ReadFile(filepath.Join(b.Dir, "meta.json"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(mRaw), "suite_metrics_matched") || strings.Contains(string(mRaw), srvA.URL) || strings.Contains(string(mRaw), srvB.URL) {
				t.Fatalf("meta.json leaked internal field or private URL: %s", string(mRaw))
			}
		}
	})

	t.Run("Fix8 Finding 1 unit: deduplicateIndependentCounterClusters separates non-overlapping runs and handles reset", func(t *testing.T) {
		mkChild := func(scene, urlStr string, startNS, endNS int64, beforeGen, afterGen, wallTenths float64, directOut, initialOut int64) parallelChildTelemetryState {
			meta := runstore.RunMeta{
				ID:          scene + "/r1",
				IsLocal:     true,
				WallSeconds: wallTenths,
				Usage:       &runstore.UsageInfo{IsLocal: true, OutputTokens: initialOut, TotalTokens: initialOut},
			}
			return parallelChildTelemetryState{
				bundle:       &runstore.RunBundle{Meta: meta},
				summary:      &paneResultSummary{Scene: scene, RunID: meta.ID, WallS: wallTenths, OutputTokens: initialOut},
				isLocal:      true,
				wallS:        wallTenths,
				hasTelemetry: true,
				telemetry: runner.SuiteChildTelemetry{
					MetricsSourceID:      runner.MetricsSourceID(urlStr),
					MetricsBeforeOK:      true,
					MetricsAfterOK:       true,
					MetricsBeforeHasGen:  true,
					MetricsAfterHasGen:   true,
					MetricsBeforeGen:     beforeGen,
					MetricsAfterGen:      afterGen,
					MetricsStartUnixNS:   startNS,
					MetricsEndUnixNS:     endNS,
					MetricsBeforeStartNS: startNS,
					MetricsBeforeEndNS:   startNS,
					MetricsAfterStartNS:  endNS,
					MetricsAfterEndNS:    endNS,
					DirectOutputTokens:   directOut,
					DirectTotalTokens:    directOut,
					UsedMetricsFallback:  directOut == 0 && initialOut > 0,
				},
				hasDirect:    directOut > 0,
				directOutput: directOut,
				directTotal:  directOut,
			}
		}
		// Non-overlapping runs on B: 0->60 then 60->100 -> stays 60 + 40 = 100.
		nonOverlap := []parallelChildTelemetryState{
			mkChild("s1", "http://127.0.0.1:9999/metrics", 100, 200, 0, 60, 0.4, 0, 60),
			mkChild("s2", "http://127.0.0.1:9999/metrics", 300, 400, 60, 100, 0.4, 0, 40),
		}
		if got := deduplicateIndependentCounterClusters(nonOverlap, false); got != 100 {
			t.Fatalf("non-overlapping sum = %d, want 100", got)
		}
		if nonOverlap[0].summary.OutputTokens != 60 || nonOverlap[1].summary.OutputTokens != 40 {
			t.Fatalf("non-overlapping tokens = (%d, %d), want (60, 40)", nonOverlap[0].summary.OutputTokens, nonOverlap[1].summary.OutputTokens)
		}

		// Overlapping runs on B where c1 has 60 direct and c2 has 0 direct, B delta = 100 -> 60 and 40 (sum 100).
		mixedOverlap := []parallelChildTelemetryState{
			mkChild("s1", "http://127.0.0.1:9999/metrics", 100, 300, 0, 100, 0.4, 60, 60),
			mkChild("s2", "http://127.0.0.1:9999/metrics", 150, 350, 0, 100, 0.4, 0, 100),
		}
		if got := deduplicateIndependentCounterClusters(mixedOverlap, false); got != 100 {
			t.Fatalf("mixed overlapping sum = %d, want 100", got)
		}
		if mixedOverlap[0].bundle.Meta.Usage.OutputTokens != 60 || mixedOverlap[1].bundle.Meta.Usage.OutputTokens != 40 {
			t.Fatalf("mixed overlapping tokens = (%d, %d), want (60, 40)", mixedOverlap[0].bundle.Meta.Usage.OutputTokens, mixedOverlap[1].bundle.Meta.Usage.OutputTokens)
		}
	})

	t.Run("Fix8 Finding 2 & 9 integration: direct Qwen session usage reserved before apportioning matched counter delta", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		qwenRuntime := filepath.Join(home, ".qwen-runtime")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(qwenRuntime, 0o755); err != nil {
			t.Fatal(err)
		}

		var scrapes atomic.Int64
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := scrapes.Add(1)
			fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", n*1000, n*250)
		}))
		defer srvA.Close()

		userSettings := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvA.URL+"/v1")
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userSettings), 0o644); err != nil {
			t.Fatal(err)
		}
		tasksRoot := t.TempDir()
		for _, sceneID := range []string{"scene-direct", "scene-fallback"} {
			sceneDir := filepath.Join(tasksRoot, sceneID)
			starterDir := filepath.Join(sceneDir, "starter")
			_ = os.MkdirAll(starterDir, 0o755)
			_ = os.WriteFile(filepath.Join(sceneDir, "task.json"), []byte(fmt.Sprintf(`{"id":%q,"title":%q,"starter_dir":"starter"}`, sceneID, sceneID)), 0o644)
			_ = os.WriteFile(filepath.Join(sceneDir, "PROMPT.md"), []byte("build a scene\n"), 0o644)
			_ = os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644)
		}

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_RUNTIME_DIR", qwenRuntime)
		installChildHelper(t)

		// Child 1 ("scene-direct") sleeps 0.4s and writes a synthetic Qwen session attributing 200 output tokens (800 prompt).
		// Child 2 ("scene-fallback") sleeps 0.4s with 0 direct usage; it MUST receive remaining 50 (NOT 125!).
		customCmd := `sleep 0.4; case "$LMARK_RUN_ID" in *scene-direct*) ` +
			`san="$(pwd | sed 's/[^A-Za-z0-9]/-/g')"; ` +
			`mkdir -p "$QWEN_RUNTIME_DIR/projects/$san/chats"; ` +
			`printf '{"type":"assistant","uuid":"u1","cwd":"%s","usageMetadata":{"promptTokenCount":800,"candidatesTokenCount":200,"totalTokenCount":1000}}\n' "$(pwd)" > "$QWEN_RUNTIME_DIR/projects/$san/chats/sess.jsonl" ;; ` +
			`esac`

		err := RunHeadlessParallelSuite(context.Background(), []string{"scene-direct", "scene-fallback"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-direct-reserve",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    customCmd,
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
		dirB, err := store.List("scene-direct")
		if err != nil || len(dirB) != 1 {
			t.Fatalf("scene-direct bundles = (%d, %v)", len(dirB), err)
		}
		fbB, err := store.List("scene-fallback")
		if err != nil || len(fbB) != 1 {
			t.Fatalf("scene-fallback bundles = (%d, %v)", len(fbB), err)
		}
		if dirB[0].Meta.Usage == nil || dirB[0].Meta.Usage.OutputTokens != 200 {
			t.Fatalf("scene-direct OutputTokens = %+v, want 200", dirB[0].Meta.Usage)
		}
		if fbB[0].Meta.Usage == nil || fbB[0].Meta.Usage.OutputTokens != 50 {
			t.Fatalf("scene-fallback OutputTokens = %+v, want 50 (remaining after reserving 200)", fbB[0].Meta.Usage)
		}

		suiteDir := filepath.Join(storeRoot, "suites", "suite-direct-reserve")
		var sumDir, sumFb paneResultSummary
		rawDir, _ := os.ReadFile(filepath.Join(suiteDir, "scene-direct.json"))
		rawFb, _ := os.ReadFile(filepath.Join(suiteDir, "scene-fallback.json"))
		_ = json.Unmarshal(rawDir, &sumDir)
		_ = json.Unmarshal(rawFb, &sumFb)
		if sumDir.OutputTokens != 200 || sumFb.OutputTokens != 50 {
			t.Fatalf("scene summaries = (%d, %d), want (200, 50)", sumDir.OutputTokens, sumFb.OutputTokens)
		}
		suiteRaw, err := os.ReadFile(filepath.Join(suiteDir, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(suiteRaw), "suite_metrics_matched") {
			t.Fatalf("suite.json must not contain suite_metrics_matched: %s", string(suiteRaw))
		}
		var suiteRep SuiteRunReport
		if err := json.Unmarshal(suiteRaw, &suiteRep); err != nil {
			t.Fatal(err)
		}
		if suiteRep.AggregateGenTokens != 250 {
			t.Fatalf("suite.json AggregateGenTokens = %d, want 250", suiteRep.AggregateGenTokens)
		}
	})

	t.Run("Fix8 Finding 3 integration: LMARK_VLLM_METRICS and REALISM_VLLM_METRICS select B and never scrape A", func(t *testing.T) {
		for _, envVar := range []string{"LMARK_VLLM_METRICS", "REALISM_VLLM_METRICS"} {
			t.Run(envVar, func(t *testing.T) {
				clearSuiteEnv(t)
				home := t.TempDir()
				storeRoot := t.TempDir()
				qwenHome := filepath.Join(home, ".qwen")
				_ = os.MkdirAll(qwenHome, 0o755)

				var scrapesA, scrapesB atomic.Int64
				srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					n := scrapesA.Add(1)
					fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", n*1000, n*250)
				}))
				defer srvA.Close()
				srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					n := scrapesB.Add(1)
					fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", n*400, n*100)
				}))
				defer srvB.Close()

				userSettings := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvA.URL+"/v1")
				_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userSettings), 0o644)

				tasksRoot := t.TempDir()
				addScene := func(sceneID, wsSettingsJSON string) {
					sceneDir := filepath.Join(tasksRoot, sceneID)
					starterDir := filepath.Join(sceneDir, "starter")
					_ = os.MkdirAll(starterDir, 0o755)
					_ = os.WriteFile(filepath.Join(sceneDir, "task.json"), []byte(fmt.Sprintf(`{"id":%q,"title":%q,"starter_dir":"starter"}`, sceneID, sceneID)), 0o644)
					_ = os.WriteFile(filepath.Join(sceneDir, "PROMPT.md"), []byte("build a scene\n"), 0o644)
					_ = os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644)
					if wsSettingsJSON != "" {
						_ = os.MkdirAll(filepath.Join(starterDir, ".qwen"), 0o755)
						_ = os.WriteFile(filepath.Join(starterDir, ".qwen", "settings.json"), []byte(wsSettingsJSON), 0o644)
					}
				}
				addScene("scene-b", fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvB.URL+"/v1"))
				addScene("scene-remote", `{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"https://api.example.com/v1"}]}}`)

				t.Setenv("HOME", home)
				t.Setenv("REALISM_BENCH_HOME", storeRoot)
				t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
				t.Setenv("QWEN_HOME", qwenHome)
				t.Setenv(envVar, srvB.URL+"/metrics")
				installChildHelper(t)

				err := RunHeadlessParallelSuite(context.Background(), []string{"scene-b", "scene-remote"}, SuitePaneOpts{
					SuiteVersion: "1.0",
					SuiteID:      "suite-alias-" + strings.ToLower(envVar),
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
				if scrapesA.Load() != 0 {
					t.Fatalf("%s: counter A received %d scrapes, want 0", envVar, scrapesA.Load())
				}
				if scrapesB.Load() != 2 {
					t.Fatalf("%s: counter B received %d scrapes, want 2", envVar, scrapesB.Load())
				}
				suiteRaw, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-alias-"+strings.ToLower(envVar), "suite.json"))
				if err != nil {
					t.Fatal(err)
				}
				var suiteRep SuiteRunReport
				if err := json.Unmarshal(suiteRaw, &suiteRep); err != nil {
					t.Fatal(err)
				}
				if suiteRep.AggregateGenTokens != 100 {
					t.Fatalf("%s: suite.json AggregateGenTokens = %d, want 100 from B (NOT 250 from A)", envVar, suiteRep.AggregateGenTokens)
				}
			})
		}
	})

	t.Run("Fix8 Finding 4 integration: leading-zero port matches parent counter and encoded dot segments hit /metrics", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)

		var scrapes atomic.Int64
		var muPaths sync.Mutex
		var seenPaths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			muPaths.Lock()
			seenPaths = append(seenPaths, r.URL.RequestURI())
			muPaths.Unlock()
			if r.URL.RequestURI() != "/metrics" {
				http.NotFound(w, r)
				return
			}
			n := scrapes.Add(1)
			fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", n*400, n*100)
		}))
		defer srv.Close()

		parsedSrv, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		leadingZeroBase := fmt.Sprintf("http://%s:0%s/v1", parsedSrv.Hostname(), parsedSrv.Port())
		dotSegBase := fmt.Sprintf("http://%s:%s/tenants/%%2e%%2e/v1", parsedSrv.Hostname(), parsedSrv.Port())

		userSettings := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srv.URL+"/v1")
		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userSettings), 0o644)

		tasksRoot := t.TempDir()
		addScene := func(sceneID, wsSettingsJSON string) {
			sceneDir := filepath.Join(tasksRoot, sceneID)
			starterDir := filepath.Join(sceneDir, "starter")
			_ = os.MkdirAll(starterDir, 0o755)
			_ = os.WriteFile(filepath.Join(sceneDir, "task.json"), []byte(fmt.Sprintf(`{"id":%q,"title":%q,"starter_dir":"starter"}`, sceneID, sceneID)), 0o644)
			_ = os.WriteFile(filepath.Join(sceneDir, "PROMPT.md"), []byte("build a scene\n"), 0o644)
			_ = os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644)
			if wsSettingsJSON != "" {
				_ = os.MkdirAll(filepath.Join(starterDir, ".qwen"), 0o755)
				_ = os.WriteFile(filepath.Join(starterDir, ".qwen", "settings.json"), []byte(wsSettingsJSON), 0o644)
			}
		}
		addScene("scene-port-dec", "")
		addScene("scene-port-zero", fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, leadingZeroBase))

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		err = RunHeadlessParallelSuite(context.Background(), []string{"scene-port-dec", "scene-port-zero"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-leading-zero-port",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
		})
		if err != nil {
			t.Fatalf("RunHeadlessParallelSuite(:0PORT): %v", err)
		}
		if scrapes.Load() != 2 {
			t.Fatalf(":0PORT child should match parent counter (total 2 scrapes, not 4), got %d", scrapes.Load())
		}
		suiteRaw, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-leading-zero-port", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var suiteRep SuiteRunReport
		if err := json.Unmarshal(suiteRaw, &suiteRep); err != nil {
			t.Fatal(err)
		}
		if suiteRep.AggregateGenTokens != 100 {
			t.Fatalf(":0PORT suite AggregateGenTokens = %d, want 100 (NOT 200)", suiteRep.AggregateGenTokens)
		}

		// Second sub-check: independent child with /tenants/%2e%2e/v1 hits live /metrics (NOT /tenants/%2e%2e/metrics).
		scrapes.Store(0)
		muPaths.Lock()
		seenPaths = nil
		muPaths.Unlock()
		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"https://api.example.com/v1"}]}}`), 0o644)
		addScene("scene-dot-seg", fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, dotSegBase))
		err = RunHeadlessParallelSuite(context.Background(), []string{"scene-dot-seg"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-dot-seg",
			Concurrency:  1,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
		})
		if err != nil {
			t.Fatalf("RunHeadlessParallelSuite(dot-seg): %v", err)
		}
		if scrapes.Load() != 2 {
			muPaths.Lock()
			gotPaths := append([]string(nil), seenPaths...)
			muPaths.Unlock()
			t.Fatalf("dot-segment child expected 2 scrapes on /metrics, got %d (paths=%v)", scrapes.Load(), gotPaths)
		}
		dotRaw, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-dot-seg", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var dotRep SuiteRunReport
		if err := json.Unmarshal(dotRaw, &dotRep); err != nil {
			t.Fatal(err)
		}
		if dotRep.AggregateGenTokens != 100 {
			t.Fatalf("dot-segment suite AggregateGenTokens = %d, want 100", dotRep.AggregateGenTokens)
		}
	})
}

func TestFix9ParallelSuiteAndSingleSceneIntegration(t *testing.T) {
	clearSuiteEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"REALISM_BENCH_POWER_CMD",
			"REALISM_BENCH_METRICS_URL",
			"REALISM_BENCH_VLLM_METRICS",
			"LMARK_VLLM_METRICS",
			"REALISM_VLLM_METRICS",
			"REALISM_BENCH_SUITE_METRICS_URL",
			"REALISM_BENCH_SUITE_METRICS_SOURCE_ID",
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_AUTH_TYPE",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"QWEN_MODEL",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
		} {
			t.Setenv(k, "")
		}
	}

	installChildHelper := func(t *testing.T) {
		t.Helper()
		orig := runParallelChild
		t.Cleanup(func() { runParallelChild = orig })
		runParallelChild = func(ctx context.Context, exe string, args, env []string, logFile *os.File) error {
			helperArgs := append([]string{"-test.run=^TestParallelSuiteCLIHelper$", "--"}, args...)
			cmd := exec.CommandContext(ctx, exe, helperArgs...)
			cmd.Env = append(env, "LMARK_TEST_PARALLEL_HELPER=1")
			if logFile != nil {
				cmd.Stdout = logFile
				cmd.Stderr = logFile
			}
			return cmd.Run()
		}
	}

	makeScenes := func(t *testing.T, tasksRoot string, sceneSettings map[string]string) {
		t.Helper()
		for sceneID, wsSettings := range sceneSettings {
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
			if wsSettings != "" {
				if err := os.MkdirAll(filepath.Join(starterDir, ".qwen"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, ".qwen", "settings.json"), []byte(wsSettings), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	t.Run("Finding 1a: prompt reset + gen increase across overlapping independent children deduplicates to 100", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}

		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 0\n")
		}))
		defer srvA.Close()

		var scrapesB atomic.Int64
		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := scrapesB.Add(1)
			if n <= 2 {
				// Both before-scrapes see prompt=200, gen=0.
				fmt.Fprint(w, "vllm:prompt_tokens_total 200\nvllm:generation_tokens_total 0\n")
			} else {
				// Both after-scrapes see prompt reset to 0 while gen rose to 100.
				fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 100\n")
			}
		}))
		defer srvB.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvA.URL+"/v1")), 0o644)
		tasksRoot := t.TempDir()
		wsCfgB := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvB.URL+"/v1")
		makeScenes(t, tasksRoot, map[string]string{
			"scene-r1": wsCfgB,
			"scene-r2": wsCfgB,
		})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		customCmd := twoChildBarrierCmd(t, "scene-r1", "scene-r2", "", "", "")
		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-r1", "scene-r2"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix9-prompt-reset",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    customCmd,
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite: %v", err)
		}
		assertTwoChildScrapePhases(t, filepath.Join(storeRoot, "suites", "suite-fix9-prompt-reset"), "scene-r1", "scene-r2", false, false)

		suiteDir := filepath.Join(storeRoot, "suites", "suite-fix9-prompt-reset")
		raw, err := os.ReadFile(filepath.Join(suiteDir, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 100 {
			t.Fatalf("AggregateGenTokens = %d, want 100 (NOT 200)", rep.AggregateGenTokens)
		}
		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		var sumGen, sumPrompt int64
		for _, r := range rep.Results {
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if b.Meta.Usage == nil {
				t.Fatalf("child %s missing Usage", r.Scene)
			}
			sumGen += b.Meta.Usage.OutputTokens
			sumPrompt += b.Meta.Usage.InputTokens
		}
		if sumGen != 100 || sumPrompt != 0 {
			t.Fatalf("bundle sums = (prompt=%d, gen=%d), want (0, 100)", sumPrompt, sumGen)
		}
	})

	t.Run("Finding 1b: 503 after-scrape + direct 70 on Child 1 and 0->100 on Child 2 deduplicates to 70+30=100", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		qwenRuntime := filepath.Join(home, ".qwen-runtime")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(qwenRuntime, 0o755); err != nil {
			t.Fatal(err)
		}

		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 0\n")
		}))
		defer srvA.Close()

		var scrapesB atomic.Int64
		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := scrapesB.Add(1)
			switch {
			case n <= 2:
				// Both before-scrapes succeed at 0.
				fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 0\n")
			case n == 3:
				// Child 1's after-scrape returns HTTP 503!
				http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			default:
				// Child 2's after-scrape measures 0 -> 100.
				fmt.Fprint(w, "vllm:prompt_tokens_total 200\nvllm:generation_tokens_total 100\n")
			}
		}))
		defer srvB.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvA.URL+"/v1")), 0o644)
		tasksRoot := t.TempDir()
		wsCfgB := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvB.URL+"/v1")
		makeScenes(t, tasksRoot, map[string]string{
			"scene-503-direct":   wsCfgB,
			"scene-200-fallback": wsCfgB,
		})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_RUNTIME_DIR", qwenRuntime)
		installChildHelper(t)

		// Synchronize both baselines before either final, and hold scene-200-fallback until
		// scene-503-direct finishes its 503 after-scrape and writes scene-503-direct.telemetry.json.
		suiteDir503 := filepath.Join(storeRoot, "suites", "suite-fix9-503-direct")
		directBody := `san="$(pwd | sed 's/[^A-Za-z0-9]/-/g')"; ` +
			`mkdir -p "$QWEN_RUNTIME_DIR/projects/$san/chats"; ` +
			`printf '{"type":"assistant","uuid":"u503","cwd":"%s","usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":70,"totalTokenCount":190}}\n' "$(pwd)" > "$QWEN_RUNTIME_DIR/projects/$san/chats/sess.jsonl"`
		customCmd := twoChildBarrierCmd(t, "scene-503-direct", "scene-200-fallback", directBody, "", filepath.Join(suiteDir503, "scene-503-direct.telemetry.json"))

		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-503-direct", "scene-200-fallback"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix9-503-direct",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    customCmd,
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite: %v", err)
		}
		assertTwoChildScrapePhases(t, suiteDir503, "scene-503-direct", "scene-200-fallback", false, true)

		suiteDir := filepath.Join(storeRoot, "suites", "suite-fix9-503-direct")
		raw, err := os.ReadFile(filepath.Join(suiteDir, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 100 {
			t.Fatalf("AggregateGenTokens = %d, want 100 (NOT 170)", rep.AggregateGenTokens)
		}
		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		gotByScene := map[string]int64{}
		for _, r := range rep.Results {
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			gotByScene[r.Scene] = b.Meta.Usage.OutputTokens
		}
		if gotByScene["scene-503-direct"] != 70 || gotByScene["scene-200-fallback"] != 30 {
			t.Fatalf("per-scene gen tokens = %+v, want scene-503-direct=70 scene-200-fallback=30", gotByScene)
		}
	})

	t.Run("Finding 1c: full gen reset (200 -> 0) discards fallback counts cleanly", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)

		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 0\n")
		}))
		defer srvA.Close()

		var scrapesB atomic.Int64
		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if scrapesB.Add(1) <= 2 {
				fmt.Fprint(w, "vllm:prompt_tokens_total 200\nvllm:generation_tokens_total 200\n")
			} else {
				fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 0\n")
			}
		}))
		defer srvB.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvA.URL+"/v1")), 0o644)
		tasksRoot := t.TempDir()
		wsCfgB := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvB.URL+"/v1")
		makeScenes(t, tasksRoot, map[string]string{
			"scene-reset-1": wsCfgB,
			"scene-reset-2": wsCfgB,
		})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		customCmd := twoChildBarrierCmd(t, "scene-reset-1", "scene-reset-2", "", "", "")
		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-reset-1", "scene-reset-2"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix9-full-reset",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    customCmd,
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite: %v", err)
		}
		assertTwoChildScrapePhases(t, filepath.Join(storeRoot, "suites", "suite-fix9-full-reset"), "scene-reset-1", "scene-reset-2", false, false)

		raw, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-fix9-full-reset", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 0 {
			t.Fatalf("full gen reset AggregateGenTokens = %d, want 0", rep.AggregateGenTokens)
		}
		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rep.Results {
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if b.Meta.Usage != nil && b.Meta.Usage.OutputTokens != 0 {
				t.Fatalf("child %s kept non-zero OutputTokens=%d after full reset", r.Scene, b.Meta.Usage.OutputTokens)
			}
		}
	})

	t.Run("Finding 2: cached prompt tokens reserved from matched counter delta while preserving breakdown", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		qwenRuntime := filepath.Join(home, ".qwen-runtime")
		_ = os.MkdirAll(qwenHome, 0o755)
		_ = os.MkdirAll(qwenRuntime, 0o755)

		var scrapes atomic.Int64
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if scrapes.Add(1) == 1 {
				fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 0\n")
			} else {
				fmt.Fprint(w, "vllm:prompt_tokens_total 500\nvllm:generation_tokens_total 250\n")
			}
		}))
		defer srvA.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvA.URL+"/v1")), 0o644)
		tasksRoot := t.TempDir()
		makeScenes(t, tasksRoot, map[string]string{
			"scene-cached": "",
			"scene-sib":    "",
		})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_RUNTIME_DIR", qwenRuntime)
		installChildHelper(t)

		// Child 1 ("scene-cached") writes Qwen session with 200 total prompt (120 uncached + 80 cached) and 200 gen.
		customCmd := `sleep 0.3; case "$LMARK_RUN_ID" in *scene-cached*) ` +
			`san="$(pwd | sed 's/[^A-Za-z0-9]/-/g')"; ` +
			`mkdir -p "$QWEN_RUNTIME_DIR/projects/$san/chats"; ` +
			`printf '{"type":"assistant","uuid":"u-c","cwd":"%s","usageMetadata":{"promptTokenCount":200,"cachedContentTokenCount":80,"candidatesTokenCount":200,"totalTokenCount":400}}\n' "$(pwd)" > "$QWEN_RUNTIME_DIR/projects/$san/chats/sess.jsonl" ;; ` +
			`esac`

		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-cached", "scene-sib"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix9-cached-prompt",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    customCmd,
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite: %v", err)
		}

		raw, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-fix9-cached-prompt", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 250 {
			t.Fatalf("AggregateGenTokens = %d, want 250", rep.AggregateGenTokens)
		}
		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		byScene := map[string]*runstore.UsageInfo{}
		for _, r := range rep.Results {
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			byScene[r.Scene] = b.Meta.Usage
		}
		c1 := byScene["scene-cached"]
		c2 := byScene["scene-sib"]
		if c1 == nil || c1.InputTokens != 120 || c1.CachedInputTokens != 80 || c1.OutputTokens != 200 {
			t.Fatalf("scene-cached usage = %+v, want in=120 cached=80 out=200", c1)
		}
		if c2 == nil || c2.InputTokens != 300 || c2.CachedInputTokens != 0 || c2.OutputTokens != 50 {
			t.Fatalf("scene-sib usage = %+v, want in=300 cached=0 out=50 (NOT in=380)", c2)
		}
	})

	t.Run("Finding 3: explicit --metrics-url and LMARK_VLLM_METRICS preserve HTTP query (?engine=B)", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)
		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"https://remote.example/v1"}]}}`), 0o644)

		var mu sync.Mutex
		var seenURIs []string
		var hits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seenURIs = append(seenURIs, r.RequestURI)
			mu.Unlock()
			if r.RequestURI != "/metrics?engine=B" {
				http.NotFound(w, r)
				return
			}
			n := hits.Add(1)
			fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", (n-1)*200, (n-1)*100)
		}))
		defer srv.Close()

		tasksRoot := t.TempDir()
		makeScenes(t, tasksRoot, map[string]string{"scene-q": ""})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		// 1. Single-scene explicit --metrics-url .../metrics?engine=B via runner.Execute
		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		taskObj, err := tasks.Load("scene-q")
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := runner.Execute(context.Background(), store, runner.RunRequest{
			Task:           taskObj,
			User:           "tester",
			Harness:        "qwen",
			Model:          "station/weights",
			CustomCmd:      "true",
			DisableHUD:     true,
			SkipPower:      true,
			VLLMMetricsURL: srv.URL + "/metrics?engine=B",
		})
		if err != nil {
			t.Fatalf("runner.Execute(--metrics-url ?engine=B): %v", err)
		}
		if bundle.Meta.Usage == nil || bundle.Meta.Usage.OutputTokens != 100 {
			t.Fatalf("single-scene usage = %+v, want OutputTokens=100 (uris=%v)", bundle.Meta.Usage, seenURIs)
		}
		if hits.Load() != 2 {
			t.Fatalf("single-scene hits on /metrics?engine=B = %d, want 2 (uris=%v)", hits.Load(), seenURIs)
		}

		// 2. Parallel suite with LMARK_VLLM_METRICS=.../metrics?engine=B
		hits.Store(0)
		mu.Lock()
		seenURIs = nil
		mu.Unlock()
		t.Setenv("LMARK_VLLM_METRICS", srv.URL+"/metrics?engine=B")

		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-q"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix9-query",
			Concurrency:  1,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(LMARK_VLLM_METRICS ?engine=B): %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-fix9-query", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 100 || hits.Load() != 2 {
			t.Fatalf("parallel suite ?engine=B got aggGen=%d hits=%d (uris=%v), want 100 / 2", rep.AggregateGenTokens, hits.Load(), seenURIs)
		}
		if strings.Contains(string(raw), srv.URL) || strings.Contains(string(raw), "engine=B") {
			t.Fatalf("suite.json leaked private metrics URL or query: %s", string(raw))
		}
	})

	t.Run("Finding 4: parent /v1 and child /v1? collapse to one counter identity (2 GETs, 100 tokens)", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)

		var mu sync.Mutex
		var seenURIs []string
		var hits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seenURIs = append(seenURIs, r.RequestURI)
			mu.Unlock()
			n := hits.Add(1)
			fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", (n-1)*200, (n-1)*100)
		}))
		defer srv.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srv.URL+"/v1")), 0o644)
		tasksRoot := t.TempDir()
		makeScenes(t, tasksRoot, map[string]string{
			"scene-plain": "",
			"scene-qmark": fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srv.URL+"/v1?"),
		})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-plain", "scene-qmark"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix9-forcequery",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "sleep 0.2",
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite: %v", err)
		}
		if hits.Load() != 2 {
			t.Fatalf("parent /v1 + child /v1? sent %d scrapes (uris=%v), want 2", hits.Load(), seenURIs)
		}
		for _, uri := range seenURIs {
			if uri != "/metrics" {
				t.Fatalf("expected all scrapes to hit /metrics, got %v", seenURIs)
			}
		}
		raw, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-fix9-forcequery", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 100 {
			t.Fatalf("AggregateGenTokens = %d, want 100 (NOT 200)", rep.AggregateGenTokens)
		}
	})

	t.Run("Finding 5: live child scraping for /téam%2Fblue/v1 and /tenants\\%2e%2e/v1 hits exact WHATWG RequestURI", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)
		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"https://remote.example/v1"}]}}`), 0o644)

		var mu sync.Mutex
		var seenURIs []string
		var hitsUnicode, hitsBackslash atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seenURIs = append(seenURIs, r.RequestURI)
			mu.Unlock()
			switch r.RequestURI {
			case "/t%C3%A9am%2Fblue/metrics":
				n := hitsUnicode.Add(1)
				fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", (n-1)*200, (n-1)*100)
			case "/metrics":
				n := hitsBackslash.Add(1)
				fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", (n-1)*200, (n-1)*100)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		tasksRoot := t.TempDir()
		makeScenes(t, tasksRoot, map[string]string{
			"scene-unicode-esc": fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srv.URL+"/téam%2Fblue/v1"),
			"scene-backslash":   fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srv.URL+`/tenants\%2e%2e/v1`),
		})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-unicode-esc", "scene-backslash"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix9-whatwg-path",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite: %v", err)
		}
		if hitsUnicode.Load() != 2 || hitsBackslash.Load() != 2 {
			t.Fatalf("hits = (unicode=%d, backslash=%d), want (2, 2); seenURIs=%v", hitsUnicode.Load(), hitsBackslash.Load(), seenURIs)
		}
		raw, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-fix9-whatwg-path", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 200 {
			t.Fatalf("AggregateGenTokens = %d, want 200 (100 unicode tenant + 100 backslash root)", rep.AggregateGenTokens)
		}
	})
}

func TestFix10ParallelSuiteAndSingleSceneIntegration(t *testing.T) {
	clearSuiteEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"REALISM_BENCH_POWER_CMD",
			"REALISM_BENCH_METRICS_URL",
			"REALISM_BENCH_VLLM_METRICS",
			"LMARK_VLLM_METRICS",
			"REALISM_VLLM_METRICS",
			"REALISM_BENCH_SUITE_METRICS_URL",
			"REALISM_BENCH_SUITE_METRICS_SOURCE_ID",
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_AUTH_TYPE",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"QWEN_MODEL",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
		} {
			t.Setenv(k, "")
		}
	}

	installChildHelper := func(t *testing.T) {
		t.Helper()
		orig := runParallelChild
		t.Cleanup(func() { runParallelChild = orig })
		runParallelChild = func(ctx context.Context, exe string, args, env []string, logFile *os.File) error {
			helperArgs := append([]string{"-test.run=^TestParallelSuiteCLIHelper$", "--"}, args...)
			cmd := exec.CommandContext(ctx, exe, helperArgs...)
			cmd.Env = append(env, "LMARK_TEST_PARALLEL_HELPER=1")
			if logFile != nil {
				cmd.Stdout = logFile
				cmd.Stderr = logFile
			}
			return cmd.Run()
		}
	}

	makeScenes := func(t *testing.T, tasksRoot string, sceneSettings map[string]string) {
		t.Helper()
		for sceneID, wsSettings := range sceneSettings {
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
			if wsSettings != "" {
				if err := os.MkdirAll(filepath.Join(starterDir, ".qwen"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, ".qwen", "settings.json"), []byte(wsSettings), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	t.Run("Finding 1 unit: evaluateClusterSeriesDelta enforces causal monotonicity, conservation bound, and boundary certainty", func(t *testing.T) {
		// 1. Flat windows 900, 4, 900, 4 with strictly ordered scrapes -> rejected by Rule A & Rule B.
		obsFlat := []clusterCounterObs{
			{startNS: 10, endNS: 12, val: 900, isBefore: true, childIdx: 0},
			{startNS: 20, endNS: 22, val: 4, isBefore: true, childIdx: 1},
			{startNS: 50, endNS: 52, val: 900, isBefore: false, childIdx: 0},
			{startNS: 60, endNS: 62, val: 4, isBefore: false, childIdx: 1},
		}
		if delta, ok := evaluateClusterSeriesDelta(obsFlat, 0, true); ok || delta != 0 {
			t.Fatalf("flatwindows ordered got (%d, %v), want (0, false)", delta, ok)
		}

		// 2. Flat windows even if all 4 scrape timestamps overlap -> rejected by Rule B (896 > 0).
		obsOverlapFlat := []clusterCounterObs{
			{startNS: 10, endNS: 100, val: 900, isBefore: true, childIdx: 0},
			{startNS: 10, endNS: 100, val: 4, isBefore: true, childIdx: 1},
			{startNS: 10, endNS: 100, val: 900, isBefore: false, childIdx: 0},
			{startNS: 10, endNS: 100, val: 4, isBefore: false, childIdx: 1},
		}
		if delta, ok := evaluateClusterSeriesDelta(obsOverlapFlat, 0, true); ok || delta != 0 {
			t.Fatalf("flatwindows overlapping got (%d, %v), want (0, false)", delta, ok)
		}

		// 3. Monotonic rise 10, 10, 30, 30 -> accepted with delta 20.
		obsPrompt := []clusterCounterObs{
			{startNS: 10, endNS: 12, val: 10, isBefore: true, childIdx: 0},
			{startNS: 20, endNS: 22, val: 10, isBefore: true, childIdx: 1},
			{startNS: 50, endNS: 52, val: 30, isBefore: false, childIdx: 0},
			{startNS: 60, endNS: 62, val: 30, isBefore: false, childIdx: 1},
		}
		if delta, ok := evaluateClusterSeriesDelta(obsPrompt, 40, true); !ok || delta != 20 {
			t.Fatalf("monotonic prompt got (%d, %v), want (20, true)", delta, ok)
		}

		// 4. Incomplete child (503 after) with overlapping differing baselines (4 vs 900) -> rejected by Rule C.
		obsUncertain := []clusterCounterObs{
			{startNS: 10, endNS: 20, val: 4, isBefore: true, childIdx: 0},
			{startNS: 12, endNS: 18, val: 900, isBefore: true, childIdx: 1},
			{startNS: 50, endNS: 55, val: 900, isBefore: false, childIdx: 1},
		}
		if delta, ok := evaluateClusterSeriesDelta(obsUncertain, 0, false); ok || delta != 0 {
			t.Fatalf("uncertain overlapping baselines got (%d, %v), want (0, false)", delta, ok)
		}

		// 5. Incomplete child (503 after) with equal overlapping baselines (0 vs 0) -> accepted with delta 100.
		obsEqualBase := []clusterCounterObs{
			{startNS: 10, endNS: 20, val: 0, isBefore: true, childIdx: 0},
			{startNS: 12, endNS: 18, val: 0, isBefore: true, childIdx: 1},
			{startNS: 50, endNS: 55, val: 100, isBefore: false, childIdx: 1},
		}
		if delta, ok := evaluateClusterSeriesDelta(obsEqualBase, 0, false); !ok || delta != 100 {
			t.Fatalf("equal overlapping baselines got (%d, %v), want (100, true)", delta, ok)
		}
	})

	t.Run("Finding 1 integration (flatwindows): 900, 4, 900, 4 gen + 10->30 prompt yields 0 gen and 20 prompt", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)

		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 0\n")
		}))
		defer srvA.Close()

		// Deterministic Astra flatwindows sequence:
		// 1st scrape (child 1 before): prompt=10, gen=900
		// 2nd scrape (child 2 before): prompt=10, gen=4
		// 3rd scrape (child 1 after):  prompt=30, gen=900
		// 4th scrape (child 2 after):  prompt=30, gen=4
		child1BaselineDone := make(chan struct{})
		var closeBaselineOnce sync.Once
		var scrapesB atomic.Int64
		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch scrapesB.Add(1) {
			case 1:
				fmt.Fprint(w, "vllm:prompt_tokens_total 10\nvllm:generation_tokens_total 900\n")
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				closeBaselineOnce.Do(func() { close(child1BaselineDone) })
			case 2:
				fmt.Fprint(w, "vllm:prompt_tokens_total 10\nvllm:generation_tokens_total 4\n")
			case 3:
				fmt.Fprint(w, "vllm:prompt_tokens_total 30\nvllm:generation_tokens_total 900\n")
			default:
				fmt.Fprint(w, "vllm:prompt_tokens_total 30\nvllm:generation_tokens_total 4\n")
			}
		}))
		defer srvB.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvA.URL+"/v1")), 0o644)
		tasksRoot := t.TempDir()
		wsCfgB := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvB.URL+"/v1")
		makeScenes(t, tasksRoot, map[string]string{
			"scene-flat-1": wsCfgB,
			"scene-flat-2": wsCfgB,
		})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)
		baseRunChild := runParallelChild
		runParallelChild = func(ctx context.Context, exe string, args, env []string, logFile *os.File) error {
			for _, a := range args {
				if a == "scene-flat-2" {
					select {
					case <-child1BaselineDone:
					case <-ctx.Done():
						return ctx.Err()
					}
					break
				}
			}
			return baseRunChild(ctx, exe, args, env, logFile)
		}

		// Deterministic barrier: child 1 completes baseline #1 (900) strictly before child 2 launches
		// for baseline #2 (4), both baselines complete before either final starts, AND
		// scene-flat-1 completes its final scrape (900) strictly before scene-flat-2 starts its final scrape (4).
		suiteDir := filepath.Join(storeRoot, "suites", "suite-fix10-flatwindows")
		customCmd := twoChildBarrierCmd(t, "scene-flat-1", "scene-flat-2", "", "", filepath.Join(suiteDir, "scene-flat-1.telemetry.json"))

		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-flat-1", "scene-flat-2"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix10-flatwindows",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    customCmd,
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(flatwindows): %v", err)
		}
		t1, t2 := assertTwoChildScrapePhases(t, suiteDir, "scene-flat-1", "scene-flat-2", false, true)
		if !t1.MetricsBeforeOK || !t1.MetricsAfterOK || t1.MetricsBeforeGen != 900 || t1.MetricsAfterGen != 900 || t1.MetricsBeforePrompt != 10 || t1.MetricsAfterPrompt != 30 {
			t.Fatalf("scene-flat-1 telemetry = (prompt %v->%v, gen %v->%v), want (10->30, 900->900)",
				t1.MetricsBeforePrompt, t1.MetricsAfterPrompt, t1.MetricsBeforeGen, t1.MetricsAfterGen)
		}
		if !t2.MetricsBeforeOK || !t2.MetricsAfterOK || t2.MetricsBeforeGen != 4 || t2.MetricsAfterGen != 4 || t2.MetricsBeforePrompt != 10 || t2.MetricsAfterPrompt != 30 {
			t.Fatalf("scene-flat-2 telemetry = (prompt %v->%v, gen %v->%v), want (10->30, 4->4)",
				t2.MetricsBeforePrompt, t2.MetricsAfterPrompt, t2.MetricsBeforeGen, t2.MetricsAfterGen)
		}
		raw, err := os.ReadFile(filepath.Join(suiteDir, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), srvB.URL) || strings.Contains(string(raw), "metrics_before_start_unix_ns") {
			t.Fatalf("suite.json leaked internal telemetry or URL: %s", string(raw))
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 0 {
			t.Fatalf("flatwindows suite.json AggregateGenTokens = %d, want 0 (NOT 896)", rep.AggregateGenTokens)
		}

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		var sumPrompt, sumGen int64
		for _, r := range rep.Results {
			if r.OutputTokens != 0 {
				t.Fatalf("flatwindows scene %s summary OutputTokens = %d, want 0", r.Scene, r.OutputTokens)
			}
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if b.Meta.Usage == nil {
				t.Fatalf("child %s missing Usage", r.Scene)
			}
			if b.Meta.Usage.OutputTokens != 0 {
				t.Fatalf("flatwindows bundle %s OutputTokens = %d, want 0", r.Scene, b.Meta.Usage.OutputTokens)
			}
			sumPrompt += b.Meta.Usage.InputTokens
			sumGen += b.Meta.Usage.OutputTokens
		}
		if sumGen != 0 || sumPrompt != 20 {
			t.Fatalf("flatwindows bundle sums = (prompt=%d, gen=%d), want (20, 0)", sumPrompt, sumGen)
		}
	})

	t.Run("Finding 2 integration (missinggen + absentgen): omitted gen series on before scrape yields 0 gen and 20 prompt", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)

		// 1. Single-scene (missinggen): initial scrape has prompt=10 only, final has prompt=30 + gen=40000.
		var singleHits atomic.Int64
		srvSingle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if singleHits.Add(1) == 1 {
				fmt.Fprint(w, "vllm:prompt_tokens_total 10\n")
			} else {
				fmt.Fprint(w, "vllm:prompt_tokens_total 30\nvllm:generation_tokens_total 40000\n")
			}
		}))
		defer srvSingle.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvSingle.URL+"/v1")), 0o644)
		tasksRoot := t.TempDir()
		makeScenes(t, tasksRoot, map[string]string{"scene-mg": ""})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		taskObj, err := tasks.Load("scene-mg")
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := runner.Execute(context.Background(), store, runner.RunRequest{
			Task:       taskObj,
			User:       "tester",
			Harness:    "qwen",
			Model:      "station/weights",
			CustomCmd:  "true",
			DisableHUD: true,
			SkipPower:  true,
		})
		if err != nil {
			t.Fatalf("runner.Execute(missinggen): %v", err)
		}
		if bundle.Meta.Usage == nil || bundle.Meta.Usage.InputTokens != 20 || bundle.Meta.Usage.OutputTokens != 0 {
			t.Fatalf("missinggen single-scene Usage = %+v, want InputTokens=20 OutputTokens=0 (NOT 40000)", bundle.Meta.Usage)
		}

		// 2. Parallel matched-parent (absentgen-matched): parent before has prompt=10 only, after has prompt=30 + gen=40000.
		var matchedHits atomic.Int64
		srvMatched := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if matchedHits.Add(1) == 1 {
				fmt.Fprint(w, "vllm:prompt_tokens_total 10\n")
			} else {
				fmt.Fprint(w, "vllm:prompt_tokens_total 30\nvllm:generation_tokens_total 40000\n")
			}
		}))
		defer srvMatched.Close()
		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvMatched.URL+"/v1")), 0o644)
		makeScenes(t, tasksRoot, map[string]string{
			"scene-agm-1": "",
			"scene-agm-2": "",
		})
		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-agm-1", "scene-agm-2"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix10-absentgen-matched",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "sleep 0.25",
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(absentgen-matched): %v", err)
		}
		rawM, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-fix10-absentgen-matched", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var repM SuiteRunReport
		if err := json.Unmarshal(rawM, &repM); err != nil {
			t.Fatal(err)
		}
		if repM.AggregateGenTokens != 0 {
			t.Fatalf("absentgen-matched AggregateGenTokens = %d, want 0 (NOT 40000)", repM.AggregateGenTokens)
		}
		var sumPromptM, sumGenM int64
		for _, r := range repM.Results {
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if b.Meta.Usage != nil {
				sumPromptM += b.Meta.Usage.InputTokens
				sumGenM += b.Meta.Usage.OutputTokens
			}
		}
		if sumPromptM != 20 || sumGenM != 0 {
			t.Fatalf("absentgen-matched sums = (prompt=%d, gen=%d), want (20, 0)", sumPromptM, sumGenM)
		}

		// 3. Parallel independent-counter (absentgen-indep): 2 overlapping children on B whose before scrapes omit gen.
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 0\n")
		}))
		defer srvA.Close()
		var indepHits atomic.Int64
		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if indepHits.Add(1) <= 2 {
				fmt.Fprint(w, "vllm:prompt_tokens_total 10\n")
			} else {
				fmt.Fprint(w, "vllm:prompt_tokens_total 30\nvllm:generation_tokens_total 40000\n")
			}
		}))
		defer srvB.Close()
		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvA.URL+"/v1")), 0o644)
		wsCfgB := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvB.URL+"/v1")
		makeScenes(t, tasksRoot, map[string]string{
			"scene-agi-1": wsCfgB,
			"scene-agi-2": wsCfgB,
		})
		customCmdAGI := twoChildBarrierCmd(t, "scene-agi-1", "scene-agi-2", "", "", "")
		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-agi-1", "scene-agi-2"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix10-absentgen-indep",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    customCmdAGI,
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(absentgen-indep): %v", err)
		}
		assertTwoChildScrapePhases(t, filepath.Join(storeRoot, "suites", "suite-fix10-absentgen-indep"), "scene-agi-1", "scene-agi-2", false, false)
		rawI, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-fix10-absentgen-indep", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var repI SuiteRunReport
		if err := json.Unmarshal(rawI, &repI); err != nil {
			t.Fatal(err)
		}
		if repI.AggregateGenTokens != 0 {
			t.Fatalf("absentgen-indep AggregateGenTokens = %d, want 0 (NOT 40000)", repI.AggregateGenTokens)
		}
		var sumPromptI, sumGenI int64
		for _, r := range repI.Results {
			if r.OutputTokens != 0 {
				t.Fatalf("absentgen-indep scene %s OutputTokens = %d, want 0", r.Scene, r.OutputTokens)
			}
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if b.Meta.Usage != nil {
				sumPromptI += b.Meta.Usage.InputTokens
				sumGenI += b.Meta.Usage.OutputTokens
			}
		}
		if sumPromptI != 20 || sumGenI != 0 {
			t.Fatalf("absentgen-indep sums = (prompt=%d, gen=%d), want (20, 0)", sumPromptI, sumGenI)
		}
	})

	t.Run("Finding 3 integration (slashquery): explicit --metrics-url preserves trailing slash + query and strips fragment", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)
		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"https://remote.example/v1"}]}}`), 0o644)

		var mu sync.Mutex
		var seenURIs []string
		var hits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seenURIs = append(seenURIs, r.RequestURI)
			mu.Unlock()
			if r.RequestURI != "/tenant/metrics/?engine=B" {
				http.NotFound(w, r)
				return
			}
			n := hits.Add(1)
			fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", (n-1)*200, (n-1)*100)
		}))
		defer srv.Close()

		tasksRoot := t.TempDir()
		makeScenes(t, tasksRoot, map[string]string{"scene-sq": ""})
		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		taskObj, err := tasks.Load("scene-sq")
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := runner.Execute(context.Background(), store, runner.RunRequest{
			Task:           taskObj,
			User:           "tester",
			Harness:        "qwen",
			Model:          "station/weights",
			CustomCmd:      "true",
			DisableHUD:     true,
			SkipPower:      true,
			VLLMMetricsURL: srv.URL + "/tenant/metrics/?engine=B#local",
		})
		if err != nil {
			t.Fatalf("runner.Execute(slashquery): %v", err)
		}
		if bundle.Meta.Usage == nil || bundle.Meta.Usage.OutputTokens != 100 || hits.Load() != 2 {
			t.Fatalf("single-scene slashquery got usage=%+v hits=%d uris=%v, want OutputTokens=100 hits=2", bundle.Meta.Usage, hits.Load(), seenURIs)
		}

		// Parallel suite with explicit --metrics-url .../tenant/metrics/?engine=B#local
		hits.Store(0)
		mu.Lock()
		seenURIs = nil
		mu.Unlock()
		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-sq"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix10-slashquery",
			Concurrency:  1,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			VLLMMetrics:  srv.URL + "/tenant/metrics/?engine=B#local",
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(slashquery): %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-fix10-slashquery", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 100 || hits.Load() != 2 {
			t.Fatalf("parallel slashquery got aggGen=%d hits=%d uris=%v, want 100 / 2", rep.AggregateGenTokens, hits.Load(), seenURIs)
		}
	})

	t.Run("Finding 4 integration: single-scene wire fidelity for pipe, caret, tab, and literal percent routes", func(t *testing.T) {
		cases := []struct {
			name    string
			suffix  string
			wantURI string
		}{
			{"pipe", "/team|blue%2Ftwo/v1", "/team|blue%2Ftwo/metrics"},
			{"caret", "/team^blue%2Ftwo/v1", "/team^blue%2Ftwo/metrics"},
			{"tab", "/team\tblue%2Ftwo/v1", "/teamblue%2Ftwo/metrics"},
			{"percent", "/100%ready%2Fblue/v1", "/100%ready%2Fblue/metrics"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearSuiteEnv(t)
				home := t.TempDir()
				storeRoot := t.TempDir()
				qwenHome := filepath.Join(home, ".qwen")
				_ = os.MkdirAll(qwenHome, 0o755)

				var mu sync.Mutex
				var seenURIs []string
				var hits atomic.Int64
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer ln.Close()
				go func() {
					for {
						conn, err := ln.Accept()
						if err != nil {
							return
						}
						go func(c net.Conn) {
							defer c.Close()
							br := bufio.NewReader(c)
							reqLine, err := br.ReadString('\n')
							if err != nil {
								return
							}
							parts := strings.Fields(reqLine)
							if len(parts) < 2 {
								return
							}
							reqTarget := parts[1]
							for {
								line, err := br.ReadString('\n')
								if err != nil || strings.TrimRight(line, "\r\n") == "" {
									break
								}
							}
							mu.Lock()
							seenURIs = append(seenURIs, reqTarget)
							mu.Unlock()
							if reqTarget != tc.wantURI {
								fmt.Fprintf(c, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
								return
							}
							n := hits.Add(1)
							body := fmt.Sprintf("vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", (n-1)*200, (n-1)*100)
							fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
						}(conn)
					}
				}()
				srvURL := "http://" + ln.Addr().String()

				cfgJSON, err := json.Marshal(map[string]any{
					"modelProviders": map[string]any{
						"openai": []map[string]any{
							{"id": "station/weights", "baseUrl": srvURL + tc.suffix},
						},
					},
					"model": map[string]any{"name": "station/weights"},
				})
				if err != nil {
					t.Fatal(err)
				}
				_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), cfgJSON, 0o644)

				tasksRoot := t.TempDir()
				makeScenes(t, tasksRoot, map[string]string{"scene-wire": ""})
				t.Setenv("HOME", home)
				t.Setenv("REALISM_BENCH_HOME", storeRoot)
				t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
				t.Setenv("QWEN_HOME", qwenHome)

				store, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				taskObj, err := tasks.Load("scene-wire")
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := runner.Execute(context.Background(), store, runner.RunRequest{
					Task:       taskObj,
					User:       "tester",
					Harness:    "qwen",
					Model:      "station/weights",
					CustomCmd:  "true",
					DisableHUD: true,
					SkipPower:  true,
				})
				if err != nil {
					t.Fatalf("runner.Execute(%s): %v", tc.name, err)
				}
				if bundle.Meta.Usage == nil || bundle.Meta.Usage.OutputTokens != 100 || hits.Load() != 2 {
					t.Fatalf("%s got usage=%+v hits=%d uris=%v, want OutputTokens=100 hits=2 uri=%q", tc.name, bundle.Meta.Usage, hits.Load(), seenURIs, tc.wantURI)
				}
			})
		}
	})

	t.Run("Fix11 Finding 1 unit: overlapping differing baselines suppress fallback even when all children complete", func(t *testing.T) {
		// Astra flat_replicas: 900, 4, 900, 900 with both baselines overlapping and both children complete.
		obsFlatReplicas := []clusterCounterObs{
			{startNS: 10, endNS: 25, val: 900, isBefore: true, childIdx: 0},
			{startNS: 10, endNS: 25, val: 4, isBefore: true, childIdx: 1},
			{startNS: 50, endNS: 55, val: 900, isBefore: false, childIdx: 0},
			{startNS: 60, endNS: 65, val: 900, isBefore: false, childIdx: 1},
		}
		if delta, ok := evaluateClusterSeriesDelta(obsFlatReplicas, 896, true); ok || delta != 0 {
			t.Fatalf("flat_replicas overlapping differing baselines got (%d, %v), want (0, false)", delta, ok)
		}
		// Control: equal overlapping baselines (10 == 10) and equal overlapping finals (30 == 30) still pass.
		obsEqual := []clusterCounterObs{
			{startNS: 10, endNS: 25, val: 10, isBefore: true, childIdx: 0},
			{startNS: 10, endNS: 25, val: 10, isBefore: true, childIdx: 1},
			{startNS: 50, endNS: 65, val: 30, isBefore: false, childIdx: 0},
			{startNS: 50, endNS: 65, val: 30, isBefore: false, childIdx: 1},
		}
		if delta, ok := evaluateClusterSeriesDelta(obsEqual, 40, true); !ok || delta != 20 {
			t.Fatalf("equal overlapping boundaries got (%d, %v), want (20, true)", delta, ok)
		}
	})

	t.Run("Fix11 Finding 1 integration (flat_replicas): concurrent held baselines 900, 4, 900, 900 yield 0 gen and 20 prompt", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)

		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 0\n")
		}))
		defer srvA.Close()

		// Hold BOTH baseline scrapes open concurrently until both arrive, then return 900 and 4.
		// Subsequent final scrapes return 900 and 900 (prompt advances 10 -> 30).
		var scrapesB atomic.Int64
		bothBaselinesReady := make(chan struct{})
		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := scrapesB.Add(1)
			switch n {
			case 1:
				select {
				case <-bothBaselinesReady:
				case <-time.After(1800 * time.Millisecond):
				}
				fmt.Fprint(w, "vllm:prompt_tokens_total 10\nvllm:generation_tokens_total 900\n")
			case 2:
				close(bothBaselinesReady)
				time.Sleep(25 * time.Millisecond)
				fmt.Fprint(w, "vllm:prompt_tokens_total 10\nvllm:generation_tokens_total 4\n")
			default:
				fmt.Fprint(w, "vllm:prompt_tokens_total 30\nvllm:generation_tokens_total 900\n")
			}
		}))
		defer srvB.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvA.URL+"/v1")), 0o644)
		tasksRoot := t.TempDir()
		wsCfgB := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvB.URL+"/v1")
		makeScenes(t, tasksRoot, map[string]string{
			"scene-rep-1": wsCfgB,
			"scene-rep-2": wsCfgB,
		})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		suiteDir := filepath.Join(storeRoot, "suites", "suite-fix11-flat-replicas")
		customCmd := twoChildBarrierCmd(t, "scene-rep-1", "scene-rep-2", "", "", "")
		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-rep-1", "scene-rep-2"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix11-flat-replicas",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    customCmd,
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(flat_replicas): %v", err)
		}
		assertTwoChildScrapePhases(t, suiteDir, "scene-rep-1", "scene-rep-2", true, false)
		raw, err := os.ReadFile(filepath.Join(suiteDir, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), srvB.URL) || strings.Contains(string(raw), "metrics_before_gen_series") {
			t.Fatalf("suite.json leaked internal telemetry: %s", string(raw))
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 0 {
			t.Fatalf("flat_replicas suite.json AggregateGenTokens = %d, want 0 (NOT 896)", rep.AggregateGenTokens)
		}

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		var sumPrompt, sumGen int64
		for _, r := range rep.Results {
			if r.OutputTokens != 0 {
				t.Fatalf("flat_replicas scene %s summary OutputTokens = %d, want 0", r.Scene, r.OutputTokens)
			}
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if b.Meta.Usage == nil {
				t.Fatalf("child %s missing Usage", r.Scene)
			}
			sumPrompt += b.Meta.Usage.InputTokens
			sumGen += b.Meta.Usage.OutputTokens
		}
		if sumPrompt != 20 || sumGen != 0 {
			t.Fatalf("flat_replicas bundle sums = (prompt=%d, gen=%d), want (20, 0)", sumPrompt, sumGen)
		}
	})

	t.Run("Fix11 Finding 2 integration (labels): new labeled series suppressed across single, parent-matched, and independent-cluster suites", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)
		tasksRoot := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}

		// 1. Single-scene labels fixture.
		var singleHits atomic.Int64
		srvSingle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if singleHits.Add(1) == 1 {
				fmt.Fprint(w, "vllm:prompt_tokens_total{model_name=\"alpha\"} 10\nvllm:generation_tokens_total{model_name=\"alpha\"} 500\n")
			} else {
				fmt.Fprint(w, "vllm:prompt_tokens_total{model_name=\"alpha\"} 30\nvllm:generation_tokens_total{model_name=\"alpha\"} 500\nvllm:generation_tokens_total{model_name=\"beta\"} 40000\n")
			}
		}))
		defer srvSingle.Close()
		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvSingle.URL+"/v1")), 0o644)
		makeScenes(t, tasksRoot, map[string]string{"scene-lbl-single": ""})
		taskObj, err := tasks.Load("scene-lbl-single")
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := runner.Execute(context.Background(), store, runner.RunRequest{
			Task:       taskObj,
			User:       "tester",
			Harness:    "qwen",
			Model:      "station/weights",
			CustomCmd:  "true",
			DisableHUD: true,
			SkipPower:  true,
		})
		if err != nil {
			t.Fatalf("runner.Execute(labels): %v", err)
		}
		if bundle.Meta.Usage == nil || bundle.Meta.Usage.InputTokens != 20 || bundle.Meta.Usage.OutputTokens != 0 {
			t.Fatalf("single-scene labels Usage = %+v, want InputTokens=20 OutputTokens=0 (NOT 40000)", bundle.Meta.Usage)
		}

		// 2. Parent-matched parallel suite labels fixture.
		var matchedHits atomic.Int64
		srvMatched := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if matchedHits.Add(1) == 1 {
				fmt.Fprint(w, "vllm:prompt_tokens_total{model_name=\"alpha\"} 10\nvllm:generation_tokens_total{model_name=\"alpha\"} 500\n")
			} else {
				fmt.Fprint(w, "vllm:prompt_tokens_total{model_name=\"alpha\"} 30\nvllm:generation_tokens_total{model_name=\"alpha\"} 500\nvllm:generation_tokens_total{model_name=\"beta\"} 40000\n")
			}
		}))
		defer srvMatched.Close()
		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvMatched.URL+"/v1")), 0o644)
		makeScenes(t, tasksRoot, map[string]string{"scene-lblm-1": "", "scene-lblm-2": ""})
		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-lblm-1", "scene-lblm-2"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix11-labels-matched",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "sleep 0.2",
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(labels-matched): %v", err)
		}
		rawM, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-fix11-labels-matched", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var repM SuiteRunReport
		if err := json.Unmarshal(rawM, &repM); err != nil {
			t.Fatal(err)
		}
		if repM.AggregateGenTokens != 0 {
			t.Fatalf("labels-matched AggregateGenTokens = %d, want 0", repM.AggregateGenTokens)
		}
		var sumPM, sumGM int64
		for _, r := range repM.Results {
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if b.Meta.Usage != nil {
				sumPM += b.Meta.Usage.InputTokens
				sumGM += b.Meta.Usage.OutputTokens
			}
		}
		if sumPM != 20 || sumGM != 0 {
			t.Fatalf("labels-matched sums = (prompt=%d, gen=%d), want (20, 0)", sumPM, sumGM)
		}

		// 3. Independent-cluster parallel suite labels fixture.
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 0\n")
		}))
		defer srvA.Close()
		var indepHits atomic.Int64
		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if indepHits.Add(1) <= 2 {
				fmt.Fprint(w, "vllm:prompt_tokens_total{model_name=\"alpha\"} 10\nvllm:generation_tokens_total{model_name=\"alpha\"} 500\n")
			} else {
				fmt.Fprint(w, "vllm:prompt_tokens_total{model_name=\"alpha\"} 30\nvllm:generation_tokens_total{model_name=\"alpha\"} 500\nvllm:generation_tokens_total{model_name=\"beta\"} 40000\n")
			}
		}))
		defer srvB.Close()
		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvA.URL+"/v1")), 0o644)
		wsCfgB := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvB.URL+"/v1")
		makeScenes(t, tasksRoot, map[string]string{"scene-lbli-1": wsCfgB, "scene-lbli-2": wsCfgB})
		customCmdLblI := twoChildBarrierCmd(t, "scene-lbli-1", "scene-lbli-2", "", "", "")
		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-lbli-1", "scene-lbli-2"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix11-labels-indep",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    customCmdLblI,
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(labels-indep): %v", err)
		}
		assertTwoChildScrapePhases(t, filepath.Join(storeRoot, "suites", "suite-fix11-labels-indep"), "scene-lbli-1", "scene-lbli-2", false, false)
		rawI, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-fix11-labels-indep", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var repI SuiteRunReport
		if err := json.Unmarshal(rawI, &repI); err != nil {
			t.Fatal(err)
		}
		if repI.AggregateGenTokens != 0 {
			t.Fatalf("labels-indep AggregateGenTokens = %d, want 0", repI.AggregateGenTokens)
		}
		var sumPI, sumGI int64
		for _, r := range repI.Results {
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if b.Meta.Usage != nil {
				sumPI += b.Meta.Usage.InputTokens
				sumGI += b.Meta.Usage.OutputTokens
			}
		}
		if sumPI != 20 || sumGI != 0 {
			t.Fatalf("labels-indep sums = (prompt=%d, gen=%d), want (20, 0)", sumPI, sumGI)
		}

		// 4. Multi-label matching control in independent cluster (alpha 500->530, beta 1000->1070 -> 100).
		var ctrlHits atomic.Int64
		srvCtrl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ctrlHits.Add(1) <= 2 {
				fmt.Fprint(w, "vllm:prompt_tokens_total{b=\"2\",a=\"1\"} 10\nvllm:generation_tokens_total{b=\"2\",a=\"1\"} 500\nvllm:generation_tokens_total{b=\"2\",a=\"2\"} 1000\n")
			} else {
				fmt.Fprint(w, "vllm:prompt_tokens_total{a=\"1\",b=\"2\"} 30\nvllm:generation_tokens_total{a=\"1\",b=\"2\"} 530\nvllm:generation_tokens_total{a=\"2\",b=\"2\",empty=\"\"} 1070\n")
			}
		}))
		defer srvCtrl.Close()
		wsCfgCtrl := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvCtrl.URL+"/v1")
		makeScenes(t, tasksRoot, map[string]string{"scene-lblc-1": wsCfgCtrl, "scene-lblc-2": wsCfgCtrl})
		customCmdLblC := twoChildBarrierCmd(t, "scene-lblc-1", "scene-lblc-2", "", "", "")
		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-lblc-1", "scene-lblc-2"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix11-labels-ctrl",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    customCmdLblC,
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(labels-ctrl): %v", err)
		}
		assertTwoChildScrapePhases(t, filepath.Join(storeRoot, "suites", "suite-fix11-labels-ctrl"), "scene-lblc-1", "scene-lblc-2", false, false)
		rawC, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-fix11-labels-ctrl", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var repC SuiteRunReport
		if err := json.Unmarshal(rawC, &repC); err != nil {
			t.Fatal(err)
		}
		if repC.AggregateGenTokens != 100 {
			t.Fatalf("labels-ctrl AggregateGenTokens = %d, want 100", repC.AggregateGenTokens)
		}
	})

	t.Run("Fix11 Finding 3 integration (stamp): timestamped NaN baseline yields 20 prompt and 0 gen", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)

		var hits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) == 1 {
				fmt.Fprint(w, "vllm:prompt_tokens_total 10 1700000000000\nvllm:generation_tokens_total NaN 1700000000000\n")
			} else {
				fmt.Fprint(w, "vllm:prompt_tokens_total 30 1700000005000\nvllm:generation_tokens_total 40000 1700000005000\n")
			}
		}))
		defer srv.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srv.URL+"/v1")), 0o644)
		tasksRoot := t.TempDir()
		makeScenes(t, tasksRoot, map[string]string{"scene-stamp": ""})
		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		taskObj, err := tasks.Load("scene-stamp")
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := runner.Execute(context.Background(), store, runner.RunRequest{
			Task:       taskObj,
			User:       "tester",
			Harness:    "qwen",
			Model:      "station/weights",
			CustomCmd:  "true",
			DisableHUD: true,
			SkipPower:  true,
		})
		if err != nil {
			t.Fatalf("runner.Execute(stamp): %v", err)
		}
		if bundle.Meta.Usage == nil || bundle.Meta.Usage.InputTokens != 20 || bundle.Meta.Usage.OutputTokens != 0 {
			t.Fatalf("stamp Usage = %+v, want InputTokens=20 OutputTokens=0 (NOT 5000)", bundle.Meta.Usage)
		}
	})

	t.Run("Fix11 Finding 4 integration (redirect): explicit /tenant/scrape -> 302 Location: counters -> /tenant/counters", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)
		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"https://remote.example/v1"}]}}`), 0o644)

		var mu sync.Mutex
		var seenURIs []string
		var counterHits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seenURIs = append(seenURIs, r.RequestURI)
			mu.Unlock()
			switch r.RequestURI {
			case "/tenant/scrape":
				w.Header().Set("Location", "counters")
				w.WriteHeader(http.StatusFound)
			case "/tenant/counters":
				n := counterHits.Add(1)
				fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", (n-1)*20, (n-1)*100)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		tasksRoot := t.TempDir()
		makeScenes(t, tasksRoot, map[string]string{"scene-redir": ""})
		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		taskObj, err := tasks.Load("scene-redir")
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := runner.Execute(context.Background(), store, runner.RunRequest{
			Task:           taskObj,
			User:           "tester",
			Harness:        "qwen",
			Model:          "station/weights",
			CustomCmd:      "true",
			DisableHUD:     true,
			SkipPower:      true,
			VLLMMetricsURL: srv.URL + "/tenant/scrape",
		})
		if err != nil {
			t.Fatalf("runner.Execute(redirect): %v", err)
		}
		if bundle.Meta.Usage == nil || bundle.Meta.Usage.InputTokens != 20 || bundle.Meta.Usage.OutputTokens != 100 {
			t.Fatalf("redirect Usage = %+v, want InputTokens=20 OutputTokens=100 (uris=%v)", bundle.Meta.Usage, seenURIs)
		}
		want := []string{"/tenant/scrape", "/tenant/counters", "/tenant/scrape", "/tenant/counters"}
		if len(seenURIs) != len(want) {
			t.Fatalf("redirect URIs = %v, want %v", seenURIs, want)
		}
		for i := range want {
			if seenURIs[i] != want[i] {
				t.Fatalf("redirect URI[%d] = %q, want %q (all=%v)", i, seenURIs[i], want[i], seenURIs)
			}
		}
	})

	t.Run("Fix11 Finding 5 & 6 integration (doublepipe, doublepercent, endspace): raw wire parity through CLI", func(t *testing.T) {
		// 1. Finding 5: double-leading-slash baseUrls derived to //team|blue%2Ftwo/metrics and //100%ready%2Fblue/metrics.
		for _, tc := range []struct {
			name    string
			suffix  string
			wantURI string
		}{
			{"doublepipe", "//team|blue%2Ftwo/v1", "//team|blue%2Ftwo/metrics"},
			{"doublepercent", "//100%ready%2Fblue/v1", "//100%ready%2Fblue/metrics"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clearSuiteEnv(t)
				home := t.TempDir()
				storeRoot := t.TempDir()
				qwenHome := filepath.Join(home, ".qwen")
				_ = os.MkdirAll(qwenHome, 0o755)

				var mu sync.Mutex
				var seenURIs []string
				var hits atomic.Int64
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer ln.Close()
				go func() {
					for {
						conn, err := ln.Accept()
						if err != nil {
							return
						}
						go func(c net.Conn) {
							defer c.Close()
							br := bufio.NewReader(c)
							reqLine, err := br.ReadString('\n')
							if err != nil {
								return
							}
							parts := strings.Fields(reqLine)
							if len(parts) < 2 {
								return
							}
							reqTarget := parts[1]
							for {
								line, err := br.ReadString('\n')
								if err != nil || strings.TrimRight(line, "\r\n") == "" {
									break
								}
							}
							mu.Lock()
							seenURIs = append(seenURIs, reqTarget)
							mu.Unlock()
							if reqTarget != tc.wantURI {
								fmt.Fprintf(c, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
								return
							}
							n := hits.Add(1)
							body := fmt.Sprintf("vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", (n-1)*20, (n-1)*100)
							fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
						}(conn)
					}
				}()
				srvURL := "http://" + ln.Addr().String()
				cfgJSON, _ := json.Marshal(map[string]any{
					"modelProviders": map[string]any{
						"openai": []map[string]any{{"id": "station/weights", "baseUrl": srvURL + tc.suffix}},
					},
					"model": map[string]any{"name": "station/weights"},
				})
				_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), cfgJSON, 0o644)

				tasksRoot := t.TempDir()
				makeScenes(t, tasksRoot, map[string]string{"scene-dbl": ""})
				t.Setenv("HOME", home)
				t.Setenv("REALISM_BENCH_HOME", storeRoot)
				t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
				t.Setenv("QWEN_HOME", qwenHome)

				store, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				taskObj, err := tasks.Load("scene-dbl")
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := runner.Execute(context.Background(), store, runner.RunRequest{
					Task:       taskObj,
					User:       "tester",
					Harness:    "qwen",
					Model:      "station/weights",
					CustomCmd:  "true",
					DisableHUD: true,
					SkipPower:  true,
				})
				if err != nil {
					t.Fatalf("runner.Execute(%s): %v", tc.name, err)
				}
				if bundle.Meta.Usage == nil || bundle.Meta.Usage.OutputTokens != 100 || hits.Load() != 2 {
					t.Fatalf("%s got usage=%+v hits=%d uris=%v, want OutputTokens=100 hits=2 uri=%q", tc.name, bundle.Meta.Usage, hits.Load(), seenURIs, tc.wantURI)
				}
			})
		}

		// 2. Finding 6: endspace via --metrics-url flag (cmdRun) AND LMARK_VLLM_METRICS env var.
		for _, viaEnv := range []bool{false, true} {
			mode := "flag"
			if viaEnv {
				mode = "env"
			}
			t.Run("endspace_"+mode, func(t *testing.T) {
				clearSuiteEnv(t)
				home := t.TempDir()
				storeRoot := t.TempDir()
				qwenHome := filepath.Join(home, ".qwen")
				_ = os.MkdirAll(qwenHome, 0o755)
				_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"https://remote.example/v1"}]}}`), 0o644)

				var mu sync.Mutex
				var seenURIs []string
				var hits atomic.Int64
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					seenURIs = append(seenURIs, r.RequestURI)
					mu.Unlock()
					if r.RequestURI != "/tenant/metrics?q=end%C2%A0" {
						http.NotFound(w, r)
						return
					}
					n := hits.Add(1)
					fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", (n-1)*20, (n-1)*100)
				}))
				defer srv.Close()

				tasksRoot := t.TempDir()
				makeScenes(t, tasksRoot, map[string]string{"scene-endspace": ""})
				t.Setenv("HOME", home)
				t.Setenv("REALISM_BENCH_HOME", storeRoot)
				t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
				t.Setenv("QWEN_HOME", qwenHome)
				t.Setenv("REALISM_BENCH_SKIP_POWER", "1")

				metricsURL := srv.URL + "/tenant/metrics?q=end\u00A0"
				args := []string{
					"scene-endspace",
					"--harness", "qwen",
					"--model", "station/weights",
					"--user", "tester",
					"--cmd", "true",
					"--no-hud",
					"--no-eval",
					"--no-submit",
				}
				if viaEnv {
					t.Setenv("LMARK_VLLM_METRICS", metricsURL)
				} else {
					args = append(args, "--metrics-url", metricsURL)
				}

				if err := cmdRun(context.Background(), args); err != nil {
					t.Fatalf("cmdRun(endspace_%s): %v", mode, err)
				}
				if hits.Load() != 2 {
					t.Fatalf("endspace_%s hits=%d uris=%v, want 2 hits to /tenant/metrics?q=end%%C2%%A0", mode, hits.Load(), seenURIs)
				}
				store, err := runstore.Open(storeRoot)
				if err != nil {
					t.Fatal(err)
				}
				runs, err := store.List("")
				if err != nil || len(runs) != 1 {
					t.Fatalf("expected 1 run in store, got %d (err=%v)", len(runs), err)
				}
				if runs[0].Meta.Usage == nil || runs[0].Meta.Usage.OutputTokens != 100 || runs[0].Meta.Usage.InputTokens != 20 {
					t.Fatalf("endspace_%s Usage = %+v, want InputTokens=20 OutputTokens=100", mode, runs[0].Meta.Usage)
				}
			})
		}
	})

	t.Run("Fix12 Finding 2 integration (rotate): redirect target mismatch suppressed across single, parent, and independent clusters with zero URL leaks", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		qwenRuntime := filepath.Join(home, ".qwen-runtime")
		_ = os.MkdirAll(qwenHome, 0o755)
		_ = os.MkdirAll(qwenRuntime, 0o755)
		tasksRoot := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_RUNTIME_DIR", qwenRuntime)
		installChildHelper(t)

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}

		// 1. Single-scene rotate: /rotate -> /tenant/a (10/500) then /tenant/b (30/40500) -> 0 / 0.
		var singleRot atomic.Int64
		var singleSame atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/rotate":
				if singleRot.Add(1) == 1 {
					http.Redirect(w, r, "/tenant/a", http.StatusFound)
				} else {
					http.Redirect(w, r, "/tenant/b", http.StatusFound)
				}
			case "/same":
				http.Redirect(w, r, "/tenant/same", http.StatusFound)
			case "/tenant/a":
				fmt.Fprint(w, "vllm:prompt_tokens_total 10\nvllm:generation_tokens_total 500\n")
			case "/tenant/b":
				fmt.Fprint(w, "vllm:prompt_tokens_total 30\nvllm:generation_tokens_total 40500\n")
			case "/tenant/same":
				if singleSame.Add(1) == 1 {
					fmt.Fprint(w, "vllm:prompt_tokens_total 10\nvllm:generation_tokens_total 500\n")
				} else {
					fmt.Fprint(w, "vllm:prompt_tokens_total 30\nvllm:generation_tokens_total 600\n")
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"https://remote.example/v1"}]}}`), 0o644)
		makeScenes(t, tasksRoot, map[string]string{"scene-rot-single": ""})
		taskObj, err := tasks.Load("scene-rot-single")
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := runner.Execute(context.Background(), store, runner.RunRequest{
			Task:           taskObj,
			User:           "tester",
			Harness:        "qwen",
			Model:          "station/weights",
			CustomCmd:      "true",
			DisableHUD:     true,
			SkipPower:      true,
			VLLMMetricsURL: srv.URL + "/rotate",
		})
		if err != nil {
			t.Fatalf("runner.Execute(rotate): %v", err)
		}
		if bundle.Meta.Usage == nil || bundle.Meta.Usage.InputTokens != 0 || bundle.Meta.Usage.OutputTokens != 0 {
			t.Fatalf("single rotate Usage = %+v, want 0/0 (NOT 40000)", bundle.Meta.Usage)
		}
		metaRaw, _ := os.ReadFile(filepath.Join(bundle.Dir, "meta.json"))
		if strings.Contains(string(metaRaw), "/tenant/a") || strings.Contains(string(metaRaw), "/tenant/b") || strings.Contains(string(metaRaw), "effective_url") {
			t.Fatalf("meta.json leaked effective URL: %s", string(metaRaw))
		}

		// Control: consistent redirect /same -> /tenant/same records 20 / 100.
		ctrlBundle, err := runner.Execute(context.Background(), store, runner.RunRequest{
			Task:           taskObj,
			User:           "tester",
			Harness:        "qwen",
			Model:          "station/weights",
			CustomCmd:      "true",
			DisableHUD:     true,
			SkipPower:      true,
			VLLMMetricsURL: srv.URL + "/same",
		})
		if err != nil {
			t.Fatalf("runner.Execute(same): %v", err)
		}
		if ctrlBundle.Meta.Usage == nil || ctrlBundle.Meta.Usage.InputTokens != 20 || ctrlBundle.Meta.Usage.OutputTokens != 100 {
			t.Fatalf("consistent redirect Usage = %+v, want 20/100", ctrlBundle.Meta.Usage)
		}

		// 2. Parent-matched parallel suite rotate: /rotate -> /tenant/a then /tenant/b -> 0 / 0, zero leaks.
		singleRot.Store(0)
		makeScenes(t, tasksRoot, map[string]string{"scene-rotm-1": "", "scene-rotm-2": ""})
		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-rotm-1", "scene-rotm-2"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix12-rotate-matched",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			VLLMMetrics:  srv.URL + "/rotate",
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(rotate-matched): %v", err)
		}
		suiteDirM := filepath.Join(storeRoot, "suites", "suite-fix12-rotate-matched")
		rawM, err := os.ReadFile(filepath.Join(suiteDirM, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(rawM), "/tenant/a") || strings.Contains(string(rawM), "/tenant/b") || strings.Contains(string(rawM), "effective_url") {
			t.Fatalf("rotate-matched suite.json leaked effective URL: %s", string(rawM))
		}
		var repM SuiteRunReport
		if err := json.Unmarshal(rawM, &repM); err != nil {
			t.Fatal(err)
		}
		if repM.AggregateGenTokens != 0 {
			t.Fatalf("rotate-matched AggregateGenTokens = %d, want 0", repM.AggregateGenTokens)
		}
		for _, r := range repM.Results {
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if b.Meta.Usage != nil && (b.Meta.Usage.InputTokens != 0 || b.Meta.Usage.OutputTokens != 0) {
				t.Fatalf("rotate-matched bundle %s Usage = %+v, want 0/0", r.Scene, b.Meta.Usage)
			}
		}

		// 3. Independent-cluster parallel suite rotate (preserving direct usage while suppressing fallback).
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 0\n")
		}))
		defer srvA.Close()
		var indepRot atomic.Int64
		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/metrics":
				if indepRot.Add(1) <= 2 {
					http.Redirect(w, r, "/tenant/a", http.StatusFound)
				} else {
					http.Redirect(w, r, "/tenant/b", http.StatusFound)
				}
			case "/tenant/a":
				fmt.Fprint(w, "vllm:prompt_tokens_total 10\nvllm:generation_tokens_total 500\n")
			case "/tenant/b":
				fmt.Fprint(w, "vllm:prompt_tokens_total 30\nvllm:generation_tokens_total 40500\n")
			default:
				http.NotFound(w, r)
			}
		}))
		defer srvB.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvA.URL+"/v1")), 0o644)
		wsCfgB := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvB.URL+"/v1")
		makeScenes(t, tasksRoot, map[string]string{"scene-roti-direct": wsCfgB, "scene-roti-fb": wsCfgB})
		directBody := `san="$(pwd | sed 's/[^A-Za-z0-9]/-/g')"; ` +
			`mkdir -p "$QWEN_RUNTIME_DIR/projects/$san/chats"; ` +
			`printf '{"type":"assistant","uuid":"urot","cwd":"%s","usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":25,"totalTokenCount":75}}\n' "$(pwd)" > "$QWEN_RUNTIME_DIR/projects/$san/chats/sess.jsonl"`
		customCmd := twoChildBarrierCmd(t, "scene-roti-direct", "scene-roti-fb", directBody, "", "")
		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-roti-direct", "scene-roti-fb"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix12-rotate-indep",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    customCmd,
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(rotate-indep): %v", err)
		}
		suiteDirI := filepath.Join(storeRoot, "suites", "suite-fix12-rotate-indep")
		t1, t2 := assertTwoChildScrapePhases(t, suiteDirI, "scene-roti-direct", "scene-roti-fb", false, false)
		wantIDA := runner.MetricsSourceID(srvB.URL + "/tenant/a")
		wantIDB := runner.MetricsSourceID(srvB.URL + "/tenant/b")
		if t1.MetricsBeforeEffectiveID != wantIDA || t1.MetricsAfterEffectiveID != wantIDB ||
			t2.MetricsBeforeEffectiveID != wantIDA || t2.MetricsAfterEffectiveID != wantIDB {
			t.Fatalf("unexpected rotate-indep effective IDs: t1=(%q -> %q) t2=(%q -> %q), want (%q -> %q)",
				t1.MetricsBeforeEffectiveID, t1.MetricsAfterEffectiveID, t2.MetricsBeforeEffectiveID, t2.MetricsAfterEffectiveID, wantIDA, wantIDB)
		}
		rawI, err := os.ReadFile(filepath.Join(suiteDirI, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(rawI), "/tenant/a") || strings.Contains(string(rawI), "/tenant/b") || strings.Contains(string(rawI), "effective_url") {
			t.Fatalf("rotate-indep suite.json leaked effective URL: %s", string(rawI))
		}
		var repI SuiteRunReport
		if err := json.Unmarshal(rawI, &repI); err != nil {
			t.Fatal(err)
		}
		if repI.AggregateGenTokens != 25 {
			t.Fatalf("rotate-indep AggregateGenTokens = %d, want 25 (direct preserved, fallback 0)", repI.AggregateGenTokens)
		}
		for _, r := range repI.Results {
			sRaw, _ := os.ReadFile(filepath.Join(suiteDirI, r.Scene+".json"))
			if strings.Contains(string(sRaw), "/tenant/a") || strings.Contains(string(sRaw), "/tenant/b") || strings.Contains(string(sRaw), "effective_url") {
				t.Fatalf("%s.json leaked effective URL: %s", r.Scene, string(sRaw))
			}
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			mRaw, _ := os.ReadFile(filepath.Join(b.Dir, "meta.json"))
			if strings.Contains(string(mRaw), "/tenant/a") || strings.Contains(string(mRaw), "/tenant/b") || strings.Contains(string(mRaw), "effective_url") {
				t.Fatalf("meta.json leaked effective URL: %s", string(mRaw))
			}
			if r.Scene == "scene-roti-direct" {
				if b.Meta.Usage == nil || b.Meta.Usage.OutputTokens != 25 {
					t.Fatalf("direct scene Usage = %+v, want OutputTokens=25", b.Meta.Usage)
				}
			} else {
				if b.Meta.Usage != nil && (b.Meta.Usage.InputTokens != 0 || b.Meta.Usage.OutputTokens != 0) {
					t.Fatalf("fallback scene Usage = %+v, want 0/0", b.Meta.Usage)
				}
			}
		}
	})

	t.Run("Fix12 Finding 4 & 6 integration: double-slash Basic Auth zero-credential-leak + Qwen provider trailing U+00A0", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)
		tasksRoot := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("benchuser:benchsecret"))
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		var authHits atomic.Int64
		var nbspHits atomic.Int64
		var mu sync.Mutex
		var seenURIs []string
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					br := bufio.NewReader(c)
					reqLine, err := br.ReadString('\n')
					if err != nil {
						return
					}
					parts := strings.Fields(reqLine)
					if len(parts) < 2 {
						return
					}
					reqTarget := parts[1]
					auth := ""
					for {
						line, err := br.ReadString('\n')
						if err != nil || strings.TrimRight(line, "\r\n") == "" {
							break
						}
						if strings.HasPrefix(strings.ToLower(line), "authorization:") {
							auth = strings.TrimSpace(line[len("authorization:"):])
						}
					}
					mu.Lock()
					seenURIs = append(seenURIs, reqTarget)
					mu.Unlock()
					switch reqTarget {
					case "//tenant/metrics":
						if auth != wantAuth {
							fmt.Fprint(c, "HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
							return
						}
						n := authHits.Add(1)
						body := fmt.Sprintf("vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", (n-1)*20, (n-1)*100)
						fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
					case "/tenant/v1%C2%A0/metrics":
						n := nbspHits.Add(1)
						body := fmt.Sprintf("vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", (n-1)*20, (n-1)*100)
						fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
					default:
						fmt.Fprint(c, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
					}
				}(conn)
			}
		}()
		hostPort := ln.Addr().String()

		// 1. Parallel independent child with double-slash Basic Auth: 20/100 recorded, ZERO credentials on disk (including .telemetry.json!).
		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"https://remote.example/v1"}]}}`), 0o644)
		wsAuth := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://benchuser:benchsecret@%s//tenant/v1"}]}}`, hostPort)
		makeScenes(t, tasksRoot, map[string]string{"scene-auth-dbl": wsAuth})
		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-auth-dbl"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix12-auth-dbl",
			Concurrency:  1,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(auth-dbl): %v", err)
		}
		suiteDir := filepath.Join(storeRoot, "suites", "suite-fix12-auth-dbl")
		rawSuite, err := os.ReadFile(filepath.Join(suiteDir, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(rawSuite, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 100 || authHits.Load() != 2 {
			t.Fatalf("auth-dbl aggGen=%d hits=%d, want 100 / 2", rep.AggregateGenTokens, authHits.Load())
		}
		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		bAuth, err := store.Load(rep.Results[0].RunID)
		if err != nil {
			t.Fatal(err)
		}
		if bAuth.Meta.Usage == nil || bAuth.Meta.Usage.InputTokens != 20 || bAuth.Meta.Usage.OutputTokens != 100 {
			t.Fatalf("auth-dbl Usage = %+v, want 20/100", bAuth.Meta.Usage)
		}
		for _, path := range []string{
			filepath.Join(suiteDir, "suite.json"),
			filepath.Join(suiteDir, "scene-auth-dbl.json"),
			filepath.Join(suiteDir, "scene-auth-dbl.telemetry.json"),
			filepath.Join(bAuth.Dir, "meta.json"),
		} {
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			if strings.Contains(string(content), "benchuser") || strings.Contains(string(content), "benchsecret") {
				t.Fatalf("credentials leaked into %s: %s", path, string(content))
			}
		}

		// 2. Qwen provider baseUrl ending in /tenant/v1\u00A0 -> sends 2 GETs to /tenant/v1%C2%A0/metrics and records 20/100.
		cfgNBSP, _ := json.Marshal(map[string]any{
			"modelProviders": map[string]any{
				"openai": []map[string]any{
					{"id": "station/weights", "baseUrl": "http://" + hostPort + "/tenant/v1\u00A0"},
				},
			},
			"model": map[string]any{"name": "station/weights"},
		})
		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), cfgNBSP, 0o644)
		makeScenes(t, tasksRoot, map[string]string{"scene-qwen-nbsp": ""})
		taskNBSP, err := tasks.Load("scene-qwen-nbsp")
		if err != nil {
			t.Fatal(err)
		}
		bNBSP, err := runner.Execute(context.Background(), store, runner.RunRequest{
			Task:       taskNBSP,
			User:       "tester",
			Harness:    "qwen",
			Model:      "station/weights",
			CustomCmd:  "true",
			DisableHUD: true,
			SkipPower:  true,
		})
		if err != nil {
			t.Fatalf("runner.Execute(qwen-nbsp): %v", err)
		}
		if nbspHits.Load() != 2 {
			mu.Lock()
			uris := append([]string(nil), seenURIs...)
			mu.Unlock()
			t.Fatalf("qwen-nbsp hits=%d uris=%v, want 2 hits to /tenant/v1%%C2%%A0/metrics", nbspHits.Load(), uris)
		}
		if bNBSP.Meta.Usage == nil || bNBSP.Meta.Usage.InputTokens != 20 || bNBSP.Meta.Usage.OutputTokens != 100 {
			t.Fatalf("qwen-nbsp Usage = %+v, want 20/100", bNBSP.Meta.Usage)
		}
	})
}

func waitForFileShell(path string) string {
	return fmt.Sprintf(`i=0; while [ ! -f %q ] && [ $i -lt 500 ]; do sleep 0.02; i=$((i+1)); done; [ -f %q ]`, path, path)
}

// twoChildBarrierCmd synchronizes two concurrent child workers so BOTH children finish their
// baseline scrapes (and enter CustomCmd) strictly before EITHER child exits CustomCmd to run its
// final scrape. If secondWaitsForFirstTelemetry is non-empty, scene2 additionally waits until
// that telemetry sidecar exists so scene1's final scrape strictly precedes scene2's.
func twoChildBarrierCmd(t *testing.T, scene1, scene2, scene1Body, scene2Body, secondWaitsForFirstTelemetry string) string {
	t.Helper()
	bDir := t.TempDir()
	s1 := filepath.Join(bDir, "started-1")
	s2 := filepath.Join(bDir, "started-2")
	cmd1 := fmt.Sprintf(`: > %q; %s`, s1, waitForFileShell(s2))
	if scene1Body != "" {
		cmd1 += "; " + scene1Body
	}
	cmd2 := fmt.Sprintf(`: > %q; %s`, s2, waitForFileShell(s1))
	if scene2Body != "" {
		cmd2 += "; " + scene2Body
	}
	if secondWaitsForFirstTelemetry != "" {
		cmd2 += "; " + waitForFileShell(secondWaitsForFirstTelemetry)
	}
	return fmt.Sprintf(`case "$LMARK_RUN_ID" in *%s*) %s ;; *) %s ;; esac`, scene1, cmd1, cmd2)
}

func assertTwoChildScrapePhases(t *testing.T, suiteDir, scene1, scene2 string, requireBaselinesOverlap, requireOrderedFinals bool) (runner.SuiteChildTelemetry, runner.SuiteChildTelemetry) {
	t.Helper()
	t1, ok1 := readPaneTelemetry(suiteDir, scene1)
	if !ok1 {
		t.Fatalf("missing telemetry sidecar for %s", scene1)
	}
	t2, ok2 := readPaneTelemetry(suiteDir, scene2)
	if !ok2 {
		t.Fatalf("missing telemetry sidecar for %s", scene2)
	}
	b1Start, b1End := childBeforeScrapeWindow(t1)
	a1Start, a1End := childAfterScrapeWindow(t1)
	b2Start, b2End := childBeforeScrapeWindow(t2)
	a2Start, a2End := childAfterScrapeWindow(t2)
	if b1Start <= 0 || b1End <= 0 || a1Start <= 0 || a1End <= 0 || b2Start <= 0 || b2End <= 0 || a2Start <= 0 || a2End <= 0 {
		t.Fatalf("expected positive scrape windows: %s=(before %d..%d, after %d..%d), %s=(before %d..%d, after %d..%d)",
			scene1, b1Start, b1End, a1Start, a1End, scene2, b2Start, b2End, a2Start, a2End)
	}
	maxBeforeEnd := b1End
	if b2End > maxBeforeEnd {
		maxBeforeEnd = b2End
	}
	minAfterStart := a1Start
	if a2Start < minAfterStart {
		minAfterStart = a2Start
	}
	if maxBeforeEnd >= minAfterStart {
		t.Fatalf("baselines did not strictly precede finals: maxBeforeEnd=%d >= minAfterStart=%d (%s before=%d..%d after=%d..%d; %s before=%d..%d after=%d..%d)",
			maxBeforeEnd, minAfterStart, scene1, b1Start, b1End, a1Start, a1End, scene2, b2Start, b2End, a2Start, a2End)
	}
	if requireBaselinesOverlap {
		b1Obs := clusterCounterObs{startNS: b1Start, endNS: b1End, isBefore: true, childIdx: 0}
		b2Obs := clusterCounterObs{startNS: b2Start, endNS: b2End, isBefore: true, childIdx: 1}
		if !obsIntervalsOverlap(b1Obs, b2Obs) {
			t.Fatalf("expected baseline scrapes to overlap: %s=%d..%d, %s=%d..%d", scene1, b1Start, b1End, scene2, b2Start, b2End)
		}
	}
	if requireOrderedFinals && a1End >= a2Start {
		t.Fatalf("expected %s final (%d..%d) to strictly precede %s final (%d..%d)", scene1, a1Start, a1End, scene2, a2Start, a2End)
	}
	return t1, t2
}

func TestFix13AstraParallelAndStorageIntegration(t *testing.T) {
	clearSuiteEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"REALISM_BENCH_POWER_CMD",
			"REALISM_BENCH_METRICS_URL",
			"REALISM_BENCH_VLLM_METRICS",
			"LMARK_VLLM_METRICS",
			"REALISM_VLLM_METRICS",
			"REALISM_BENCH_SUITE_METRICS_URL",
			"REALISM_BENCH_SUITE_METRICS_SOURCE_ID",
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_AUTH_TYPE",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"QWEN_MODEL",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
		} {
			t.Setenv(k, "")
		}
	}

	installChildHelper := func(t *testing.T) {
		t.Helper()
		orig := runParallelChild
		t.Cleanup(func() { runParallelChild = orig })
		runParallelChild = func(ctx context.Context, exe string, args, env []string, logFile *os.File) error {
			helperArgs := append([]string{"-test.run=^TestParallelSuiteCLIHelper$", "--"}, args...)
			cmd := exec.CommandContext(ctx, exe, helperArgs...)
			cmd.Env = append(env, "LMARK_TEST_PARALLEL_HELPER=1")
			if logFile != nil {
				cmd.Stdout = logFile
				cmd.Stderr = logFile
			}
			return cmd.Run()
		}
	}

	makeScenes := func(t *testing.T, tasksRoot string, sceneSettings map[string]string) {
		t.Helper()
		for sceneID, wsSettings := range sceneSettings {
			sceneDir := filepath.Join(tasksRoot, sceneID)
			starterDir := filepath.Join(sceneDir, "starter")
			if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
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
			if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const starter = 1;\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if wsSettings != "" {
				if err := os.MkdirAll(filepath.Join(starterDir, ".qwen"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(starterDir, ".qwen", "settings.json"), []byte(wsSettings), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	t.Run("Finding 1 (auth-matched): parent userA vs child userB on same host/path do not collide", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)
		tasksRoot := t.TempDir()

		var hitsA, hitsB atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, p, ok := r.BasicAuth()
			if !ok {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			switch u + ":" + p {
			case "userA:passA":
				hitsA.Add(1)
				fmt.Fprint(w, "vllm:prompt_tokens_total 10\nvllm:generation_tokens_total 500\n")
			case "userB:passB":
				n := hitsB.Add(1)
				fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", 10+(n-1)*20, 500+(n-1)*100)
			default:
				http.Error(w, "forbidden", http.StatusForbidden)
			}
		}))
		defer srv.Close()
		host := strings.TrimPrefix(srv.URL, "http://")

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://userA:passA@%s/v1"}]}}`, host)), 0o644)
		wsCfgB := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://userB:passB@%s/v1"}]}}`, host)
		makeScenes(t, tasksRoot, map[string]string{"scene-auth-child": wsCfgB})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-auth-child"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix13-auth-matched",
			Concurrency:  1,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(auth-matched): %v", err)
		}

		if hitsA.Load() != 2 || hitsB.Load() != 2 {
			t.Fatalf("auth-matched hits=(A:%d, B:%d), want (2, 2)", hitsA.Load(), hitsB.Load())
		}
		suiteDir := filepath.Join(storeRoot, "suites", "suite-fix13-auth-matched")
		telPath := filepath.Join(suiteDir, "scene-auth-child.telemetry.json")
		if runtime.GOOS != "windows" {
			if st, err := os.Stat(telPath); err != nil {
				t.Fatal(err)
			} else if st.Mode().Perm() != 0o600 {
				t.Fatalf("telemetry.json mode = %#o, want 0600", st.Mode().Perm())
			}
		}
		telRaw, err := os.ReadFile(telPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"userA", "passA", "userB", "passB", "http://", host} {
			if strings.Contains(string(telRaw), forbidden) {
				t.Fatalf("telemetry.json leaked %q: %s", forbidden, string(telRaw))
			}
		}
		tel, ok := readPaneTelemetry(suiteDir, "scene-auth-child")
		if !ok || tel.SuiteMetricsMatched {
			t.Fatalf("expected SuiteMetricsMatched=false, got ok=%v tel=%+v", ok, tel)
		}
		rawSuite, err := os.ReadFile(filepath.Join(suiteDir, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(rawSuite, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 100 {
			t.Fatalf("auth-matched AggregateGenTokens = %d, want 100", rep.AggregateGenTokens)
		}
		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		b, err := store.Load(rep.Results[0].RunID)
		if err != nil {
			t.Fatal(err)
		}
		if b.Meta.Usage == nil || b.Meta.Usage.OutputTokens != 100 || b.Meta.Usage.InputTokens != 20 {
			t.Fatalf("auth-matched Usage = %+v, want 20/100", b.Meta.Usage)
		}
	})

	t.Run("Finding 2 (aliases): converging redirect URLs cluster via effective source ID (independent + parent-child)", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)
		tasksRoot := t.TempDir()

		srvParent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 0\n")
		}))
		defer srvParent.Close()

		// Two independent aliases (/alias1/metrics and /alias2/metrics) both redirect to /shared/metrics:
		// baseline scrapes observe 10, 10; final scrapes observe 110, 110 -> total delta is 100 (NOT 200!).
		var sharedHits atomic.Int64
		srvShared := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/alias1/metrics", "/alias2/metrics":
				http.Redirect(w, r, "/shared/metrics", http.StatusFound)
			case "/shared/metrics":
				n := sharedHits.Add(1)
				if n <= 2 {
					fmt.Fprint(w, "vllm:prompt_tokens_total 10\nvllm:generation_tokens_total 10\n")
				} else {
					fmt.Fprint(w, "vllm:prompt_tokens_total 30\nvllm:generation_tokens_total 110\n")
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srvShared.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvParent.URL+"/v1")), 0o644)
		makeScenes(t, tasksRoot, map[string]string{
			"scene-alias-1": fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvShared.URL+"/alias1/v1"),
			"scene-alias-2": fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvShared.URL+"/alias2/v1"),
		})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		customCmd := twoChildBarrierCmd(t, "scene-alias-1", "scene-alias-2", "", "", "")
		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-alias-1", "scene-alias-2"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix13-aliases",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    customCmd,
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(aliases): %v", err)
		}

		suiteDir := filepath.Join(storeRoot, "suites", "suite-fix13-aliases")
		assertTwoChildScrapePhases(t, suiteDir, "scene-alias-1", "scene-alias-2", false, false)
		rawSuite, err := os.ReadFile(filepath.Join(suiteDir, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(rawSuite, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 100 {
			t.Fatalf("aliases AggregateGenTokens = %d, want 100 (NOT 200)", rep.AggregateGenTokens)
		}
		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		var sumGen int64
		for _, r := range rep.Results {
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if b.Meta.Usage == nil {
				t.Fatalf("scene %s missing Usage", r.Scene)
			}
			sumGen += b.Meta.Usage.OutputTokens
		}
		if sumGen != 100 {
			t.Fatalf("aliases bundle OutputTokens sum = %d, want 100 (NOT 200)", sumGen)
		}

		// Parent-vs-child alias convergence: parent /parent-alias -> /shared/metrics AND child /child-alias -> /shared/metrics.
		var pcSharedHits atomic.Int64
		srvPC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/parent-alias/metrics", "/child-alias/metrics":
				http.Redirect(w, r, "/shared/metrics", http.StatusFound)
			case "/shared/metrics":
				n := pcSharedHits.Add(1)
				// 1: parent before (10), 2: child-alias before (10), 3: child-alias after (110), 4: parent after (110)
				if n <= 2 {
					fmt.Fprint(w, "vllm:prompt_tokens_total 10\nvllm:generation_tokens_total 10\n")
				} else {
					fmt.Fprint(w, "vllm:prompt_tokens_total 30\nvllm:generation_tokens_total 110\n")
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srvPC.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvPC.URL+"/parent-alias/v1")), 0o644)
		makeScenes(t, tasksRoot, map[string]string{
			"scene-pc-parent": "",
			"scene-pc-child":  fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvPC.URL+"/child-alias/v1"),
		})
		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-pc-parent", "scene-pc-child"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix13-parent-child-alias",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    twoChildBarrierCmd(t, "scene-pc-parent", "scene-pc-child", "", "", ""),
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(parent-child-alias): %v", err)
		}
		rawPC, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-fix13-parent-child-alias", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var repPC SuiteRunReport
		if err := json.Unmarshal(rawPC, &repPC); err != nil {
			t.Fatal(err)
		}
		if repPC.AggregateGenTokens != 100 {
			t.Fatalf("parent-child-alias AggregateGenTokens = %d, want 100 (NOT 200)", repPC.AggregateGenTokens)
		}
		var sumPC int64
		for _, r := range repPC.Results {
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if b.Meta.Usage != nil {
				sumPC += b.Meta.Usage.OutputTokens
			}
		}
		if sumPC != 100 {
			t.Fatalf("parent-child-alias bundle sum = %d, want 100 (NOT 200)", sumPC)
		}
	})

	t.Run("Finding 3 (h2 subprocess): SSL_CERT_FILE negotiates HTTP/2 on TLS HTTP/2-only exporter", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)
		tasksRoot := t.TempDir()

		var h2Hits, nonH2Hits atomic.Int64
		srvH2 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ProtoMajor != 2 {
				nonH2Hits.Add(1)
				http.Error(w, "HTTP/2 required", http.StatusHTTPVersionNotSupported)
				return
			}
			n := h2Hits.Add(1)
			fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", 10+(n-1)*20, 500+(n-1)*100)
		}))
		srvH2.EnableHTTP2 = true
		srvH2.StartTLS()
		defer srvH2.Close()

		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvH2.Certificate().Raw})
		certFile := filepath.Join(t.TempDir(), "ca.pem")
		if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
			t.Fatal(err)
		}

		// Parent points to remote so child runs its own TLS HTTP/2 scrapes in a fresh OS process with SSL_CERT_FILE!
		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"https://remote.example/v1"}]}}`), 0o644)
		makeScenes(t, tasksRoot, map[string]string{
			"scene-h2": fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvH2.URL+"/v1"),
		})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("SSL_CERT_FILE", certFile)
		installChildHelper(t)

		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-h2"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix13-h2",
			Concurrency:  1,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(h2): %v", err)
		}
		if h2Hits.Load() != 2 || nonH2Hits.Load() != 0 {
			t.Fatalf("h2 subprocess hits=(h2:%d, nonH2:%d), want (2, 0)", h2Hits.Load(), nonH2Hits.Load())
		}
		rawSuite, err := os.ReadFile(filepath.Join(storeRoot, "suites", "suite-fix13-h2", "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(rawSuite, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 100 {
			t.Fatalf("h2 subprocess AggregateGenTokens = %d, want 100", rep.AggregateGenTokens)
		}
	})

	t.Run("Finding 4 (query): redirect query credential never persisted to any JSON or .telemetry.json", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)
		tasksRoot := t.TempDir()

		var hits atomic.Int64
		srvQ := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/metrics":
				http.Redirect(w, r, "/final?access_token=SECRET_MARKER_FIX13", http.StatusFound)
			case "/final":
				if r.URL.Query().Get("access_token") != "SECRET_MARKER_FIX13" {
					http.Error(w, "missing token", http.StatusUnauthorized)
					return
				}
				n := hits.Add(1)
				fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", 10+(n-1)*20, 500+(n-1)*100)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srvQ.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"https://remote.example/v1"}]}}`), 0o644)
		makeScenes(t, tasksRoot, map[string]string{
			"scene-query": fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvQ.URL+"/v1"),
		})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-query"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix13-query",
			Concurrency:  1,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(query): %v", err)
		}

		suiteDir := filepath.Join(storeRoot, "suites", "suite-fix13-query")
		rawSuite, err := os.ReadFile(filepath.Join(suiteDir, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(rawSuite, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 100 || hits.Load() != 2 {
			t.Fatalf("query aggGen=%d hits=%d, want 100 / 2", rep.AggregateGenTokens, hits.Load())
		}
		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		b, err := store.Load(rep.Results[0].RunID)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{
			filepath.Join(suiteDir, "suite.json"),
			filepath.Join(suiteDir, "scene-query.json"),
			filepath.Join(suiteDir, "scene-query.telemetry.json"),
			filepath.Join(b.Dir, "meta.json"),
		} {
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("read %s: %v", p, err)
			}
			for _, secret := range []string{"access_token", "SECRET_MARKER_FIX13", srvQ.URL} {
				if strings.Contains(string(data), secret) {
					t.Fatalf("query secret %q leaked into %s: %s", secret, p, string(data))
				}
			}
		}
	})

	t.Run("Finding 5 (basic-storage): starter .qwen/.env works live then scrubbed from saved workspace and git objects", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)
		tasksRoot := t.TempDir()

		var hits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, p, ok := r.BasicAuth()
			if !ok || u != "liveuser" || p != "livesecret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			n := hits.Add(1)
			fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", 10+(n-1)*20, 500+(n-1)*100)
		}))
		defer srv.Close()
		host := strings.TrimPrefix(srv.URL, "http://")

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"https://remote.example/v1"}]}}`), 0o644)
		wsCfg := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://liveuser:livesecret@%s/v1"}]}}`, host)
		makeScenes(t, tasksRoot, map[string]string{"scene-basic-storage": wsCfg})
		starterDir := filepath.Join(tasksRoot, "scene-basic-storage", "starter")
		_ = os.WriteFile(filepath.Join(starterDir, ".qwen", ".env"), []byte("QWEN_TOKEN=qwenenvsecret\n"), 0o644)
		_ = os.WriteFile(filepath.Join(starterDir, ".env"), []byte("ROOT_TOKEN=rootenvsecret\n"), 0o644)
		_ = os.WriteFile(filepath.Join(starterDir, ".env.local"), []byte("LOCAL_TOKEN=localenvsecret\n"), 0o644)

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		task, err := tasks.Load("scene-basic-storage")
		if err != nil {
			t.Fatal(err)
		}
		b, err := runner.Execute(context.Background(), store, runner.RunRequest{
			Task:       task,
			User:       "tester",
			Harness:    "qwen",
			Model:      "station/weights",
			CustomCmd:  "true",
			DisableHUD: true,
			SkipPower:  true,
		})
		if err != nil {
			t.Fatalf("runner.Execute(basic-storage): %v", err)
		}
		if hits.Load() != 2 || b.Meta.Usage == nil || b.Meta.Usage.InputTokens != 20 || b.Meta.Usage.OutputTokens != 100 {
			t.Fatalf("basic-storage hits=%d usage=%+v, want 2 / (20, 100)", hits.Load(), b.Meta.Usage)
		}

		workDir := filepath.Join(b.Dir, "workspace")
		for _, removed := range []string{
			filepath.Join(workDir, ".qwen", "settings.json"),
			filepath.Join(workDir, ".qwen", ".env"),
			filepath.Join(workDir, ".env"),
			filepath.Join(workDir, ".env.local"),
		} {
			if _, err := os.Lstat(removed); !os.IsNotExist(err) {
				t.Fatalf("expected %s to be scrubbed before publish, stat err=%v", removed, err)
			}
		}
		if entries, err := os.ReadDir(filepath.Join(workDir, ".qwen")); err != nil && !os.IsNotExist(err) {
			t.Fatalf("readdir %s: %v", filepath.Join(workDir, ".qwen"), err)
		} else if len(entries) != 0 {
			t.Fatalf("expected %s to contain 0 remaining files after scrub, got %d", filepath.Join(workDir, ".qwen"), len(entries))
		}

		// Verify git HEAD does NOT contain .qwen/settings.json and git object database has zero secrets.
		showCmd := exec.Command("git", "show", "HEAD:.qwen/settings.json")
		showCmd.Dir = workDir
		if out, err := showCmd.CombinedOutput(); err == nil {
			t.Fatalf("HEAD:.qwen/settings.json unexpectedly exists in git history: %s", string(out))
		}
		catCmd := exec.Command("git", "cat-file", "--batch-all-objects", "--batch")
		catCmd.Dir = workDir
		catOut, err := catCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git cat-file failed: %v (%s)", err, string(catOut))
		}
		secrets := []string{"liveuser", "livesecret", "qwenenvsecret", "rootenvsecret", "localenvsecret"}
		for _, sec := range secrets {
			if strings.Contains(string(catOut), sec) {
				t.Fatalf("git object database leaked secret %q", sec)
			}
		}
		// Scan every file in the entire saved run directory.
		if err := filepath.WalkDir(b.Dir, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil || d.IsDir() {
				return werr
			}
			raw, rerr := os.ReadFile(p)
			if rerr != nil {
				return rerr
			}
			for _, sec := range secrets {
				if strings.Contains(string(raw), sec) {
					t.Fatalf("saved run file %s leaked secret %q", p, sec)
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("walk saved run dir: %v", err)
		}
		if runner.HasWorkspaceChanges(workDir) {
			t.Fatal("HasWorkspaceChanges = true on unmodified starter after .qwen/.env scrub, want false")
		}
	})

	t.Run("Finding 6 (nel): Qwen provider baseUrl U+0085 does not fall through to OPENAI_BASE_URL", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)
		tasksRoot := t.TempDir()

		var unrelatedHits atomic.Int64
		srvUnrelated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := unrelatedHits.Add(1)
			fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", 10+(n-1)*20, 500+(n-1)*100)
		}))
		defer srvUnrelated.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"\u0085"}]}}`), 0o644)
		makeScenes(t, tasksRoot, map[string]string{"scene-nel": ""})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("OPENAI_BASE_URL", srvUnrelated.URL+"/v1")

		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		task, err := tasks.Load("scene-nel")
		if err != nil {
			t.Fatal(err)
		}
		b, err := runner.Execute(context.Background(), store, runner.RunRequest{
			Task:       task,
			User:       "tester",
			Harness:    "qwen",
			Model:      "station/weights",
			CustomCmd:  "true",
			DisableHUD: true,
			SkipPower:  true,
		})
		if err != nil {
			t.Fatalf("runner.Execute(nel): %v", err)
		}
		if unrelatedHits.Load() != 0 {
			t.Fatalf("nel scraped unrelated OPENAI_BASE_URL %d times, want 0", unrelatedHits.Load())
		}
		if b.Meta.Usage != nil && (b.Meta.Usage.InputTokens != 0 || b.Meta.Usage.OutputTokens != 0) {
			t.Fatalf("nel Usage = %+v, want 0/0", b.Meta.Usage)
		}
	})
}

func TestFix14FinalSixAstraFindings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell custom commands required")
	}

	clearSuiteEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"REALISM_BENCH_HOME", "REALISM_BENCH_TASKS_DIR", "REALISM_BENCH_SUITE_DIR",
			"REALISM_BENCH_SKIP_POWER", "REALISM_BENCH_SKIP_METRICS",
			"REALISM_BENCH_SUITE_METRICS_SOURCE_ID", "REALISM_BENCH_SUITE_METRICS_URL",
			"REALISM_BENCH_METRICS_URL", "REALISM_BENCH_VLLM_METRICS", "REALISM_BENCH_POWER_CMD",
			"OPENAI_BASE_URL", "OPENAI_MODEL", "ANTHROPIC_BASE_URL", "ANTHROPIC_MODEL",
			"QWEN_HOME", "QWEN_RUNTIME_DIR", "QWEN_MODEL", "QWEN_AUTH_TYPE",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"VLLM_BASE_URL", "SGLANG_BASE_URL", "OLLAMA_HOST",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	installChildHelper := func(t *testing.T) {
		t.Helper()
		origRun := runParallelChild
		t.Cleanup(func() { runParallelChild = origRun })
		runParallelChild = func(ctx context.Context, exe string, args, env []string, logFile *os.File) error {
			helperArgs := append([]string{"-test.run=^TestParallelSuiteCLIHelper$", "--"}, args...)
			cmd := exec.CommandContext(ctx, exe, helperArgs...)
			cmd.Env = append(env, "LMARK_TEST_PARALLEL_HELPER=1")
			if logFile != nil {
				cmd.Stdout = logFile
				cmd.Stderr = logFile
			}
			return cmd.Run()
		}
	}

	makeScenes := func(t *testing.T, tasksRoot string, sceneSettings map[string]string) {
		t.Helper()
		for sceneID, wsSettings := range sceneSettings {
			taskDir := filepath.Join(tasksRoot, sceneID)
			starterDir := filepath.Join(taskDir, "starter")
			if err := os.MkdirAll(starterDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(taskDir, "task.json"),
				[]byte(fmt.Sprintf(`{"id":%q,"title":%q,"kind":"scene","starter_dir":"starter","scene":{"tier":"anchored","duration_s":8}}`, sceneID, sceneID)), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(taskDir, "PROMPT.md"), []byte("build scene\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if wsSettings != "" {
				qDir := filepath.Join(starterDir, ".qwen")
				if err := os.MkdirAll(qDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(qDir, "settings.json"), []byte(wsSettings), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	t.Run("Finding 1: overlapping children with demo:pass and %64emo:pass deduplicate to 100 (not 200)", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)
		tasksRoot := t.TempDir()

		srvParent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 0\n")
		}))
		defer srvParent.Close()

		var hits atomic.Int64
		srvShared := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, p, ok := r.BasicAuth()
			if !ok || u != "demo" || p != "pass" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			n := hits.Add(1)
			if n <= 2 {
				fmt.Fprint(w, "vllm:prompt_tokens_total 5\nvllm:generation_tokens_total 10\n")
			} else {
				fmt.Fprint(w, "vllm:prompt_tokens_total 25\nvllm:generation_tokens_total 110\n")
			}
		}))
		defer srvShared.Close()

		uShared, err := url.Parse(srvShared.URL)
		if err != nil {
			t.Fatal(err)
		}
		plainBase := fmt.Sprintf("http://demo:pass@%s/v1", uShared.Host)
		pctBase := fmt.Sprintf("http://%%64emo:pass@%s/v1", uShared.Host)

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvParent.URL+"/v1")), 0o644)
		makeScenes(t, tasksRoot, map[string]string{
			"scene-auth-plain": fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, plainBase),
			"scene-auth-pct":   fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, pctBase),
		})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		customCmd := twoChildBarrierCmd(t, "scene-auth-plain", "scene-auth-pct", "", "", "")
		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-auth-plain", "scene-auth-pct"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix14-decoded-basic",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    customCmd,
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(decoded-basic): %v", err)
		}

		suiteDir := filepath.Join(storeRoot, "suites", "suite-fix14-decoded-basic")
		t1, t2 := assertTwoChildScrapePhases(t, suiteDir, "scene-auth-plain", "scene-auth-pct", false, false)
		if t1.MetricsSourceID == "" || t1.MetricsSourceID != t2.MetricsSourceID {
			t.Fatalf("expected identical MetricsSourceID for demo:pass vs %%64emo:pass, got %q vs %q", t1.MetricsSourceID, t2.MetricsSourceID)
		}
		rawSuite, err := os.ReadFile(filepath.Join(suiteDir, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(rawSuite, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 100 {
			t.Fatalf("decoded-basic AggregateGenTokens = %d, want 100 (NOT 200)", rep.AggregateGenTokens)
		}
		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		var sumGen int64
		for _, r := range rep.Results {
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if b.Meta.Usage == nil {
				t.Fatalf("scene %s missing Usage", r.Scene)
			}
			sumGen += b.Meta.Usage.OutputTokens
		}
		if sumGen != 100 {
			t.Fatalf("decoded-basic bundles sum gen = %d, want 100", sumGen)
		}
	})

	t.Run("Finding 2: partial parent convergence preserves child gen 100 and deduplicates prompt 20", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)
		tasksRoot := t.TempDir()

		// Parent hits /parent-alias -> /shared (served prompt-only: 5 -> 25, NO gen).
		// Child hits /child-alias -> /shared (served prompt: 5 -> 25 AND gen: 10 -> 110).
		var sharedHits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/parent-alias/metrics":
				http.Redirect(w, r, "/shared/metrics", http.StatusFound)
			case "/child-alias/metrics":
				http.Redirect(w, r, "/shared/metrics", http.StatusFound)
			case "/shared/metrics":
				n := sharedHits.Add(1)
				// Sequence for 1 child:
				// 1: parent before (prompt=5 only)
				// 2: child before (prompt=5, gen=10)
				// 3: child after (prompt=25, gen=110)
				// 4: parent after (prompt=25 only)
				switch n {
				case 1:
					fmt.Fprint(w, "vllm:prompt_tokens_total 5\n")
				case 2:
					fmt.Fprint(w, "vllm:prompt_tokens_total 5\nvllm:generation_tokens_total 10\n")
				case 3:
					fmt.Fprint(w, "vllm:prompt_tokens_total 25\nvllm:generation_tokens_total 110\n")
				default:
					fmt.Fprint(w, "vllm:prompt_tokens_total 25\n")
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srv.URL+"/parent-alias/v1")), 0o644)
		makeScenes(t, tasksRoot, map[string]string{
			"scene-partial-parent": fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srv.URL+"/child-alias/v1"),
		})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-partial-parent"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix14-partial-parent",
			Concurrency:  1,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(partial-parent): %v", err)
		}

		suiteDir := filepath.Join(storeRoot, "suites", "suite-fix14-partial-parent")
		rawSuite, err := os.ReadFile(filepath.Join(suiteDir, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(rawSuite, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 100 {
			t.Fatalf("partial-parent AggregateGenTokens = %d, want 100 (NOT 0)", rep.AggregateGenTokens)
		}
		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		b, err := store.Load(rep.Results[0].RunID)
		if err != nil {
			t.Fatal(err)
		}
		if b.Meta.Usage == nil || b.Meta.Usage.OutputTokens != 100 || b.Meta.Usage.InputTokens != 20 {
			t.Fatalf("partial-parent bundle Usage = %+v, want InputTokens=20 OutputTokens=100", b.Meta.Usage)
		}

		// Two overlapping converged children with partial parent (prompt 5->25 on parent, gen 10,10,110,110 on children).
		var hits2 atomic.Int64
		srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/parent-alias/metrics", "/child-alias-1/metrics", "/child-alias-2/metrics":
				http.Redirect(w, r, "/shared/metrics", http.StatusFound)
			case "/shared/metrics":
				n := hits2.Add(1)
				// 1: parent before (prompt=5 only)
				// 2, 3: child1 before, child2 before (prompt=5, gen=10)
				// 4, 5: child1 after, child2 after (prompt=25, gen=110)
				// 6: parent after (prompt=25 only)
				switch {
				case n == 1:
					fmt.Fprint(w, "vllm:prompt_tokens_total 5\n")
				case n == 2 || n == 3:
					fmt.Fprint(w, "vllm:prompt_tokens_total 5\nvllm:generation_tokens_total 10\n")
				case n == 4 || n == 5:
					fmt.Fprint(w, "vllm:prompt_tokens_total 25\nvllm:generation_tokens_total 110\n")
				default:
					fmt.Fprint(w, "vllm:prompt_tokens_total 25\n")
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv2.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srv2.URL+"/parent-alias/v1")), 0o644)
		makeScenes(t, tasksRoot, map[string]string{
			"scene-pp-c1": fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srv2.URL+"/child-alias-1/v1"),
			"scene-pp-c2": fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srv2.URL+"/child-alias-2/v1"),
		})

		customCmd2 := twoChildBarrierCmd(t, "scene-pp-c1", "scene-pp-c2", "", "", "")
		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-pp-c1", "scene-pp-c2"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix14-partial-parent-2",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    customCmd2,
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(partial-parent-2): %v", err)
		}
		suiteDir2 := filepath.Join(storeRoot, "suites", "suite-fix14-partial-parent-2")
		assertTwoChildScrapePhases(t, suiteDir2, "scene-pp-c1", "scene-pp-c2", false, false)
		rawSuite2, err := os.ReadFile(filepath.Join(suiteDir2, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep2 SuiteRunReport
		if err := json.Unmarshal(rawSuite2, &rep2); err != nil {
			t.Fatal(err)
		}
		if rep2.AggregateGenTokens != 100 {
			t.Fatalf("partial-parent-2 AggregateGenTokens = %d, want 100", rep2.AggregateGenTokens)
		}
		var sumP2, sumG2 int64
		for _, r := range rep2.Results {
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			sumP2 += b.Meta.Usage.InputTokens
			sumG2 += b.Meta.Usage.OutputTokens
		}
		if sumP2 != 20 || sumG2 != 100 {
			t.Fatalf("partial-parent-2 bundles sum = (prompt=%d, gen=%d), want (20, 100)", sumP2, sumG2)
		}
	})

	t.Run("Finding 2 unit: all 4 (parentPromptOK, parentGenOK) combinations preserve direct usage", func(t *testing.T) {
		sharedID := runner.MetricsSourceID("http://127.0.0.1:9000/shared/metrics")
		cfgID := runner.MetricsSourceID("http://127.0.0.1:9000/child-alias/metrics")
		for _, tc := range []struct {
			name           string
			parentPromptOK bool
			parentGenOK    bool
			parentPrompt   int64
			parentGen      int64
			wantDirectIn   int64
			wantDirectOut  int64
			wantFbIn       int64
			wantFbOut      int64
			wantTotalGen   int64
		}{
			{name: "TT", parentPromptOK: true, parentGenOK: true, parentPrompt: 20, parentGen: 100, wantDirectIn: 15, wantDirectOut: 60, wantFbIn: 5, wantFbOut: 40, wantTotalGen: 100},
			{name: "TF", parentPromptOK: true, parentGenOK: false, parentPrompt: 20, parentGen: 0, wantDirectIn: 15, wantDirectOut: 60, wantFbIn: 5, wantFbOut: 40, wantTotalGen: 100},
			{name: "FT", parentPromptOK: false, parentGenOK: true, parentPrompt: 0, parentGen: 100, wantDirectIn: 15, wantDirectOut: 60, wantFbIn: 5, wantFbOut: 40, wantTotalGen: 100},
			{name: "FF", parentPromptOK: false, parentGenOK: false, parentPrompt: 0, parentGen: 0, wantDirectIn: 15, wantDirectOut: 60, wantFbIn: 5, wantFbOut: 40, wantTotalGen: 100},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mkTel := func(startNS, endNS int64) runner.SuiteChildTelemetry {
					return runner.SuiteChildTelemetry{
						MetricsSourceID:           cfgID,
						MetricsBeforeEffectiveID:  sharedID,
						MetricsAfterEffectiveID:   sharedID,
						MetricsBeforeOK:           true,
						MetricsAfterOK:            true,
						MetricsBeforeHasPrompt:    true,
						MetricsBeforeHasGen:       true,
						MetricsAfterHasPrompt:     true,
						MetricsAfterHasGen:        true,
						MetricsBeforePromptSeries: map[string]float64{"sha256:p": 5},
						MetricsAfterPromptSeries:  map[string]float64{"sha256:p": 25},
						MetricsBeforeGenSeries:    map[string]float64{"sha256:g": 10},
						MetricsAfterGenSeries:     map[string]float64{"sha256:g": 110},
						MetricsStartUnixNS:        startNS,
						MetricsEndUnixNS:          endNS,
						MetricsBeforeStartNS:      startNS,
						MetricsBeforeEndNS:        startNS + 10,
						MetricsAfterStartNS:       endNS - 10,
						MetricsAfterEndNS:         endNS,
					}
				}
				children := []parallelChildTelemetryState{
					{
						bundle:            &runstore.RunBundle{Meta: runstore.RunMeta{ID: "r1", WallSeconds: 1, Usage: &runstore.UsageInfo{IsLocal: true, InputTokens: 15, OutputTokens: 60, TotalTokens: 75}}},
						summary:           &paneResultSummary{Scene: "s1", RunID: "r1", OutputTokens: 60},
						isLocal:           true,
						promptParentOwned: tc.parentPromptOK,
						genParentOwned:    tc.parentGenOK,
						wallS:             1,
						hasTelemetry:      true,
						telemetry:         mkTel(1000, 2000),
						hasDirect:         true,
						directInput:       15,
						directOutput:      60,
						directTotal:       75,
					},
					{
						bundle:            &runstore.RunBundle{Meta: runstore.RunMeta{ID: "r2", WallSeconds: 1, Usage: &runstore.UsageInfo{IsLocal: true, InputTokens: 20, OutputTokens: 100, TotalTokens: 120}}},
						summary:           &paneResultSummary{Scene: "s2", RunID: "r2", OutputTokens: 100},
						isLocal:           true,
						promptParentOwned: tc.parentPromptOK,
						genParentOwned:    tc.parentGenOK,
						wallS:             1,
						hasTelemetry:      true,
						telemetry:         mkTel(1050, 2050),
					},
				}
				var parentPromptMembers, parentGenMembers []int
				for i := range children {
					if children[i].promptParentOwned {
						parentPromptMembers = append(parentPromptMembers, i)
					}
					if children[i].genParentOwned {
						parentGenMembers = append(parentGenMembers, i)
					}
				}
				if len(parentPromptMembers) > 0 {
					attributeCounterFamily(children, parentPromptMembers, tc.parentPrompt, false, false, true)
				}
				var matchedGen int64
				if len(parentGenMembers) > 0 {
					matchedGen = attributeCounterFamily(children, parentGenMembers, tc.parentGen, true, false, true)
				}
				unmatchedGen := deduplicateIndependentCounterClusters(children, false)
				totalGen := matchedGen + unmatchedGen
				if totalGen != tc.wantTotalGen {
					t.Fatalf("totalGen = %d, want %d (matched=%d unmatched=%d)", totalGen, tc.wantTotalGen, matchedGen, unmatchedGen)
				}
				u0 := children[0].bundle.Meta.Usage
				u1 := children[1].bundle.Meta.Usage
				if u0.InputTokens != tc.wantDirectIn || u0.OutputTokens != tc.wantDirectOut {
					t.Fatalf("direct child Usage = (%d, %d), want (%d, %d)", u0.InputTokens, u0.OutputTokens, tc.wantDirectIn, tc.wantDirectOut)
				}
				if u1.InputTokens != tc.wantFbIn || u1.OutputTokens != tc.wantFbOut {
					t.Fatalf("fallback child Usage = (%d, %d), want (%d, %d)", u1.InputTokens, u1.OutputTokens, tc.wantFbIn, tc.wantFbOut)
				}
			})
		}
	})

	t.Run("Finding 4: pre-existing mode 0644 sidecar is atomically replaced with mode 0600 on upgrade", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)
		tasksRoot := t.TempDir()

		// Direct unit test of writePaneTelemetryIfActive upgrading 0644 -> 0600.
		unitDir := t.TempDir()
		unitSidecar := filepath.Join(unitDir, "scene-upg.telemetry.json")
		if err := os.WriteFile(unitSidecar, []byte(`{"legacy":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(unitSidecar, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("REALISM_BENCH_SUITE_DIR", unitDir)
		if err := writePaneTelemetryIfActive("scene-upg", runner.SuiteChildTelemetry{MetricsBeforeOK: true}); err != nil {
			t.Fatalf("writePaneTelemetryIfActive: %v", err)
		}
		stUnit, err := os.Stat(unitSidecar)
		if err != nil {
			t.Fatal(err)
		}
		if stUnit.Mode().Perm() != 0o600 {
			t.Fatalf("upgraded unit sidecar mode = %04o, want 0600", stUnit.Mode().Perm())
		}
		_ = os.Unsetenv("REALISM_BENCH_SUITE_DIR")

		// Full RunHeadlessParallelSuite upgrade test with pre-existing 0644 sidecar.
		var hits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", 5+(n-1)*20, 10+(n-1)*100)
		}))
		defer srv.Close()

		suiteID := "suite-fix14-upgrade-0600"
		suiteDir := filepath.Join(storeRoot, "suites", suiteID)
		if err := os.MkdirAll(suiteDir, 0o755); err != nil {
			t.Fatal(err)
		}
		sidecarPath := filepath.Join(suiteDir, "scene-upg.telemetry.json")
		if err := os.WriteFile(sidecarPath, []byte(`{"metrics_url":"http://old-cli-legacy"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(sidecarPath, 0o644); err != nil {
			t.Fatal(err)
		}

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srv.URL+"/v1")), 0o644)
		makeScenes(t, tasksRoot, map[string]string{"scene-upg": ""})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-upg"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      suiteID,
			Concurrency:  1,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(upgrade-0600): %v", err)
		}
		st, err := os.Stat(sidecarPath)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("upgraded suite sidecar mode = %04o, want 0600", st.Mode().Perm())
		}
	})

	t.Run("Finding 6: Prometheus series keys are SHA-256 hashed in sidecar with zero label leakage", func(t *testing.T) {
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		_ = os.MkdirAll(qwenHome, 0o755)
		tasksRoot := t.TempDir()

		srvParent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "vllm:prompt_tokens_total 0\nvllm:generation_tokens_total 0\n")
		}))
		defer srvParent.Close()

		var hits atomic.Int64
		srvChild := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			fmt.Fprintf(w,
				"vllm:prompt_tokens_total{endpoint=\"https://secret-host.invalid/v1?api_key=LABEL_SECRET\"} %d\n"+
					"vllm:generation_tokens_total{endpoint=\"https://secret-host.invalid/v1?api_key=LABEL_SECRET\"} %d\n",
				5+(n-1)*20, 10+(n-1)*100)
		}))
		defer srvChild.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvParent.URL+"/v1")), 0o644)
		makeScenes(t, tasksRoot, map[string]string{
			"scene-labeled": fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srvChild.URL+"/v1"),
		})

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		installChildHelper(t)

		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-labeled"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix14-hashed-series",
			Concurrency:  1,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    "true",
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(hashed-series): %v", err)
		}

		suiteDir := filepath.Join(storeRoot, "suites", "suite-fix14-hashed-series")
		rawSuite, err := os.ReadFile(filepath.Join(suiteDir, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(rawSuite, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 100 {
			t.Fatalf("hashed-series AggregateGenTokens = %d, want 100", rep.AggregateGenTokens)
		}
		tel, ok := readPaneTelemetry(suiteDir, "scene-labeled")
		if !ok {
			t.Fatal("missing scene-labeled.telemetry.json")
		}
		for _, m := range []map[string]float64{
			tel.MetricsBeforePromptSeries,
			tel.MetricsBeforeGenSeries,
			tel.MetricsAfterPromptSeries,
			tel.MetricsAfterGenSeries,
		} {
			if len(m) != 1 {
				t.Fatalf("expected 1 hashed series entry, got %+v", m)
			}
			for k := range m {
				if runner.NormalizeMetricsSourceID(k) != k {
					t.Fatalf("series key %q does not match ^sha256:[0-9a-f]{64}$", k)
				}
			}
		}

		// Verify zero label leakage across runs/ and suites/ (meta.json, <scene>.json, suite.json, <scene>.telemetry.json, git objects).
		leaks := []string{"secret-host.invalid", "LABEL_SECRET", "endpoint="}
		for _, sub := range []string{"runs", "suites"} {
			root := filepath.Join(storeRoot, sub)
			if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
				if werr != nil || d.IsDir() {
					return werr
				}
				raw, rerr := os.ReadFile(p)
				if rerr != nil {
					return rerr
				}
				for _, leak := range leaks {
					if strings.Contains(string(raw), leak) {
						t.Fatalf("persisted file %s leaked Prometheus label content %q", p, leak)
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("walk %s: %v", root, err)
			}
		}
	})
}

func TestFix15Finding1ParentMatchedDirectReservationCarryOver(t *testing.T) {
	t.Run("unit matrix: exact-matched child carries direct reservation into missing parent family across TT/TF/FT/FF and respects non-overlap", func(t *testing.T) {
		sharedID := runner.MetricsSourceID("http://127.0.0.1:9000/shared/metrics")
		parentCfgID := runner.MetricsSourceID("http://127.0.0.1:9000/parent-alias/metrics")
		aliasCfgID := runner.MetricsSourceID("http://127.0.0.1:9000/child-alias/metrics")

		for _, tc := range []struct {
			name           string
			parentPromptOK bool
			parentGenOK    bool
			parentPrompt   int64
			parentGen      int64
			overlap        bool
			wantDirectIn   int64
			wantDirectOut  int64
			wantFbIn       int64
			wantFbOut      int64
			wantTotalGen   int64
		}{
			{name: "TT-overlap", parentPromptOK: true, parentGenOK: true, parentPrompt: 20, parentGen: 100, overlap: true, wantDirectIn: 15, wantDirectOut: 60, wantFbIn: 5, wantFbOut: 40, wantTotalGen: 100},
			{name: "TF-overlap-astra-mixed", parentPromptOK: true, parentGenOK: false, parentPrompt: 20, parentGen: 0, overlap: true, wantDirectIn: 15, wantDirectOut: 60, wantFbIn: 5, wantFbOut: 40, wantTotalGen: 100},
			{name: "FT-overlap", parentPromptOK: false, parentGenOK: true, parentPrompt: 0, parentGen: 100, overlap: true, wantDirectIn: 15, wantDirectOut: 60, wantFbIn: 5, wantFbOut: 40, wantTotalGen: 100},
			{name: "FF-overlap", parentPromptOK: false, parentGenOK: false, parentPrompt: 0, parentGen: 0, overlap: true, wantDirectIn: 15, wantDirectOut: 60, wantFbIn: 5, wantFbOut: 40, wantTotalGen: 100},
			{name: "TF-sequential-no-overlap", parentPromptOK: true, parentGenOK: false, parentPrompt: 20, parentGen: 0, overlap: false, wantDirectIn: 15, wantDirectOut: 60, wantFbIn: 5, wantFbOut: 100, wantTotalGen: 160},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c2Start, c2End := int64(1050), int64(2050)
				if !tc.overlap {
					c2Start, c2End = 3000, 4000
				}
				children := []parallelChildTelemetryState{
					{
						bundle:             &runstore.RunBundle{Meta: runstore.RunMeta{ID: "r1", WallSeconds: 1, Usage: &runstore.UsageInfo{IsLocal: true, InputTokens: 15, OutputTokens: 60, TotalTokens: 75}}},
						summary:            &paneResultSummary{Scene: "s1", RunID: "r1", OutputTokens: 60},
						isLocal:            true,
						metricsMatched:     true,
						promptParentOwned:  tc.parentPromptOK,
						genParentOwned:     tc.parentGenOK,
						matchedSourceID:    parentCfgID,
						matchedEffectiveID: sharedID,
						wallS:              1,
						hasTelemetry:       true,
						telemetry: runner.SuiteChildTelemetry{
							SuiteMetricsMatched: true,
							MetricsStartUnixNS:  1000,
							MetricsEndUnixNS:    2000,
							DirectInputTokens:   15,
							DirectOutputTokens:  60,
							DirectTotalTokens:   75,
						},
						hasDirect:    true,
						directInput:  15,
						directOutput: 60,
						directTotal:  75,
					},
					{
						bundle:            &runstore.RunBundle{Meta: runstore.RunMeta{ID: "r2", WallSeconds: 1, Usage: &runstore.UsageInfo{IsLocal: true, InputTokens: 20, OutputTokens: 100, TotalTokens: 120}}},
						summary:           &paneResultSummary{Scene: "s2", RunID: "r2", OutputTokens: 100},
						isLocal:           true,
						promptParentOwned: tc.parentPromptOK,
						genParentOwned:    tc.parentGenOK,
						wallS:             1,
						hasTelemetry:      true,
						telemetry: runner.SuiteChildTelemetry{
							MetricsSourceID:           aliasCfgID,
							MetricsBeforeEffectiveID:  sharedID,
							MetricsAfterEffectiveID:   sharedID,
							MetricsBeforeOK:           true,
							MetricsAfterOK:            true,
							MetricsBeforeHasPrompt:    true,
							MetricsBeforeHasGen:       true,
							MetricsAfterHasPrompt:     true,
							MetricsAfterHasGen:        true,
							MetricsBeforePromptSeries: map[string]float64{"sha256:p": 5},
							MetricsAfterPromptSeries:  map[string]float64{"sha256:p": 25},
							MetricsBeforeGenSeries:    map[string]float64{"sha256:g": 10},
							MetricsAfterGenSeries:     map[string]float64{"sha256:g": 110},
							MetricsStartUnixNS:        c2Start,
							MetricsEndUnixNS:          c2End,
							MetricsBeforeStartNS:      c2Start,
							MetricsBeforeEndNS:        c2Start + 10,
							MetricsAfterStartNS:       c2End - 10,
							MetricsAfterEndNS:         c2End,
						},
					},
				}
				var parentPromptMembers, parentGenMembers []int
				for i := range children {
					if children[i].promptParentOwned {
						parentPromptMembers = append(parentPromptMembers, i)
					}
					if children[i].genParentOwned {
						parentGenMembers = append(parentGenMembers, i)
					}
				}
				if len(parentPromptMembers) > 0 {
					attributeCounterFamily(children, parentPromptMembers, tc.parentPrompt, false, false, true)
				}
				var matchedGen int64
				if len(parentGenMembers) > 0 {
					matchedGen = attributeCounterFamily(children, parentGenMembers, tc.parentGen, true, false, true)
				}
				unmatchedGen := deduplicateIndependentCounterClusters(children, false)
				totalGen := matchedGen + unmatchedGen
				if totalGen != tc.wantTotalGen {
					t.Fatalf("totalGen = %d, want %d (matched=%d unmatched=%d)", totalGen, tc.wantTotalGen, matchedGen, unmatchedGen)
				}
				u0 := children[0].bundle.Meta.Usage
				u1 := children[1].bundle.Meta.Usage
				if u0.InputTokens != tc.wantDirectIn || u0.OutputTokens != tc.wantDirectOut {
					t.Fatalf("exact-matched direct child Usage = (%d, %d), want (%d, %d)", u0.InputTokens, u0.OutputTokens, tc.wantDirectIn, tc.wantDirectOut)
				}
				if u1.InputTokens != tc.wantFbIn || u1.OutputTokens != tc.wantFbOut {
					t.Fatalf("alias fallback child Usage = (%d, %d), want (%d, %d)", u1.InputTokens, u1.OutputTokens, tc.wantFbIn, tc.wantFbOut)
				}
			})
		}
	})

	t.Run("end-to-end mixed suite: parent prompt-only on /shared, Child 1 exact-matched with 60 direct output, overlapping Child 2 alias measuring gen 10->110", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX shell barrier script required")
		}
		clearSuiteEnv := func(t *testing.T) {
			t.Helper()
			for _, k := range []string{
				"QWEN_HOME", "QWEN_RUNTIME_DIR", "QWEN_AUTH_TYPE",
				"QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH",
				"QWEN_CODE_TRUSTED_FOLDERS_PATH",
				"OPENAI_BASE_URL", "ANTHROPIC_BASE_URL",
				"REALISM_BENCH_METRICS_URL", "REALISM_BENCH_VLLM_METRICS",
				"REALISM_BENCH_POWER_CMD", "REALISM_BENCH_SKIP_METRICS",
				"REALISM_BENCH_SKIP_POWER", "REALISM_BENCH_SUITE_DIR",
				"REALISM_BENCH_SUITE_METRICS_URL", "REALISM_BENCH_SUITE_METRICS_SOURCE_ID",
			} {
				t.Setenv(k, "")
			}
		}
		clearSuiteEnv(t)
		home := t.TempDir()
		storeRoot := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		qwenRuntime := filepath.Join(home, ".qwen-runtime")
		_ = os.MkdirAll(qwenHome, 0o755)
		_ = os.MkdirAll(qwenRuntime, 0o755)
		tasksRoot := t.TempDir()

		var sharedHits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/parent-alias/metrics", "/child-alias/metrics":
				http.Redirect(w, r, "/shared/metrics", http.StatusFound)
			case "/shared/metrics":
				// 1: parent before (prompt=5 only, gen omitted)
				// 2: child2 (alias) before (prompt=5, gen=10)
				// 3: child2 (alias) after (prompt=25, gen=110)
				// 4: parent after (prompt=25 only, gen omitted)
				n := sharedHits.Add(1)
				switch n {
				case 1:
					fmt.Fprint(w, "vllm:prompt_tokens_total 5\n")
				case 2:
					fmt.Fprint(w, "vllm:prompt_tokens_total 5\nvllm:generation_tokens_total 10\n")
				case 3:
					fmt.Fprint(w, "vllm:prompt_tokens_total 25\nvllm:generation_tokens_total 110\n")
				default:
					fmt.Fprint(w, "vllm:prompt_tokens_total 25\n")
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		_ = os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srv.URL+"/parent-alias/v1")), 0o644)
		// Child 1 inherits parent's configured URL (/parent-alias/v1 -> SuiteMetricsMatched=true);
		// Child 2 overrides via workspace .qwen/settings.json to /child-alias/v1 (redirects to /shared/metrics).
		for _, sc := range []struct {
			id       string
			settings string
		}{
			{id: "scene-mixed-direct", settings: ""},
			{id: "scene-mixed-alias", settings: fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"station/weights","baseUrl":%q}]}}`, srv.URL+"/child-alias/v1")},
		} {
			sDir := filepath.Join(tasksRoot, sc.id)
			stDir := filepath.Join(sDir, "starter")
			if err := os.MkdirAll(filepath.Join(stDir, "src"), 0o755); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(sDir, "task.json"), []byte(fmt.Sprintf(`{"id":%q,"title":%q,"kind":"scene","starter_dir":"starter","scene":{"tier":"anchored","duration_s":8}}`, sc.id, sc.id)), 0o644)
			_ = os.WriteFile(filepath.Join(sDir, "PROMPT.md"), []byte("build scene\n"), 0o644)
			_ = os.WriteFile(filepath.Join(stDir, "index.html"), []byte("<!doctype html>\n"), 0o644)
			_ = os.WriteFile(filepath.Join(stDir, "src", "main.js"), []byte("export const x = 1;\n"), 0o644)
			if sc.settings != "" {
				_ = os.MkdirAll(filepath.Join(stDir, ".qwen"), 0o755)
				_ = os.WriteFile(filepath.Join(stDir, ".qwen", "settings.json"), []byte(sc.settings), 0o644)
			}
		}

		t.Setenv("HOME", home)
		t.Setenv("REALISM_BENCH_HOME", storeRoot)
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_RUNTIME_DIR", qwenRuntime)
		origRun := runParallelChild
		runParallelChild = func(ctx context.Context, exe string, args, env []string, logFile *os.File) error {
			testArgs := append([]string{"-test.run=^TestParallelSuiteCLIHelper$", "--"}, args...)
			c := exec.CommandContext(ctx, exe, testArgs...)
			c.Env = append(env, "LMARK_TEST_PARALLEL_HELPER=1")
			if logFile != nil {
				c.Stdout = logFile
				c.Stderr = logFile
			}
			return c.Run()
		}
		t.Cleanup(func() { runParallelChild = origRun })

		directBody := `san=$(pwd | sed 's/[^a-zA-Z0-9]/-/g'); mkdir -p "$QWEN_RUNTIME_DIR/projects/$san/chats"; ` +
			`printf '{"type":"assistant","uuid":"u-mixed","cwd":"%s","usageMetadata":{"promptTokenCount":15,"candidatesTokenCount":60,"totalTokenCount":75}}\n' "$(pwd)" > "$QWEN_RUNTIME_DIR/projects/$san/chats/sess.jsonl"`
		customCmd := twoChildBarrierCmd(t, "scene-mixed-direct", "scene-mixed-alias", directBody, "", "")

		if err := RunHeadlessParallelSuite(context.Background(), []string{"scene-mixed-direct", "scene-mixed-alias"}, SuitePaneOpts{
			SuiteVersion: "1.0",
			SuiteID:      "suite-fix15-mixed",
			Concurrency:  2,
			Harness:      "qwen",
			Model:        "station/weights",
			User:         "tester",
			CustomCmd:    customCmd,
			NoEval:       true,
			NoSubmit:     true,
		}); err != nil {
			t.Fatalf("RunHeadlessParallelSuite(mixed): %v", err)
		}

		suiteDir := filepath.Join(storeRoot, "suites", "suite-fix15-mixed")
		rawSuite, err := os.ReadFile(filepath.Join(suiteDir, "suite.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep SuiteRunReport
		if err := json.Unmarshal(rawSuite, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.AggregateGenTokens != 100 {
			t.Fatalf("mixed suite AggregateGenTokens = %d, want 100 (NOT 160)", rep.AggregateGenTokens)
		}
		store, err := runstore.Open(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		byScene := map[string]*runstore.UsageInfo{}
		for _, r := range rep.Results {
			b, err := store.Load(r.RunID)
			if err != nil {
				t.Fatal(err)
			}
			byScene[r.Scene] = b.Meta.Usage
		}
		uDirect := byScene["scene-mixed-direct"]
		uAlias := byScene["scene-mixed-alias"]
		if uDirect == nil || uDirect.InputTokens != 15 || uDirect.OutputTokens != 60 {
			t.Fatalf("scene-mixed-direct Usage = %+v, want InputTokens=15 OutputTokens=60", uDirect)
		}
		if uAlias == nil || uAlias.InputTokens != 5 || uAlias.OutputTokens != 40 {
			t.Fatalf("scene-mixed-alias Usage = %+v, want InputTokens=5 OutputTokens=40", uAlias)
		}
		// Verify Child 1 recorded its coding window even though SuiteMetricsMatched=true!
		telDirect, ok := readPaneTelemetry(suiteDir, "scene-mixed-direct")
		if !ok || !telDirect.SuiteMetricsMatched || telDirect.MetricsStartUnixNS <= 0 || telDirect.MetricsEndUnixNS < telDirect.MetricsStartUnixNS {
			t.Fatalf("scene-mixed-direct telemetry = %+v (ok=%v), want SuiteMetricsMatched=true and valid coding window", telDirect, ok)
		}
	})
}

// The wizard has no sandbox flags, and workers in new terminals do not inherit its environment.
func TestBuildPaneJobsPassesSandboxEnvironment(t *testing.T) {
	t.Setenv("REALISM_BENCH_SANDBOX", "on")
	t.Setenv("REALISM_BENCH_SANDBOX_BIND", "~/tools")
	args := strings.Join(BuildPaneJobs([]string{"r-rain-window"}, SuitePaneOpts{Harness: "claude"})[0].Args, " ")
	if !strings.Contains(args, "--sandbox on --sandbox-bind ~/tools") {
		t.Errorf("worker arguments lose the sandbox settings: %s", args)
	}
	args = strings.Join(BuildPaneJobs([]string{"r-rain-window"}, SuitePaneOpts{Harness: "claude", Sandbox: "off"})[0].Args, " ")
	if !strings.Contains(args, "--sandbox off") {
		t.Errorf("an explicit mode must win over the environment: %s", args)
	}
}

func TestBuildPaneJobsPropagatesWorkerAndVerifierModels(t *testing.T) {
	jobs := BuildPaneJobs([]string{"r-rain-window"}, SuitePaneOpts{
		Harness:       "alex",
		Model:         "Qwen/Qwen4-35B-A3B",
		WorkerModel:   "Qwen/Qwen4-35B",
		VerifierModel: "openai/gpt-5.1-codex-max",
	})
	if len(jobs) != 1 {
		t.Fatalf("len(jobs) = %d, want 1", len(jobs))
	}
	joined := strings.Join(jobs[0].Args, " ")
	for _, want := range []string{"--worker-model Qwen/Qwen4-35B", "--verifier-model openai/gpt-5.1-codex-max"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("BuildPaneJobs args %q missing %q", joined, want)
		}
	}
}

// Tokens from a shared counter replace a family of a child whose log named its models.
func TestCounterTokensKeepModelsServedConsistent(t *testing.T) {
	meta := &runstore.RunMeta{Usage: &runstore.UsageInfo{InputTokens: 100, TotalTokens: 100, ModelsServed: map[string]int64{"qwen4": 100}}}
	applyFallbackCounterFamilyTokens(meta, &paneResultSummary{}, true, 40, true, false)
	if err := meta.Usage.CheckModelsServed(); err != nil || meta.Usage.TotalTokens != 140 || meta.Usage.ModelsServed[runstore.UnknownModel] != 40 {
		t.Errorf("%+v: %v", meta.Usage, err)
	}
}
