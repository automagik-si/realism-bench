package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"automagik.si/lmark/internal/client"
	"automagik.si/lmark/internal/config"
	"automagik.si/lmark/internal/runner"
	"automagik.si/lmark/internal/runstore"
	"automagik.si/lmark/internal/tasks"
)

type paneResultSummary struct {
	Scene                string  `json:"scene"`
	RunID                string  `json:"run_id,omitempty"`
	SuiteVersion         string  `json:"suite_version,omitempty"`
	Passed               bool    `json:"passed"`
	Evaled               bool    `json:"evaled"`
	AvgFPS               float64 `json:"avg_fps,omitempty"`
	Realtime             bool    `json:"realtime"`
	WallS                float64 `json:"wall_s,omitempty"`
	SubagentsSpawned     int     `json:"subagents_spawned,omitempty"`
	MaxParallelSubagents int     `json:"max_parallel_subagents,omitempty"`
	ModularFiles         int     `json:"modular_files,omitempty"`
	OutputTokens         int64   `json:"output_tokens,omitempty"`
	EffectiveTokPerSec   float64 `json:"effective_tok_per_s,omitempty"`
	CostUSD              float64 `json:"cost_usd,omitempty"`
	EnergyWh             float64 `json:"energy_wh,omitempty"`
	SubmittedURL         string  `json:"submitted_url,omitempty"`
	Error                string  `json:"error,omitempty"`
}

func writePaneSummaryIfActive(res paneResultSummary) {
	dir := strings.TrimSpace(os.Getenv("REALISM_BENCH_SUITE_DIR"))
	if dir == "" || res.Scene == "" {
		return
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, res.Scene+".json"), raw, 0o644)
}

func writeAgentDoneIfActive(sceneID string) {
	dir := strings.TrimSpace(os.Getenv("REALISM_BENCH_SUITE_DIR"))
	if dir == "" || sceneID == "" {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, sceneID+".agent_done"), []byte("1\n"), 0o644)
}

type SuitePaneOpts struct {
	SuiteVersion string // "1.0" | "2.0"
	SuiteID      string
	Concurrency  int
	Harness      string
	Profile      string
	Model        string
	Effort       string
	User         string
	CustomCmd    string
	Yolo         bool
	Headless     bool
	DisableHUD   bool
	NoEval       bool
	NoSubmit     bool
	ForceSub     bool
	VideoSec     int
	Spawner      string // auto | headless | tmux | wezterm | kitty | iterm | terminal | ghostty
	IsLocal      bool
	CostUSD      float64
	PowerCmd     string
	Watts        float64
	KWhRate      float64
	VLLMMetrics  string
	Recipe       string
}

type PaneJob struct {
	SceneID string
	Label   string
	Title   string
	Args    []string
}

func sceneShortLabel(id string) string {
	switch id {
	case "r-rain-window":
		return "R1"
	case "r-glass-counter":
		return "R2"
	case "r-wet-lot":
		return "R3"
	case "dusk-regatta":
		return "C1"
	case "last-call":
		return "C2"
	default:
		u := strings.ToUpper(id)
		if len(u) > 4 {
			return u[:4]
		}
		return u
	}
}

