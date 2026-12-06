// Package runner prepares clean task workspaces, records hardware & git metrics, and runs any harness.
package runner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"automagik.si/lmark/internal/harness"
	"automagik.si/lmark/internal/hud"
	"automagik.si/lmark/internal/runstore"
	"automagik.si/lmark/internal/tasks"
)

// SuiteChildTelemetry carries local-only parallel suite coordination telemetry written by a
// child worker to <suiteDir>/<scene>.telemetry.json for its parent orchestrator.
// Only opaque SHA-256 source identifiers and SHA-256 hashed Prometheus series keys (never raw
// URLs, credentials, query strings, or raw label values) are stored here, and none of these
// fields are ever persisted into meta.json, <scene>.json, or suite.json.
type SuiteChildTelemetry struct {
	SuiteMetricsMatched        bool               `json:"suite_metrics_matched"`
	MetricsSourceID            string             `json:"metrics_source_id,omitempty"`
	MetricsBeforeEffectiveID   string             `json:"metrics_before_effective_id,omitempty"`
	MetricsAfterEffectiveID    string             `json:"metrics_after_effective_id,omitempty"`
	MetricsBeforeOK            bool               `json:"metrics_before_ok,omitempty"`
	MetricsAfterOK             bool               `json:"metrics_after_ok,omitempty"`
	MetricsBeforeHasPrompt     bool               `json:"metrics_before_has_prompt,omitempty"`
	MetricsBeforeHasGen        bool               `json:"metrics_before_has_gen,omitempty"`
	MetricsAfterHasPrompt      bool               `json:"metrics_after_has_prompt,omitempty"`
	MetricsAfterHasGen         bool               `json:"metrics_after_has_gen,omitempty"`
	MetricsBeforePromptInvalid bool               `json:"metrics_before_prompt_invalid,omitempty"`
	MetricsBeforeGenInvalid    bool               `json:"metrics_before_gen_invalid,omitempty"`
	MetricsAfterPromptInvalid  bool               `json:"metrics_after_prompt_invalid,omitempty"`
	MetricsAfterGenInvalid     bool               `json:"metrics_after_gen_invalid,omitempty"`
	MetricsBeforePrompt        float64            `json:"metrics_before_prompt,omitempty"`
	MetricsBeforeGen           float64            `json:"metrics_before_gen,omitempty"`
	MetricsAfterPrompt         float64            `json:"metrics_after_prompt,omitempty"`
	MetricsAfterGen            float64            `json:"metrics_after_gen,omitempty"`
	MetricsBeforePromptSeries  map[string]float64 `json:"metrics_before_prompt_series,omitempty"`
	MetricsBeforeGenSeries     map[string]float64 `json:"metrics_before_gen_series,omitempty"`
	MetricsAfterPromptSeries   map[string]float64 `json:"metrics_after_prompt_series,omitempty"`
	MetricsAfterGenSeries      map[string]float64 `json:"metrics_after_gen_series,omitempty"`
	MetricsStartUnixNS         int64              `json:"metrics_start_unix_ns,omitempty"`
	MetricsEndUnixNS           int64              `json:"metrics_end_unix_ns,omitempty"`
	MetricsBeforeStartNS       int64              `json:"metrics_before_start_unix_ns,omitempty"`
	MetricsBeforeEndNS         int64              `json:"metrics_before_end_unix_ns,omitempty"`
	MetricsAfterStartNS        int64              `json:"metrics_after_start_unix_ns,omitempty"`
	MetricsAfterEndNS          int64              `json:"metrics_after_end_unix_ns,omitempty"`
	DirectInputTokens          int64              `json:"direct_input_tokens,omitempty"`
	DirectCachedInputTokens    int64              `json:"direct_cached_input_tokens,omitempty"`
	DirectOutputTokens         int64              `json:"direct_output_tokens,omitempty"`
	DirectTotalTokens          int64              `json:"direct_total_tokens,omitempty"`
	UsedMetricsFallback        bool               `json:"used_metrics_fallback,omitempty"`
}

type RunRequest struct {
	Task             tasks.Task
	User             string
	Harness          string
	Profile          string
	Model            string
	Effort           string
	Yolo             bool
	Headless         bool
	CustomCmd        string
	DisableHUD       bool
	IsLocal          bool
	ManualCostUSD    float64
	PowerCmd         string
	ManualWatts      float64
	KWhRateUSD       float64
	VLLMMetricsURL   string
	SuiteID          string
	SuiteConcurrency int
	SkipPower            bool
	SkipMetrics          bool
	SuiteMetricsSourceID string               // optional opaque SHA-256 suite metrics source ID from parent orchestrator
	SuiteMetricsURL      string               // optional legacy raw suite metrics URL (converted to opaque source ID)
	SuiteTelemetry       *SuiteChildTelemetry // optional local-only coordination output for parallel suite parent
	Recipe           *runstore.RecipeInfo
}

// runAgent launches the agent inside the HUD; tests replace it to simulate a failing HUD.
var runAgent = hud.Run

// localityHint reports whether a run is local before its run ID is minted: an explicit
// flag, recipe-declared GPUs, resolved local endpoint, or (when not explicitly remote) a local route hint.
func localityHint(req RunRequest, modelLabel string) bool {
	recipeHasGPUs := req.Recipe != nil && strings.TrimSpace(req.Recipe.HardwareGPUs) != ""
	modelHintLocal := runstore.ModelHintsLocal(modelLabel) || (req.Recipe != nil && runstore.ModelHintsLocal(req.Recipe.Model))
	endpointIsLocal, explicitRemote, _ := ResolveEndpointLocality(TelemetryOpts{
		Harness:         req.Harness,
		Profile:         req.Profile,
		Model:           modelLabel,
		RawModel:        strings.TrimSpace(req.Model),
		RawModelSet:     true,
		IsLocalOverride: req.IsLocal,
		ManualCostUSD:   req.ManualCostUSD,
		PowerCmd:        req.PowerCmd,
		ManualWatts:     req.ManualWatts,
		KWhRateUSD:      req.KWhRateUSD,
		VLLMMetricsURL:  req.VLLMMetricsURL,
	})
	return req.IsLocal || recipeHasGPUs || endpointIsLocal || (!explicitRemote && modelHintLocal)
}

