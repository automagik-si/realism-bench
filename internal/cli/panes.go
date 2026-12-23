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
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/automagik-si/realism-bench/v2/internal/client"
	"github.com/automagik-si/realism-bench/v2/internal/config"
	"github.com/automagik-si/realism-bench/v2/internal/runner"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/sandbox"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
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

func writePrivateFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".telemetry-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	committed = true
	return nil
}

func writePaneTelemetryIfActive(sceneID string, tel runner.SuiteChildTelemetry) error {
	dir := strings.TrimSpace(os.Getenv("REALISM_BENCH_SUITE_DIR"))
	if dir == "" || sceneID == "" {
		return nil
	}
	raw, err := json.Marshal(tel)
	if err != nil {
		return fmt.Errorf("marshal pane telemetry for %s: %w", sceneID, err)
	}
	if err := writePrivateFileAtomic(filepath.Join(dir, sceneID+".telemetry.json"), raw); err != nil {
		return fmt.Errorf("write pane telemetry for %s: %w", sceneID, err)
	}
	return nil
}

func readPaneTelemetry(suiteDir, sceneID string) (runner.SuiteChildTelemetry, bool) {
	if suiteDir == "" || sceneID == "" {
		return runner.SuiteChildTelemetry{}, false
	}
	raw, err := os.ReadFile(filepath.Join(suiteDir, sceneID+".telemetry.json"))
	if err != nil {
		return runner.SuiteChildTelemetry{}, false
	}
	var tel runner.SuiteChildTelemetry
	if err := json.Unmarshal(raw, &tel); err != nil {
		return runner.SuiteChildTelemetry{}, false
	}
	return tel, true
}

func writeAgentDoneIfActive(sceneID string) {
	dir := strings.TrimSpace(os.Getenv("REALISM_BENCH_SUITE_DIR"))
	if dir == "" || sceneID == "" {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, sceneID+".agent_done"), []byte("1\n"), 0o644)
}