func BuildPaneJobs(sceneIDs []string, opts SuitePaneOpts) []PaneJob {
	jobs := make([]PaneJob, 0, len(sceneIDs))
	suiteVer := strings.TrimSpace(opts.SuiteVersion)
	if suiteVer == "" {
		suiteVer = tasks.DefaultSuiteVersion
	}
	for _, id := range sceneIDs {
		lbl := sceneShortLabel(id)
		args := []string{"run", id, "--harness", opts.Harness}
		if suiteVer != tasks.DefaultSuiteVersion {
			args = append(args, "--suite", suiteVer)
		}
		if opts.SuiteID != "" {
			args = append(args, "--suite-id", opts.SuiteID)
		}
		if opts.Concurrency > 0 {
			args = append(args, "--suite-concurrency", fmt.Sprintf("%d", opts.Concurrency))
		}
		if opts.Profile != "" {
			args = append(args, "--profile", opts.Profile)
		}
		if opts.Model != "" {
			args = append(args, "--model", opts.Model)
		}
		if opts.Effort != "" {
			args = append(args, "--effort", opts.Effort)
		}
		if opts.User != "" {
			args = append(args, "--user", opts.User)
		}
		if opts.CustomCmd != "" {
			args = append(args, "--cmd", opts.CustomCmd)
		}
		if !opts.Yolo {
			args = append(args, "--yolo=false")
		}
		if opts.Headless {
			args = append(args, "--headless")
		}
		if opts.DisableHUD {
			args = append(args, "--no-hud")
		}
		if opts.NoEval {
			args = append(args, "--no-eval")
		}
		if opts.NoSubmit {
			args = append(args, "--no-submit")
		} else if opts.ForceSub {
			args = append(args, "--submit")
		}
		if opts.VideoSec > 0 {
			args = append(args, "--video-seconds", fmt.Sprintf("%d", opts.VideoSec))
		}
		if opts.IsLocal {
			args = append(args, "--local")
		}
		if opts.CostUSD > 0 {
			args = append(args, "--cost-usd", fmt.Sprintf("%.5f", opts.CostUSD))
		}
		if opts.PowerCmd != "" {
			args = append(args, "--power-cmd", opts.PowerCmd)
		}
		if opts.Watts > 0 {
			args = append(args, "--watts", fmt.Sprintf("%.2f", opts.Watts))
		}
		if opts.KWhRate > 0 && opts.KWhRate != 0.15 {
			args = append(args, "--kwh-rate", fmt.Sprintf("%.4f", opts.KWhRate))
		}
		if opts.VLLMMetrics != "" {
			args = append(args, "--metrics-url", opts.VLLMMetrics)
		}
		if opts.Recipe != "" {
			args = append(args, "--recipe", opts.Recipe)
		}
		jobs = append(jobs, PaneJob{
			SceneID: id,
			Label:   lbl,
			Title:   fmt.Sprintf("%s · %s", lbl, id),
			Args:    args,
		})
	}
	return jobs
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func buildPaneShellCommand(exe string, job PaneJob, suiteDir string) string {
	var parts []string
	for _, envKey := range []string{"REALISM_BENCH_HOME", "REALISM_BENCH_TASKS_DIR"} {
		if val := strings.TrimSpace(os.Getenv(envKey)); val != "" {
			parts = append(parts, envKey+"="+shellQuote(val))
		}
	}
	if suiteDir != "" {
		parts = append(parts, "REALISM_BENCH_SUITE_DIR="+shellQuote(suiteDir))
	}
	parts = append(parts, shellQuote(exe))
	for _, a := range job.Args {
		parts = append(parts, shellQuote(a))
	}
	return strings.Join(parts, " ")
}

// canonicalSceneOrder orders v1.0 scenes as R1, R2, R3, C1, C2 so panes appear in ladder order.
func canonicalSceneOrder(id string) int {
	switch id {
	case "r-rain-window":
		return 0
	case "r-glass-counter":
		return 1
	case "r-wet-lot":
		return 2
	case "dusk-regatta":
		return 3
	case "last-call":
		return 4
	default:
		return 100
	}
}

func detectPaneSpawner(requested string) (string, error) {
	req := strings.ToLower(strings.TrimSpace(requested))
	if req != "" && req != "auto" {
		if req == "tmux" && os.Getenv("TMUX") != "" {
			return "tmux-window", nil
		}
		return req, nil
	}

	if os.Getenv("TMUX") != "" {
		if _, err := exec.LookPath("tmux"); err == nil {
			return "tmux-window", nil
		}
	}
	if os.Getenv("WEZTERM_PANE") != "" {
		if _, err := exec.LookPath("wezterm"); err == nil {
			return "wezterm", nil
		}
	}
	if os.Getenv("KITTY_WINDOW_ID") != "" {
		if _, err := exec.LookPath("kitty"); err == nil {
			return "kitty", nil
		}
	}
	if _, err := exec.LookPath("tmux"); err == nil {
		return "tmux", nil
	}
	if runtime.GOOS == "darwin" {
		if os.Getenv("TERM_PROGRAM") == "iTerm.app" {
			return "iterm", nil
		}
		return "terminal", nil
	}
	if os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" {
		for _, termBin := range []string{"ghostty", "wezterm", "kitty", "gnome-terminal", "konsole", "alacritty", "xterm"} {
			if _, err := exec.LookPath(termBin); err == nil {
				return termBin, nil
			}
		}
	}
	return "", fmt.Errorf("no pane spawner found (install tmux via `brew install tmux` or `apt install tmux` for 5-pane parallel runs, pass --parallel for headless parallel workers, or pass --sequential)")
}

type SuiteRunReport struct {
	SuiteID            string               `json:"suite_id"`
	SuiteVersion       string               `json:"suite_version"`
	Harness            string               `json:"harness"`
	Profile            string               `json:"profile,omitempty"`
	Model              string               `json:"model,omitempty"`
	Concurrency        int                  `json:"concurrency"`
	StartedAt          time.Time            `json:"started_at"`
	EndedAt            time.Time            `json:"ended_at"`
	CodingWallSeconds  float64              `json:"coding_wall_s"`
	TotalWallSeconds   float64              `json:"total_wall_s"`
	SumSceneWallS      float64              `json:"sum_scene_wall_s"`
	ParallelSpeedup    float64              `json:"parallel_speedup,omitempty"`
	AggregateGenTokens int64                `json:"aggregate_gen_tokens,omitempty"`
	AggregateTokPerSec float64              `json:"aggregate_tok_per_s,omitempty"`
	TotalEnergyWh      float64              `json:"total_energy_wh,omitempty"`
	AvgWatts           float64              `json:"avg_watts,omitempty"`
	PeakWatts          float64              `json:"peak_watts,omitempty"`
	EnergySource       string               `json:"energy_source,omitempty"`
	Results            []*paneResultSummary `json:"results"`
}

// runParallelChild executes a child worker process for RunHeadlessParallelSuite.
// Tests may replace it to run child workers against a test harness binary.
var runParallelChild = func(ctx context.Context, exe string, args, env []string, logFile *os.File) error {
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = env
	if logFile != nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	return cmd.Run()
}

func parallelExplicitLocal(opts SuitePaneOpts) bool {
	return opts.IsLocal ||
		strings.TrimSpace(opts.PowerCmd) != "" ||
		opts.Watts > 0 ||
		strings.TrimSpace(opts.VLLMMetrics) != "" ||
		strings.TrimSpace(os.Getenv("REALISM_BENCH_POWER_CMD")) != "" ||
		strings.TrimSpace(os.Getenv("REALISM_BENCH_METRICS_URL")) != "" ||
		strings.TrimSpace(os.Getenv("REALISM_BENCH_VLLM_METRICS")) != ""
}

func buildParallelChildOpts(opts SuitePaneOpts, suiteVer, suiteID string, conc int, explicitLocal bool) SuitePaneOpts {
	childOpts := opts
	childOpts.SuiteVersion = suiteVer
	childOpts.SuiteID = suiteID
	childOpts.Concurrency = conc
	childOpts.Headless = true
	childOpts.DisableHUD = true
	childOpts.NoSubmit = true
	childOpts.ForceSub = false
	childOpts.PowerCmd = ""
	childOpts.Watts = 0
	childOpts.VLLMMetrics = ""
	if explicitLocal {
		childOpts.IsLocal = true
	}
	return childOpts
}

