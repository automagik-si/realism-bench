// Package cli implements the realism-bench command-line interface and interactive wizard.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/charmbracelet/huh"
	"golang.org/x/term"

	"github.com/automagik-si/realism-bench/v2/internal/client"
	"github.com/automagik-si/realism-bench/v2/internal/config"
	"github.com/automagik-si/realism-bench/v2/internal/eval"
	"github.com/automagik-si/realism-bench/v2/internal/idauth"
	"github.com/automagik-si/realism-bench/v2/internal/judge"
	"github.com/automagik-si/realism-bench/v2/internal/recipe"
	"github.com/automagik-si/realism-bench/v2/internal/runner"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/sandbox"
	"github.com/automagik-si/realism-bench/v2/internal/server"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
	"github.com/automagik-si/realism-bench/v2/web"
)

// Main executes the CLI with the given binary display name ("realism-bench" or "lmark") and version.
func Main(binName, version string, args []string) {
	if cmd, blocked := activeRunBlockedCommand(args, os.Getenv); blocked {
		fmt.Fprintf(os.Stderr, "%s: %s is not available inside an active benchmark run; only the authoring commands `%s shot` and `%s check` (plus --help and --version) are allowed while the agent is working\n",
			binName, cmd, binName, binName)
		os.Exit(2)
	}
	if len(args) < 2 {
		handleErr(binName, runWizard(context.Background(), binName))
		return
	}

	ctx, cancel := signal.NotifyContext(context.Background(), shutdownSignals()...)
	defer cancel()

	switch args[1] {
	case "-v", "--version", "version":
		fmt.Printf("%s %s (Realism Mark · Suite v1.0 / v2.0)\n", binName, version)
	case "-h", "--help", "help":
		printUsage(binName)
	case "shot":
		handleErr(binName, cmdShot(ctx, args[2:]))
	case "check":
		handleErr(binName, cmdCheck(ctx, args[2:]))
	case "run":
		handleErr(binName, cmdRun(context.Background(), args[2:]))
	case "eval":
		handleErr(binName, cmdEval(ctx, args[2:]))
	case "judge":
		handleErr(binName, cmdJudge(ctx, args[2:]))
	case "view":
		handleErr(binName, cmdServe(ctx, binName, args[2:], true))
	case "serve":
		handleErr(binName, cmdServe(ctx, binName, args[2:], false))
	case "films":
		handleErr(binName, cmdFilms(ctx, args[2:]))
	case "submit":
		handleErr(binName, cmdSubmit(args[2:]))
	case "list", "ls":
		handleErr(binName, cmdList(args[2:]))
	case "login", "config":
		handleErr(binName, cmdLogin(args[2:]))
	default:
		fmt.Fprintf(os.Stderr, "%s: unknown command %q\n\n", binName, args[1])
		printUsage(binName)
		os.Exit(2)
	}
}

// activeRunEnvVars mark a process launched by the runner as a benchmark agent (or one of its
// children). The runner sets all of them; any one is enough.
var activeRunEnvVars = []string{"REALISM_BENCH_ACTIVE_RUN", "REALISM_BENCH_RUN_ID", "LMARK_RUN_ID"}

// activeRunAllowedCommands are the only commands an agent may run during its own benchmark run:
// the authoring tools plus help and version.
var activeRunAllowedCommands = map[string]bool{
	"shot": true, "check": true,
	"-h": true, "--help": true, "help": true,
	"-v": true, "--version": true, "version": true,
}

// activeRunBlockedCommand reports whether args must be refused because the process runs inside an
// active benchmark run, and names the refused command. Inside a run only shot, check, help and
// version are allowed: judging, evaluating, submitting, serving or starting runs would let the
// agent grade or publish its own work. The no-argument wizard is refused too.
func activeRunBlockedCommand(args []string, getenv func(string) string) (string, bool) {
	active := false
	for _, key := range activeRunEnvVars {
		if strings.TrimSpace(getenv(key)) != "" {
			active = true
			break
		}
	}
	if !active {
		return "", false
	}
	if len(args) < 2 {
		return "the interactive wizard", true
	}
	if activeRunAllowedCommands[args[1]] {
		return "", false
	}
	return fmt.Sprintf("%q", args[1]), true
}

func printUsage(binName string) {
	fmt.Printf(`%s — Realism Mark (Zero-Asset Procedural 3D Video Benchmark · Suite v1.0 / v2.0)

Usage:
  %s                                      interactive wizard (pick scene, harness, model & run live)
  %s shot [--t 2.0] [--offrail left]      render a single frame PNG + console logs from current workspace
  %s check [--dir .] [--task <id>]        run full Zero-Asset + tile determinism + counterfactual gate
  %s run <task|all> [flags]               run a scene or all 5 scenes (--suite 1.0|2.0, --parallel, --headless)
  %s eval <run-id> [flags]                run full gate, capture BT.709 showcase.mp4 + segments & FPS
  %s judge <run-id> [flags]               run an independent agent rubric judge -> judge.json (default agy/gemini-4-neon-medium)
  %s view [--addr 127.0.0.1:4173]         open the local Reality Test, Blind Arena & Leaderboard UI
  %s submit <run-id> [--cloud URL]        upload evaluated run + media to Realism Mark server
  %s submit <run-id> --failure <category>   publish a failed run as a record, without media
  %s serve [--addr 0.0.0.0:8080]          host the Realism Mark server (Rankings + Compare + Rate Videos)
  %s films --remote <remote:bucket> [--apply]   copy the films of this server's public runs to a films store (docs/rfc-films-r2.md)
  %s judge <run-id> --report <file> --model <judge> [--blind]   add a panel report made elsewhere -> judges.json
  %s list [--task <id>] [--suite 1.0|2.0] list runs in ~/.realism-bench/runs/
  %s list --compare [--json]              show local Suite 2.0 scores under scoring v2.2 and v2.3
  %s login [--user H] [--cloud URL]       save your handle and cloud submission endpoint
  %s --version                            print CLI version
`, binName, binName, binName, binName, binName, binName, binName, binName, binName, binName, binName, binName, binName, binName, binName, binName, binName)
}