// Execute prepares a private staging run directory (outside the readable store), runs the agent
// inside the HUD PTY in its workspace, cleans up whatever the agent left beside the workspace,
// collects workspace stats and saves meta.json. Only once that cleanup has succeeded is the run
// published to ~/.lmark/runs/<task>/<id> with one rename; a run whose cleanup failed stays in
// staging, where Store.Load and Store.List never see it.
func Execute(ctx context.Context, store *runstore.Store, req RunRequest) (runstore.RunBundle, error) {
	modelLabel := req.Model
	if modelLabel == "" {
		modelLabel = "default"
	}
	recipeLocal := req.Recipe != nil && strings.TrimSpace(req.Recipe.HardwareGPUs) != ""
	hintLocal := localityHint(req, modelLabel)
	initialPublicModel := runstore.CanonicalModel(modelLabel, req.Recipe, hintLocal)

	runID, runDir, finalDir, err := store.ReserveStagingRunDir(req.Task.ID, req.Harness, initialPublicModel)
	if err != nil {
		return runstore.RunBundle{}, err
	}
	workDir := filepath.Join(runDir, "workspace")
	var extraConfigRelPaths []string
	scrubNeeded := true
	defer func() {
		if scrubNeeded && workDir != "" {
			_ = scrubWorkspaceRuntimeConfig(workDir, extraConfigRelPaths)
		}
	}()

	// Copy starter workspace & scene rail.json if declared
	if req.Task.StarterDir != "" || len(req.Task.RailBytes) > 0 {
		if err := req.Task.CopyStarter(workDir); err != nil {
			return runstore.RunBundle{}, err
		}
	}

	telOpts := TelemetryOpts{
		Harness:         req.Harness,
		Profile:         req.Profile,
		Model:           modelLabel,
		RawModel:        strings.TrimSpace(req.Model),
		RawModelSet:     true,
		WorkDir:         workDir,
		IsLocalOverride: req.IsLocal,
		ManualCostUSD:   req.ManualCostUSD,
		PowerCmd:        req.PowerCmd,
		ManualWatts:     req.ManualWatts,
		KWhRateUSD:      req.KWhRateUSD,
		VLLMMetricsURL:  req.VLLMMetricsURL,
	}
	modelHintLocal := runstore.ModelHintsLocal(modelLabel) || (req.Recipe != nil && runstore.ModelHintsLocal(req.Recipe.Model))
	hLower := strings.ToLower(strings.TrimSpace(req.Harness))
	isQwenHarness := hLower == "qwen" || hLower == "qwen-code"

	var (
		qwenSettingsSnap harness.QwenSettings
		endpointIsLocal  bool
		explicitRemote   bool
		vllmMetricsURL   string
	)
	if isQwenHarness {
		// Load effective Qwen settings ONCE after staging so endpoint locality, public model,
		// run ID re-reservation, and QwenRuntimeDir all derive from a single snapshot.
		qwenSettingsSnap, _ = harness.LoadEffectiveQwenSettings(workDir)
		endpointIsLocal, explicitRemote, vllmMetricsURL = ResolveEndpointLocalityWithSettings(telOpts, qwenSettingsSnap)
	} else {
		endpointIsLocal, explicitRemote, vllmMetricsURL = ResolveEndpointLocality(telOpts)
	}
	extraConfigRelPaths = mergeWorkspaceRelPaths(qwenSettingsSnap.WorkspaceLocalConfigRelPaths, harness.QwenWorkspaceLocalConfigRelPaths(workDir))
	effectiveIsLocal := req.IsLocal || recipeLocal || endpointIsLocal || (!explicitRemote && modelHintLocal)
	endpointLocality := ""
	if endpointIsLocal {
		endpointLocality = "local"
	} else if explicitRemote && !effectiveIsLocal {
		endpointLocality = "remote"
	}
	finalPublicModel := runstore.CanonicalModel(modelLabel, req.Recipe, effectiveIsLocal)

	// If child-workspace context (e.g., trusted workspace .qwen/settings.json or workspace-relative
	// QWEN_HOME inside starter) changed the resolved public model identity, reserve a matching
	// staging directory while keeping the single pre-captured settings snapshot.
	if finalPublicModel != initialPublicModel {
		reservedPublicModel := finalPublicModel
		oldRunDir := runDir
		newRunID, newRunDir, newFinalDir, rerr := store.ReserveStagingRunDir(req.Task.ID, req.Harness, reservedPublicModel)
		if rerr != nil {
			_ = os.RemoveAll(oldRunDir)
			return runstore.RunBundle{}, rerr
		}
		newWorkDir := filepath.Join(newRunDir, "workspace")
		if req.Task.StarterDir != "" || len(req.Task.RailBytes) > 0 {
			if cerr := req.Task.CopyStarter(newWorkDir); cerr != nil {
				_ = os.RemoveAll(oldRunDir)
				_ = os.RemoveAll(newRunDir)
				return runstore.RunBundle{}, cerr
			}
		}
		_ = os.RemoveAll(oldRunDir)
		runID, runDir, finalDir, workDir = newRunID, newRunDir, newFinalDir, newWorkDir
		telOpts.WorkDir = workDir
		extraConfigRelPaths = mergeWorkspaceRelPaths(extraConfigRelPaths, harness.QwenWorkspaceLocalConfigRelPaths(workDir))
		if isQwenHarness {
			endpointIsLocal, explicitRemote, vllmMetricsURL = ResolveEndpointLocalityWithSettings(telOpts, qwenSettingsSnap)
			effectiveIsLocal = req.IsLocal || recipeLocal || endpointIsLocal || (!explicitRemote && modelHintLocal)
			endpointLocality = ""
			if endpointIsLocal {
				endpointLocality = "local"
			} else if explicitRemote && !effectiveIsLocal {
				endpointLocality = "remote"
			}
			finalPublicModel = runstore.CanonicalModel(modelLabel, req.Recipe, effectiveIsLocal)
		}
		if finalPublicModel != reservedPublicModel {
			_ = os.RemoveAll(runDir)
			return runstore.RunBundle{}, fmt.Errorf("reserved public model %q drifted to %q", reservedPublicModel, finalPublicModel)
		}
	}

	// When a recipe's declared model replaces the route the run was produced through (e.g.
	// "local/alex-swarm" serving Qwen weights), remember the route's host-neutral form so the
	// submission can carry it and judge-independence checks still see it.
	// The route itself is also kept as ProducingRoute, which a later recipe replacement
	// (submit --recipe) does not reorder or drop.
	var modelAliases []string
	var producingRoute string
	if origRoute := runstore.CanonicalModel(modelLabel, nil, effectiveIsLocal); origRoute != "" && origRoute != "default" {
		producingRoute = origRoute
		if origRoute != finalPublicModel {
			modelAliases = runstore.AddModelAliases(nil, origRoute)
		}
	}

	promptFile := filepath.Join(workDir, "PROMPT.md")
	if err := os.WriteFile(promptFile, []byte(req.Task.Prompt), 0o644); err != nil {
		return runstore.RunBundle{}, err
	}
	initGitRepo(workDir, extraConfigRelPaths...)
	if isQwenHarness {
		telOpts.QwenRuntimeDir = harness.QwenRuntimeDirFromSettings(qwenSettingsSnap, workDir)
	}

	var hVer string
	if info, ok := harness.Lookup(req.Harness); ok {
		hVer = info.Version
	}

	effort := strings.TrimSpace(req.Effort)
	if len(harness.DefaultEfforts(req.Harness)) == 0 {
		effort = ""
	}

	launchOpts := harness.LaunchOpts{
		Harness:    req.Harness,
		Profile:    req.Profile,
		Model:      req.Model,
		Effort:     effort,
		Yolo:       req.Yolo,
		Headless:   req.Headless,
		Prompt:     req.Task.Prompt,
		PromptFile: promptFile,
		CustomCmd:  req.CustomCmd,
		WorkDir:    workDir,
	}
	if isQwenHarness {
		launchOpts.QwenSettings = &qwenSettingsSnap
	}
	argv, err := harness.BuildCommand(launchOpts)
	if err != nil {
		return runstore.RunBundle{}, err
	}

	hw := DetectHardware()
	if req.Recipe != nil && strings.TrimSpace(req.Recipe.HardwareGPUs) != "" {
		hw.GPU = strings.TrimSpace(req.Recipe.HardwareGPUs)
		if req.Recipe.HardwareVRAMGiB > 0 {
			hw.GPUVRAM = fmt.Sprintf("%d GiB", req.Recipe.HardwareVRAMGiB)
		}
	}

	meta := runstore.RunMeta{
		ID:               runID,
		Task:             req.Task.ID,
		SuiteVersion:     req.Task.SuiteVersion,
		TaskVersion:      req.Task.TaskVersion,
		ProtocolVersion:  req.Task.ProtocolVersion,
		User:             req.User,
		Harness:          req.Harness,
		HarnessVersion:   hVer,
		Model:            finalPublicModel,
		ModelAliases:     modelAliases,
		ProducingRoute:   producingRoute,
		IsLocal:          effectiveIsLocal,
		EndpointLocality: endpointLocality,
		Effort:           effort,
		StartedAt:        time.Now().UTC(),
		Hardware:         hw,
		Recipe:           req.Recipe,
	}
	if err := store.SaveMeta(runDir, meta); err != nil {
		return runstore.RunBundle{}, err
	}
	// Seal what the runner wrote so an agent edit, replacement or hard link is detected later.
	seal, err := sealMeta(filepath.Join(runDir, "meta.json"))
	if err != nil {
		return runstore.RunBundle{}, err
	}

	suiteMetricsKey := NormalizeMetricsSourceID(req.SuiteMetricsSourceID)
	if suiteMetricsKey == "" {
		suiteMetricsKey = NormalizeMetricsSourceID(os.Getenv("REALISM_BENCH_SUITE_METRICS_SOURCE_ID"))
	}
	if suiteMetricsKey == "" {
		suiteMetricsKey = MetricsSourceID(req.SuiteMetricsURL)
	}
	if suiteMetricsKey == "" {
		suiteMetricsKey = MetricsSourceID(os.Getenv("REALISM_BENCH_SUITE_METRICS_URL"))
	}
	childMetricsURL := CanonicalMetricsURL(vllmMetricsURL)
	childMetricsKey := MetricsSourceID(childMetricsURL)
	suiteMetricsMatched := !req.SkipMetrics && endpointIsLocal && childMetricsKey != "" && suiteMetricsKey != "" && childMetricsKey == suiteMetricsKey
	skipChildMetrics := req.SkipMetrics || suiteMetricsMatched

	var (
		vllmBefore           vllmSnapshot
		metricsStartNS       int64
		metricsBeforeStartNS int64
		metricsBeforeEndNS   int64
	)
	if !skipChildMetrics && childMetricsURL != "" {
		metricsBeforeStartNS = time.Now().UnixNano()
		metricsStartNS = metricsBeforeStartNS
		vllmBefore = scrapeVLLMMetrics(childMetricsURL)
		metricsBeforeEndNS = time.Now().UnixNano()
	}
	var energyMon *EnergyMonitor
	if !req.SkipPower {
		energyMon = StartEnergyMonitor(telOpts, effectiveIsLocal)
	}

	var res hud.Result
	if req.Harness == "manual" {
		fmt.Printf("\nWorkspace ready: %s\n", workDir)
		fmt.Printf("Prompt file:     %s\n", promptFile)
		fmt.Print("Open this folder in your IDE/agent, run PROMPT.md, and press Enter here when finished...")
		t0 := time.Now()
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		t1 := time.Now()
		res = hud.Result{ExitCode: 0, StartedAt: t0, EndedAt: t1, WallS: t1.Sub(t0).Seconds()}
	} else {
		env := []string{
			"REALISM_BENCH_ACTIVE_RUN=1",
			"REALISM_BENCH_RUN_ID=" + runID,
			"REALISM_BENCH_PROMPT_FILE=" + promptFile,
			"REALISM_BENCH_PROMPT=" + req.Task.Prompt,
			"LMARK_RUN_ID=" + runID,
			"LMARK_PROMPT_FILE=" + promptFile,
			"LMARK_PROMPT=" + req.Task.Prompt,
		}
		if exe, eerr := os.Executable(); eerr == nil && exe != "" {
			binDir, binPath := ensureIsolatedCLI(store.Root, exe)
			env = append(env, "REALISM_BENCH_BIN="+binPath)
			if newPath := prependDirToPath(binDir, os.Getenv("PATH")); newPath != "" {
				env = append(env, "PATH="+newPath)
			}
		}
		if req.Yolo {
			env = append(env, "DSH_PERMISSION_MODE=danger-full-access")
		}
		res, err = runAgent(ctx, argv, hud.Options{
			WorkDir:    workDir,
			Task:       req.Task.ID,
			User:       req.User,
			Harness:    req.Harness,
			Model:      modelLabel,
			Effort:     effort,
			RunID:      runID,
			DisableHUD: req.DisableHUD,
			Env:        env,
		})
		if err != nil {
			_ = energyMon.Stop(0)
			// Even a failed agent run is published so eval or submit can load it later, but only
			// after the same cleanup; a cleanup failure is reported with the run error and the
			// run stays unpublished in staging.
			if serr := secureRunDirAfterAgent(store, runDir, meta, seal); serr != nil {
				return runstore.RunBundle{}, errors.Join(err, unpublishedRunError(runDir, serr))
			}
			scrubPaths := mergeWorkspaceRelPaths(extraConfigRelPaths, harness.QwenWorkspaceLocalConfigRelPaths(workDir))
			scrubErr := scrubWorkspaceRuntimeConfig(workDir, scrubPaths)
			scrubNeeded = false
			if scrubErr != nil {
				return runstore.RunBundle{}, errors.Join(err, unpublishedRunError(runDir, fmt.Errorf("scrub workspace runtime config: %w", scrubErr)))
			}
			if perr := store.PublishStagedRunDir(runDir, finalDir); perr != nil {
				return runstore.RunBundle{}, errors.Join(err, unpublishedRunError(runDir, perr))
			}
			return runstore.RunBundle{}, err
		}
	}

	// Anything the agent wrote into the run directory outside workspace/ (a forged judge.json,
	// eval.json, showcase.mp4, an edited meta.json, ...) is moved aside before any metadata is
	// recorded.
	if err := secureRunDirAfterAgent(store, runDir, meta, seal); err != nil {
		_ = energyMon.Stop(0)
		return runstore.RunBundle{}, unpublishedRunError(runDir, err)
	}

	// Telemetry (harness session files are matched on the agent's working directory) and
	// workspace stats are collected while the workspace is still at the staged path the agent
	// ran in; the run is published only after its final meta.json is written.
	energyInfo := energyMon.Stop(res.WallS)
	var (
		vllmAfter           vllmSnapshot
		metricsEndNS        int64
		metricsAfterStartNS int64
		metricsAfterEndNS   int64
	)
	if !skipChildMetrics && childMetricsURL != "" {
		metricsAfterStartNS = time.Now().UnixNano()
		vllmAfter = scrapeVLLMMetrics(childMetricsURL)
		metricsAfterEndNS = time.Now().UnixNano()
		metricsEndNS = metricsAfterEndNS
	}
	usageInfo, directMeta := collectUsageWithDirectMeta(telOpts, res.StartedAt, res.EndedAt, effectiveIsLocal, vllmBefore, vllmAfter, energyInfo)
	orchInfo := CollectOrchestration(telOpts, res.StartedAt, res.EndedAt, res.WallS, usageInfo, req.SuiteID, req.SuiteConcurrency)

	if req.SuiteTelemetry != nil {
		scrapedSourceID := ""
		if !skipChildMetrics && childMetricsKey != "" {
			scrapedSourceID = childMetricsKey
		}
		beforeOK := !skipChildMetrics && scrapedSourceID != "" && vllmBefore.ok
		afterOK := !skipChildMetrics && scrapedSourceID != "" && vllmAfter.ok
		beforeEffID := ""
		afterEffID := ""
		if beforeOK {
			beforeEffID = NormalizeMetricsSourceID(vllmBefore.effectiveSourceID)
		}
		if afterOK {
			afterEffID = NormalizeMetricsSourceID(vllmAfter.effectiveSourceID)
		}
		var (
			beforePromptSeries map[string]float64
			beforeGenSeries    map[string]float64
			afterPromptSeries  map[string]float64
			afterGenSeries     map[string]float64
		)
		if beforeOK && vllmBefore.hasPrompt {
			beforePromptSeries = hashSeriesMap(vllmBefore.promptSeries)
		}
		if beforeOK && vllmBefore.hasGen {
			beforeGenSeries = hashSeriesMap(vllmBefore.genSeries)
		}
		if afterOK && vllmAfter.hasPrompt {
			afterPromptSeries = hashSeriesMap(vllmAfter.promptSeries)
		}
		if afterOK && vllmAfter.hasGen {
			afterGenSeries = hashSeriesMap(vllmAfter.genSeries)
		}
		*req.SuiteTelemetry = SuiteChildTelemetry{
			SuiteMetricsMatched:        suiteMetricsMatched,
			MetricsSourceID:            scrapedSourceID,
			MetricsBeforeEffectiveID:   beforeEffID,
			MetricsAfterEffectiveID:    afterEffID,
			MetricsBeforeOK:            beforeOK,
			MetricsAfterOK:             afterOK,
			MetricsBeforeHasPrompt:     beforeOK && vllmBefore.hasPrompt,
			MetricsBeforeHasGen:        beforeOK && vllmBefore.hasGen,
			MetricsAfterHasPrompt:      afterOK && vllmAfter.hasPrompt,
			MetricsAfterHasGen:         afterOK && vllmAfter.hasGen,
			MetricsBeforePromptInvalid: beforeOK && vllmBefore.promptInvalid,
			MetricsBeforeGenInvalid:    beforeOK && vllmBefore.genInvalid,
			MetricsAfterPromptInvalid:  afterOK && vllmAfter.promptInvalid,
			MetricsAfterGenInvalid:     afterOK && vllmAfter.genInvalid,
			MetricsBeforePrompt:        vllmBefore.promptTokens,
			MetricsBeforeGen:           vllmBefore.genTokens,
			MetricsAfterPrompt:         vllmAfter.promptTokens,
			MetricsAfterGen:            vllmAfter.genTokens,
			MetricsBeforePromptSeries:  beforePromptSeries,
			MetricsBeforeGenSeries:     beforeGenSeries,
			MetricsAfterPromptSeries:   afterPromptSeries,
			MetricsAfterGenSeries:      afterGenSeries,
			MetricsStartUnixNS:         metricsStartNS,
			MetricsEndUnixNS:           metricsEndNS,
			MetricsBeforeStartNS:       metricsBeforeStartNS,
			MetricsBeforeEndNS:         metricsBeforeEndNS,
			MetricsAfterStartNS:        metricsAfterStartNS,
			MetricsAfterEndNS:          metricsAfterEndNS,
			DirectInputTokens:          directMeta.directInputTokens,
			DirectCachedInputTokens:    directMeta.directCachedInputTokens,
			DirectOutputTokens:         directMeta.directOutputTokens,
			DirectTotalTokens:          directMeta.directTotalTokens,
			UsedMetricsFallback:        directMeta.usedMetricsFallback,
		}
	}

	scrubPaths := mergeWorkspaceRelPaths(extraConfigRelPaths, harness.QwenWorkspaceLocalConfigRelPaths(workDir))
	scrubErr := scrubWorkspaceRuntimeConfig(workDir, scrubPaths)
	scrubNeeded = false
	if scrubErr != nil {
		return runstore.RunBundle{}, unpublishedRunError(runDir, fmt.Errorf("scrub workspace runtime config: %w", scrubErr))
	}

	files, loc, commits := collectWorkspaceStats(workDir)
	meta.EndedAt = res.EndedAt.UTC()
	meta.WallSeconds = round1(res.WallS)
	meta.ExitCode = res.ExitCode
	meta.FilesChanged = files
	meta.SourceLOC = loc
	meta.Commits = commits
	meta.Usage = usageInfo
	meta.Energy = energyInfo
	meta.Orchestration = orchInfo
	if err := store.SaveMeta(runDir, meta); err != nil {
		return runstore.RunBundle{}, unpublishedRunError(runDir, err)
	}
	if err := store.PublishStagedRunDir(runDir, finalDir); err != nil {
		return runstore.RunBundle{}, unpublishedRunError(runDir, err)
	}
	return runstore.RunBundle{Meta: meta, Dir: finalDir}, nil
}