func computeSuiteAggregateTelemetry(localCount int, deltaGen, localHarnessOutTokens, remoteHarnessOutTokens int64, codingWallS float64, suiteEnergy *runstore.EnergyInfo) (aggGen int64, aggTokS float64, reportEnergy *runstore.EnergyInfo) {
	if localCount > 0 {
		localGen := deltaGen
		if localGen == 0 {
			localGen = localHarnessOutTokens
		}
		aggGen = localGen + remoteHarnessOutTokens
		reportEnergy = suiteEnergy
	} else {
		aggGen = remoteHarnessOutTokens
	}
	if aggGen > 0 && codingWallS > 0 {
		aggTokS = math.Round((float64(aggGen)/codingWallS)*10) / 10
	}
	return aggGen, aggTokS, reportEnergy
}

func backfillParallelSuiteBundle(meta *runstore.RunMeta, r *paneResultSummary, suiteID string, conc int, codingWallS, share float64, explicitLocal bool, suiteEnergy *runstore.EnergyInfo, deltaPrompt, deltaGen int64) {
	if meta.Orchestration == nil {
		meta.Orchestration = &runstore.OrchestrationInfo{}
	}
	meta.Orchestration.SuiteID = suiteID
	meta.Orchestration.SuiteConcurrency = conc
	meta.Orchestration.SuiteWallSeconds = math.Round(codingWallS*10) / 10

	childIsLocal := explicitLocal || meta.EffectiveIsLocal()

	if childIsLocal && suiteEnergy != nil && suiteEnergy.EnergyWh > 0 {
		sceneWh := math.Round(suiteEnergy.EnergyWh*share*1000) / 1000
		sceneElec := math.Round((sceneWh/1000.0)*suiteEnergy.KWhRateUSD*100000) / 100000
		meta.Energy = &runstore.EnergyInfo{
			EnergyWh:       sceneWh,
			AvgWatts:       suiteEnergy.AvgWatts,
			PeakWatts:      suiteEnergy.PeakWatts,
			Samples:        suiteEnergy.Samples,
			KWhRateUSD:     suiteEnergy.KWhRateUSD,
			ElectricityUSD: sceneElec,
			Source:         suiteEnergy.Source,
		}
		r.EnergyWh = sceneWh
		if meta.Usage == nil {
			meta.Usage = &runstore.UsageInfo{IsLocal: true}
		} else if explicitLocal {
			meta.Usage.IsLocal = true
		}
		if meta.Usage != nil && meta.Usage.IsLocal && meta.Usage.CostUSD == 0 && sceneElec > 0 {
			meta.Usage.CostUSD = sceneElec
			meta.Usage.CostSource = "electricity"
			r.CostUSD = sceneElec
		}
	}

	if childIsLocal && (deltaPrompt > 0 || deltaGen > 0) && (meta.Usage == nil || (meta.Usage.InputTokens == 0 && meta.Usage.OutputTokens == 0 && meta.Usage.TotalTokens == 0)) {
		if meta.Usage == nil {
			meta.Usage = &runstore.UsageInfo{IsLocal: true}
		} else if explicitLocal {
			meta.Usage.IsLocal = true
		}
		meta.Usage.InputTokens = int64(math.Round(float64(deltaPrompt) * share))
		meta.Usage.OutputTokens = int64(math.Round(float64(deltaGen) * share))
		meta.Usage.TotalTokens = meta.Usage.InputTokens + meta.Usage.OutputTokens
		if meta.Usage.OutputTokens > 0 && meta.WallSeconds > 0 {
			meta.Orchestration.EffectiveTokPerSec = math.Round((float64(meta.Usage.OutputTokens)/meta.WallSeconds)*10) / 10
			r.OutputTokens = meta.Usage.OutputTokens
			r.EffectiveTokPerSec = meta.Orchestration.EffectiveTokPerSec
		}
	}
}