type SuitePaneOpts struct {
	SuiteVersion  string // "1.0" | "2.0"
	SuiteID       string
	Concurrency   int
	Harness       string
	Profile       string
	Model         string
	WorkerModel   string
	VerifierModel string
	Effort        string
	User          string
	CustomCmd     string
	Yolo          bool
	Headless      bool
	DisableHUD    bool
	NoEval        bool
	NoSubmit      bool
	ForceSub      bool
	VideoSec      int
	Spawner       string // auto | headless | tmux | wezterm | kitty | iterm | terminal | ghostty
	IsLocal       bool
	CostUSD       float64
	PowerCmd      string
	Watts         float64
	KWhRate       float64
	VLLMMetrics   string
	Recipe        string
	Sandbox       string // agent sandbox mode; workers in new terminals do not inherit the environment
	SandboxBind   string
	RecipeGPUs    string // hardware_gpus of the resolved Recipe: the hardware doing the inference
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
	if opts.Sandbox == "" {
		opts.Sandbox = os.Getenv(sandbox.ModeEnv)
	}
	if opts.SandboxBind == "" {
		opts.SandboxBind = os.Getenv(sandbox.BindEnv)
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
		if opts.WorkerModel != "" {
			args = append(args, "--worker-model", opts.WorkerModel)
		}
		if opts.VerifierModel != "" {
			args = append(args, "--verifier-model", opts.VerifierModel)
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
		if opts.Sandbox != "" {
			args = append(args, "--sandbox", opts.Sandbox)
		}
		if opts.SandboxBind != "" {
			args = append(args, "--sandbox-bind", opts.SandboxBind)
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

func parallelExplicitMetrics(opts SuitePaneOpts) bool {
	return runner.ResolveExplicitMetricsURL(opts.VLLMMetrics) != ""
}

func parallelExplicitLocal(opts SuitePaneOpts) bool {
	return opts.IsLocal ||
		strings.TrimSpace(opts.PowerCmd) != "" ||
		opts.Watts > 0 ||
		strings.TrimSpace(os.Getenv("REALISM_BENCH_POWER_CMD")) != "" ||
		parallelExplicitMetrics(opts)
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

// computeApportionmentShares derives normalized single-denominator shares across eligible
// children. When any eligible child has positive wall time, each child receives
// max(0, w_i)/sum(w_j) so sum(shares) == 1.0 and 0.0s children receive 0. When all
// eligible children have missing or rounded-zero wall time, shares are uniform 1/N.
func computeApportionmentShares(weights []float64) []float64 {
	n := len(weights)
	if n == 0 {
		return nil
	}
	var totalW float64
	for _, w := range weights {
		if w > 0 {
			totalW += w
		}
	}
	shares := make([]float64, n)
	if totalW > 0 {
		for i, w := range weights {
			if w > 0 {
				shares[i] = w / totalW
			}
		}
		return shares
	}
	uniform := 1.0 / float64(n)
	for i := range shares {
		shares[i] = uniform
	}
	return shares
}

// apportionLargestRemainder distributes total across len(shares) buckets via Hamilton's
// largest-remainder method. Zero-share buckets always receive 0 and the sum of returned
// allocations equals total exactly (when at least one share is positive).
func apportionLargestRemainder(total int64, shares []float64) []int64 {
	n := len(shares)
	out := make([]int64, n)
	if n == 0 || total <= 0 {
		return out
	}
	type remItem struct {
		idx int
		rem float64
	}
	var eligible []remItem
	var sumFloor int64
	for i, s := range shares {
		if s <= 0 {
			continue
		}
		exact := float64(total) * s
		fl := int64(math.Floor(exact))
		if fl < 0 {
			fl = 0
		}
		out[i] = fl
		sumFloor += fl
		eligible = append(eligible, remItem{idx: i, rem: exact - float64(fl)})
	}
	if len(eligible) == 0 {
		return out
	}
	if sumFloor > total {
		sort.Slice(eligible, func(i, j int) bool {
			if eligible[i].rem != eligible[j].rem {
				return eligible[i].rem < eligible[j].rem
			}
			return eligible[i].idx > eligible[j].idx
		})
		excess := sumFloor - total
		for j := 0; j < len(eligible) && excess > 0; j++ {
			if out[eligible[j].idx] > 0 {
				out[eligible[j].idx]--
				excess--
			}
		}
		return out
	}
	leftover := total - sumFloor
	if leftover <= 0 {
		return out
	}
	sort.Slice(eligible, func(i, j int) bool {
		if eligible[i].rem != eligible[j].rem {
			return eligible[i].rem > eligible[j].rem
		}
		return eligible[i].idx < eligible[j].idx
	})
	for j := int64(0); j < leftover && int(j) < len(eligible); j++ {
		out[eligible[j].idx]++
	}
	return out
}

func computeSuiteAggregateTelemetry(localCount, matchedCount int, deltaGen, matchedHarnessOutTokens, unmatchedLocalOutTokens, remoteHarnessOutTokens int64, codingWallS float64, suiteEnergy *runstore.EnergyInfo) (aggGen int64, aggTokS float64, reportEnergy *runstore.EnergyInfo) {
	var matchedGen int64
	if matchedCount > 0 {
		matchedGen = deltaGen
		if matchedGen == 0 {
			matchedGen = matchedHarnessOutTokens
		}
	}
	aggGen = matchedGen + unmatchedLocalOutTokens + remoteHarnessOutTokens
	if localCount > 0 {
		reportEnergy = suiteEnergy
	}
	if aggGen > 0 && codingWallS > 0 {
		aggTokS = math.Round((float64(aggGen)/codingWallS)*10) / 10
	}
	return aggGen, aggTokS, reportEnergy
}

type parallelChildTelemetryState struct {
	bundle             *runstore.RunBundle
	summary            *paneResultSummary
	isLocal            bool
	metricsMatched     bool
	promptParentOwned  bool
	genParentOwned     bool
	matchedSourceID    string
	matchedEffectiveID string
	wallS              float64
	hasTelemetry       bool
	telemetry          runner.SuiteChildTelemetry
	hasDirect          bool
	directInput        int64
	directCachedInput  int64
	directOutput       int64
	directTotal        int64
}

func childOutputTokens(c *parallelChildTelemetryState) int64 {
	if c == nil {
		return 0
	}
	if c.bundle != nil && c.bundle.Meta.Usage != nil && c.bundle.Meta.Usage.OutputTokens > 0 {
		return c.bundle.Meta.Usage.OutputTokens
	}
	if c.summary != nil && c.summary.OutputTokens > 0 {
		return c.summary.OutputTokens
	}
	return 0
}

func applyFallbackCounterFamilyTokens(meta *runstore.RunMeta, r *paneResultSummary, explicitLocal bool, alloc int64, isGen, resetExisting bool) {
	if meta == nil || r == nil {
		return
	}
	if !resetExisting && alloc == 0 {
		return
	}
	if meta.Usage == nil {
		if alloc == 0 {
			if isGen {
				r.OutputTokens = 0
				if resetExisting {
					if meta.Orchestration != nil {
						meta.Orchestration.EffectiveTokPerSec = 0
					}
					r.EffectiveTokPerSec = 0
				}
			}
			return
		}
		meta.Usage = &runstore.UsageInfo{IsLocal: true}
	} else if explicitLocal {
		meta.Usage.IsLocal = true
	}
	if isGen {
		meta.Usage.OutputTokens = alloc
	} else {
		meta.Usage.InputTokens = alloc
	}
	meta.Usage.TotalTokens = meta.Usage.InputTokens + meta.Usage.CachedInputTokens + meta.Usage.OutputTokens
	meta.Usage.SettleModelsServed()
	if isGen {
		r.OutputTokens = meta.Usage.OutputTokens
		if meta.Usage.OutputTokens > 0 && meta.WallSeconds > 0 {
			if meta.Orchestration == nil {
				meta.Orchestration = &runstore.OrchestrationInfo{}
			}
			meta.Orchestration.EffectiveTokPerSec = math.Round((float64(meta.Usage.OutputTokens)/meta.WallSeconds)*10) / 10
			r.EffectiveTokPerSec = meta.Orchestration.EffectiveTokPerSec
		} else if resetExisting {
			if meta.Orchestration != nil {
				meta.Orchestration.EffectiveTokPerSec = 0
			}
			r.EffectiveTokPerSec = 0
		}
	}
}

func applyFallbackCounterTokens(meta *runstore.RunMeta, r *paneResultSummary, explicitLocal bool, allocPrompt, allocGen int64, resetExisting bool) {
	applyFallbackCounterFamilyTokens(meta, r, explicitLocal, allocPrompt, false, resetExisting)
	applyFallbackCounterFamilyTokens(meta, r, explicitLocal, allocGen, true, resetExisting)
}

// attributeCounterFamily attributes a single measured Prometheus counter family (prompt when
// isGen=false, generation when isGen=true) across a cluster of children sharing that counter:
//  1. Direct-evidence children (with harness/session usage before any /metrics fallback) keep
//     their direct counts verbatim and reserve them from the measured counter delta.
//  2. Remaining unattributed tokens (max(0, delta - reserved)) are apportioned strictly across
//     fallback-eligible children using single-denominator wall-time shares + largest remainder.
//  3. Returns the exact attributable token total for this family across members.
func attributeCounterFamily(children []parallelChildTelemetryState, members []int, delta int64, isGen, explicitLocal, resetFallback bool) int64 {
	var reserved int64
	var fallbackMembers []int
	var fallbackWeights []float64
	for _, idx := range members {
		c := &children[idx]
		if c.hasDirect {
			if isGen {
				reserved += c.directOutput
			} else {
				reserved += c.directInput + c.directCachedInput
			}
			continue
		}
		if c.bundle != nil {
			fallbackMembers = append(fallbackMembers, idx)
			fallbackWeights = append(fallbackWeights, c.wallS)
		} else if isGen && c.summary != nil && c.summary.OutputTokens > 0 && !c.telemetry.UsedMetricsFallback {
			reserved += c.summary.OutputTokens
		}
	}
	rem := delta - reserved
	if rem < 0 {
		rem = 0
	}
	if len(fallbackMembers) == 0 {
		return reserved
	}
	shares := computeApportionmentShares(fallbackWeights)
	split := apportionLargestRemainder(rem, shares)
	var allocSum int64
	for k, idx := range fallbackMembers {
		c := &children[idx]
		applyFallbackCounterFamilyTokens(&c.bundle.Meta, c.summary, explicitLocal, split[k], isGen, resetFallback)
		allocSum += split[k]
	}
	return reserved + allocSum
}

// attributeCounterCluster attributes a measured Prometheus counter delta (deltaPrompt, deltaGen)
// across a cluster of children sharing that counter and returns the exact attributable
// generated-token total for this cluster.
func attributeCounterCluster(children []parallelChildTelemetryState, members []int, deltaPrompt, deltaGen int64, explicitLocal, resetFallback bool) int64 {
	attributeCounterFamily(children, members, deltaPrompt, false, explicitLocal, resetFallback)
	return attributeCounterFamily(children, members, deltaGen, true, explicitLocal, resetFallback)
}

type clusterCounterObs struct {
	startNS  int64
	endNS    int64
	val      float64
	isBefore bool
	childIdx int
}

func obsStrictlyPrecedes(u, v clusterCounterObs) bool {
	if u.childIdx == v.childIdx && u.isBefore && !v.isBefore {
		return true
	}
	if u.startNS <= 0 || u.endNS <= 0 || v.startNS <= 0 || v.endNS <= 0 {
		return false
	}
	if u.endNS < v.startNS {
		return true
	}
	if u.endNS == v.startNS && (u.startNS < u.endNS || v.startNS < v.endNS) {
		return true
	}
	return false
}

func obsIntervalsOverlap(u, v clusterCounterObs) bool {
	if u.startNS <= 0 || u.endNS <= 0 || v.startNS <= 0 || v.endNS <= 0 {
		return true
	}
	return !obsStrictlyPrecedes(u, v) && !obsStrictlyPrecedes(v, u)
}

func childBeforeScrapeWindow(t runner.SuiteChildTelemetry) (int64, int64) {
	if t.MetricsBeforeStartNS > 0 || t.MetricsBeforeEndNS > 0 {
		s, e := t.MetricsBeforeStartNS, t.MetricsBeforeEndNS
		if s <= 0 {
			s = e
		}
		if e < s {
			e = s
		}
		return s, e
	}
	if t.MetricsStartUnixNS > 0 {
		return t.MetricsStartUnixNS, t.MetricsStartUnixNS
	}
	return 0, 0
}

func childAfterScrapeWindow(t runner.SuiteChildTelemetry) (int64, int64) {
	if t.MetricsAfterStartNS > 0 || t.MetricsAfterEndNS > 0 {
		s, e := t.MetricsAfterStartNS, t.MetricsAfterEndNS
		if s <= 0 {
			s = e
		}
		if e < s {
			e = s
		}
		return s, e
	}
	if t.MetricsEndUnixNS > 0 {
		return t.MetricsEndUnixNS, t.MetricsEndUnixNS
	}
	return 0, 0
}

// evaluateClusterSeriesDeltaFloat evaluates a single Prometheus time series across an
// overlapping cluster of children in observation order. It suppresses fallback attribution
// (returning 0, false) whenever a baseline/final sample is missing, a causally ordered decrease
// occurred, a connected cover violates delta conservation, or any two observations with
// differing values have overlapping scrape intervals (making reset vs increase order-dependent).
func evaluateClusterSeriesDeltaFloat(obs []clusterCounterObs, completeChildDeltaSum float64, allChildrenComplete bool) (float64, bool) {
	if len(obs) == 0 {
		return 0, false
	}
	distinctChildren := make(map[int]struct{}, len(obs))
	var (
		hasBefore, hasAfter bool
		minBefore, maxAfter float64
	)
	for _, o := range obs {
		if math.IsNaN(o.val) || math.IsInf(o.val, 0) {
			return 0, false
		}
		distinctChildren[o.childIdx] = struct{}{}
		if o.isBefore {
			if !hasBefore || o.val < minBefore {
				minBefore = o.val
				hasBefore = true
			}
		} else {
			if !hasAfter || o.val > maxAfter {
				maxAfter = o.val
				hasAfter = true
			}
		}
	}
	if !hasBefore || !hasAfter || maxAfter < minBefore {
		return 0, false
	}
	multiChild := len(distinctChildren) > 1
	if multiChild {
		for _, o := range obs {
			if o.startNS <= 0 || o.endNS <= 0 {
				return 0, false
			}
		}
	}

	// Rule A: Strict causal monotonicity across ALL observations in the cluster.
	for i := range obs {
		for j := range obs {
			if i == j {
				continue
			}
			if obsStrictlyPrecedes(obs[i], obs[j]) && obs[j].val < obs[i].val {
				return 0, false
			}
		}
	}

	// Rule B: Connected-cover conservation bound.
	if allChildrenComplete && (maxAfter-minBefore) > completeChildDeltaSum+1e-6 {
		return 0, false
	}

	// Rule C: Overlapping differing observations make reset vs increase order-dependent
	// regardless of whether all children completed both scrapes.
	if multiChild {
		for i := range obs {
			for j := i + 1; j < len(obs); j++ {
				if obs[i].val != obs[j].val && obsIntervalsOverlap(obs[i], obs[j]) {
					return 0, false
				}
			}
		}
	}

	delta := maxAfter - minBefore
	if math.IsNaN(delta) || math.IsInf(delta, 0) || delta < 0 {
		return 0, false
	}
	return delta, true
}

func evaluateClusterSeriesDelta(obs []clusterCounterObs, completeChildDeltaSum float64, allChildrenComplete bool) (int64, bool) {
	delta, ok := evaluateClusterSeriesDeltaFloat(obs, completeChildDeltaSum, allChildrenComplete)
	if !ok {
		return 0, false
	}
	rounded := int64(math.Round(delta))
	if rounded < 0 {
		return 0, false
	}
	return rounded, true
}

func telemetrySeriesMap(series map[string]float64, ok, has, invalid bool, scalar float64) map[string]float64 {
	if !ok || invalid || !has {
		return nil
	}
	if len(series) > 0 {
		return series
	}
	if math.IsNaN(scalar) || math.IsInf(scalar, 0) {
		return nil
	}
	return map[string]float64{"": scalar}
}

func sameSeriesKeySet(ref map[string]struct{}, m map[string]float64) bool {
	if len(ref) != len(m) {
		return false
	}
	for k := range m {
		if _, ok := ref[k]; !ok {
			return false
		}
	}
	return true
}

func collectClusterSeriesDelta(children []parallelChildTelemetryState, cluster []int, isGen bool) int64 {
	type childSpan struct {
		startNS int64
		endNS   int64
	}
	type childFamilySnap struct {
		idx       int
		hasBefore bool
		hasAfter  bool
		bStart    int64
		bEnd      int64
		aStart    int64
		aEnd      int64
		bSeries   map[string]float64
		aSeries   map[string]float64
	}

	snaps := make([]childFamilySnap, 0, len(cluster))
	spans := make([]childSpan, 0, len(cluster))
	var (
		refKeys                 map[string]struct{}
		refEffectiveID          string
		sawNonEmptyEffective    bool
		sawEmptyEffective       bool
		hasAnyBefore            bool
		hasAnyAfter             bool
		allContributingComplete = true
	)
	checkEffectiveID := func(raw string) bool {
		id := runner.NormalizeMetricsSourceID(raw)
		if id == "" {
			sawEmptyEffective = true
			return !sawNonEmptyEffective
		}
		if sawEmptyEffective {
			return false
		}
		if !sawNonEmptyEffective {
			refEffectiveID = id
			sawNonEmptyEffective = true
			return true
		}
		return id == refEffectiveID
	}

	for _, idx := range cluster {
		t := children[idx].telemetry
		if t.MetricsBeforeOK && !checkEffectiveID(t.MetricsBeforeEffectiveID) {
			return 0
		}
		if t.MetricsAfterOK && !checkEffectiveID(t.MetricsAfterEffectiveID) {
			return 0
		}
		var (
			beforeInvalid, afterInvalid bool
			bSeries, aSeries            map[string]float64
		)
		if isGen {
			beforeInvalid = t.MetricsBeforeOK && t.MetricsBeforeGenInvalid
			afterInvalid = t.MetricsAfterOK && t.MetricsAfterGenInvalid
			bSeries = telemetrySeriesMap(t.MetricsBeforeGenSeries, t.MetricsBeforeOK, t.MetricsBeforeHasGen, t.MetricsBeforeGenInvalid, t.MetricsBeforeGen)
			aSeries = telemetrySeriesMap(t.MetricsAfterGenSeries, t.MetricsAfterOK, t.MetricsAfterHasGen, t.MetricsAfterGenInvalid, t.MetricsAfterGen)
		} else {
			beforeInvalid = t.MetricsBeforeOK && t.MetricsBeforePromptInvalid
			afterInvalid = t.MetricsAfterOK && t.MetricsAfterPromptInvalid
			bSeries = telemetrySeriesMap(t.MetricsBeforePromptSeries, t.MetricsBeforeOK, t.MetricsBeforeHasPrompt, t.MetricsBeforePromptInvalid, t.MetricsBeforePrompt)
			aSeries = telemetrySeriesMap(t.MetricsAfterPromptSeries, t.MetricsAfterOK, t.MetricsAfterHasPrompt, t.MetricsAfterPromptInvalid, t.MetricsAfterPrompt)
		}
		if beforeInvalid || afterInvalid {
			return 0
		}
		hasBefore := len(bSeries) > 0
		hasAfter := len(aSeries) > 0
		// A successful Prometheus scrape that omitted this counter family observed an empty
		// series set, which cannot safely match a non-empty series set.
		if (t.MetricsBeforeOK && !hasBefore) || (t.MetricsAfterOK && !hasAfter) {
			return 0
		}
		if !hasBefore && !hasAfter {
			continue
		}

		for _, m := range []map[string]float64{bSeries, aSeries} {
			if len(m) == 0 {
				continue
			}
			if refKeys == nil {
				refKeys = make(map[string]struct{}, len(m))
				for k := range m {
					refKeys[k] = struct{}{}
				}
			} else if !sameSeriesKeySet(refKeys, m) {
				return 0
			}
		}

		bStart, bEnd := childBeforeScrapeWindow(t)
		aStart, aEnd := childAfterScrapeWindow(t)
		if hasBefore {
			hasAnyBefore = true
		}
		if hasAfter {
			hasAnyAfter = true
		}
		snaps = append(snaps, childFamilySnap{
			idx:       idx,
			hasBefore: hasBefore,
			hasAfter:  hasAfter,
			bStart:    bStart,
			bEnd:      bEnd,
			aStart:    aStart,
			aEnd:      aEnd,
			bSeries:   bSeries,
			aSeries:   aSeries,
		})
		if hasBefore && hasAfter {
			spanStart := bStart
			if spanStart <= 0 {
				spanStart = t.MetricsStartUnixNS
			}
			spanEnd := aEnd
			if spanEnd <= 0 {
				spanEnd = t.MetricsEndUnixNS
			}
			spans = append(spans, childSpan{startNS: spanStart, endNS: spanEnd})
		} else {
			allContributingComplete = false
		}
	}

	if len(refKeys) == 0 || !hasAnyBefore || !hasAnyAfter {
		return 0
	}

	connectedComplete := allContributingComplete && len(spans) > 0
	if connectedComplete && len(spans) > 1 {
		sort.Slice(spans, func(i, j int) bool {
			if spans[i].startNS != spans[j].startNS {
				return spans[i].startNS < spans[j].startNS
			}
			return spans[i].endNS < spans[j].endNS
		})
		if spans[0].startNS <= 0 || spans[0].endNS <= 0 {
			connectedComplete = false
		} else {
			maxEnd := spans[0].endNS
			for _, sp := range spans[1:] {
				if sp.startNS <= 0 || sp.endNS <= 0 || sp.startNS > maxEnd {
					connectedComplete = false
					break
				}
				if sp.endNS > maxEnd {
					maxEnd = sp.endNS
				}
			}
		}
	}

	seriesKeys := make([]string, 0, len(refKeys))
	for k := range refKeys {
		seriesKeys = append(seriesKeys, k)
	}
	sort.Strings(seriesKeys)

	var totalDelta float64
	for _, key := range seriesKeys {
		obs := make([]clusterCounterObs, 0, len(snaps)*2)
		var completeDeltaSum float64
		for _, sn := range snaps {
			if sn.hasBefore {
				obs = append(obs, clusterCounterObs{
					startNS:  sn.bStart,
					endNS:    sn.bEnd,
					val:      sn.bSeries[key],
					isBefore: true,
					childIdx: sn.idx,
				})
			}
			if sn.hasAfter {
				obs = append(obs, clusterCounterObs{
					startNS:  sn.aStart,
					endNS:    sn.aEnd,
					val:      sn.aSeries[key],
					isBefore: false,
					childIdx: sn.idx,
				})
			}
			if sn.hasBefore && sn.hasAfter {
				bv := sn.bSeries[key]
				av := sn.aSeries[key]
				if av >= bv {
					completeDeltaSum += av - bv
				}
			}
		}
		d, ok := evaluateClusterSeriesDeltaFloat(obs, completeDeltaSum, connectedComplete)
		if !ok {
			return 0
		}
		totalDelta += d
	}
	if math.IsNaN(totalDelta) || math.IsInf(totalDelta, 0) || totalDelta < 0 {
		return 0
	}
	return int64(math.Round(totalDelta))
}
func childTelemetryWindow(t runner.SuiteChildTelemetry) (int64, int64) {
	s, e := t.MetricsStartUnixNS, t.MetricsEndUnixNS
	if s <= 0 {
		s, _ = childBeforeScrapeWindow(t)
	}
	if e <= 0 {
		_, e = childAfterScrapeWindow(t)
	}
	if e < s {
		e = s
	}
	return s, e
}

func childWindowsOverlap(a, b runner.SuiteChildTelemetry) bool {
	sa, ea := childTelemetryWindow(a)
	sb, eb := childTelemetryWindow(b)
	if sa <= 0 || ea <= 0 || sb <= 0 || eb <= 0 {
		return true
	}
	return sa <= eb && sb <= ea
}

func childObservedEffectiveIDs(t runner.SuiteChildTelemetry) (beforeID, afterID string) {
	if t.MetricsBeforeOK {
		beforeID = runner.NormalizeMetricsSourceID(t.MetricsBeforeEffectiveID)
	}
	if t.MetricsAfterOK {
		afterID = runner.NormalizeMetricsSourceID(t.MetricsAfterEffectiveID)
	}
	return beforeID, afterID
}

func childSelfRotatedSource(t runner.SuiteChildTelemetry) bool {
	bID, aID := childObservedEffectiveIDs(t)
	return bID != "" && aID != "" && bID != aID
}

func childSharesCounterSource(a, b runner.SuiteChildTelemetry) bool {
	bA, aA := childObservedEffectiveIDs(a)
	bB, aB := childObservedEffectiveIDs(b)
	for _, idA := range []string{bA, aA} {
		if idA == "" {
			continue
		}
		for _, idB := range []string{bB, aB} {
			if idB != "" && idA == idB {
				return true
			}
		}
	}
	cfgA := runner.NormalizeMetricsSourceID(a.MetricsSourceID)
	cfgB := runner.NormalizeMetricsSourceID(b.MetricsSourceID)
	return cfgA != "" && cfgA == cfgB
}

func childStateEffectiveIDs(c parallelChildTelemetryState) []string {
	var out []string
	b, a := childObservedEffectiveIDs(c.telemetry)
	if b != "" {
		out = append(out, b)
	}
	if a != "" && a != b {
		out = append(out, a)
	}
	if id := runner.NormalizeMetricsSourceID(c.matchedEffectiveID); id != "" {
		dup := false
		for _, existing := range out {
			if existing == id {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, id)
		}
	}
	return out
}

func childStateConfiguredID(c parallelChildTelemetryState) string {
	if id := runner.NormalizeMetricsSourceID(c.telemetry.MetricsSourceID); id != "" {
		return id
	}
	return runner.NormalizeMetricsSourceID(c.matchedSourceID)
}

func childStateSharesCounterSource(a, b parallelChildTelemetryState) bool {
	effA := childStateEffectiveIDs(a)
	effB := childStateEffectiveIDs(b)
	for _, idA := range effA {
		for _, idB := range effB {
			if idA == idB {
				return true
			}
		}
	}
	cfgA := childStateConfiguredID(a)
	cfgB := childStateConfiguredID(b)
	return cfgA != "" && cfgA == cfgB
}

// deduplicateIndependentCounterClusters groups local children lacking parent ownership on at
// least one counter family into connected overlapping clusters via union-find over shared
// observed/parent-matched effective source IDs OR shared configured source IDs (catching both
// converging redirect aliases, parent-matched siblings carrying direct reservations into a
// missing parent family, and 503/failed-scrape siblings), suppresses self-rotated children
// while preserving direct harness usage, enforces identical effective source IDs inside every
// cluster, and returns the exact total generated tokens across all unowned local children.
func deduplicateIndependentCounterClusters(children []parallelChildTelemetryState, explicitLocal bool) int64 {
	var (
		rotatedIndices []int
		clusterCand    []int
		unmatchedOther []int
	)
	for i := range children {
		c := &children[i]
		if c.summary == nil || c.summary.RunID == "" || !c.isLocal || (c.promptParentOwned && c.genParentOwned) {
			continue
		}
		cfgID := childStateConfiguredID(*c)
		effIDs := childStateEffectiveIDs(*c)
		if (c.hasTelemetry || c.metricsMatched) && (cfgID != "" || len(effIDs) > 0) {
			if childSelfRotatedSource(c.telemetry) {
				rotatedIndices = append(rotatedIndices, i)
			} else {
				clusterCand = append(clusterCand, i)
			}
		} else {
			unmatchedOther = append(unmatchedOther, i)
		}
	}

	var totalGen int64
	for _, idx := range rotatedIndices {
		if !children[idx].promptParentOwned {
			attributeCounterFamily(children, []int{idx}, 0, false, explicitLocal, true)
		}
		if !children[idx].genParentOwned {
			totalGen += attributeCounterFamily(children, []int{idx}, 0, true, explicitLocal, true)
		}
	}

	if len(clusterCand) > 0 {
		parent := make([]int, len(clusterCand))
		for i := range parent {
			parent[i] = i
		}
		var find func(int) int
		find = func(x int) int {
			for parent[x] != x {
				parent[x] = parent[parent[x]]
				x = parent[x]
			}
			return x
		}
		union := func(a, b int) {
			ra, rb := find(a), find(b)
			if ra == rb {
				return
			}
			if ra < rb {
				parent[rb] = ra
			} else {
				parent[ra] = rb
			}
		}
		for i := 0; i < len(clusterCand); i++ {
			ci := children[clusterCand[i]]
			for j := i + 1; j < len(clusterCand); j++ {
				cj := children[clusterCand[j]]
				if childWindowsOverlap(ci.telemetry, cj.telemetry) && childStateSharesCounterSource(ci, cj) {
					union(i, j)
				}
			}
		}

		compMap := make(map[int][]int)
		var compRoots []int
		for i, childIdx := range clusterCand {
			r := find(i)
			if _, exists := compMap[r]; !exists {
				compRoots = append(compRoots, r)
			}
			compMap[r] = append(compMap[r], childIdx)
		}
		sort.Ints(compRoots)

		for _, root := range compRoots {
			cluster := compMap[root]
			sort.Slice(cluster, func(a, b int) bool {
				sa, _ := childTelemetryWindow(children[cluster[a]].telemetry)
				sb, _ := childTelemetryWindow(children[cluster[b]].telemetry)
				if sa != sb {
					return sa < sb
				}
				return cluster[a] < cluster[b]
			})
			var promptMembers, genMembers []int
			for _, idx := range cluster {
				c := &children[idx]
				if !c.promptParentOwned {
					promptMembers = append(promptMembers, idx)
				}
				if !c.genParentOwned {
					genMembers = append(genMembers, idx)
				}
			}
			if len(promptMembers) > 0 {
				clusterDeltaPrompt := collectClusterSeriesDelta(children, promptMembers, false)
				attributeCounterFamily(children, promptMembers, clusterDeltaPrompt, false, explicitLocal, true)
			}
			if len(genMembers) > 0 {
				clusterDeltaGen := collectClusterSeriesDelta(children, genMembers, true)
				totalGen += attributeCounterFamily(children, genMembers, clusterDeltaGen, true, explicitLocal, true)
			}
		}
	}

	for _, idx := range unmatchedOther {
		if !children[idx].genParentOwned {
			totalGen += childOutputTokens(&children[idx])
		}
	}
	return totalGen
}

func backfillParallelSuiteBundle(meta *runstore.RunMeta, r *paneResultSummary, suiteID string, conc int, codingWallS float64, explicitLocal, metricsMatched bool, suiteEnergy *runstore.EnergyInfo, allocMilliWh, allocPrompt, allocGen int64) {
	if meta.Orchestration == nil {
		meta.Orchestration = &runstore.OrchestrationInfo{}
	}
	meta.Orchestration.SuiteID = suiteID
	meta.Orchestration.SuiteConcurrency = conc
	meta.Orchestration.SuiteWallSeconds = math.Round(codingWallS*10) / 10

	childIsLocal := explicitLocal || meta.EffectiveIsLocal()

	if childIsLocal && suiteEnergy != nil && allocMilliWh > 0 {
		sceneWh := float64(allocMilliWh) / 1000.0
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
		if suiteEnergy.EnergyWh > 0 && !math.IsNaN(suiteEnergy.EnergyWh) && !math.IsInf(suiteEnergy.EnergyWh, 0) {
			meta.Energy.SharedBatch = true
			meta.Energy.SuiteEnergyWh = suiteEnergy.EnergyWh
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

	if childIsLocal && metricsMatched && (allocPrompt > 0 || allocGen > 0) && (meta.Usage == nil || (meta.Usage.InputTokens == 0 && meta.Usage.CachedInputTokens == 0 && meta.Usage.OutputTokens == 0 && meta.Usage.TotalTokens == 0)) {
		if meta.Usage == nil {
			meta.Usage = &runstore.UsageInfo{IsLocal: true}
		} else if explicitLocal {
			meta.Usage.IsLocal = true
		}
		meta.Usage.InputTokens = allocPrompt
		meta.Usage.OutputTokens = allocGen
		meta.Usage.TotalTokens = meta.Usage.InputTokens + meta.Usage.OutputTokens
		if meta.Usage.OutputTokens > 0 {
			r.OutputTokens = meta.Usage.OutputTokens
			if meta.WallSeconds > 0 {
				meta.Orchestration.EffectiveTokPerSec = math.Round((float64(meta.Usage.OutputTokens)/meta.WallSeconds)*10) / 10
				r.EffectiveTokPerSec = meta.Orchestration.EffectiveTokPerSec
			}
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
	explicitMetrics := parallelExplicitMetrics(opts)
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
		HardwareGPUs:    opts.RecipeGPUs,
	}
	isLocal, metricsURL := runner.DetectLocalEndpoint(telOpts)
	canonSuiteMetricsURL := runner.CanonicalMetricsURL(metricsURL)
	suiteMetricsSourceID := runner.MetricsSourceID(canonSuiteMetricsURL)
	metricsBefore := runner.ScrapeInferenceMetrics(canonSuiteMetricsURL)
	// A recipe that names GPUs makes every child local, so the parent must meter (or refuse) for them.
	suiteEnergyMon := runner.StartEnergyMonitor(telOpts, isLocal || strings.TrimSpace(opts.RecipeGPUs) != "")
	suiteEnergyMon.WarnIfUnmeasured(os.Stderr)

	childOpts := buildParallelChildOpts(opts, suiteVer, suiteID, conc, explicitLocal)

	jobs := BuildPaneJobs(sceneIDs, childOpts)
	suiteStart := time.Now()

	fmt.Printf("▶ Running Realism-Bench v%s headless parallel suite (%d scenes, concurrency=%d, suite_id=%s)\n",
		suiteVer, len(jobs), conc, suiteID)
	fmt.Printf("  Logs: %s  (GPU eval serialized via eval.lock)\n", suiteDir)

	var (
		mu            sync.Mutex
		agentDoneMap  = make(map[string]bool, len(jobs))
		codingWallS   float64
		suiteEnergy   *runstore.EnergyInfo
		metricsAfter  runner.MetricsSnapshot
		telemetryStop sync.Once
		results       = make([]*paneResultSummary, len(jobs))
		hardErrors    []string
	)

	stopSuiteTelemetry := func() {
		telemetryStop.Do(func() {
			codingWallS = time.Since(suiteStart).Seconds()
			suiteEnergy = suiteEnergyMon.Stop(codingWallS)
			metricsAfter = runner.ScrapeInferenceMetrics(canonSuiteMetricsURL)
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
			if explicitMetrics {
				env = append(env, "REALISM_BENCH_SKIP_METRICS=1", "REALISM_BENCH_SUITE_METRICS_SOURCE_ID=", "REALISM_BENCH_SUITE_METRICS_URL=")
			} else if suiteMetricsSourceID != "" {
				env = append(env, "REALISM_BENCH_SKIP_METRICS=", "REALISM_BENCH_SUITE_METRICS_SOURCE_ID="+suiteMetricsSourceID, "REALISM_BENCH_SUITE_METRICS_URL=")
			} else {
				env = append(env, "REALISM_BENCH_SKIP_METRICS=", "REALISM_BENCH_SUITE_METRICS_SOURCE_ID=", "REALISM_BENCH_SUITE_METRICS_URL=")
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

	// Compute per-child locality, counter association, and direct harness evidence from bundles
	// and local-only <scene>.telemetry.json sidecars. Rig-wide energy apportions across local
	// children only; each distinct Prometheus counter (parent counter A or independent counter B)
	// reserves direct harness usage first and apportions remaining counter deltas across fallback-
	// eligible children in each overlapping cluster without double-counting.
	childInfo := make([]parallelChildTelemetryState, len(results))

	var sumSceneWallS float64
	var localIndices []int
	var localWeights []float64
	var localCount int
	var remoteHarnessOutTokens int64
	for i, r := range results {
		if r == nil || r.RunID == "" {
			continue
		}
		if r.WallS > 0 {
			sumSceneWallS += r.WallS
		}
		bundle, lerr := store.Load(r.RunID)
		tel, hasTel := readPaneTelemetry(suiteDir, r.Scene)
		isLocal := explicitLocal
		wallS := r.WallS
		childInfo[i].summary = r
		childInfo[i].hasTelemetry = hasTel
		childInfo[i].telemetry = tel
		if lerr == nil {
			b := bundle
			childInfo[i].bundle = &b
			isLocal = explicitLocal || b.Meta.EffectiveIsLocal()
			if b.Meta.WallSeconds > 0 {
				wallS = b.Meta.WallSeconds
			}
		}
		if hasTel {
			childInfo[i].directInput = tel.DirectInputTokens
			childInfo[i].directCachedInput = tel.DirectCachedInputTokens
			childInfo[i].directOutput = tel.DirectOutputTokens
			childInfo[i].directTotal = tel.DirectTotalTokens
			childInfo[i].hasDirect = tel.DirectInputTokens > 0 || tel.DirectCachedInputTokens > 0 || tel.DirectOutputTokens > 0 || tel.DirectTotalTokens > 0
		} else if childInfo[i].bundle != nil && childInfo[i].bundle.Meta.Usage != nil {
			u := childInfo[i].bundle.Meta.Usage
			if u.InputTokens > 0 || u.CachedInputTokens > 0 || u.OutputTokens > 0 || u.TotalTokens > 0 {
				childInfo[i].directInput = u.InputTokens
				childInfo[i].directCachedInput = u.CachedInputTokens
				childInfo[i].directOutput = u.OutputTokens
				childInfo[i].directTotal = u.TotalTokens
				childInfo[i].hasDirect = true
			}
		}
		metricsMatched := isLocal && (explicitMetrics || (hasTel && tel.SuiteMetricsMatched))
		childInfo[i].isLocal = isLocal
		childInfo[i].metricsMatched = metricsMatched
		childInfo[i].wallS = wallS
		if isLocal {
			localCount++
			if childInfo[i].bundle != nil {
				localIndices = append(localIndices, i)
				localWeights = append(localWeights, wallS)
			}
		} else {
			remoteHarnessOutTokens += childOutputTokens(&childInfo[i])
		}
	}
	parentPromptDelta, parentPromptOK := runner.ComputeSnapshotFamilyDelta(metricsBefore, metricsAfter, false)
	if !parentPromptOK || parentPromptDelta < 0 {
		parentPromptDelta = 0
	}
	parentGenDelta, parentGenOK := runner.ComputeSnapshotFamilyDelta(metricsBefore, metricsAfter, true)
	if !parentGenOK || parentGenDelta < 0 {
		parentGenDelta = 0
	}

	energyAlloc := make([]int64, len(results))
	if suiteEnergy != nil && suiteEnergy.EnergyWh > 0 && len(localIndices) > 0 {
		totalMilliWh := int64(math.Round(suiteEnergy.EnergyWh * 1000))
		shares := computeApportionmentShares(localWeights)
		split := apportionLargestRemainder(totalMilliWh, shares)
		for k, idx := range localIndices {
			energyAlloc[idx] = split[k]
		}
	}

	// Check parent-vs-child alias convergence per counter family: if parent's own rig scrapes
	// converged to a single consistent effective source ID, claim only the counter families that
	// parent actually observed (parentPromptOK / parentGenOK) for converged children so aliased
	// URLs never double-count while preserving valid child observations for any family missing
	// from parent's scrapes.
	parentBeforeEffID := ""
	if metricsBefore.OK {
		parentBeforeEffID = runner.NormalizeMetricsSourceID(metricsBefore.EffectiveSourceID)
	}
	parentAfterEffID := ""
	if metricsAfter.OK {
		parentAfterEffID = runner.NormalizeMetricsSourceID(metricsAfter.EffectiveSourceID)
	}
	parentEffectiveID := ""
	if parentBeforeEffID != "" && parentAfterEffID != "" {
		if parentBeforeEffID == parentAfterEffID {
			parentEffectiveID = parentBeforeEffID
		}
	} else if parentBeforeEffID != "" {
		parentEffectiveID = parentBeforeEffID
	} else if parentAfterEffID != "" {
		parentEffectiveID = parentAfterEffID
	}
	// Exact-matched children (SuiteMetricsMatched=true) are parent-owned ONLY for the counter
	// families that parent actually observed. For any missing parent family, they retain the
	// parent's configured/effective source identity so their direct reservations and wall-time
	// shares carry into overlapping alias-converged clusters on the same exporter.
	for i := range childInfo {
		if childInfo[i].metricsMatched {
			childInfo[i].promptParentOwned = parentPromptOK
			childInfo[i].genParentOwned = parentGenOK
			childInfo[i].matchedSourceID = suiteMetricsSourceID
			childInfo[i].matchedEffectiveID = parentEffectiveID
		}
	}
	if parentBeforeEffID != "" && parentBeforeEffID == parentAfterEffID && (parentPromptOK || parentGenOK) {
		var convergedIndices []int
		convergedSet := map[int]bool{}
		mergedCfgIDs := map[string]bool{}
		for i := range childInfo {
			c := &childInfo[i]
			if c.summary == nil || c.summary.RunID == "" || !c.isLocal || c.metricsMatched || !c.hasTelemetry {
				continue
			}
			if childSelfRotatedSource(c.telemetry) {
				continue
			}
			bEff, aEff := childObservedEffectiveIDs(c.telemetry)
			if bEff == parentBeforeEffID || aEff == parentBeforeEffID {
				convergedSet[i] = true
				convergedIndices = append(convergedIndices, i)
				if cfgID := runner.NormalizeMetricsSourceID(c.telemetry.MetricsSourceID); cfgID != "" {
					mergedCfgIDs[cfgID] = true
				}
			}
		}
		if len(mergedCfgIDs) > 0 {
			for i := range childInfo {
				c := &childInfo[i]
				if convergedSet[i] || c.summary == nil || c.summary.RunID == "" || !c.isLocal || c.metricsMatched || !c.hasTelemetry {
					continue
				}
				bEff, aEff := childObservedEffectiveIDs(c.telemetry)
				if bEff != "" || aEff != "" {
					continue
				}
				if cfgID := runner.NormalizeMetricsSourceID(c.telemetry.MetricsSourceID); cfgID != "" && mergedCfgIDs[cfgID] {
					convergedSet[i] = true
					convergedIndices = append(convergedIndices, i)
				}
			}
		}
		for _, idx := range convergedIndices {
			if parentPromptOK {
				childInfo[idx].promptParentOwned = true
			}
			if parentGenOK {
				childInfo[idx].genParentOwned = true
			}
		}
	}

	var parentPromptMembers, parentGenMembers []int
	for i := range childInfo {
		if childInfo[i].promptParentOwned {
			parentPromptMembers = append(parentPromptMembers, i)
		}
		if childInfo[i].genParentOwned {
			parentGenMembers = append(parentGenMembers, i)
		}
	}

	// Step 1: Backfill suite orchestration metadata and rig energy on every child bundle.
	for i, r := range results {
		if r == nil || r.RunID == "" || childInfo[i].bundle == nil {
			continue
		}
		backfillParallelSuiteBundle(&childInfo[i].bundle.Meta, r, suiteID, conc, codingWallS, explicitLocal, childInfo[i].metricsMatched, suiteEnergy, energyAlloc[i], 0, 0)
	}

	// Step 2: Attribute parent counter delta per family across parent-owned children (reserving
	// direct harness usage first, and resetting any fallback tokens on alias-converged children
	// only for families parent observed), then deduplicate/re-attribute overlapping independent
	// counter clusters for any remaining unowned families.
	if len(parentPromptMembers) > 0 {
		attributeCounterFamily(childInfo, parentPromptMembers, parentPromptDelta, false, explicitLocal, true)
	}
	var matchedGen int64
	if len(parentGenMembers) > 0 {
		matchedGen = attributeCounterFamily(childInfo, parentGenMembers, parentGenDelta, true, explicitLocal, true)
	}
	unmatchedLocalGen := deduplicateIndependentCounterClusters(childInfo, explicitLocal)

	// Step 3: Persist updated meta.json and <scene>.json for every child, and auto-submit if enabled.
	for i, r := range results {
		if r == nil || r.RunID == "" {
			continue
		}
		bundle := childInfo[i].bundle
		if bundle == nil {
			continue
		}

		_ = store.SaveMeta(bundle.Dir, bundle.Meta)

		if shouldSubmit && r.Error == "" {
			if bundle.Eval == nil || !bundle.Eval.Passed {
				fmt.Printf("SKIP auto-submit: run did not pass eval (%s)\n", runLabel(bundle.Meta))
			} else {
				fmt.Printf("▶ Auto-submitting %s to %s…\n", runLabel(bundle.Meta), cfg.CloudURL)
				bundle.Judge = nil
				res, serr := client.Submit(cfg.CloudURL, cfg.CloudToken, *bundle)
				if serr != nil {
					fmt.Fprintf(os.Stderr, "WARN: auto-submit failed for %s: %v\n", runLabel(bundle.Meta), serr)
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

	aggGen := matchedGen + unmatchedLocalGen + remoteHarnessOutTokens
	var aggTokS float64
	if aggGen > 0 && codingWallS > 0 {
		aggTokS = math.Round((float64(aggGen)/codingWallS)*10) / 10
	}
	var reportEnergy *runstore.EnergyInfo
	if localCount > 0 {
		reportEnergy = suiteEnergy
	}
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
	suiteEnergyMon.WarnIfUnmeasured(os.Stderr)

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