// unpublishedRunError reports that a run was kept in staging (never published to the readable
// store) and where it is, so its leftovers can be inspected.
func unpublishedRunError(stageDir string, err error) error {
	return fmt.Errorf("run not published, left in %s: %w", stageDir, err)
}

// quarantineDirPrefix starts the name of the private folder (created fresh, mode 0700, by
// os.MkdirTemp) that holds anything an agent wrote outside its workspace. store.Load never reads
// it, so forged reports there are inert but kept as evidence.
const quarantineDirPrefix = ".quarantine-"

// runScaffoldDirs are the directories store.ReserveStagingRunDir creates before the agent starts;
// they stay in place while they are still empty real directories, because then the agent left
// them alone.
var runScaffoldDirs = map[string]bool{"screenshots": true, "offrail": true, "segments": true}

// quarantineAgentEscapeArtifacts moves every entry directly inside runDir other than workspace/
// (a real directory), meta.json (a regular file, kept only when keepMeta is set) and still-empty
// scaffold directories into a fresh private runDir/.quarantine-*/ directory, so a judge.json,
// eval.json, media file, symlink or edited meta.json that the agent planted from its workspace is
// never loaded as part of the run. Nothing is deleted. A pre-existing .quarantine* entry is
// agent-made too, whatever its permissions, and is moved inside the fresh directory with its
// contents. Every entry is attempted; it returns the sorted names it moved and all move errors
// joined. A clean run creates no quarantine directory.
func quarantineAgentEscapeArtifacts(runDir string, keepMeta bool) ([]string, error) {
	entries, err := os.ReadDir(runDir)
	if err != nil {
		return nil, err
	}
	var suspects []string
	for _, e := range entries {
		name := e.Name()
		full := filepath.Join(runDir, name)
		// workspace/ and meta.json stay only as what the runner made: a real directory and a
		// regular file. A symlink in their place would redirect later writes out of the run.
		switch {
		case name == "workspace":
			if st, err := os.Lstat(full); err == nil && st.IsDir() {
				continue
			}
		case name == "meta.json" && keepMeta:
			if st, err := os.Lstat(full); err == nil && st.Mode().IsRegular() {
				continue
			}
		case runScaffoldDirs[name] && isEmptyRealDir(full):
			continue
		}
		suspects = append(suspects, name)
	}
	if len(suspects) == 0 {
		return nil, nil
	}
	qDir, err := os.MkdirTemp(runDir, quarantineDirPrefix)
	if err != nil {
		return nil, fmt.Errorf("create quarantine: %w", err)
	}
	var moved []string
	var errs []error
	for _, name := range suspects {
		if err := os.Rename(filepath.Join(runDir, name), filepath.Join(qDir, name)); err != nil {
			errs = append(errs, err)
			continue
		}
		moved = append(moved, name)
	}
	sort.Strings(moved)
	if len(moved) > 0 {
		fmt.Fprintf(os.Stderr, "WARN: agent wrote outside its workspace; moved %s into %s (not loaded as part of the run)\n",
			strings.Join(moved, ", "), qDir)
	}
	return moved, errors.Join(errs...)
}