// RunHeadlessParallelSuite executes all scenes concurrently as in-process managed child workers
// (no tmux or GUI required), writing per-scene logs, serializing Chrome GPU evals via eval.lock,
// sharing a single rig-level power & inference metrics monitor, and recording suite speedup.
func RunHeadlessParallelSuite(ctx context.Context, sceneIDs []string, opts SuitePaneOpts) error {
	if len(sceneIDs) == 0 {
		return fmt.Errorf("no scenes to launch")
	}
	suiteCtx, cancelSuite := signal.NotifyContext(ctx, shutdownSignals()...)
	defer cancelSuite()
	ctx = suiteCtx
	exe, err := os.Executable()
	if err != nil || exe == "" {
		exe = "realism-bench"
	}
	store, err := runstore.OpenDefault()
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	suiteVer := strings.TrimSpace(opts.SuiteVersion)
	if suiteVer == "" {
		suiteVer = tasks.DefaultSuiteVersion
	}
	conc := opts.Concurrency
	if conc <= 0 || conc > len(sceneIDs) {
		conc = len(sceneIDs)
	}
	suiteID := strings.TrimSpace(opts.SuiteID)
	if suiteID == "" {
		tag := sanitizeTmuxName(opts.Model)
		if opts.Model == "" && opts.Profile != "" {
			tag = sanitizeTmuxName(opts.Profile)
		}
		suiteID = fmt.Sprintf("suite-%s-%s", time.Now().Format("20060102-150405"), tag)
	}
	suiteDir := filepath.Join(store.Root, "suites", suiteID)
	if err := os.MkdirAll(suiteDir, 0o755); err != nil {
		return fmt.Errorf("create suite dir: %w", err)
	}

	shouldSubmit := !opts.NoSubmit && (opts.ForceSub || (strings.TrimSpace(cfg.CloudURL) != "" && strings.TrimSpace(cfg.CloudToken) != ""))

	// Start ONE rig-level EnergyMonitor & inference /metrics snapshot so 5 parallel scenes
	// never spawn redundant SSH power pollers or 5x-overcount shared GPU energy.
	explicitLocal := parallelExplicitLocal(opts)
	telOpts := runner.TelemetryOpts{
		Harness:         opts.Harness,
		Profile:         opts.Profile,
		Model:           opts.Model,
		RawModel:        strings.TrimSpace(opts.Model),
		RawModelSet:     true,
		IsLocalOverride: opts.IsLocal,
		PowerCmd:        opts.PowerCmd,
		ManualWatts:     opts.Watts,
		KWhRateUSD:      opts.KWhRate,
		VLLMMetricsURL:  opts.VLLMMetrics,
	}
	isLocal, metricsURL := runner.DetectLocalEndpoint(telOpts)
	metricsBefore := runner.ScrapeInferenceMetrics(metricsURL)
	suiteEnergyMon := runner.StartEnergyMonitor(telOpts, isLocal)

	childOpts := buildParallelChildOpts(opts, suiteVer, suiteID, conc, explicitLocal)

	jobs := BuildPaneJobs(sceneIDs, childOpts)
	suiteStart := time.Now()

	fmt.Printf("▶ Running Realism-Bench v%s headless parallel suite (%d scenes, concurrency=%d, suite_id=%s)\n",
		suiteVer, len(jobs), conc, suiteID)
	fmt.Printf("  Logs: %s  (GPU eval serialized via eval.lock)\n", suiteDir)

	var (
		mu              sync.Mutex
		agentDoneMap    = make(map[string]bool, len(jobs))
		codingWallS     float64
		suiteEnergy     *runstore.EnergyInfo
		metricsAfter    runner.MetricsSnapshot
		telemetryStop   sync.Once
		results         = make([]*paneResultSummary, len(jobs))
		hardErrors      []string
	)

	stopSuiteTelemetry := func() {
		telemetryStop.Do(func() {
			codingWallS = time.Since(suiteStart).Seconds()
			suiteEnergy = suiteEnergyMon.Stop(codingWallS)
			metricsAfter = runner.ScrapeInferenceMetrics(metricsURL)
		})
	}
	markAgentDone := func(sceneID string) {
		mu.Lock()
		if !agentDoneMap[sceneID] {
			agentDoneMap[sceneID] = true
		}
		allDone := len(agentDoneMap) >= len(jobs)
		mu.Unlock()
		if allDone {
			stopSuiteTelemetry()
		}
	}

	watchStop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-watchStop:
				return
			case <-ticker.C:
				for _, j := range jobs {
					if _, err := os.Stat(filepath.Join(suiteDir, j.SceneID+".agent_done")); err == nil {
						markAgentDone(j.SceneID)
					}
				}
			}
		}
	}()

	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup

	for idx, job := range jobs {
		wg.Add(1)
		go func(i int, j PaneJob) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			ts := time.Now().Format("15:04:05")
			logPath := filepath.Join(suiteDir, j.SceneID+".log")
			fmt.Printf("[%s] ▶ [%s] %s started\n", ts, j.Label, j.SceneID)

			logFile, lerr := os.Create(logPath)
			env := append(os.Environ(), "REALISM_BENCH_SUITE_DIR="+suiteDir)
			if suiteEnergyMon != nil {
				env = append(env, "REALISM_BENCH_SKIP_POWER=1")
			}
			if metricsBefore.OK || metricsURL != "" {
				env = append(env, "REALISM_BENCH_SKIP_METRICS=1")
			}
			var outFile *os.File
			if lerr == nil {
				outFile = logFile
			}
			runErr := runParallelChild(ctx, exe, j.Args, env, outFile)
			if logFile != nil {
				_ = logFile.Close()
			}
			markAgentDone(j.SceneID)

			var sum *paneResultSummary
			if raw, rerr := os.ReadFile(filepath.Join(suiteDir, j.SceneID+".json")); rerr == nil {
				var parsed paneResultSummary
				if json.Unmarshal(raw, &parsed) == nil {
					sum = &parsed
				}
			}
			if sum == nil {
				sum = &paneResultSummary{
					Scene:        j.SceneID,
					SuiteVersion: suiteVer,
				}
			}
			if runErr != nil && sum.Error == "" {
				sum.Error = runErr.Error()
			}

			mu.Lock()
			results[i] = sum
			if sum.Error != "" {
				hardErrors = append(hardErrors, fmt.Sprintf("%s: %s", j.SceneID, sum.Error))
			}
			mu.Unlock()

			doneTS := time.Now().Format("15:04:05")
			status := "DONE"
			if sum.Error != "" {
				status = "ERR (" + sum.Error + ")"
			} else if sum.Evaled {
				if sum.Passed {
					status = fmt.Sprintf("PASS · %.1f FPS", sum.AvgFPS)
				} else {
					status = "FAIL"
				}
			}
			orchNote := ""
			if sum.SubagentsSpawned > 0 || sum.ModularFiles > 0 {
				orchNote = fmt.Sprintf(" · %d subagents (peak %d) · %d mods", sum.SubagentsSpawned, sum.MaxParallelSubagents, sum.ModularFiles)
			}
			fmt.Printf("[%s] ✓ [%s] %s — %s · %.0fs%s\n", doneTS, j.Label, j.SceneID, status, sum.WallS, orchNote)
		}(idx, job)
	}

	wg.Wait()
	close(watchStop)
	stopSuiteTelemetry()

	totalSuiteWallS := time.Since(suiteStart).Seconds()
	if codingWallS <= 0 {
		codingWallS = totalSuiteWallS
	}

	// Compute per-child locality and pre-backfill token/wall-time sums across all scenes.
	// Load each bundle once so local backfill shares and suite.json aggregates only attribute
	// rig-wide local /metrics and energy to local children.
	type childTelemetryInfo struct {
		bundle  *runstore.RunBundle
		isLocal bool
		wallS   float64
	}
	childInfo := make([]childTelemetryInfo, len(results))

	var sumSceneWallS float64
	var sumLocalWallS float64
	var localCount int
	var localHarnessOutTokens int64
	var remoteHarnessOutTokens int64
	for i, r := range results {
		if r == nil || r.RunID == "" {
			continue
		}
		if r.WallS > 0 {
			sumSceneWallS += r.WallS
		}
		bundle, lerr := store.Load(r.RunID)
		isLocal := explicitLocal
		wallS := r.WallS
		if lerr == nil {
			b := bundle
			childInfo[i].bundle = &b
			isLocal = explicitLocal || b.Meta.EffectiveIsLocal()
			if b.Meta.WallSeconds > 0 {
				wallS = b.Meta.WallSeconds
			}
		}
		childInfo[i].isLocal = isLocal
		childInfo[i].wallS = wallS
		if isLocal {
			localCount++
			if wallS > 0 {
				sumLocalWallS += wallS
			}
			localHarnessOutTokens += r.OutputTokens
		} else {
			remoteHarnessOutTokens += r.OutputTokens
		}
	}
	var deltaPrompt, deltaGen int64
	if metricsBefore.OK && metricsAfter.OK {
		if dp := int64(math.Round(metricsAfter.PromptTokens - metricsBefore.PromptTokens)); dp > 0 {
			deltaPrompt = dp
		}
		if dg := int64(math.Round(metricsAfter.GenTokens - metricsBefore.GenTokens)); dg > 0 {
			deltaGen = dg
		}
	}

	// Backfill exact suite_wall_s, apportioned rig EnergyWh, and fallback engine tokens onto each run's meta.json.
	for i, r := range results {
		if r == nil || r.RunID == "" {
			continue
		}
		bundle := childInfo[i].bundle
		if bundle == nil {
			continue
		}
		var share float64
		if childInfo[i].isLocal && localCount > 0 {
			share = 1.0 / float64(localCount)
			if sumLocalWallS > 0 && childInfo[i].wallS > 0 {
				share = childInfo[i].wallS / sumLocalWallS
			}
		}

		backfillParallelSuiteBundle(&bundle.Meta, r, suiteID, conc, codingWallS, share, explicitLocal, suiteEnergy, deltaPrompt, deltaGen)

		_ = store.SaveMeta(bundle.Dir, bundle.Meta)

		if shouldSubmit && r.Error == "" {
			if bundle.Eval == nil || !bundle.Eval.Passed {
				fmt.Printf("SKIP auto-submit: run did not pass eval (%s)\n", bundle.Meta.ID)
			} else {
				fmt.Printf("▶ Auto-submitting %s to %s…\n", bundle.Meta.ID, cfg.CloudURL)
				bundle.Judge = nil
				res, serr := client.Submit(cfg.CloudURL, cfg.CloudToken, *bundle)
				if serr != nil {
					fmt.Fprintf(os.Stderr, "WARN: auto-submit failed for %s: %v\n", bundle.Meta.ID, serr)
				} else {
					bundle.Meta.SubmittedURL = res.URL
					_ = store.SaveMeta(bundle.Dir, bundle.Meta)
					r.SubmittedURL = res.URL
				}
			}
		}
		// Refresh summary JSON on disk with backfilled values
		if raw, merr := json.Marshal(r); merr == nil {
			_ = os.WriteFile(filepath.Join(suiteDir, r.Scene+".json"), raw, 0o644)
		}
	}

	aggGen, aggTokS, reportEnergy := computeSuiteAggregateTelemetry(
		localCount, deltaGen, localHarnessOutTokens, remoteHarnessOutTokens, codingWallS, suiteEnergy,
	)
	var speedup float64
	if sumSceneWallS > 0 && codingWallS > 0 {
		speedup = math.Round((sumSceneWallS/codingWallS)*100) / 100
	}

	report := SuiteRunReport{
		SuiteID:            suiteID,
		SuiteVersion:       suiteVer,
		Harness:            opts.Harness,
		Profile:            opts.Profile,
		Model:              opts.Model,
		Concurrency:        conc,
		StartedAt:          suiteStart.UTC(),
		EndedAt:            time.Now().UTC(),
		CodingWallSeconds:  math.Round(codingWallS*10) / 10,
		TotalWallSeconds:   math.Round(totalSuiteWallS*10) / 10,
		SumSceneWallS:      math.Round(sumSceneWallS*10) / 10,
		ParallelSpeedup:    speedup,
		AggregateGenTokens: aggGen,
		AggregateTokPerSec: aggTokS,
		Results:            results,
	}
	if reportEnergy != nil {
		report.TotalEnergyWh = reportEnergy.EnergyWh
		report.AvgWatts = reportEnergy.AvgWatts
		report.PeakWatts = reportEnergy.PeakWatts
		report.EnergySource = reportEnergy.Source
	}
	if raw, err := json.MarshalIndent(report, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(suiteDir, "suite.json"), append(raw, '\n'), 0o644)
	}

	printParallelSuiteSummary(jobs, suiteDir, &report)

	if len(hardErrors) > 0 {
		return fmt.Errorf("%d/%d scene(s) errored: %s", len(hardErrors), len(jobs), strings.Join(hardErrors, "; "))
	}
	return nil
}