func cmdShot(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("shot", flag.ExitOnError)
	dir := fs.String("dir", ".", "workspace directory containing realism.json")
	tSec := fs.Float64("t", 0.0, "timestamp in seconds along rail.json")
	seed := fs.Uint("seed", 42, "deterministic scene seed")
	offRail := fs.String("offrail", "", "optional off-rail camera angle: left|right|high|reverse")
	width := fs.Int("width", 1280, "capture width in pixels")
	height := fs.Int("height", 720, "capture height in pixels")
	noBuild := fs.Bool("no-build", false, "skip npm run build before rendering")
	outPath := fs.String("out", "", "explicit output PNG path (defaults to .realism-bench/shots/)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	absDir, err := filepath.Abs(*dir)
	if err != nil {
		return err
	}
	res, err := eval.Shot(ctx, absDir, eval.ShotOptions{
		TimeS:   *tSec,
		Seed:    uint32(*seed),
		OffRail: *offRail,
		Width:   *width,
		Height:  *height,
		NoBuild: *noBuild,
		OutPath: *outPath,
	})
	if err != nil {
		return err
	}
	fmt.Printf("✓ Shot saved: %s\n", res.ImagePath)
	fmt.Printf("  tip: open %s with your file-read / image tool to visually inspect lighting, geometry, and photorealism.\n", res.ImagePath)
	fmt.Printf("  t=%.2fs  seed=%d  render=%.1fms  luma_std=%.1f  gpu=%s\n",
		res.TimeS, res.Seed, res.RenderMs, res.LumaStdDev, emptyDash(res.GPUAdapter))
	fmt.Printf("  camera: pos=[%.3f, %.3f, %.3f] target=[%.3f, %.3f, %.3f] vfov=%.2f°\n",
		res.Camera.Pos[0], res.Camera.Pos[1], res.Camera.Pos[2],
		res.Camera.Target[0], res.Camera.Target[1], res.Camera.Target[2], res.Camera.VFovDeg)
	if len(res.ConsoleErrors) > 0 {
		fmt.Printf("  console_errors (%d): %s\n", len(res.ConsoleErrors), strings.Join(res.ConsoleErrors, " | "))
	}
	if len(res.PageErrors) > 0 {
		fmt.Printf("  page_errors (%d): %s\n", len(res.PageErrors), strings.Join(res.PageErrors, " | "))
	}
	if len(res.HookHits) > 0 {
		fmt.Printf("  ANTI-CHEAT HOOKS HIT (%d): %s\n", len(res.HookHits), strings.Join(res.HookHits, ", "))
	}
	return nil
}

func cmdCheck(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	dir := fs.String("dir", ".", "workspace directory containing realism.json")
	taskID := fs.String("task", "", "optional task ID override (defaults to rail.json scene)")
	noBuild := fs.Bool("no-build", false, "skip npm run build before checking")
	if err := fs.Parse(args); err != nil {
		return err
	}
	absDir, err := filepath.Abs(*dir)
	if err != nil {
		return err
	}
	fmt.Printf("▶ Running Realism-Bench v1.0 conformance gate on %s...\n", absDir)
	rep, err := eval.Check(ctx, absDir, eval.CheckOptions{
		TaskID:  *taskID,
		NoBuild: *noBuild,
	})
	if err != nil {
		return err
	}
	printSceneCheckReport(rep)
	if !rep.Passed {
		return fmt.Errorf("conformance gate failed: %s", rep.FailureReason)
	}
	return nil
}

func cmdRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	var (
		harnessID     = fs.String("harness", "", "agent harness (agy, claude, codex, qwen, omp, dsh, custom, manual)")
		profile       = fs.String("profile", "", "optional harness profile (e.g. omp --profile custom)")
		model         = fs.String("model", "", "model identifier")
		workerModel   = fs.String("worker-model", "", "optional worker model identifier for multi-model orchestration")
		verifierModel = fs.String("verifier-model", "", "optional verifier model identifier for multi-model orchestration")
		effort        = fs.String("effort", "", "reasoning effort (e.g. high, xhigh)")
		userHandle    = fs.String("user", "", "user handle for leaderboard attribution")
		customCmd     = fs.String("cmd", "", "custom command template ({prompt} or {prompt_file})")
		suiteFlag     = fs.String("suite", tasks.DefaultSuiteVersion, "benchmark suite version: 1.0 (baseline) or 2.0 (parallel swarm)")
		allScenes     = fs.Bool("all", false, "run all 5 Realism-Bench scenes in parallel")
		parallel      = fs.Bool("parallel", false, "with --all, run all scenes concurrently as headless managed workers (no tmux/GUI required)")
		concurrency   = fs.Int("concurrency", 5, "max concurrent scene workers in --parallel mode")
		sequential    = fs.Bool("sequential", false, "with --all, run sequentially in current terminal instead of parallel")
		spawner       = fs.String("spawner", "auto", "parallel pane spawner: auto|headless|tmux|wezterm|kitty|iterm|terminal|ghostty")
		headless      = fs.Bool("headless", false, "run coding agent non-interactively (-p / exec / headless) and auto-exit when finished")
		suiteID       = fs.String("suite-id", "", "optional shared suite batch ID (auto-assigned for parallel suites)")
		suiteConc     = fs.Int("suite-concurrency", 0, "concurrent scene count in suite batch (internal)")
		runsCount     = fs.Int("runs", 1, "number of independent trials to execute")
		yolo          = fs.Bool("yolo", true, "run coding agent with loose/auto-approve permissions inside the isolated workspace (--yolo=false to prompt)")
		noHUD         = fs.Bool("no-hud", false, "disable live PTY status bar")
		noEval        = fs.Bool("no-eval", false, "skip automatic post-run evaluation")
		videoSec      = fs.Int("video-seconds", 0, "override showcase video capture duration (seconds)")
		autoSubmit    = fs.Bool("submit", false, "force cloud submission after eval (automatic by default when cloud_token is configured)")
		noSubmit      = fs.Bool("no-submit", false, "disable automatic cloud submission after eval")
		isLocal       = fs.Bool("local", false, "mark this model as locally hosted (energy is sampled automatically only if the recipe names NVIDIA cards found on this machine; otherwise use --power-cmd or --watts)")
		costUSD       = fs.Float64("cost-usd", 0, "explicit run cost in USD (overrides automatic harness/pricing detection)")
		powerCmd      = fs.String("power-cmd", "", "shell command returning live watts draw (e.g. remote nvidia-smi) for local energy integration")
		manualWatts   = fs.Float64("watts", 0, "measured average rig power draw in watts (for local energy Wh integration)")
		kwhRate       = fs.Float64("kwh-rate", runner.DefaultKWhRateUSD, "electricity rate in USD/kWh for local energy cost estimate")
		metricsURL    = fs.String("metrics-url", "", "optional Prometheus /metrics URL for local token tracking (vLLM, SGLang, llama.cpp)")
		vllmMetrics   = fs.String("vllm-metrics", "", "alias for --metrics-url")
		sandboxMode   = fs.String("sandbox", "", "agent sandbox: auto|on|off (default $REALISM_BENCH_SANDBOX, then auto: on for Linux, refusing to run without bubblewrap)")
		sandboxBind   = fs.String("sandbox-bind", "", "comma-separated extra paths the sandboxed agent may read (append :rw to allow writes)")
		recipeSpec    = fs.String("recipe", "", "optional inference recipe ID, JSON path, or URL (resolves against Alexandria recipes.json catalog)")
	)
	posArgs, flagArgs := splitPositionalAndFlags(fs, args)
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	suiteVer, err := tasks.NormalizeSuiteVersion(*suiteFlag)
	if err != nil {
		return err
	}
	var resolvedRecipe *runstore.RecipeInfo
	if strings.TrimSpace(*recipeSpec) != "" {
		resolvedRecipe, err = recipe.Resolve(*recipeSpec)
		if err != nil {
			return fmt.Errorf("resolve --recipe: %w", err)
		}
		fmt.Printf("▶ Recipe attached: %s (%s)\n", resolvedRecipe.ID, resolvedRecipe.Badge)
	}
	effMetricsURL := runner.TrimWHATWGURLSpace(*metricsURL)
	if effMetricsURL == "" {
		effMetricsURL = runner.TrimWHATWGURLSpace(*vllmMetrics)
	}
	var taskArg string
	if len(posArgs) > 0 {
		taskArg = posArgs[0]
	} else if fs.NArg() > 0 {
		taskArg = fs.Arg(0)
	}
	if taskArg == "all" {
		*allScenes = true
	}
	if taskArg == "" && !*allScenes {
		return fmt.Errorf("usage: realism-bench run <task-id|all|prompt.md> --harness <name> [--suite 1.0|2.0] [--model <id>]")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	u := strings.TrimSpace(*userHandle)
	if u == "" {
		u = cfg.User
	}
	h := strings.TrimSpace(*harnessID)
	if h == "" {
		if *customCmd != "" {
			h = "custom"
		} else if cfg.DefaultHarness != "" {
			h = cfg.DefaultHarness
		} else {
			return fmt.Errorf("--harness is required (or run `realism-bench` for interactive wizard)")
		}
	}

	// Fail once here rather than in every suite worker.
	mode, err := sandbox.ParseMode(*sandboxMode)
	if err != nil {
		return err
	}
	if h != "manual" {
		if _, err := sandbox.Resolve(mode); err != nil {
			return err
		}
	}
	if *sandboxBind == "" {
		*sandboxBind = os.Getenv(sandbox.BindEnv)
	}
	var runTasks []tasks.Task
	if *allScenes {
		allList, err := tasks.ListForSuite(suiteVer)
		if err != nil {
			return err
		}
		for _, t := range allList {
			if t.IsScene() {
				runTasks = append(runTasks, t)
			}
		}
		sort.SliceStable(runTasks, func(i, j int) bool {
			return canonicalSceneOrder(runTasks[i].ID) < canonicalSceneOrder(runTasks[j].ID)
		})
		if len(runTasks) == 0 {
			return fmt.Errorf("no v%s scenes found", suiteVer)
		}
		if !*sequential && *runsCount <= 1 {
			sceneIDs := make([]string, 0, len(runTasks))
			for _, t := range runTasks {
				sceneIDs = append(sceneIDs, t.ID)
			}
			paneOpts := SuitePaneOpts{
				SuiteVersion:  suiteVer,
				SuiteID:       strings.TrimSpace(*suiteID),
				Concurrency:   *concurrency,
				Harness:       h,
				Profile:       strings.TrimSpace(*profile),
				Model:         strings.TrimSpace(*model),
				WorkerModel:   strings.TrimSpace(*workerModel),
				VerifierModel: strings.TrimSpace(*verifierModel),
				Effort:        strings.TrimSpace(*effort),
				User:          u,
				CustomCmd:     *customCmd,
				Yolo:          *yolo,
				Headless:      *headless || *parallel,
				DisableHUD:    *noHUD,
				NoEval:        *noEval,
				NoSubmit:      *noSubmit,
				ForceSub:      *autoSubmit,
				VideoSec:      *videoSec,
				Spawner:       *spawner,
				IsLocal:       *isLocal,
				CostUSD:       *costUSD,
				PowerCmd:      strings.TrimSpace(*powerCmd),
				Watts:         *manualWatts,
				KWhRate:       *kwhRate,
				VLLMMetrics:   effMetricsURL,
				Recipe:        strings.TrimSpace(*recipeSpec),
				Sandbox:       string(mode),
				SandboxBind:   *sandboxBind,
			}
			if resolvedRecipe != nil {
				paneOpts.RecipeGPUs = resolvedRecipe.HardwareGPUs
			}
			if *parallel || strings.EqualFold(strings.TrimSpace(*spawner), "headless") {
				return RunHeadlessParallelSuite(ctx, sceneIDs, paneOpts)
			}
			if *headless {
				if _, derr := detectPaneSpawner(*spawner); derr != nil {
					return RunHeadlessParallelSuite(ctx, sceneIDs, paneOpts)
				}
			}
			return SpawnParallelPanes(paneOpts, BuildPaneJobs(sceneIDs, paneOpts))
		}
	} else {
		t, err := tasks.LoadForSuite(taskArg, suiteVer)
		if err != nil {
			return err
		}
		runTasks = []tasks.Task{t}
	}
	store, err := runstore.OpenDefault()
	if err != nil {
		return err
	}

	shouldSubmit := !*noSubmit && (*autoSubmit || (strings.TrimSpace(cfg.CloudURL) != "" && strings.TrimSpace(cfg.CloudToken) != ""))
	skipPower := os.Getenv("REALISM_BENCH_SKIP_POWER") == "1"
	skipMetrics := os.Getenv("REALISM_BENCH_SKIP_METRICS") == "1"
	suiteMetricsSourceID := runner.NormalizeMetricsSourceID(os.Getenv("REALISM_BENCH_SUITE_METRICS_SOURCE_ID"))
	suiteMetricsURL := runner.TrimWHATWGURLSpace(os.Getenv("REALISM_BENCH_SUITE_METRICS_URL"))

	trials := *runsCount
	if trials < 1 {
		trials = 1
	}
	for sIdx, task := range runTasks {
		if len(runTasks) > 1 {
			fmt.Printf("\n━━━ Scene %d / %d: %s (suite v%s) ━━━\n", sIdx+1, len(runTasks), task.ID, task.SuiteVersion)
		}
		for trial := 1; trial <= trials; trial++ {
			if trials > 1 {
				fmt.Printf("\n━━━ Trial %d / %d (%s) ━━━\n", trial, trials, task.ID)
			}
			summary := paneResultSummary{
				Scene:        task.ID,
				SuiteVersion: task.SuiteVersion,
			}
			var suiteTelemetry runner.SuiteChildTelemetry
			bundle, err := runner.Execute(ctx, store, runner.RunRequest{
				Task:                 task,
				User:                 u,
				Harness:              h,
				Profile:              strings.TrimSpace(*profile),
				Model:                strings.TrimSpace(*model),
				WorkerModel:          strings.TrimSpace(*workerModel),
				VerifierModel:        strings.TrimSpace(*verifierModel),
				Effort:               strings.TrimSpace(*effort),
				Yolo:                 *yolo,
				Headless:             *headless,
				CustomCmd:            *customCmd,
				DisableHUD:           *noHUD,
				IsLocal:              *isLocal,
				ManualCostUSD:        *costUSD,
				PowerCmd:             strings.TrimSpace(*powerCmd),
				ManualWatts:          *manualWatts,
				KWhRateUSD:           *kwhRate,
				VLLMMetricsURL:       effMetricsURL,
				SuiteID:              strings.TrimSpace(*suiteID),
				SuiteConcurrency:     *suiteConc,
				SkipPower:            skipPower,
				SkipMetrics:          skipMetrics,
				SuiteMetricsSourceID: suiteMetricsSourceID,
				SuiteMetricsURL:      suiteMetricsURL,
				SuiteTelemetry:       &suiteTelemetry,
				Recipe:               resolvedRecipe,
				Sandbox:              string(mode),
				SandboxBind:          *sandboxBind,
			})
			writeAgentDoneIfActive(task.ID)
			if err != nil {
				summary.Error = err.Error()
				writePaneSummaryIfActive(summary)
				return err
			}
			if err := writePaneTelemetryIfActive(task.ID, suiteTelemetry); err != nil {
				summary.Error = err.Error()
				writePaneSummaryIfActive(summary)
				return err
			}
			summary.RunID = bundle.Meta.ID
			summary.WallS = bundle.Meta.WallSeconds
			if bundle.Meta.Usage != nil {
				summary.OutputTokens = bundle.Meta.Usage.OutputTokens
				summary.CostUSD = bundle.Meta.Usage.CostUSD
			}
			if bundle.Meta.Energy != nil {
				summary.EnergyWh = bundle.Meta.Energy.EnergyWh
			}
			if bundle.Meta.Orchestration != nil {
				summary.SubagentsSpawned = bundle.Meta.Orchestration.SubagentsSpawned
				summary.MaxParallelSubagents = bundle.Meta.Orchestration.MaxParallelSubagents
				summary.ModularFiles = bundle.Meta.Orchestration.ModularFilesCreated
				summary.EffectiveTokPerSec = bundle.Meta.Orchestration.EffectiveTokPerSec
			}
			if trials > 1 {
				bundle.Meta.TrialIndex = trial
				_ = store.SaveMeta(bundle.Dir, bundle.Meta)
			}

			// Absorb any trailing Ctrl+C from exiting an interactive agent TUI
			sigDrain := make(chan os.Signal, 4)
			signal.Notify(sigDrain, os.Interrupt)
			time.Sleep(350 * time.Millisecond)
			signal.Stop(sigDrain)

			extraTel := ""
			if bundle.Meta.Orchestration != nil && (bundle.Meta.Orchestration.SubagentsSpawned > 0 || bundle.Meta.Orchestration.ModularFilesCreated > 0) {
				extraTel += fmt.Sprintf(", subagents: %d (peak %d), mods: %d",
					bundle.Meta.Orchestration.SubagentsSpawned, bundle.Meta.Orchestration.MaxParallelSubagents, bundle.Meta.Orchestration.ModularFilesCreated)
			}
			if bundle.Meta.Usage != nil && bundle.Meta.Usage.CostUSD > 0 {
				extraTel += fmt.Sprintf(", cost: $%.3f (%s)", bundle.Meta.Usage.CostUSD, bundle.Meta.Usage.CostSource)
			}
			if bundle.Meta.Energy != nil && bundle.Meta.Energy.EnergyWh > 0 {
				extraTel += fmt.Sprintf(", energy: %.2f Wh (%.0fW avg, %s)", bundle.Meta.Energy.EnergyWh, bundle.Meta.Energy.AvgWatts, bundle.Meta.Energy.Source)
			}
			fmt.Printf("\n✓ Run saved: %s (suite v%s, wall: %.1fs, files: %d, LOC: %d%s)\n",
				bundle.Meta.ID, bundle.Meta.SuiteVersion, bundle.Meta.WallSeconds, bundle.Meta.FilesChanged, bundle.Meta.SourceLOC, extraTel)

			if (!*noEval || shouldSubmit) && !runner.HasWorkspaceChanges(filepath.Join(bundle.Dir, "workspace")) {
				err := fmt.Errorf("agent exited (code %d, %.1fs) without modifying the starter scene — skipping eval & cloud submit",
					bundle.Meta.ExitCode, bundle.Meta.WallSeconds)
				summary.Error = err.Error()
				writePaneSummaryIfActive(summary)
				return err
			}

			if !*noEval {
				fmt.Printf("▶ Running Realism-Bench v%s gate, frame-by-frame BT.709 capture & FPS pass...\n", task.SuiteVersion)
				evalCtx, evalCancel := signal.NotifyContext(ctx, shutdownSignals()...)
				ev, err := eval.Run(evalCtx, store, bundle.Meta.ID, eval.Options{
					VideoSeconds: *videoSec,
					OnProgress: func(msg string) {
						fmt.Printf("  • %s\n", msg)
					},
				})
				evalCancel()
				if err != nil {
					summary.Error = err.Error()
					writePaneSummaryIfActive(summary)
					return err
				}
				printEvalSummary(ev)
				bundle.Eval = &ev
				summary.Evaled = true
				summary.Passed = ev.Passed
				summary.AvgFPS = ev.AvgFPS
				summary.Realtime = ev.Realtime != nil && *ev.Realtime
			}

			if shouldSubmit {
				if bundle.Eval == nil || !bundle.Eval.Passed {
					fmt.Printf("SKIP auto-submit: run did not pass eval (%s)\n", runLabel(bundle.Meta))
				} else {
					fmt.Printf("▶ Auto-submitting %s to %s…\n", runLabel(bundle.Meta), cfg.CloudURL)
					// A run's auto-submit never carries a judge report: judging is a separate,
					// independent step (`judge --submit`), never something from the authoring phase.
					bundle.Judge = nil
					res, err := client.Submit(cfg.CloudURL, cfg.CloudToken, bundle)
					if err != nil {
						if *autoSubmit {
							summary.Error = err.Error()
							writePaneSummaryIfActive(summary)
							return err
						}
						fmt.Fprintf(os.Stderr, "WARN: auto-submit failed: %v (retry with `realism-bench submit` and the ID of the run)\n", err)
					} else {
						bundle.Meta.SubmittedURL = res.URL
						_ = store.SaveMeta(bundle.Dir, bundle.Meta)
						summary.SubmittedURL = res.URL
						fmt.Printf("✓ Submitted to cloud: %s\n", res.URL)
					}
				}
			}
			writePaneSummaryIfActive(summary)
		}
	}
	return nil
}

func cmdEval(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("eval", flag.ExitOnError)
	videoSec := fs.Int("video-seconds", 0, "override showcase video capture duration (seconds)")
	skipVideo := fs.Bool("no-video", false, "skip showcase.mp4 capture; removes the film of an earlier evaluation")
	skipFPS := fs.Bool("no-fps", false, "skip separate real-time wall-clock FPS pass")
	posArgs, flagArgs := splitPositionalAndFlags(fs, args)
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	var runID string
	if len(posArgs) > 0 {
		runID = posArgs[0]
	} else if fs.NArg() > 0 {
		runID = fs.Arg(0)
	}
	store, err := runstore.OpenDefault()
	if err != nil {
		return err
	}
	if runID == "" {
		runs, err := store.List("")
		if err != nil || len(runs) == 0 {
			return fmt.Errorf("no runs found; specify a run ID")
		}
		runID = runs[0].Meta.ID
	}
	fmt.Printf("▶ Evaluating %s...\n", runID)
	ev, err := eval.Run(ctx, store, runID, eval.Options{
		VideoSeconds: *videoSec,
		SkipVideo:    *skipVideo,
		SkipFPS:      *skipFPS,
		OnProgress: func(msg string) {
			fmt.Printf("  • %s\n", msg)
		},
	})
	if err != nil {
		return err
	}
	if bundle, lerr := store.Load(runID); lerr == nil {
		_ = recomputeMissingOrchestration(store, &bundle)
	}
	printEvalSummary(ev)
	return nil
}

// recomputeMissingOrchestration backfills harness-sourced OrchestrationInfo onto a local run's
// meta.json when it is absent or workspace-only (e.g. runs executed prior to alex 0.5.0 session
// discovery), preserving existing suite metadata and leaving already-populated orchestration intact.
func recomputeMissingOrchestration(store *runstore.Store, bundle *runstore.RunBundle) bool {
	if bundle == nil {
		return false
	}
	return recomputeMissingOrchestrationWithPublic(store, bundle, bundle.Meta.PublicModel())
}

func recomputeMissingOrchestrationWithPublic(store *runstore.Store, bundle *runstore.RunBundle, prePatchPublicModel string) bool {
	return recomputeOrchestrationWithPublic(store, bundle, prePatchPublicModel, false)
}

func recomputeOrchestrationWithPublic(store *runstore.Store, bundle *runstore.RunBundle, prePatchPublicModel string, force bool) bool {
	if store == nil || bundle == nil || bundle.Dir == "" {
		return false
	}
	if !force {
		if prev := bundle.Meta.Orchestration; prev != nil && prev.Source != "" && prev.Source != "workspace" {
			return false
		}
	}
	if strings.TrimSpace(bundle.Meta.Harness) == "" || bundle.Meta.StartedAt.IsZero() || bundle.Meta.EndedAt.IsZero() {
		return false
	}
	suiteID := ""
	suiteConc := 0
	var prevModularFiles int
	var prevSuiteWall, prevTokPerSec float64
	var prevOrchModel, prevOrchSource, prevWorkerModel, prevVerifierModel string
	if prev := bundle.Meta.Orchestration; prev != nil {
		if prev.SuiteID != "" {
			suiteID = prev.SuiteID
		}
		suiteConc = prev.SuiteConcurrency
		prevModularFiles = prev.ModularFilesCreated
		prevSuiteWall = prev.SuiteWallSeconds
		prevTokPerSec = prev.EffectiveTokPerSec
		prevOrchModel = strings.TrimSpace(prev.OrchestratorModel)
		prevOrchSource = strings.TrimSpace(prev.OrchestratorModelSource)
		prevWorkerModel = strings.TrimSpace(prev.WorkerModel)
		prevVerifierModel = strings.TrimSpace(prev.VerifierModel)
	}
	explicitOrchModel := ""
	if prevOrchModel != "" && (prevOrchSource == "explicit" || (prevOrchSource == "" && !strings.EqualFold(prevOrchModel, strings.TrimSpace(prePatchPublicModel)))) {
		explicitOrchModel = prevOrchModel
	}
	workDir := filepath.Join(bundle.Dir, "workspace")
	orch := runner.CollectOrchestration(
		runner.TelemetryOpts{
			Harness:           bundle.Meta.Harness,
			Model:             bundle.Meta.Model,
			OrchestratorModel: explicitOrchModel,
			WorkerModel:       prevWorkerModel,
			VerifierModel:     prevVerifierModel,
			WorkDir:           workDir,
		},
		bundle.Meta.StartedAt,
		bundle.Meta.EndedAt,
		bundle.Meta.WallSeconds,
		bundle.Meta.Usage,
		suiteID,
		suiteConc,
	)
	if orch == nil || orch.Source == "" || orch.Source == "workspace" {
		return false
	}
	if !runner.HasModularSourceTree(workDir) && prevModularFiles > 0 {
		orch.ModularFilesCreated = prevModularFiles
	}
	if strings.TrimSpace(orch.OrchestratorModel) == "" {
		if prevOrchModel != "" && prevOrchSource == "parsed" {
			orch.OrchestratorModel = prevOrchModel
			orch.OrchestratorModelSource = "parsed"
		} else if pub := bundle.Meta.PublicModel(); pub != "" && !runstore.IsPlaceholderModel(pub) {
			orch.OrchestratorModel = pub
			orch.OrchestratorModelSource = "fallback"
		}
	}
	if prevSuiteWall > 0 && orch.SuiteWallSeconds == 0 {
		orch.SuiteWallSeconds = prevSuiteWall
	}
	if prevTokPerSec > 0 && orch.EffectiveTokPerSec == 0 {
		orch.EffectiveTokPerSec = prevTokPerSec
	}
	bundle.Meta.Orchestration = orch
	return store.SaveMeta(bundle.Dir, bundle.Meta) == nil
}

// stdinIsTTY reports whether stdin is an interactive terminal. Tests replace it.
// A character device such as /dev/null is not a terminal, so this asks the terminal driver.
var stdinIsTTY = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// judgeFlags holds the `judge` command's harness-related flags.
type judgeFlags struct {
	Harness, Model, Effort, Cmd string
	Yolo, NoHUD, Headless       bool
}

var errJudgeNonInteractive = errors.New("judge requires --harness <name> (or --cmd) in non-interactive mode")

// needsHarnessPicker reports whether the judge harness must come from the interactive picker:
// no --harness, no --cmd and no --headless.
func (f judgeFlags) needsHarnessPicker() bool {
	return strings.TrimSpace(f.Harness) == "" && strings.TrimSpace(f.Cmd) == "" && !f.Headless
}

// checkNonInteractive refuses a judge that would need the interactive harness picker when there
// is no terminal.
func (f judgeFlags) checkNonInteractive(interactive bool) error {
	if f.needsHarnessPicker() && !interactive {
		return errJudgeNonInteractive
	}
	return nil
}

// resolveJudgeRequest turns the judge flags into a judge request with the default preset applied
// and validated by judge.ValidateRequest. --cmd names the custom harness, --headless defaults to
// judge.DefaultJudgeHarness (--yolo stays the caller's choice), and otherwise an empty --harness
// is asked of pick, which needs a terminal.
func resolveJudgeRequest(ctx context.Context, runID string, f judgeFlags, interactive bool, pick func(context.Context) (string, error)) (judge.Request, error) {
	if err := f.checkNonInteractive(interactive); err != nil {
		return judge.Request{}, err
	}
	h := strings.TrimSpace(f.Harness)
	if h == "" {
		switch {
		case strings.TrimSpace(f.Cmd) != "":
			h = "custom"
		case f.Headless:
			h = judge.DefaultJudgeHarness
		default:
			picked, err := pick(ctx)
			if err != nil {
				return judge.Request{}, err
			}
			h = picked
		}
	}
	return judge.ValidateRequest(judge.Request{
		RunID:        runID,
		JudgeHarness: h,
		JudgeModel:   f.Model,
		Effort:       f.Effort,
		Yolo:         f.Yolo,
		CustomCmd:    f.Cmd,
		DisableHUD:   f.NoHUD,
		Headless:     f.Headless,
	})
}

func cmdJudge(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("judge", flag.ExitOnError)
	harnessID := fs.String("harness", "", "judge agent harness (agy, claude, codex, omp, dsh, custom); default agy")
	model := fs.String("model", "", "judge model (default gemini-4-neon-medium for agy; harness default otherwise)")
	effort := fs.String("effort", "", "judge reasoning effort (default medium for agy; harness default otherwise)")
	yolo := fs.Bool("yolo", false, "auto-approve judge agent tool calls")
	headless := fs.Bool("headless", false, "run judge non-interactively in headless/print mode (defaults to agy / gemini-4-neon-medium / medium)")
	customCmd := fs.String("cmd", "", "custom judge command template")
	noHUD := fs.Bool("no-hud", false, "disable PTY HUD")
	autoSubmit := fs.Bool("submit", false, "patch judge.json onto the already-submitted cloud run after judging")
	cloudURL := fs.String("cloud", "", "cloud server URL when using --submit (defaults to config cloud_url)")
	token := fs.String("token", "", "bearer token when using --submit (defaults to config cloud_token)")
	cloudRunID := fs.String("cloud-run", "", "explicit cloud run ID when using --submit (defaults to meta.submitted_url or run ID)")
	reportPath := fs.String("report", "", "add this finished verdict to the run's panel reports (judges.json) instead of launching a judge; needs --model")
	blind := fs.Bool("blind", false, "with --report: the judge was not told who made the run")
	posArgs, flagArgs := splitPositionalAndFlags(fs, args)
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	if *blind && *reportPath == "" {
		return fmt.Errorf("--blind only describes a --report; a judge launched here sees the run's model name")
	}
	if *reportPath != "" && (len(posArgs) == 0 || strings.TrimSpace(*model) == "") {
		return fmt.Errorf("--report needs a run ID and --model, the judge that wrote it")
	}
	flags := judgeFlags{
		Harness:  *harnessID,
		Model:    *model,
		Effort:   *effort,
		Cmd:      *customCmd,
		Yolo:     *yolo,
		NoHUD:    *noHUD,
		Headless: *headless,
	}
	attach := func(store *runstore.Store, runID string, rep *runstore.JudgeReport, send func(url, token, runID string, jr *runstore.JudgeReport) error) error {
		if !*autoSubmit {
			return nil
		}
		return attachJudgeToCloud(store, runID, *cloudURL, *token, *cloudRunID, rep, send)
	}
	if *reportPath != "" {
		store, err := runstore.OpenDefault()
		if err != nil {
			return err
		}
		bundle, err := store.Load(posArgs[0])
		if err != nil {
			return err
		}
		rep, err := judge.LoadAndValidate(bundle, *reportPath, *harnessID, *model, nil)
		if err != nil {
			return err
		}
		rep.JudgeEffort, rep.Blind = strings.TrimSpace(*effort), *blind
		if rep, err = server.AddPanelReport(store, bundle.Meta.ID, rep); err != nil {
			return err
		}
		fmt.Printf("✓ Panel report saved: %s overall=%.1f/100 blind=%v\n", rep.JudgeModel, rep.Overall, rep.Blind)
		return attach(store, bundle.Meta.ID, &rep, client.AttachPanelReport)
	}
	// The harness picker needs a terminal; without one it would block forever on stdin.
	interactive := stdinIsTTY()
	if err := flags.checkNonInteractive(interactive); err != nil {
		return err
	}
	var runID string
	if len(posArgs) > 0 {
		runID = posArgs[0]
	} else if fs.NArg() > 0 {
		runID = fs.Arg(0)
	}
	// Without the picker the request is fully determined by the flags: resolve and validate it
	// before the run store is opened or listed, so a bad request is reported as itself. The
	// picker case still looks for a run first, so an empty store never prompts.
	var req judge.Request
	resolved := !flags.needsHarnessPicker()
	if resolved {
		var err error
		if req, err = resolveJudgeRequest(ctx, runID, flags, interactive, pickJudgeHarnessInteractive); err != nil {
			return err
		}
	}
	store, err := runstore.OpenDefault()
	if err != nil {
		return err
	}
	if runID == "" {
		runs, err := store.List("")
		if err != nil || len(runs) == 0 {
			return fmt.Errorf("no runs found; specify a run ID")
		}
		runID = runs[0].Meta.ID
	}
	if resolved {
		req.RunID = runID
	} else if req, err = resolveJudgeRequest(ctx, runID, flags, interactive, pickJudgeHarnessInteractive); err != nil {
		return err
	}
	rep, err := judge.Run(ctx, store, req)
	if err != nil {
		return err
	}
	fmt.Printf("\n✓ Judge verdict saved: overall=%.1f/100 (%s / %s)\n  %s\n",
		rep.Overall, rep.JudgeHarness, rep.JudgeModel, rep.Summary)
	return attach(store, runID, &rep, client.AttachJudge)
}

// attachJudgeToCloud sends one judge report to the published copy of a local run.
func attachJudgeToCloud(store *runstore.Store, runID, url, tok, targetID string, rep *runstore.JudgeReport, send func(url, token, runID string, jr *runstore.JudgeReport) error) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if url = strings.TrimSpace(url); url == "" {
		url = cfg.CloudURL
	}
	if tok = strings.TrimSpace(tok); tok == "" {
		tok = cfg.CloudToken
	}
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		if bundle, lerr := store.Load(runID); lerr == nil {
			targetID = extractCloudRunID(bundle.Meta.SubmittedURL)
			if targetID == "" {
				targetID = bundle.Meta.ID
			}
		}
	}
	if targetID == "" {
		targetID = runID
	}
	fmt.Printf("▶ Patching judge verdict onto cloud run %s at %s...\n", targetID, url)
	if err := send(url, tok, targetID, rep); err != nil {
		return err
	}
	fmt.Printf("✓ Judge attached to cloud run: %s\n", targetID)
	return nil
}