// isEmptyRealDir reports whether path is a directory (not a symlink to one) with no entries.
func isEmptyRealDir(path string) bool {
	st, err := os.Lstat(path)
	if err != nil || !st.IsDir() {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	names, err := f.Readdirnames(1)
	return len(names) == 0 && err == io.EOF
}

func DetectHardware() runstore.HardwareInfo {
	hw := runstore.HardwareInfo{
		OS:   runtime.GOOS,
		Arch: runtime.GOARCH,
	}
	if runtime.GOOS == "linux" {
		if raw, err := os.ReadFile("/proc/cpuinfo"); err == nil {
			for _, ln := range strings.Split(string(raw), "\n") {
				if strings.HasPrefix(ln, "model name") {
					if parts := strings.SplitN(ln, ":", 2); len(parts) == 2 {
						hw.CPU = strings.TrimSpace(parts[1])
						break
					}
				}
			}
		}
		if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
			for _, ln := range strings.Split(string(raw), "\n") {
				if strings.HasPrefix(ln, "MemTotal:") {
					fields := strings.Fields(ln)
					if len(fields) >= 2 {
						if kb, err := strconv.Atoi(fields[1]); err == nil {
							hw.RAMGiB = (kb + 524288) / 1048576
						}
					}
					break
				}
			}
		}
	} else if runtime.GOOS == "darwin" {
		if out, err := exec.Command("sysctl", "-n", "machdep.cpu.brand_string").Output(); err == nil {
			hw.CPU = strings.TrimSpace(string(out))
		}
		if out, err := exec.Command("sysctl", "-n", "hw.memsize").Output(); err == nil {
			if b, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64); err == nil {
				hw.RAMGiB = int((b + 536870912) / 1073741824)
			}
		}
	}
	// Try nvidia-smi for discrete GPUs
	if out, err := exec.Command("nvidia-smi", "--query-gpu=name,memory.total", "--format=csv,noheader").Output(); err == nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(lines) > 0 && strings.TrimSpace(lines[0]) != "" {
			parts := strings.Split(lines[0], ",")
			name := strings.TrimSpace(parts[0])
			if len(lines) > 1 {
				hw.GPU = fmt.Sprintf("%dx %s", len(lines), name)
			} else {
				hw.GPU = name
			}
			if len(parts) >= 2 {
				hw.GPUVRAM = strings.TrimSpace(parts[1])
			}
		}
	}
	return hw
}