// SpawnParallelPanes launches one independent terminal pane per scene so all 5 agents run
// in parallel with isolated sessions while Chrome GPU evals serialize safely via eval.lock.
func SpawnParallelPanes(opts SuitePaneOpts, jobs []PaneJob) error {
	if len(jobs) == 0 {
		return fmt.Errorf("no scenes to launch")
	}
	spawner, err := detectPaneSpawner(opts.Spawner)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil || exe == "" {
		exe = "realism-bench"
	}

	modeLabel := "interactive TUI"
	if opts.Headless {
		modeLabel = "unattended headless"
	}
	fmt.Printf("▶ Spawning %d isolated parallel panes via %s (%s · GPU eval serialized via eval.lock)\n",
		len(jobs), spawner, modeLabel)

	switch spawner {
	case "tmux-window":
		return spawnTmuxPanes(exe, jobs, opts, true)
	case "tmux":
		return spawnTmuxPanes(exe, jobs, opts, false)
	case "wezterm":
		return spawnWeztermPanes(exe, jobs)
	case "kitty":
		return spawnKittyPanes(exe, jobs)
	case "iterm":
		return spawnITermPanes(exe, jobs)
	case "terminal":
		return spawnMacTerminalWindows(exe, jobs)
	case "ghostty", "gnome-terminal", "konsole", "alacritty", "xterm":
		return spawnLinuxGUIWindows(spawner, exe, jobs)
	default:
		return fmt.Errorf("unsupported spawner %q (use auto, tmux, wezterm, kitty, iterm, terminal, or ghostty)", spawner)
	}
}