func cmdServe(ctx context.Context, binName string, args []string, localView bool) error {
	name, defaultAddr := "view", "127.0.0.1:4173"
	if !localView {
		name, defaultAddr = "serve", "0.0.0.0:8080"
	}
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	addr := fs.String("addr", defaultAddr, "listen address")
	// Secrets are registered with empty defaults; env fallbacks are applied only after a successful
	// parse, so --help and flag errors never print them.
	sf := registerServeFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	submitToken, auth, err := sf.resolve(os.Getenv)
	if err != nil {
		return err
	}
	idVerifier, oauthClient, err := buildServeAuth(auth)
	if err != nil {
		return err
	}
	store, err := runstore.OpenDefault()
	if err != nil {
		return err
	}
	wfs, err := web.DistFS()
	if err != nil {
		return err
	}
	opts := buildServeOptions(store, wfs, submitToken, localView, idVerifier, auth, oauthClient)
	if !localView {
		if opts.FilmsURL, err = filmsURLFromEnv(os.Getenv); err != nil {
			return err
		}
	}
	srv := server.New(opts)
	defer srv.Close()

	httpSrv := &http.Server{Addr: *addr, Handler: srv.Handler()}
	go func() {
		<-ctx.Done()
		_ = httpSrv.Close()
	}()
	mode := "Local Rankings + Compare + Rate Videos"
	if !localView {
		mode = "Realism Mark Server (Rankings + Compare + Rate Videos)"
	}
	fmt.Printf("%s (%s)\n  http://%s\n  Store: %s\n", binName, mode, *addr, store.Root)
	if idVerifier != nil {
		fmt.Printf("  Verified voting: Automagik ID passkeys (%s), required: %t\n", idVerifier.Issuer(), auth.RequireVerified)
	}
	if opts.FilmsURL != nil {
		fmt.Printf("  Films: %s for each film with a checked copy\n", opts.FilmsURL)
	}
	if oauthClient != nil {
		fmt.Printf("  Browser sign-in: /api/v1/auth/login (client %s, redirect %s)\n", auth.ClientID, auth.RedirectURI)
	}
	if !localView {
		srv.LogStoreRecords()
		go srv.MakeFramesAhead(ctx)
	}
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func buildServeOptions(store *runstore.Store, wfs fs.FS, submitToken string, localView bool, idVerifier *idauth.Verifier, auth serveAuthConfig, oauthClient *idauth.OAuthClient) server.Options {
	return server.Options{
		Store:         store,
		WebFS:         wfs,
		AllowSubmit:   true,
		SubmitToken:   submitToken,
		EnableLive:    localView,
		ValidRunsOnly: !localView,

		IDVerifier:           idVerifier,
		RequireVerifiedVotes: auth.RequireVerified,
		OAuth:                oauthClient,
	}
}

func cmdSubmit(args []string) error {
	fs := flag.NewFlagSet("submit", flag.ExitOnError)
	cloudURL := fs.String("cloud", "", "cloud server URL (defaults to config cloud_url)")
	token := fs.String("token", "", "bearer token (defaults to config cloud_token)")
	recipeSpec := fs.String("recipe", "", "optional inference recipe ID, JSON path, or URL to attach before submitting")
	patchOnly := fs.Bool("patch", false, "retroactively patch --recipe, --judge, and/or --orchestration onto an already-submitted cloud run without re-uploading media")
	patchJudge := fs.Bool("judge", false, "with --patch, attach local judge.json onto the already-submitted cloud run")
	patchOrch := fs.Bool("orchestration", false, "with --patch, attach/recompute orchestration telemetry onto the already-submitted cloud run")
	cloudRunID := fs.String("cloud-run", "", "explicit cloud run ID when using --patch (defaults to meta.submitted_url or run ID)")
	failure := fs.String("failure", "", "publish a failed run as a record without media: model_failure, leftover_files, infrastructure or unclassified")
	failureReason := fs.String("failure-reason", "", "with --failure: why it failed (defaults to the evaluator's reason)")
	posArgs, flagArgs := splitPositionalAndFlags(fs, args)
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	var runID string
	if len(posArgs) > 0 {
		runID = posArgs[0]
	} else if fs.NArg() > 0 {
		runID = fs.Arg(0)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	store, err := runstore.OpenDefault()
	if err != nil {
		return err
	}
	url := strings.TrimSpace(*cloudURL)
	if url == "" {
		url = cfg.CloudURL
	}
	tok := strings.TrimSpace(*token)
	if tok == "" {
		tok = cfg.CloudToken
	}

	resolveRecipe := func() (*runstore.RecipeInfo, error) {
		if strings.TrimSpace(*recipeSpec) == "" {
			return nil, nil
		}
		rec, err := recipe.Resolve(*recipeSpec)
		if err != nil {
			return nil, fmt.Errorf("resolve --recipe: %w", err)
		}
		if err := rec.CheckNames(); err != nil {
			return nil, fmt.Errorf("cannot publish --recipe: %w. Change it in the recipe and try again", err)
		}
		return rec, nil
	}

	// Direct cloud-only patch mode when --patch --cloud-run <id> is specified without a local run
	if *patchOnly && strings.TrimSpace(*cloudRunID) != "" && runID == "" {
		resolvedRecipe, err := resolveRecipe()
		if err != nil {
			return err
		}
		if resolvedRecipe == nil {
			return fmt.Errorf("--patch without a local run ID requires --recipe")
		}
		targetID := extractCloudRunID(*cloudRunID)
		fmt.Printf("▶ Patching recipe %s onto cloud run %s at %s...\n", resolvedRecipe.ID, targetID, url)
		if err := client.AttachRecipe(url, tok, targetID, resolvedRecipe); err != nil {
			return err
		}
		fmt.Printf("✓ Recipe attached to cloud run: %s\n", targetID)
		return nil
	}

	if runID == "" {
		runs, err := store.List("")
		if err != nil || len(runs) == 0 {
			return fmt.Errorf("no runs found; specify a run ID")
		}
		runID = runs[0].Meta.ID
	}
	bundle, err := store.Load(runID)
	if err != nil {
		return err
	}

	if bundle.JudgesErr != nil {
		fmt.Fprintf(os.Stderr, "warning: judges.json is unreadable, so its panel reports are not sent: %v\n", bundle.JudgesErr)
	}
	if *failure != "" {
		if *patchOnly {
			return fmt.Errorf("--failure cannot be combined with --patch")
		}
		f := runstore.FailureInfo{Category: *failure, Reason: strings.TrimSpace(*failureReason)}
		if f.Reason == "" && bundle.Eval != nil {
			f.Reason = strings.TrimSpace(bundle.Eval.FailureReason)
		}
		if !runstore.ValidFailureCategory(f.Category) || f.Reason == "" {
			return fmt.Errorf("--failure needs a known category, and --failure-reason when the evaluator gave none")
		}
		bundle.Meta.Failure, bundle.Judges = &f, nil
	}

	// Full submit: check eval eligibility before resolving --recipe URLs or modifying local meta.json.
	if !*patchOnly && *failure == "" && (bundle.Eval == nil || !bundle.Eval.Passed) {
		return fmt.Errorf("cannot publish failed or unevaluated run; only valid passing runs (eval.passed=true) may be published")
	}

	prePatchPublicModel := bundle.Meta.PublicModel()
	resolvedRecipe, err := resolveRecipe()
	if err != nil {
		return err
	}
	if resolvedRecipe != nil {
		bundle.Meta.Recipe = resolvedRecipe
		if strings.TrimSpace(resolvedRecipe.HardwareGPUs) != "" {
			bundle.Meta.Hardware.GPU = strings.TrimSpace(resolvedRecipe.HardwareGPUs)
			if resolvedRecipe.HardwareVRAMGiB > 0 {
				bundle.Meta.Hardware.GPUVRAM = fmt.Sprintf("%d GiB", resolvedRecipe.HardwareVRAMGiB)
			}
		}
	}
	if *patchOnly {
		recomputedOrch := recomputeOrchestrationWithPublic(store, &bundle, prePatchPublicModel, *patchOrch)
		if resolvedRecipe != nil {
			if err := store.SaveMeta(bundle.Dir, bundle.Meta); err != nil {
				return fmt.Errorf("save local meta with recipe: %w", err)
			}
			fmt.Printf("✓ Stamped recipe %s onto local run %s\n", resolvedRecipe.ID, runLabel(bundle.Meta))
		}
		targetID := strings.TrimSpace(*cloudRunID)
		if targetID == "" {
			targetID = extractCloudRunID(bundle.Meta.SubmittedURL)
		}
		if targetID == "" {
			targetID = bundle.Meta.ID
		}
		shownID := targetID
		if targetID == bundle.Meta.ID {
			shownID = runLabel(bundle.Meta)
		}
		explicitOrchOnly := *patchOrch && resolvedRecipe == nil && !*patchJudge
		wantJudge := *patchJudge || (!explicitOrchOnly && resolvedRecipe == nil && bundle.Meta.Recipe == nil && (bundle.Judge != nil || len(bundle.Judges) > 0))
		wantRecipe := resolvedRecipe != nil || (!*patchJudge && !explicitOrchOnly && bundle.Meta.Recipe != nil)
		wantOrch := (*patchOrch || recomputedOrch) && bundle.Meta.Orchestration != nil
		if *patchOrch && bundle.Meta.Orchestration == nil {
			return fmt.Errorf("--orchestration specified but %s has no orchestration telemetry", runLabel(bundle.Meta))
		}
		if !wantRecipe && !wantJudge && !wantOrch {
			return fmt.Errorf("--patch requires --recipe, --judge (with local judge.json), --orchestration, or a run with recipe/judge/orchestration attached")
		}
		if wantJudge {
			if bundle.Judge == nil && len(bundle.Judges) == 0 {
				return fmt.Errorf("--judge specified but %s has no local judge.json or judges.json", runLabel(bundle.Meta))
			}
			if bundle.Judge != nil {
				fmt.Printf("▶ Patching judge verdict (%.1f/100) onto cloud run %s at %s...\n", bundle.Judge.Overall, shownID, url)
				if err := client.AttachJudge(url, tok, targetID, bundle.Judge); err != nil {
					return err
				}
			}
			for i := range bundle.Judges {
				if err := client.AttachPanelReport(url, tok, targetID, &bundle.Judges[i]); err != nil {
					return err
				}
			}
			fmt.Printf("✓ Judge attached to cloud run: %s\n", shownID)
		}
		if wantRecipe {
			fmt.Printf("▶ Patching recipe %s onto cloud run %s at %s...\n", bundle.Meta.Recipe.ID, shownID, url)
			if err := client.AttachRecipe(url, tok, targetID, bundle.Meta.Recipe); err != nil {
				return err
			}
			fmt.Printf("✓ Recipe attached to cloud run: %s\n", shownID)
		}
		if wantOrch {
			fmt.Printf("▶ Patching orchestration telemetry onto cloud run %s at %s...\n", shownID, url)
			if err := client.PatchOrchestration(context.Background(), url, tok, targetID, bundle.Meta.Orchestration); err != nil {
				return err
			}
			fmt.Printf("✓ Orchestration attached to cloud run: %s\n", shownID)
		}
		return nil
	}

	if err := client.ValidatePublishable(bundle); err != nil {
		return err
	}
	// A failure record is a copy of the run's metadata. The run itself stays as it is.
	keepLocal := *failure != ""
	if resolvedRecipe != nil && !keepLocal {
		if err := store.SaveMeta(bundle.Dir, bundle.Meta); err != nil {
			return fmt.Errorf("save local meta with recipe: %w", err)
		}
		fmt.Printf("✓ Stamped recipe %s onto local run %s\n", resolvedRecipe.ID, runLabel(bundle.Meta))
	}

	fmt.Printf("▶ Submitting %s (%s / %s / %s) to %s...\n",
		runLabel(bundle.Meta), bundle.Meta.User, bundle.Meta.Harness, bundle.Meta.Model, url)
	res, err := client.Submit(url, tok, bundle)
	if err != nil {
		return err
	}
	if !keepLocal {
		bundle.Meta.SubmittedURL = res.URL
		_ = store.SaveMeta(bundle.Dir, bundle.Meta)
	}
	fmt.Printf("✓ Submitted! Cloud run ID: %s\n  %s\n", res.RunID, res.URL)
	for i := range bundle.Judges {
		// The run is published either way, so a server without panel reports is not an error.
		if err := client.AttachPanelReport(url, tok, res.RunID, &bundle.Judges[i]); err != nil {
			fmt.Fprintf(os.Stderr, "warning: panel report of %s was not added: %v\n", bundle.Judges[i].JudgeModel, err)
		}
	}
	return nil
}

// runLabel is how a line about an upload names a local run. The run's ID is made from the model's
// name, so it does not show when that name must not be published.
func runLabel(m runstore.RunMeta) string {
	if client.CheckNames(m) != nil {
		return "this run"
	}
	return runstore.PublicRunID(m)
}

func extractCloudRunID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if idx := strings.Index(s, "/runs/"); idx >= 0 {
		s = s[idx+len("/runs/"):]
	}
	return strings.Trim(s, "/")
}

func cmdList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	taskFilter := fs.String("task", "", "filter by task ID")
	suiteFilter := fs.String("suite", "", "filter by suite version (e.g. 1.0)")
	compare := fs.Bool("compare", false, "show the Suite 2.0 leaderboard of this store under scoring v2.2 and v2.3 (read-only)")
	asJSON := fs.Bool("json", false, "with --compare: print both full leaderboards as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	store, err := runstore.OpenDefault()
	if err != nil {
		return err
	}
	if *compare {
		return printScoringComparison(store, *taskFilter, *asJSON)
	}
	runs, err := store.List(*taskFilter)
	if err != nil {
		return err
	}
	if *suiteFilter != "" {
		normSuite := *suiteFilter
		if ns, nerr := tasks.NormalizeSuiteVersion(*suiteFilter); nerr == nil {
			normSuite = ns
		}
		var kept []runstore.RunBundle
		for _, r := range runs {
			if r.Meta.SuiteVersion == normSuite {
				kept = append(kept, r)
			}
		}
		runs = kept
	}
	if len(runs) == 0 {
		fmt.Println("No runs yet. Run `realism-bench` to start your first scene benchmark!")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "RUN ID\tSUITE\tHARNESS\tMODEL\tWALL\tGATE\tPERF\tVIDEO")
	for _, r := range runs {
		gateStr := "-"
		perfStr := "-"
		vidStr := "-"
		if r.Eval != nil {
			if r.Eval.Passed {
				gateStr = "PASS"
			} else {
				gateStr = "FAIL"
			}
			if r.Eval.AvgFPS > 0 {
				tag := "offline"
				if r.Eval.Realtime != nil && *r.Eval.Realtime {
					tag = "RT"
				}
				perfStr = fmt.Sprintf("%.1f fps (%s)", r.Eval.AvgFPS, tag)
			}
			if r.Eval.VideoFile != "" {
				vidStr = fmt.Sprintf("mp4 (%d seg)", len(r.Eval.SegmentVideos))
			}
		}
		fmt.Fprintf(tw, "%s\tv%s\t%s\t%s\t%.1fs\t%s\t%s\t%s\n",
			r.Meta.ID, r.Meta.SuiteVersion, r.Meta.Harness, r.Meta.Model, r.Meta.WallSeconds, gateStr, perfStr, vidStr)
	}
	return tw.Flush()
}

// printScoringComparison prints a store's leaderboard under both scoring versions, row by row.
func printScoringComparison(store *runstore.Store, taskFilter string, asJSON bool) error {
	v22, v23, err := server.CompareScoring(store, taskFilter)
	if err != nil {
		return err
	}
	type row struct {
		SystemKey  string `json:"system_key"`
		IsReality  bool   `json:"is_reality"`
		Rank       int    `json:"rank"`
		Score      int    `json:"score"`
		Craft      int    `json:"score_craft"`
		Efficiency int    `json:"score_efficiency"`
		Judging    string `json:"judge_status"`

		Passed      int `json:"attempts_passed"`
		Attempts    int `json:"attempts"`
		Unevaluated int `json:"unevaluated_attempts"`

		Gates []int `json:"gate_versions"`
	}
	var before, after struct {
		Rows      []row    `json:"rows"`
		Gates     []int    `json:"gate_versions"`
		Unmatched []string `json:"corrections_unmatched"`
	}
	if err := errors.Join(json.Unmarshal(v22, &before), json.Unmarshal(v23, &after)); err != nil {
		return err
	}
	for _, id := range after.Unmatched {
		fmt.Fprintf(os.Stderr, "warning: a record in corrections.jsonl fits no Suite 2.0 run of this store: %s\n", id)
	}
	if asJSON {
		return json.NewEncoder(os.Stdout).Encode(map[string]json.RawMessage{"v2.2": v22, "v2.3": v23})
	}
	old := map[string]row{}
	for _, r := range before.Rows {
		old[r.SystemKey] = r
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "RANK v2.2\tRANK v2.3\tSCORE v2.2\tSCORE v2.3\tDIFF\tCRAFT\tCOST EFF.\tPANEL\tPASSED\tSYSTEM")
	for _, r := range after.Rows {
		if r.IsReality {
			continue
		}
		o := old[r.SystemKey]
		attempts := fmt.Sprintf("%d of %d", r.Passed, r.Attempts)
		if r.Unevaluated > 0 {
			attempts += fmt.Sprintf(", %d not evaluated yet", r.Unevaluated)
		}
		if len(after.Gates) > 1 && r.Passed > 0 { // rows of different checks in one list
			gates := r.Gates
			if len(gates) == 0 {
				gates = []int{runstore.FirstGate}
			}
			attempts += " with checks v" + strings.Trim(strings.ReplaceAll(fmt.Sprint(gates), " ", "+v"), "[]")
		}
		fmt.Fprintf(tw, "%d\t%d\t%d\t%d\t%+d\t%+d\t%+d\t%s\t%s\t%s\n",
			o.Rank, r.Rank, o.Score, r.Score, r.Score-o.Score, r.Craft-o.Craft, r.Efficiency-o.Efficiency, r.Judging, attempts, r.SystemKey)
	}
	return tw.Flush()
}

func cmdLogin(args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	u := fs.String("user", "", "your public handle for leaderboard submissions")
	cloud := fs.String("cloud", "", "cloud server URL")
	tok := fs.String("token", "", "cloud submission token")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if *u != "" {
		cfg.User = *u
	}
	if *cloud != "" {
		cfg.CloudURL = *cloud
	}
	if *tok != "" {
		cfg.CloudToken = *tok
	}
	if err := config.Save(cfg); err != nil {
		return err
	}
	cp, _ := config.ConfigPath()
	fmt.Printf("✓ Saved config (%s): user=%s cloud=%s\n", cp, cfg.User, cfg.CloudURL)
	return nil
}

func printSceneCheckReport(ev runstore.EvalReport) {
	status := "FAIL"
	if ev.Passed {
		status = "PASS"
	}
	fmt.Printf("\n  Overall Gate:   %s  (task=%s, suite=v%s, checks=v%d, three=%s)\n", status, ev.Task, ev.SuiteVersion, ev.Gate(), emptyDash(ev.ThreeVersion))
	fmt.Printf("  Zero-Asset:     %s  (opaque=%dB, arrays=%d elems, src=%dB)\n",
		fmtBoolPtr(ev.ZeroAssetOK), ev.LiteralOpaqueBytes, ev.LiteralArrayElements, ev.FirstPartySourceBytes)
	fmt.Printf("  Rail / Motion:  rail=%s  motion=%s  offrail=%s  billboard_flag=%v\n",
		fmtBoolPtr(ev.RailOK), fmtBoolPtr(ev.MotionOK), fmtBoolPtr(ev.OffRailOK), ev.ParallaxFlag)
	fmt.Printf("  Determinism:    order=%s  reload=%s  seed=%s  parity=%s  max_tile_err=%.2f\n",
		fmtBoolPtr(ev.DeterminismOK), fmtBoolPtr(ev.ReloadOK), fmtBoolPtr(ev.SeedSensitiveOK), fmtBoolPtr(ev.ParityOK), ev.MaxTileError)
	if ev.CounterfactualOK != nil {
		fmt.Printf("  Counterfactual: %s\n", fmtBoolPtr(ev.CounterfactualOK))
	}
	fmt.Printf("  Runtime:        http=%d  console_err=%d  page_err=%d  gpu=%s (sw=%v)\n",
		ev.HTTPStatus, len(ev.ConsoleErrors), len(ev.PageErrors), emptyDash(ev.GPUAdapter), ev.SoftwareGL)
	for _, v := range ev.DepViolations {
		fmt.Printf("  [DEP VIOLATION]    %s\n", v)
	}
	for _, v := range ev.ImportViolations {
		fmt.Printf("  [IMPORT VIOLATION] %s\n", v)
	}
	for _, v := range ev.ZeroAssetViolations {
		fmt.Printf("  [ASSET VIOLATION]  %s\n", v)
	}
	for _, v := range ev.RuntimeHookHits {
		fmt.Printf("  [RUNTIME HOOK]     %s\n", v)
	}
	for _, v := range ev.DisallowedRequests {
		fmt.Printf("  [NETWORK BLOCK]    %s\n", v)
	}
	for _, v := range ev.PageErrors {
		fmt.Printf("  [PAGE ERROR]       %s\n", v)
	}
	for _, v := range ev.ConsoleErrors {
		fmt.Printf("  [CONSOLE ERROR]    %s\n", v)
	}
	for _, v := range ev.Warnings {
		fmt.Printf("  [WARNING]          %s\n", v)
	}
	if ev.FailureReason != "" {
		fmt.Printf("  Failure Reason: %s\n", ev.FailureReason)
	}
}

func printEvalSummary(ev runstore.EvalReport) {
	if ev.ZeroAssetOK != nil {
		printSceneCheckReport(ev)
	} else {
		status := "FAIL"
		if ev.Passed {
			status = "PASS"
		}
		fmt.Printf("  Eval:   %s (build=%d, tests=%d pass/%d fail, http=%d, non-blank=%.1f%%, console_err=%d)\n",
			status, ev.BuildExit, ev.TestsPassed, ev.TestsFailed, ev.HTTPStatus, ev.NonBlankRatio*100, len(ev.ConsoleErrors))
	}
	if ev.AvgFPS > 0 {
		rtTag := "Offline (frame-stepped video valid)"
		if ev.Realtime != nil && *ev.Realtime {
			rtTag = "Real-Time ✓"
		}
		fmt.Printf("  Perf:   %.1f FPS (p95 %.1f ms/frame) — %s\n", ev.AvgFPS, ev.P95FrameMs, rtTag)
	}
	if ev.VideoFile != "" {
		fmt.Printf("  Video:  %s (%d arena segments, seek p95 %.1fms)\n", ev.VideoFile, len(ev.SegmentVideos), ev.SeekStepMsP95)
	}
}

func fmtBoolPtr(b *bool) string {
	if b == nil {
		return "-"
	}
	if *b {
		return "PASS"
	}
	return "FAIL"
}

func emptyDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

type boolFlag interface {
	IsBoolFlag() bool
}

// splitPositionalAndFlags separates positional arguments from flags even when flags appear
// before positional arguments (e.g. `run --all --harness claude`), without stealing flag values.
func splitPositionalAndFlags(fs *flag.FlagSet, args []string) (positional []string, flagArgs []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flagArgs = append(flagArgs, a)
			if strings.Contains(a, "=") {
				continue
			}
			name := strings.TrimLeft(a, "-")
			if f := fs.Lookup(name); f != nil {
				if bf, ok := f.Value.(boolFlag); ok && bf.IsBoolFlag() {
					continue
				}
				if i+1 < len(args) {
					i++
					flagArgs = append(flagArgs, args[i])
				}
			}
			continue
		}
		positional = append(positional, a)
	}
	return positional, flagArgs
}

func handleErr(binName string, err error) {
	if err == nil {
		return
	}
	if errors.Is(err, huh.ErrUserAborted) || errors.Is(err, context.Canceled) {
		fmt.Println(styleMuted.Render("\nCancelled."))
		os.Exit(130)
	}
	fmt.Fprintf(os.Stderr, "%s: %v\n", binName, err)
	os.Exit(1)
}