func isWorkspaceDotEnvName(name string) bool {
	return name == ".env" || strings.HasPrefix(name, ".env.")
}

func mergeWorkspaceRelPaths(lists ...[]string) []string {
	seen := map[string]bool{}
	for _, list := range lists {
		for _, raw := range list {
			rel := filepath.ToSlash(filepath.Clean(strings.TrimSpace(raw)))
			if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") || filepath.IsAbs(raw) {
				continue
			}
			seen[rel] = true
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for rel := range seen {
		out = append(out, rel)
	}
	sort.Strings(out)
	return out
}

func removeNonDirEntrySafe(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if st.IsDir() {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// scrubWorkspaceRuntimeConfig removes staged Qwen runtime config and dotenv files
// (.qwen/settings.json, .qwen/.env*, .env, .env.*, plus any workspace-local Qwen config
// paths in extraRelPaths strictly inside workDir) after the agent and telemetry complete
// so starter credentials are never retained in published run workspaces. Any failure other
// than os.ErrNotExist is returned so callers refuse to publish an unscrubbed run.
func scrubWorkspaceRuntimeConfig(workDir string, extraRelPaths []string) error {
	st, err := os.Lstat(workDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("workspace %q is not a directory", workDir)
	}
	var errs []error
	entries, err := os.ReadDir(workDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if isWorkspaceDotEnvName(e.Name()) {
			if rerr := removeNonDirEntrySafe(filepath.Join(workDir, e.Name())); rerr != nil {
				errs = append(errs, rerr)
			}
		}
	}

	qwenDir := filepath.Join(workDir, ".qwen")
	if qst, lerr := os.Lstat(qwenDir); lerr != nil {
		if !errors.Is(lerr, os.ErrNotExist) {
			errs = append(errs, lerr)
		}
	} else if qst.Mode()&os.ModeSymlink != 0 {
		if rerr := os.Remove(qwenDir); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			errs = append(errs, rerr)
		}
	} else if qst.IsDir() {
		qEntries, rerr := os.ReadDir(qwenDir)
		if rerr != nil {
			if !errors.Is(rerr, os.ErrNotExist) {
				errs = append(errs, rerr)
			}
		} else {
			for _, e := range qEntries {
				name := e.Name()
				if name == "settings.json" || name == "trustedFolders.json" || isWorkspaceDotEnvName(name) {
					if derr := removeNonDirEntrySafe(filepath.Join(qwenDir, name)); derr != nil {
						errs = append(errs, derr)
					}
				}
			}
			remaining, rerr := os.ReadDir(qwenDir)
			if rerr != nil {
				if !errors.Is(rerr, os.ErrNotExist) {
					errs = append(errs, rerr)
				}
			} else if len(remaining) == 0 {
				if derr := os.Remove(qwenDir); derr != nil && !errors.Is(derr, os.ErrNotExist) {
					errs = append(errs, derr)
				}
			}
		}
	}

	pruneDirs := map[string]bool{}
	for _, rawRel := range extraRelPaths {
		rel := filepath.ToSlash(filepath.Clean(strings.TrimSpace(rawRel)))
		if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") || filepath.IsAbs(rawRel) {
			continue
		}
		parts := strings.Split(rel, "/")
		cur := workDir
		blocked := false
		for _, seg := range parts[:len(parts)-1] {
			if seg == "" || seg == "." || seg == ".." {
				blocked = true
				break
			}
			cur = filepath.Join(cur, seg)
			ast, lerr := os.Lstat(cur)
			if lerr != nil {
				if !errors.Is(lerr, os.ErrNotExist) {
					errs = append(errs, lerr)
				}
				blocked = true
				break
			}
			if ast.Mode()&os.ModeSymlink != 0 || !ast.IsDir() {
				// Never traverse through a symlink out of workDir.
				blocked = true
				break
			}
		}
		if blocked {
			continue
		}
		target := filepath.Join(cur, parts[len(parts)-1])
		tst, lerr := os.Lstat(target)
		if lerr != nil {
			if !errors.Is(lerr, os.ErrNotExist) {
				errs = append(errs, lerr)
			}
			continue
		}
		if tst.IsDir() {
			continue
		}
		if rerr := os.Remove(target); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			errs = append(errs, rerr)
			continue
		}
		for d := len(parts) - 1; d >= 1; d-- {
			anc := filepath.Join(append([]string{workDir}, parts[:d]...)...)
			pruneDirs[anc] = true
		}
	}

	if len(pruneDirs) > 0 {
		dirs := make([]string, 0, len(pruneDirs))
		for d := range pruneDirs {
			dirs = append(dirs, d)
		}
		sort.Slice(dirs, func(i, j int) bool {
			di := strings.Count(filepath.ToSlash(dirs[i]), "/")
			dj := strings.Count(filepath.ToSlash(dirs[j]), "/")
			if di != dj {
				return di > dj
			}
			return len(dirs[i]) > len(dirs[j])
		})
		for _, d := range dirs {
			dst, lerr := os.Lstat(d)
			if lerr != nil {
				if !errors.Is(lerr, os.ErrNotExist) {
					errs = append(errs, lerr)
				}
				continue
			}
			if dst.Mode()&os.ModeSymlink != 0 || !dst.IsDir() {
				continue
			}
			remaining, rerr := os.ReadDir(d)
			if rerr != nil {
				if !errors.Is(rerr, os.ErrNotExist) {
					errs = append(errs, rerr)
				}
				continue
			}
			if len(remaining) == 0 {
				if derr := os.Remove(d); derr != nil && !errors.Is(derr, os.ErrNotExist) {
					errs = append(errs, derr)
				}
			}
		}
	}

	return errors.Join(errs...)
}