func sanitizeTmuxName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 20 {
		out = out[:20]
	}
	if out == "" {
		return "suite"
	}
	return out
}

func spawnTmuxPanes(exe string, jobs []PaneJob, opts SuitePaneOpts, insideTmux bool) error {
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		return fmt.Errorf("tmux not found on PATH: %w", err)
	}

	runTmux := func(args ...string) (string, error) {
		out, err := exec.Command(tmuxBin, args...).CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("tmux %s: %v (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return strings.TrimSpace(string(out)), nil
	}

	suiteDir, _ := os.MkdirTemp("", "rb-suite-*")
	tag := sanitizeTmuxName(opts.Model)
	winName := "rb-" + tag
	sessionName := fmt.Sprintf("rb-%s-%s", tag, time.Now().Format("150405"))

	cols, rows := 220, 60
	if w, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil && w >= 80 && h >= 24 {
		cols, rows = w, h
	}

	bashBin, _ := exec.LookPath("bash")
	if bashBin == "" {
		bashBin = "/bin/sh"
	}
	autoClose := "0"
	if opts.Headless && !insideTmux {
		autoClose = "1"
	}
	killTarget := sessionName
	killCmd := fmt.Sprintf("%s kill-session -t %s", shellQuote(tmuxBin), shellQuote(killTarget))
	if insideTmux {
		killCmd = fmt.Sprintf("%s kill-window", shellQuote(tmuxBin))
	}

	wrapPaneCmd := func(job PaneJob) string {
		raw := buildPaneShellCommand(exe, job, suiteDir)
		if bashBin == "/bin/sh" {
			return fmt.Sprintf(`%s; _ec=$?; printf "\n━━━ Done (exit %%d) · Press Enter to close pane · Ctrl-b q to exit all ━━━\n" "$_ec"; read _`, raw)
		}
		inner := fmt.Sprintf(
			`%s; _ec=$?; touch %s; `+
				`if [ %q = "1" ] && [ "$(ls -1 %s/*.done 2>/dev/null | wc -l | tr -d ' ')" -ge %d ]; then `+
				`printf "\n✓ All %d scenes complete! Returning to your shell in 3s…\n"; sleep 3; %s 2>/dev/null || true; exit 0; fi; `+
				`printf "\n━━━ Done (exit %%d) · Press [q] to exit all · [Enter] to close pane ━━━\n" "$_ec"; `+
				`while IFS= read -r -n 1 _k; do case "$_k" in q|Q) %s 2>/dev/null || true; exit 0 ;; "") exit 0 ;; esac; done`,
			raw,
			shellQuote(filepath.Join(suiteDir, job.SceneID+".done")),
			autoClose,
			shellQuote(suiteDir),
			len(jobs),
			len(jobs),
			killCmd,
			killCmd,
		)
		return shellQuote(bashBin) + " -c " + shellQuote(inner)
	}

	firstCmd := wrapPaneCmd(jobs[0])
	var targetWin, firstPane string
	if insideTmux {
		out, err := runTmux("new-window", "-P", "-F", "#{window_id} #{pane_id}", "-n", winName, firstCmd)
		if err != nil {
			return err
		}
		parts := strings.Fields(out)
		if len(parts) < 2 {
			return fmt.Errorf("unexpected tmux new-window output: %q", out)
		}
		targetWin, firstPane = parts[0], parts[1]
	} else {
		out, err := runTmux("new-session", "-d", "-P", "-F", "#{window_id} #{pane_id}",
			"-s", sessionName, "-n", winName,
			"-x", fmt.Sprintf("%d", cols), "-y", fmt.Sprintf("%d", rows),
			firstCmd)
		if err != nil {
			return err
		}
		parts := strings.Fields(out)
		if len(parts) < 2 {
			return fmt.Errorf("unexpected tmux new-session output: %q", out)
		}
		targetWin, firstPane = parts[0], parts[1]
		_, _ = runTmux("set-option", "-t", sessionName, "mouse", "on")
		_, _ = runTmux("set-option", "-t", sessionName, "status-right-length", "100")
		_, _ = runTmux("set-option", "-t", sessionName, "status-right", " #[fg=black,bg=yellow,bold] Done pane: [q] exit all · [Enter] close pane · Anytime: Ctrl-b q exit all · Ctrl-b d detach #[default] ")
		_, _ = runTmux("bind-key", "-T", "prefix", "q", "kill-session")
		_, _ = runTmux("bind-key", "-T", "prefix", "X", "kill-session")
	}

	_, _ = runTmux("set-window-option", "-t", targetWin, "pane-border-status", "top")
	_, _ = runTmux("set-window-option", "-t", targetWin, "pane-border-format", " #[bold]#{pane_title}#[default] ")
	_, _ = runTmux("select-pane", "-t", firstPane, "-T", jobs[0].Title)

	for _, job := range jobs[1:] {
		cmdStr := wrapPaneCmd(job)
		paneID, err := runTmux("split-window", "-t", targetWin, "-P", "-F", "#{pane_id}", cmdStr)
		if err != nil {
			return err
		}
		_, _ = runTmux("select-pane", "-t", paneID, "-T", job.Title)
		_, _ = runTmux("select-layout", "-t", targetWin, "tiled")
	}
	_, _ = runTmux("select-pane", "-t", firstPane)

	if insideTmux {
		fmt.Printf("✓ Opened tmux window %q with %d tiled panes (in finished panes: [q] exit all · [Enter] close pane)\n", winName, len(jobs))
		return nil
	}

	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		fmt.Printf("✓ Spawned %d tiled panes in tmux session %q\n  Attach with: tmux attach -t %s\n", len(jobs), sessionName, sessionName)
		return nil
	}

	fmt.Printf("✓ Attaching to tmux session %q (%d tiled panes · [q] on done pane or Ctrl-b q to exit all · Ctrl-b d to detach)\n", sessionName, len(jobs))
	att := exec.Command(tmuxBin, "attach-session", "-t", sessionName)
	att.Stdin = os.Stdin
	att.Stdout = os.Stdout
	att.Stderr = os.Stderr
	_ = att.Run()

	// Check if user detached (session still running) vs finished/exited
	if exec.Command(tmuxBin, "has-session", "-t", sessionName).Run() == nil {
		fmt.Printf("\nDetached from tmux session %q (panes still running).\n  Reattach: tmux attach -t %s\n  Stop all: tmux kill-session -t %s\n", sessionName, sessionName, sessionName)
		return nil
	}

	printParallelSuiteSummary(jobs, suiteDir, nil)
	if suiteDir != "" {
		_ = os.RemoveAll(suiteDir)
	}
	return nil
}

func printParallelSuiteSummary(jobs []PaneJob, suiteDir string, report *SuiteRunReport) {
	if suiteDir == "" {
		return
	}
	var found int
	results := make([]*paneResultSummary, len(jobs))
	suiteVer := "1.0"
	if report != nil && report.SuiteVersion != "" {
		suiteVer = report.SuiteVersion
	}
	for i, j := range jobs {
		raw, err := os.ReadFile(filepath.Join(suiteDir, j.SceneID+".json"))
		if err != nil {
			continue
		}
		var s paneResultSummary
		if json.Unmarshal(raw, &s) == nil {
			results[i] = &s
			found++
			if s.SuiteVersion != "" {
				suiteVer = s.SuiteVersion
			}
		}
	}
	if found == 0 {
		return
	}
	fmt.Printf("\n━━━ Realism-Bench v%s Parallel Suite Summary ━━━\n", suiteVer)
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "SCENE\tGATE\tPERF\tWALL\tSUBAGENTS\tMODS\tTOK/S\tCOST / ENERGY\tCLOUD URL")
	for i, j := range jobs {
		r := results[i]
		if r == nil {
			fmt.Fprintf(tw, "%s (%s)\t-\t-\t-\t-\t-\t-\t-\t-\n", j.Label, j.SceneID)
			continue
		}
		gate := "PENDING"
		if r.Error != "" {
			gate = "ERR"
		} else if r.Evaled {
			if r.Passed {
				gate = "PASS"
			} else {
				gate = "FAIL"
			}
		}
		perf := "-"
		if r.AvgFPS > 0 {
			tag := "Offline"
			if r.Realtime {
				tag = "RT ✓"
			}
			perf = fmt.Sprintf("%.1f FPS (%s)", r.AvgFPS, tag)
		}
		wall := "-"
		if r.WallS > 0 {
			wall = fmt.Sprintf("%.0fs", r.WallS)
		}
		subs := "-"
		if r.SubagentsSpawned > 0 {
			subs = fmt.Sprintf("%d (peak %d)", r.SubagentsSpawned, r.MaxParallelSubagents)
		}
		mods := "-"
		if r.ModularFiles > 0 {
			mods = fmt.Sprintf("%d", r.ModularFiles)
		}
		toks := "-"
		if r.EffectiveTokPerSec > 0 {
			toks = fmt.Sprintf("%.1f", r.EffectiveTokPerSec)
		}
		econ := "-"
		if r.EnergyWh > 0 {
			if r.EnergyWh < 1.0 {
				econ = fmt.Sprintf("%.2f Wh", r.EnergyWh)
			} else {
				econ = fmt.Sprintf("%.1f Wh", r.EnergyWh)
			}
		} else if r.CostUSD > 0 {
			econ = fmt.Sprintf("$%.3f", r.CostUSD)
		}
		url := r.SubmittedURL
		if url == "" {
			url = "-"
		}
		fmt.Fprintf(tw, "%s (%s)\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", j.Label, j.SceneID, gate, perf, wall, subs, mods, toks, econ, url)
	}
	_ = tw.Flush()
	if report != nil {
		var parts []string
		parts = append(parts, fmt.Sprintf("Suite coding wall: %.1fs (total w/ eval: %.1fs)", report.CodingWallSeconds, report.TotalWallSeconds))
		if report.ParallelSpeedup > 0 {
			parts = append(parts, fmt.Sprintf("Speedup: %.2fx (sum %.1fs)", report.ParallelSpeedup, report.SumSceneWallS))
		}
		if report.AggregateTokPerSec > 0 {
			parts = append(parts, fmt.Sprintf("Aggregate: %.1f tok/s (%d gen tok)", report.AggregateTokPerSec, report.AggregateGenTokens))
		}
		if report.TotalEnergyWh > 0 {
			parts = append(parts, fmt.Sprintf("Rig energy: %.2f Wh (%.0fW avg, %s)", report.TotalEnergyWh, report.AvgWatts, report.EnergySource))
		}
		fmt.Println("  " + strings.Join(parts, "  ·  "))
		fmt.Printf("  Report: %s\n", filepath.Join(suiteDir, "suite.json"))
	}
	fmt.Println("")
}