func escapeGitExcludePattern(rel string) string {
	var b strings.Builder
	b.WriteByte('/')
	for i := 0; i < len(rel); i++ {
		c := rel[i]
		switch c {
		case '\\', '*', '?', '[', ']':
			b.WriteByte('\\')
		case ' ':
			if i == len(rel)-1 {
				b.WriteByte('\\')
			}
		}
		b.WriteByte(c)
	}
	return b.String()
}

func writeWorkspaceGitExclude(dir string, extraRelPaths []string) {
	infoDir := filepath.Join(dir, ".git", "info")
	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		return
	}
	excludePath := filepath.Join(infoDir, "exclude")
	existing, _ := os.ReadFile(excludePath)
	var b strings.Builder
	b.Write(existing)
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		b.WriteByte('\n')
	}
	b.WriteString(".qwen/\n.qwen\n.env\n.env.*\n")
	for _, rel := range mergeWorkspaceRelPaths(extraRelPaths) {
		b.WriteString(escapeGitExcludePattern(rel))
		b.WriteByte('\n')
	}
	_ = os.WriteFile(excludePath, []byte(b.String()), 0o644)
}

func initGitRepo(dir string, extraRelPaths ...string) {
	runQuiet(dir, "git", "init", "-q")
	cleanExtras := mergeWorkspaceRelPaths(extraRelPaths)
	writeWorkspaceGitExclude(dir, cleanExtras)
	runQuiet(dir, "git", "config", "user.name", "lmark")
	runQuiet(dir, "git", "config", "user.email", "lmark@local")
	addArgs := []string{"add", "--", ".", ":(exclude).qwen", ":(exclude).qwen/**", ":(exclude).env", ":(exclude).env.*"}
	for _, rel := range cleanExtras {
		addArgs = append(addArgs, ":(exclude,literal)"+rel)
	}
	runQuiet(dir, "git", addArgs...)
	runQuiet(dir, "git", "commit", "-q", "-m", "lmark: initial workspace", "--allow-empty")
}