func spawnWeztermPanes(exe string, jobs []PaneJob) error {
	bin, err := exec.LookPath("wezterm")
	if err != nil {
		return err
	}
	var rootPane string
	for i, job := range jobs {
		cmdStr := buildPaneShellCommand(exe, job, "")
		var cmd *exec.Cmd
		if i == 0 {
			cmd = exec.Command(bin, "cli", "spawn", "--", "sh", "-lc", cmdStr)
		} else {
			args := []string{"cli", "split-pane", "--pane-id", rootPane}
			if i%2 == 1 {
				args = append(args, "--right")
			} else {
				args = append(args, "--bottom")
			}
			args = append(args, "--", "sh", "-lc", cmdStr)
			cmd = exec.Command(bin, args...)
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("wezterm spawn %s: %v (%s)", job.SceneID, err, strings.TrimSpace(string(out)))
		}
		if i == 0 {
			rootPane = strings.TrimSpace(string(out))
		}
	}
	fmt.Printf("✓ Spawned %d parallel WezTerm panes\n", len(jobs))
	return nil
}

func spawnKittyPanes(exe string, jobs []PaneJob) error {
	bin, err := exec.LookPath("kitty")
	if err != nil {
		return err
	}
	for i, job := range jobs {
		cmdStr := buildPaneShellCommand(exe, job, "")
		launchType := "window"
		if i == 0 {
			launchType = "tab"
		}
		out, err := exec.Command(bin, "@", "launch", "--type="+launchType, "--title", job.Title, "--keep-focus", "sh", "-lc", cmdStr).CombinedOutput()
		if err != nil {
			return fmt.Errorf("kitty launch %s: %v (%s)", job.SceneID, err, strings.TrimSpace(string(out)))
		}
	}
	fmt.Printf("✓ Spawned %d parallel Kitty panes\n", len(jobs))
	return nil
}

func escapeAppleScript(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}

func spawnITermPanes(exe string, jobs []PaneJob) error {
	var script strings.Builder
	script.WriteString("tell application \"iTerm\"\n")
	script.WriteString("  activate\n")
	script.WriteString("  set newWin to (create window with default profile)\n")
	script.WriteString("  tell current session of newWin\n")
	script.WriteString(fmt.Sprintf("    set name to \"%s\"\n", escapeAppleScript(jobs[0].Title)))
	script.WriteString(fmt.Sprintf("    write text \"%s\"\n", escapeAppleScript(buildPaneShellCommand(exe, jobs[0], ""))))
	for i, job := range jobs[1:] {
		dir := "vertically"
		if i%2 == 1 {
			dir = "horizontally"
		}
		script.WriteString(fmt.Sprintf("    set p%d to (split %s with default profile)\n", i, dir))
		script.WriteString(fmt.Sprintf("    tell p%d\n", i))
		script.WriteString(fmt.Sprintf("      set name to \"%s\"\n", escapeAppleScript(job.Title)))
		script.WriteString(fmt.Sprintf("      write text \"%s\"\n", escapeAppleScript(buildPaneShellCommand(exe, job, ""))))
		script.WriteString("    end tell\n")
	}
	script.WriteString("  end tell\n")
	script.WriteString("end tell\n")

	out, err := exec.Command("osascript", "-e", script.String()).CombinedOutput()
	if err != nil {
		return fmt.Errorf("iTerm2 AppleScript failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	fmt.Printf("✓ Opened iTerm2 window with %d parallel panes\n", len(jobs))
	return nil
}

func spawnMacTerminalWindows(exe string, jobs []PaneJob) error {
	for _, job := range jobs {
		cmdStr := buildPaneShellCommand(exe, job, "")
		as := fmt.Sprintf(`tell application "Terminal"
  activate
  do script "%s"
end tell`, escapeAppleScript(cmdStr))
		if out, err := exec.Command("osascript", "-e", as).CombinedOutput(); err != nil {
			return fmt.Errorf("Terminal.app spawn %s: %v (%s)", job.SceneID, err, strings.TrimSpace(string(out)))
		}
	}
	fmt.Printf("✓ Opened %d macOS Terminal windows\n", len(jobs))
	return nil
}

func spawnLinuxGUIWindows(termBin, exe string, jobs []PaneJob) error {
	bin, err := exec.LookPath(termBin)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		cmdStr := buildPaneShellCommand(exe, job, "") + "; echo ''; read -p 'Press Enter to close...' _"
		var cmd *exec.Cmd
		switch termBin {
		case "ghostty":
			cmd = exec.Command(bin, "-e", "sh", "-lc", cmdStr)
		case "gnome-terminal":
			cmd = exec.Command(bin, "--title="+job.Title, "--", "sh", "-lc", cmdStr)
		case "konsole":
			cmd = exec.Command(bin, "-e", "sh", "-lc", cmdStr)
		case "wezterm":
			cmd = exec.Command(bin, "start", "--", "sh", "-lc", cmdStr)
		case "kitty":
			cmd = exec.Command(bin, "--title", job.Title, "sh", "-lc", cmdStr)
		default:
			cmd = exec.Command(bin, "-e", "sh", "-lc", cmdStr)
		}
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("launch %s for %s: %w", termBin, job.SceneID, err)
		}
	}
	fmt.Printf("✓ Launched %d parallel %s windows\n", len(jobs), termBin)
	return nil
}