func runQuiet(dir, name string, args ...string) {
	c := exec.Command(name, args...)
	c.Dir = dir
	_ = c.Run()
}

// HasWorkspaceChanges returns true if the agent modified or added at least one source/project
// file relative to the initial starter commit (ignoring install/build artifacts like node_modules,
// dist, .realism-bench, and package-lock.json, plus workspace-local Qwen config files).
func HasWorkspaceChanges(workDir string) bool {
	if _, err := os.Stat(filepath.Join(workDir, ".git")); err != nil {
		return true // non-git workspace: cannot prove untouched, allow eval
	}
	extraIgnored := make(map[string]bool)
	for _, rel := range harness.QwenWorkspaceLocalConfigRelPaths(workDir) {
		extraIgnored[rel] = true
	}
	isIgnored := func(p string) bool {
		p = strings.Trim(strings.TrimSpace(p), `"`)
		p = filepath.ToSlash(p)
		if p == "" || p == "package-lock.json" || p == ".gitignore" || isWorkspaceDotEnvName(p) || extraIgnored[p] {
			return true
		}
		for _, prefix := range []string{"node_modules/", "dist/", ".realism-bench/", ".git/", ".qwen/"} {
			if strings.HasPrefix(p, prefix) || p == strings.TrimSuffix(prefix, "/") {
				return true
			}
		}
		return false
	}

	// 1. Check committed changes since the initial workspace commit
	revCmd := exec.Command("git", "rev-list", "--max-parents=0", "HEAD")
	revCmd.Dir = workDir
	if rootOut, err := revCmd.Output(); err == nil {
		roots := strings.Fields(string(rootOut))
		if len(roots) > 0 {
			diffCmd := exec.Command("git", "diff", "--name-only", roots[0], "HEAD")
			diffCmd.Dir = workDir
			if diffOut, err := diffCmd.Output(); err == nil {
				for _, line := range strings.Split(string(diffOut), "\n") {
					if !isIgnored(line) {
						return true
					}
				}
			}
		}
	}

	// 2. Check uncommitted tracked & untracked working-tree changes
	stCmd := exec.Command("git", "status", "--porcelain", "-uall")
	stCmd.Dir = workDir
	stOut, err := stCmd.Output()
	if err != nil {
		return true
	}
	for _, line := range strings.Split(string(stOut), "\n") {
		if len(line) < 4 {
			continue
		}
		p := strings.TrimSpace(line[3:])
		if idx := strings.Index(p, " -> "); idx >= 0 {
			p = p[idx+4:]
		}
		if !isIgnored(p) {
			return true
		}
	}
	return false
}

func collectWorkspaceStats(root string) (files, loc, commits int) {
	if out, err := exec.Command("git", "-C", root, "rev-list", "--count", "HEAD").Output(); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(out))); err == nil && n > 0 {
			commits = n - 1
		}
	}
	exts := map[string]bool{
		".js": true, ".mjs": true, ".cjs": true, ".ts": true, ".tsx": true, ".jsx": true,
		".wgsl": true, ".glsl": true, ".css": true, ".html": true, ".go": true, ".py": true, ".rs": true,
	}
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			n := d.Name()
			if n == ".git" || n == "node_modules" || n == "dist" || n == "build" || n == "fixtures" || n == "brand" {
				return filepath.SkipDir
			}
			return nil
		}
		if !exts[strings.ToLower(filepath.Ext(d.Name()))] {
			return nil
		}
		files++
		if raw, err := os.ReadFile(path); err == nil {
			for _, b := range raw {
				if b == '\n' {
					loc++
				}
			}
		}
		return nil
	})
	return files, loc, commits
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil || rel == "." {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.Create(target)
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
}

func round1(v float64) float64 {
	return float64(int(v*10+0.5)) / 10
}

// ensureIsolatedCLI stages the running realism-bench binary inside <storeRoot>/bin/realism-bench
// (hardlinked when on the same filesystem, copied otherwise, atomically replaced) so child agents
// invoking `which realism-bench` or `realism-bench check` never see or wander into a dev repo path.
func ensureIsolatedCLI(storeRoot, exe string) (binDir, binPath string) {
	fallbackDir := filepath.Dir(exe)
	if strings.TrimSpace(storeRoot) == "" || strings.TrimSpace(exe) == "" {
		return fallbackDir, exe
	}
	binDir = filepath.Join(storeRoot, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return fallbackDir, exe
	}
	binName := "realism-bench"
	if runtime.GOOS == "windows" {
		binName = "realism-bench.exe"
	}
	dst := filepath.Join(binDir, binName)
	srcInfo, err := os.Stat(exe)
	if err != nil {
		return fallbackDir, exe
	}
	if dstInfo, derr := os.Stat(dst); derr == nil {
		if os.SameFile(srcInfo, dstInfo) || (srcInfo.Size() == dstInfo.Size() && srcInfo.ModTime().Equal(dstInfo.ModTime())) {
			return binDir, dst
		}
	}
	tmp := filepath.Join(binDir, fmt.Sprintf(".%s.tmp.%d.%d", binName, os.Getpid(), time.Now().UnixNano()))
	staged := false
	if err := os.Link(exe, tmp); err == nil {
		staged = true
	} else {
		if in, oerr := os.Open(exe); oerr == nil {
			if out, cerr := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755); cerr == nil {
				if _, cpErr := io.Copy(out, in); cpErr == nil {
					staged = true
				}
				_ = out.Close()
			}
			_ = in.Close()
			if staged {
				_ = os.Chtimes(tmp, srcInfo.ModTime(), srcInfo.ModTime())
			}
		}
	}
	if !staged {
		_ = os.Remove(tmp)
		return fallbackDir, exe
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return fallbackDir, exe
	}
	return binDir, dst
}

// prependDirToPath places dir at the front of curPath so child agents and subagents
// always find the exact running realism-bench binary for `realism-bench shot` / `check`,
// even when invoked directly from a local build path like `./bin/realism-bench`.
func prependDirToPath(dir, curPath string) string {
	dir = filepath.Clean(strings.TrimSpace(dir))
	if dir == "" || dir == "." {
		return curPath
	}
	parts := filepath.SplitList(curPath)
	out := make([]string, 0, len(parts)+1)
	out = append(out, dir)
	for _, p := range parts {
		if p == "" || filepath.Clean(p) == dir {
			continue
		}
		out = append(out, p)
	}
	return strings.Join(out, string(os.PathListSeparator))
}
