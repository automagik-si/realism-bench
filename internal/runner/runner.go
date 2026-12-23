// Package runner prepares clean task workspaces, records hardware & git metrics, and runs any harness.
package runner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/harness"
	"github.com/automagik-si/realism-bench/v2/internal/hud"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/sandbox"
	"github.com/automagik-si/realism-bench/v2/internal/scenefile"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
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
	Task                 tasks.Task
	User                 string
	Harness              string
	Profile              string
	Model                string
	OrchestratorModel    string
	WorkerModel          string
	VerifierModel        string
	Effort               string
	Yolo                 bool
	Headless             bool
	CustomCmd            string
	DisableHUD           bool
	IsLocal              bool
	ManualCostUSD        float64
	PowerCmd             string
	ManualWatts          float64
	KWhRateUSD           float64
	VLLMMetricsURL       string
	SuiteID              string
	SuiteConcurrency     int
	SkipPower            bool
	SkipMetrics          bool
	SuiteMetricsSourceID string               // optional opaque SHA-256 suite metrics source ID from parent orchestrator
	SuiteMetricsURL      string               // optional legacy raw suite metrics URL (converted to opaque source ID)
	SuiteTelemetry       *SuiteChildTelemetry // optional local-only coordination output for parallel suite parent
	Recipe               *runstore.RecipeInfo
	Sandbox              string // auto | on | off; empty means $REALISM_BENCH_SANDBOX, then auto
	SandboxBind          string // extra paths for sandbox.ParseBinds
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
	sandboxed, sandboxBinds, err := resolveSandbox(req)
	if err != nil {
		return runstore.RunBundle{}, err
	}
	// Materialize the isolated CLI binary (<store>/bin/realism-bench) ONCE before locality
	// hinting and the staging convergence loop so operator overrides targeting
	// <store>/bin/realism-bench or <store>/bin/realism-bench/ observe the exact same
	// runner-owned file on disk as the launched child process.
	var isolatedBinDir, isolatedBinPath string
	if req.Harness != "manual" {
		if exe, eerr := os.Executable(); eerr == nil && exe != "" {
			isolatedBinDir, isolatedBinPath = ensureIsolatedCLI(store.Root, exe)
		}
	}

	recipeLocal := req.Recipe != nil && strings.TrimSpace(req.Recipe.HardwareGPUs) != ""
	hintLocal := localityHint(req, modelLabel)
	reservedPublicModel := runstore.CanonicalModel(modelLabel, req.Recipe, hintLocal)

	runID, runDir, finalDir, err := store.ReserveStagingRunDir(req.Task.ID, req.Harness, reservedPublicModel)
	if err != nil {
		return runstore.RunBundle{}, err
	}
	workDir := filepath.Join(runDir, "workspace")
	var (
		wsRoot              *os.Root
		wsInfo              os.FileInfo
		extraConfigRelPaths []string
		extraHomeRelDirs    []string
		preHomeRoots        map[string]*os.Root
	)
	defer func() {
		closePinnedHomeRoots(preHomeRoots)
		preHomeRoots = nil
		if wsRoot != nil {
			_ = wsRoot.Close()
		}
	}()
	scrubNeeded := true
	defer func() {
		if scrubNeeded && wsRoot != nil {
			_, _ = scrubWorkspaceRuntimeConfigInRoot(wsRoot, extraConfigRelPaths, extraHomeRelDirs, preHomeRoots)
		}
		closePinnedHomeRoots(preHomeRoots)
		preHomeRoots = nil
	}()

	telOpts := TelemetryOpts{
		Harness:           req.Harness,
		Profile:           req.Profile,
		Model:             modelLabel,
		RawModel:          strings.TrimSpace(req.Model),
		RawModelSet:       true,
		OrchestratorModel: strings.TrimSpace(req.OrchestratorModel),
		WorkerModel:       strings.TrimSpace(req.WorkerModel),
		VerifierModel:     strings.TrimSpace(req.VerifierModel),
		WorkDir:           workDir,
		IsLocalOverride:   req.IsLocal,
		ManualCostUSD:     req.ManualCostUSD,
		PowerCmd:          req.PowerCmd,
		ManualWatts:       req.ManualWatts,
		KWhRateUSD:        req.KWhRateUSD,
		VLLMMetricsURL:    req.VLLMMetricsURL,
	}
	modelHintLocal := runstore.ModelHintsLocal(modelLabel) || (req.Recipe != nil && runstore.ModelHintsLocal(req.Recipe.Model))
	hLower := strings.ToLower(strings.TrimSpace(req.Harness))
	isQwenHarness := hLower == "qwen" || hLower == "qwen-code"

	var (
		qwenSettingsSnap harness.QwenSettings
		qwenSettingsErr  error
		endpointIsLocal  bool
		explicitRemote   bool
		vllmMetricsURL   string
		effectiveIsLocal bool
		endpointLocality string
		finalPublicModel string
		promptFile       string
		prevRunDirs      []string
	)

	refuseBlockingFIFO := func(blockingErr error) (runstore.RunBundle, error) {
		closePinnedHomeRoots(preHomeRoots)
		preHomeRoots = nil
		if wsRoot != nil {
			_ = wsRoot.Close()
			wsRoot = nil
		}
		scrubNeeded = false
		retErr := fmt.Errorf("refusing to launch Qwen with blocking FIFO config path: %w", blockingErr)
		if rmErr := os.RemoveAll(runDir); rmErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("remove staging dir: %w", rmErr))
		}
		return runstore.RunBundle{}, retErr
	}

	// Stage, initialize PROMPT.md, .git, and initial meta.json, then evaluate authoritative Qwen
	// settings/locality in a bounded convergence loop (up to 3 attempts). Re-evaluating after
	// all runner-owned files (<store>/bin/realism-bench, PROMPT.md, .git, meta.json) exist
	// ensures operator overrides referencing runner-created entries match the child process, and
	// re-evaluating after re-reservation (without reusing discarded staging directories) ensures
	// overrides referencing an earlier staging path converge cleanly in the actual launch workspace.
	const maxStagingAttempts = 3
	for attempt := 0; attempt < maxStagingAttempts; attempt++ {
		telOpts.WorkDir = workDir
		extraConfigRelPaths = nil
		extraHomeRelDirs = nil
		qwenSettingsSnap = harness.QwenSettings{}
		qwenSettingsErr = nil
		endpointIsLocal, explicitRemote, vllmMetricsURL = false, false, ""

		// Copy starter workspace & scene rail.json if declared
		if req.Task.StarterDir != "" || len(req.Task.RailBytes) > 0 {
			if err := req.Task.CopyStarter(workDir); err != nil {
				scrubNeeded = false
				if rmErr := os.RemoveAll(runDir); rmErr != nil {
					err = errors.Join(err, fmt.Errorf("remove partial staging dir: %w", rmErr))
				}
				return runstore.RunBundle{}, err
			}
		}

		// Open ONE pinned *os.Root workspace handle and record its directory identity so
		// discovery, post-run cleanup, and pre-publication identity verification all operate
		// on the exact same directory inode.
		wsRoot, wsInfo, err = openPinnedWorkspaceRoot(workDir)
		if err != nil {
			scrubNeeded = false
			return runstore.RunBundle{}, unpublishedRunError(runDir, fmt.Errorf("pin workspace root: %w", err))
		}

		// Run pre-Git discovery & security validation BEFORE writing PROMPT.md or initializing
		// Git so workspace-local Qwen configs/homes are always excluded from the initial commit.
		var preQwenSnap harness.QwenSettings
		if isQwenHarness {
			preQwenSnap, _ = harness.LoadEffectiveQwenSettingsInRoot(wsRoot, workDir)
			if preQwenSnap.BlockingIOErr != nil {
				return refuseBlockingFIFO(preQwenSnap.BlockingIOErr)
			}
			if preQwenSnap.WorkspaceDiscoveryErr != nil {
				scrubNeeded = false
				return runstore.RunBundle{}, unpublishedRunError(runDir, fmt.Errorf("discover workspace runtime config: %w", preQwenSnap.WorkspaceDiscoveryErr))
			}
		}
		discovered, derr := harness.DiscoverAndPinWorkspaceLocalQwenConfigInRoot(wsRoot, workDir)
		if derr != nil {
			scrubNeeded = false
			return runstore.RunBundle{}, unpublishedRunError(runDir, fmt.Errorf("discover workspace runtime config: %w", derr))
		}
		preHomeRoots = discovered.HomeRoots
		if err := validateWorkspaceConfigPaths(
			[][]string{preQwenSnap.WorkspaceLocalConfigRelPaths, discovered.RelPaths},
			[][]string{preQwenSnap.WorkspaceLocalHomeRelDirs, discovered.HomeRelDirs},
		); err != nil {
			scrubNeeded = false
			return runstore.RunBundle{}, unpublishedRunError(runDir, err)
		}
		extraConfigRelPaths = mergeWorkspaceRelPaths(preQwenSnap.WorkspaceLocalConfigRelPaths, discovered.RelPaths)
		extraHomeRelDirs = mergeWorkspaceHomeRelDirs(preQwenSnap.WorkspaceLocalHomeRelDirs, discovered.HomeRelDirs)
		if err := validateNoProtectedCoreInodeCollisionInRoot(wsRoot, extraConfigRelPaths, extraHomeRelDirs); err != nil {
			scrubNeeded = false
			return runstore.RunBundle{}, unpublishedRunError(runDir, err)
		}
		if starterDir, ok, serr := req.Task.DiskStarterDir(); serr == nil && ok {
			if starterRoot, oerr := os.OpenRoot(starterDir); oerr == nil {
				ierr := validateNoProtectedCoreInodeCollisionInRoot(starterRoot, extraConfigRelPaths, extraHomeRelDirs)
				_ = starterRoot.Close()
				if ierr != nil {
					scrubNeeded = false
					return runstore.RunBundle{}, unpublishedRunError(runDir, ierr)
				}
			}
		}

		promptFile = filepath.Join(workDir, "PROMPT.md")
		if err := os.WriteFile(promptFile, []byte(req.Task.Prompt), 0o644); err != nil {
			return runstore.RunBundle{}, err
		}
		if err := initGitRepoWithHomesInRoot(wsRoot, workDir, extraHomeRelDirs, extraConfigRelPaths); err != nil {
			scrubNeeded = false
			return runstore.RunBundle{}, unpublishedRunError(runDir, fmt.Errorf("initialize workspace git repo: %w", err))
		}

		// Materialize initial meta.json in runDir BEFORE the authoritative Qwen settings
		// snapshot so operator overrides targeting ../meta.json or ../meta.json/ observe the
		// exact same runner-owned file on disk as the launched child process. The complete
		// final meta.json is saved and sealed immediately after convergence.
		initialMeta := runstore.RunMeta{
			ID:              runID,
			Task:            req.Task.ID,
			SuiteVersion:    req.Task.SuiteVersion,
			TaskVersion:     req.Task.TaskVersion,
			ProtocolVersion: req.Task.ProtocolVersion,
			User:            req.User,
			Harness:         req.Harness,
			Model:           reservedPublicModel,
		}
		if err := store.SaveMeta(runDir, initialMeta); err != nil {
			return runstore.RunBundle{}, err
		}

		if isQwenHarness {
			// Take the authoritative post-setup Qwen settings snapshot AFTER <store>/bin/realism-bench,
			// PROMPT.md, .git, and meta.json exist in this exact launch workspace so endpoint locality,
			// public model, runtime dir, and launch options match what the child process will load.
			qwenSettingsSnap, qwenSettingsErr = harness.LoadEffectiveQwenSettingsInRoot(wsRoot, workDir)
			if qwenSettingsSnap.BlockingIOErr != nil {
				return refuseBlockingFIFO(qwenSettingsSnap.BlockingIOErr)
			}
			if qwenSettingsSnap.WorkspaceDiscoveryErr != nil {
				scrubNeeded = false
				return runstore.RunBundle{}, unpublishedRunError(runDir, fmt.Errorf("discover workspace runtime config: %w", qwenSettingsSnap.WorkspaceDiscoveryErr))
			}
			if err := validateWorkspaceConfigPaths(
				[][]string{qwenSettingsSnap.WorkspaceLocalConfigRelPaths},
				[][]string{qwenSettingsSnap.WorkspaceLocalHomeRelDirs},
			); err != nil {
				scrubNeeded = false
				return runstore.RunBundle{}, unpublishedRunError(runDir, err)
			}
			extraConfigRelPaths = mergeWorkspaceRelPaths(extraConfigRelPaths, qwenSettingsSnap.WorkspaceLocalConfigRelPaths)
			extraHomeRelDirs = mergeWorkspaceHomeRelDirs(extraHomeRelDirs, qwenSettingsSnap.WorkspaceLocalHomeRelDirs)
			if err := validateNoProtectedCoreInodeCollisionInRoot(wsRoot, extraConfigRelPaths, extraHomeRelDirs); err != nil {
				scrubNeeded = false
				return runstore.RunBundle{}, unpublishedRunError(runDir, err)
			}
			if qwenSettingsErr == nil || errors.Is(qwenSettingsErr, os.ErrNotExist) {
				endpointIsLocal, explicitRemote, vllmMetricsURL = ResolveEndpointLocalityWithSettings(telOpts, qwenSettingsSnap)
			} else {
				endpointIsLocal, explicitRemote, vllmMetricsURL = false, false, ""
			}
		} else {
			endpointIsLocal, explicitRemote, vllmMetricsURL = ResolveEndpointLocality(telOpts)
		}

		effectiveIsLocal = req.IsLocal || recipeLocal || endpointIsLocal || (!explicitRemote && modelHintLocal)
		endpointLocality = ""
		if endpointIsLocal {
			endpointLocality = "local"
		} else if explicitRemote && !effectiveIsLocal {
			endpointLocality = "remote"
		}
		finalPublicModel = runstore.CanonicalModel(modelLabel, req.Recipe, effectiveIsLocal)

		if finalPublicModel == reservedPublicModel {
			break
		}

		closePinnedHomeRoots(preHomeRoots)
		preHomeRoots = nil
		_ = wsRoot.Close()
		wsRoot = nil

		if attempt == maxStagingAttempts-1 {
			scrubNeeded = false
			_ = os.RemoveAll(runDir)
			return runstore.RunBundle{}, fmt.Errorf("reserved public model %q drifted to %q", reservedPublicModel, finalPublicModel)
		}

		// Reserve a fresh staging directory for finalPublicModel that cannot collide with
		// either current runDir (kept on disk during reservation) or any previously discarded
		// staging dirs (briefly claimed via empty 0700 placeholders during reservation only).
		oldRunDir := runDir
		var tempPlaceholders []string
		for _, d := range prevRunDirs {
			if mkErr := os.Mkdir(d, 0o700); mkErr == nil {
				tempPlaceholders = append(tempPlaceholders, d)
			}
		}
		newRunID, newRunDir, newFinalDir, rerr := store.ReserveStagingRunDir(req.Task.ID, req.Harness, finalPublicModel)
		for _, d := range tempPlaceholders {
			_ = os.Remove(d)
		}
		if rerr != nil {
			scrubNeeded = false
			_ = os.RemoveAll(oldRunDir)
			return runstore.RunBundle{}, rerr
		}
		if rmErr := os.RemoveAll(oldRunDir); rmErr != nil {
			scrubNeeded = false
			if rmNewErr := os.RemoveAll(newRunDir); rmNewErr != nil {
				rmErr = errors.Join(rmErr, fmt.Errorf("remove new staging dir: %w", rmNewErr))
			}
			return runstore.RunBundle{}, fmt.Errorf("remove previous staging dir: %w", rmErr)
		}
		prevRunDirs = append(prevRunDirs, oldRunDir)
		runID, runDir, finalDir = newRunID, newRunDir, newFinalDir
		workDir = filepath.Join(runDir, "workspace")
		reservedPublicModel = finalPublicModel
	}

	// When a recipe's declared model replaces the route the run was produced through (e.g.
	// "local/alex-swarm" serving Qwen weights), remember the route's host-neutral form so the
	// submission can carry it and judge-independence checks still see it.
	// The route itself is also kept as ProducingRoute, which a later recipe replacement
	// (submit --recipe) does not reorder or drop. A path that would leave a folder in it stays as it
	// is, so that the client can refuse to upload it.
	var modelAliases []string
	var producingRoute string
	if origRoute := runstore.CanonicalModel(modelLabel, nil, effectiveIsLocal); origRoute != "" && origRoute != "default" {
		producingRoute = runstore.RouteToRecord(modelLabel, effectiveIsLocal)
		if origRoute != finalPublicModel {
			modelAliases = runstore.AddModelAliases(nil, origRoute)
		}
	}

	var (
		qwenDiagExact      []harness.NodeDiagnosticOutput
		qwenDiagPatterns   []harness.NodeDiagnosticOutput
		starterFileSet     map[string]bool
		starterFilesLoaded bool
	)
	if isQwenHarness {
		telOpts.QwenRuntimeDir = harness.QwenRuntimeDirFromSettings(qwenSettingsSnap, workDir)
		telOpts.QwenRuntimeDirs = harness.QwenCandidateRuntimeDirsFromSettings(qwenSettingsSnap, workDir)
		qwenDiagExact, qwenDiagPatterns = harness.QwenLauncherDiagnosticOutputs(nil, workDir)
		if len(qwenDiagExact) > 0 || len(qwenDiagPatterns) > 0 {
			if req.Task.StarterDir == "" {
				starterFilesLoaded = true
			} else if files, lerr := req.Task.ListStarterFiles(); lerr == nil {
				starterFileSet = make(map[string]bool, len(files))
				for _, rel := range files {
					starterFileSet[rel] = true
				}
				starterFilesLoaded = true
			}
		}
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
		Sandbox:          "none",
	}
	if sandboxed {
		meta.Sandbox = "bwrap"
	}
	if err := store.SaveMeta(runDir, meta); err != nil {
		return runstore.RunBundle{}, err
	}
	// Seal what the runner wrote so an agent edit, replacement or hard link is detected later.
	seal, err := sealMeta(filepath.Join(runDir, "meta.json"))
	if err != nil {
		return runstore.RunBundle{}, err
	}

	var agentSandbox *sandbox.Sandbox
	if sandboxed {
		agentSandbox, err = sandbox.Prepare(sandbox.Request{
			StoreRoot: store.Root,
			WorkDir:   workDir,
			Harness:   req.Harness,
			Profile:   req.Profile,
			CustomCmd: req.CustomCmd,
			Binary:    argv[0],
			CLIPath:   isolatedBinPath,
			TasksDir:  tasks.FindTasksDir(),
			QwenDirs:  dirsOutside(workDir, telOpts.QwenRuntimeDirs),
			Binds:     sandboxBinds,
		})
		if err != nil {
			return runstore.RunBundle{}, unpublishedRunError(runDir, err)
		}
		defer func() { _ = agentSandbox.Finish() }()
		argv = agentSandbox.Wrap(argv)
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
		if req.Recipe != nil {
			telOpts.HardwareGPUs = req.Recipe.HardwareGPUs
		}
		if isQwenHarness {
			telOpts.QwenSettings = &qwenSettingsSnap
		}
		energyMon = StartEnergyMonitor(telOpts, effectiveIsLocal)
		energyMon.WarnIfUnmeasured(os.Stderr)
	}

	var res hud.Result
	codingStartNS := time.Now().UnixNano()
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
		if isolatedBinPath != "" {
			env = append(env, "REALISM_BENCH_BIN="+isolatedBinPath)
			if newPath := prependDirToPath(isolatedBinDir, os.Getenv("PATH")); newPath != "" {
				env = append(env, "PATH="+newPath)
			}
		}
		if req.Yolo {
			env = append(env, "DSH_PERMISSION_MODE=danger-full-access")
		}
		baseEnv := agentBaseEnv(os.Environ(), storedCloudToken(store.Root))
		if agentSandbox != nil {
			baseEnv = sandbox.DropPersonalEnv(baseEnv)
			env = append(env, agentSandbox.Env()...)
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
			BaseEnv:    baseEnv,
		})
		// The agent is gone; put its session logs where telemetry looks for them.
		if ferr := agentSandbox.Finish(); ferr != nil {
			fmt.Fprintf(os.Stderr, "WARN: %v (token and cost telemetry may be missing)\n", ferr)
		}
		if err != nil {
			_ = energyMon.Stop(0)
			// Even a failed agent run is published so eval or submit can load it later, but only
			// after the same cleanup; a cleanup failure is reported with the run error and the
			// run stays unpublished in staging.
			if serr := secureRunDirAfterAgent(store, runDir, meta, seal); serr != nil {
				return runstore.RunBundle{}, errors.Join(err, unpublishedRunError(runDir, serr))
			}
			postDiscover, derr := harness.DiscoverWorkspaceLocalQwenConfigInRoot(wsRoot, workDir)
			if derr != nil {
				return runstore.RunBundle{}, errors.Join(err, unpublishedRunError(runDir, fmt.Errorf("discover workspace runtime config: %w", derr)))
			}
			if verr := validateNoProtectedCoreCollision(postDiscover.RelPaths); verr != nil {
				scrubNeeded = false
				return runstore.RunBundle{}, errors.Join(err, unpublishedRunError(runDir, verr))
			}
			scrubPaths := mergeWorkspaceRelPaths(extraConfigRelPaths, postDiscover.RelPaths)
			allHomeRelDirs := mergeWorkspaceHomeRelDirs(extraHomeRelDirs, postDiscover.HomeRelDirs)
			scrubbedPaths, scrubErr := scrubWorkspaceRuntimeConfigInRoot(wsRoot, scrubPaths, allHomeRelDirs, preHomeRoots)
			scrubNeeded = false
			if scrubErr != nil {
				return runstore.RunBundle{}, errors.Join(err, unpublishedRunError(runDir, fmt.Errorf("scrub workspace runtime config: %w", scrubErr)))
			}
			allSensitivePaths := mergeWorkspaceRelPaths(scrubPaths, scrubbedPaths)
			if ierr := verifyWorkspaceIdentity(wsInfo, workDir); ierr != nil {
				return runstore.RunBundle{}, errors.Join(err, unpublishedRunError(runDir, ierr))
			}
			if ierr := verifyPreLaunchHomeIdentitiesInRoot(wsRoot, preHomeRoots); ierr != nil {
				return runstore.RunBundle{}, errors.Join(err, unpublishedRunError(runDir, ierr))
			}
			if gerr := verifyNoSensitivePathsInGit(workDir, allSensitivePaths, allHomeRelDirs); gerr != nil {
				return runstore.RunBundle{}, errors.Join(err, unpublishedRunError(runDir, gerr))
			}
			if rerr := writeWorkspaceGitResetAttributesInRoot(wsRoot, workDir, false); rerr != nil {
				return runstore.RunBundle{}, errors.Join(err, unpublishedRunError(runDir, rerr))
			}
			var verifiedDiags []runstore.StarterExcludedDiagnostic
			if starterFilesLoaded && (len(qwenDiagExact) > 0 || len(qwenDiagPatterns) > 0) {
				verifiedDiags = collectVerifiedDiagnosticsInRoot(wsRoot, qwenDiagExact, qwenDiagPatterns, starterFileSet)
			}
			if merr := runstore.WriteStarterExcludedManifestWithDiagnostics(runDir, allSensitivePaths, verifiedDiags); merr != nil {
				return runstore.RunBundle{}, errors.Join(err, unpublishedRunError(runDir, fmt.Errorf("write starter excluded manifest: %w", merr)))
			}
			if ierr := verifyWorkspaceIdentity(wsInfo, workDir); ierr != nil {
				return runstore.RunBundle{}, errors.Join(err, unpublishedRunError(runDir, ierr))
			}
			if ierr := verifyPreLaunchHomeIdentitiesInRoot(wsRoot, preHomeRoots); ierr != nil {
				return runstore.RunBundle{}, errors.Join(err, unpublishedRunError(runDir, ierr))
			}
			if perr := store.PublishStagedRunDir(runDir, finalDir); perr != nil {
				return runstore.RunBundle{}, errors.Join(err, unpublishedRunError(runDir, perr))
			}
			return runstore.RunBundle{}, err
		}
	}
	codingEndNS := time.Now().UnixNano()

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
	energyMon.WarnIfUnmeasured(os.Stderr) // again: the agent's screen has scrolled the first one away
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
	if orchInfo != nil && strings.TrimSpace(orchInfo.OrchestratorModel) == "" {
		if pub := meta.PublicModel(); pub != "" && !runstore.IsPlaceholderModel(pub) {
			orchInfo.OrchestratorModel = pub
			orchInfo.OrchestratorModelSource = "fallback"
		}
	}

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
		startNS := metricsStartNS
		if startNS == 0 {
			if !res.StartedAt.IsZero() {
				startNS = res.StartedAt.UnixNano()
			} else {
				startNS = codingStartNS
			}
		}
		endNS := metricsEndNS
		if endNS == 0 {
			if !res.EndedAt.IsZero() {
				endNS = res.EndedAt.UnixNano()
			} else {
				endNS = codingEndNS
			}
		}
		if endNS < startNS {
			endNS = startNS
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
			MetricsStartUnixNS:         startNS,
			MetricsEndUnixNS:           endNS,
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

	postDiscover, derr := harness.DiscoverWorkspaceLocalQwenConfigInRoot(wsRoot, workDir)
	if derr != nil {
		return runstore.RunBundle{}, unpublishedRunError(runDir, fmt.Errorf("discover workspace runtime config: %w", derr))
	}
	if verr := validateNoProtectedCoreCollision(postDiscover.RelPaths); verr != nil {
		scrubNeeded = false
		return runstore.RunBundle{}, unpublishedRunError(runDir, verr)
	}
	scrubPaths := mergeWorkspaceRelPaths(extraConfigRelPaths, postDiscover.RelPaths)
	allHomeRelDirs := mergeWorkspaceHomeRelDirs(extraHomeRelDirs, postDiscover.HomeRelDirs)
	scrubbedPaths, scrubErr := scrubWorkspaceRuntimeConfigInRoot(wsRoot, scrubPaths, allHomeRelDirs, preHomeRoots)
	scrubNeeded = false
	if scrubErr != nil {
		return runstore.RunBundle{}, unpublishedRunError(runDir, fmt.Errorf("scrub workspace runtime config: %w", scrubErr))
	}
	allSensitivePaths := mergeWorkspaceRelPaths(scrubPaths, scrubbedPaths)
	if ierr := verifyWorkspaceIdentity(wsInfo, workDir); ierr != nil {
		return runstore.RunBundle{}, unpublishedRunError(runDir, ierr)
	}
	if ierr := verifyPreLaunchHomeIdentitiesInRoot(wsRoot, preHomeRoots); ierr != nil {
		return runstore.RunBundle{}, unpublishedRunError(runDir, ierr)
	}
	if gerr := verifyNoSensitivePathsInGit(workDir, allSensitivePaths, allHomeRelDirs); gerr != nil {
		return runstore.RunBundle{}, unpublishedRunError(runDir, gerr)
	}
	if rerr := writeWorkspaceGitResetAttributesInRoot(wsRoot, workDir, false); rerr != nil {
		return runstore.RunBundle{}, unpublishedRunError(runDir, rerr)
	}
	var verifiedDiags []runstore.StarterExcludedDiagnostic
	if starterFilesLoaded && (len(qwenDiagExact) > 0 || len(qwenDiagPatterns) > 0) {
		verifiedDiags = collectVerifiedDiagnosticsInRoot(wsRoot, qwenDiagExact, qwenDiagPatterns, starterFileSet)
	}
	if merr := runstore.WriteStarterExcludedManifestWithDiagnostics(runDir, allSensitivePaths, verifiedDiags); merr != nil {
		return runstore.RunBundle{}, unpublishedRunError(runDir, fmt.Errorf("write starter excluded manifest: %w", merr))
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
	if err := verifyWorkspaceIdentity(wsInfo, workDir); err != nil {
		return runstore.RunBundle{}, unpublishedRunError(runDir, err)
	}
	if err := verifyPreLaunchHomeIdentitiesInRoot(wsRoot, preHomeRoots); err != nil {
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

func openPinnedWorkspaceRoot(workDir string) (*os.Root, os.FileInfo, error) {
	if workDir == "" {
		return nil, nil, fmt.Errorf("workspace directory is empty")
	}
	linfo, err := os.Lstat(workDir)
	if err != nil {
		return nil, nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
		return nil, nil, fmt.Errorf("workspace %q is not a real directory", workDir)
	}
	root, err := os.OpenRoot(workDir)
	if err != nil {
		return nil, nil, err
	}
	info, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, nil, err
	}
	if !info.IsDir() || !os.SameFile(linfo, info) {
		_ = root.Close()
		return nil, nil, fmt.Errorf("workspace %q identity changed while opening pinned root", workDir)
	}
	return root, info, nil
}

// verifyWorkspaceIdentity proves right before publication that workDir still resolves to the
// exact same real directory inode pinned by wsRoot during discovery and cleanup.
func verifyWorkspaceIdentity(pinnedInfo os.FileInfo, workDir string) error {
	if pinnedInfo == nil {
		return fmt.Errorf("missing pinned workspace identity")
	}
	curInfo, err := os.Lstat(workDir)
	if err != nil {
		return fmt.Errorf("verify workspace identity: %w", err)
	}
	if curInfo.Mode()&os.ModeSymlink != 0 || !curInfo.IsDir() {
		return fmt.Errorf("workspace %q is no longer a real directory", workDir)
	}
	if !os.SameFile(pinnedInfo, curInfo) {
		return fmt.Errorf("workspace %q identity changed before publication", workDir)
	}
	return nil
}

func isWorkspaceDotEnvName(name string) bool {
	return name == ".env" || strings.HasPrefix(name, ".env.")
}

func isWorkspaceNotExistOrNotDir(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// normalizeWorkspaceRelPath validates and slash-normalizes a workspace-relative path
// WITHOUT trimming whitespace so literal Unix filenames like " " or "opts.json " are
// preserved verbatim.
func normalizeWorkspaceRelPath(raw string) (string, bool) {
	if raw == "" || filepath.IsAbs(raw) || strings.HasPrefix(raw, "/") || strings.IndexByte(raw, 0) >= 0 {
		return "", false
	}
	rel := filepath.ToSlash(filepath.Clean(raw))
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return "", false
	}
	return rel, true
}

func normalizeWorkspaceHomeRelDir(raw string) (string, bool) {
	if raw == "" || raw == "." {
		return ".", true
	}
	return normalizeWorkspaceRelPath(raw)
}

func mergeWorkspaceRelPaths(lists ...[]string) []string {
	seen := map[string]bool{}
	for _, list := range lists {
		for _, raw := range list {
			rel, ok := normalizeWorkspaceRelPath(raw)
			if !ok {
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

// verifyDiagnosticLeafHashInRoot nonblockingly opens leaf inside a verified *os.Root directory
// (refusing symlinks and FIFOs), confirms regular-file + inode identity against st via
// os.SameFile, strictly validates its content against the expected Node/V8 diagnostic kind
// within kind's bounded size limit (512 MiB streaming for V8 profile logs, 32 MiB for others),
// and returns the canonical "sha256:<lower-hex>" content digest covering the complete file.
func verifyDiagnosticLeafHashInRoot(dirRoot *os.Root, leaf string, st os.FileInfo, kind harness.NodeDiagnosticKind) (string, bool) {
	if dirRoot == nil || leaf == "" || st == nil {
		return "", false
	}
	maxBytes := harness.MaxBytesForNodeDiagnosticKind(kind)
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > maxBytes {
		return "", false
	}
	f, fst, _, err := tasks.OpenRegularFileNonBlockInRoot(dirRoot, leaf)
	if err != nil {
		return "", false
	}
	defer f.Close()
	if !fst.Mode().IsRegular() || !os.SameFile(st, fst) || fst.Size() <= 0 || fst.Size() > maxBytes {
		return "", false
	}
	if kind == harness.NodeDiagLocalStorage {
		lr := &io.LimitedReader{R: f, N: maxBytes + 1}
		dbData, rerr := io.ReadAll(lr)
		if rerr != nil || lr.N <= 0 || int64(len(dbData)) > maxBytes {
			return "", false
		}
		var walData []byte
		walSt, werr := dirRoot.Lstat(leaf + "-wal")
		if werr != nil {
			if !errors.Is(werr, os.ErrNotExist) {
				return "", false
			}
		} else {
			if walSt.Mode()&os.ModeSymlink != 0 || !walSt.Mode().IsRegular() || walSt.Size() < 0 || walSt.Size() > maxBytes {
				return "", false
			}
			wf, wfst, _, oerr := tasks.OpenRegularFileNonBlockInRoot(dirRoot, leaf+"-wal")
			if oerr != nil {
				return "", false
			}
			if !wfst.Mode().IsRegular() || !os.SameFile(walSt, wfst) || wfst.Size() < 0 || wfst.Size() > maxBytes {
				_ = wf.Close()
				return "", false
			}
			wlr := &io.LimitedReader{R: wf, N: maxBytes + 1}
			wBytes, wrerr := io.ReadAll(wlr)
			_ = wf.Close()
			if wrerr != nil || wlr.N <= 0 || int64(len(wBytes)) > maxBytes {
				return "", false
			}
			walData = wBytes
		}
		if valid, _ := harness.IsValidNodeWebStorageSQLiteWithWAL(dbData, walData); !valid {
			return "", false
		}
		sum := sha256.Sum256(dbData)
		return "sha256:" + hex.EncodeToString(sum[:]), true
	}
	h := sha256.New()
	lr := &io.LimitedReader{R: f, N: maxBytes + 1}
	if !harness.ValidateNodeDiagnosticContent(kind, io.TeeReader(lr, h)) {
		return "", false
	}
	if _, err := io.Copy(h, lr); err != nil {
		return "", false
	}
	if lr.N <= 0 {
		return "", false
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), true
}

// openRealDirInRoot steps safely through relDir inside wsRoot using Lstat + OpenRoot +
// SameFile so symlinks are never followed. When relDir is "." or "", it returns wsRoot directly
// with a no-op closer.
func openRealDirInRoot(wsRoot *os.Root, relDir string) (*os.Root, func(), bool) {
	if wsRoot == nil {
		return nil, func() {}, false
	}
	if relDir == "" || relDir == "." {
		return wsRoot, func() {}, true
	}
	parts := strings.Split(relDir, "/")
	cur := wsRoot
	var opened []*os.Root
	closeAll := func() {
		for i := len(opened) - 1; i >= 0; i-- {
			_ = opened[i].Close()
		}
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			closeAll()
			return nil, func() {}, false
		}
		st, err := cur.Lstat(seg)
		if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			closeAll()
			return nil, func() {}, false
		}
		next, err := cur.OpenRoot(seg)
		if err != nil {
			closeAll()
			return nil, func() {}, false
		}
		opened = append(opened, next)
		nextSt, err := next.Stat(".")
		if err != nil || !os.SameFile(st, nextSt) {
			closeAll()
			return nil, func() {}, false
		}
		cur = next
	}
	return cur, closeAll, true
}

// collectVerifiedDiagnosticsInRoot filters configured Node/V8 diagnostic output targets
// (both literal paths and pattern targets such as `--trace-event-file-pattern` templates or
// per-isolate V8 profile logs) to concrete real regular files inside wsRoot whose contents
// strictly match the expected diagnostic format, never following symlinks, never blocking on
// FIFOs, and never colliding with shipped starter files or protected core starter paths.
// Each verified artifact is returned as a content-bound StarterExcludedDiagnostic entry.
func collectVerifiedDiagnosticsInRoot(wsRoot *os.Root, exact []harness.NodeDiagnosticOutput, patterns []harness.NodeDiagnosticOutput, starterFiles map[string]bool) []runstore.StarterExcludedDiagnostic {
	if wsRoot == nil || (len(exact) == 0 && len(patterns) == 0) {
		return nil
	}
	seen := make(map[string]bool, len(exact))
	var out []runstore.StarterExcludedDiagnostic
	addIfValid := func(rel, contentHash string, kind harness.NodeDiagnosticKind) {
		if rel == "" || contentHash == "" || seen[rel] || starterFiles[rel] || runstore.IsProtectedCoreStarterPath(rel) {
			return
		}
		seen[rel] = true
		out = append(out, runstore.StarterExcludedDiagnostic{
			PathHash:    runstore.HashStarterExcludedRelPath(rel),
			ContentHash: contentHash,
			Kind:        harness.NodeDiagnosticKindString(kind),
		})
	}
	for _, target := range exact {
		rel := target.RelPath
		if rel == "" || seen[rel] || starterFiles[rel] || runstore.IsProtectedCoreStarterPath(rel) {
			continue
		}
		parentDir := path.Dir(rel)
		leaf := path.Base(rel)
		dirRoot, closeDir, ok := openRealDirInRoot(wsRoot, parentDir)
		if !ok {
			continue
		}
		st, lerr := dirRoot.Lstat(leaf)
		var contentHash string
		valid := false
		if lerr == nil {
			contentHash, valid = verifyDiagnosticLeafHashInRoot(dirRoot, leaf, st, target.Kind)
		}
		closeDir()
		if !valid {
			continue
		}
		addIfValid(rel, contentHash, target.Kind)
	}
	for _, pat := range patterns {
		if pat.RelPath == "" || !pat.IsPattern {
			continue
		}
		parentDir := path.Dir(pat.RelPath)
		dirRoot, closeDir, ok := openRealDirInRoot(wsRoot, parentDir)
		if !ok {
			continue
		}
		df, err := dirRoot.Open(".")
		if err != nil {
			closeDir()
			continue
		}
		entries, rerr := df.ReadDir(-1)
		_ = df.Close()
		if rerr != nil {
			closeDir()
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			rel := name
			if parentDir != "" && parentDir != "." {
				rel = parentDir + "/" + name
			}
			if seen[rel] || starterFiles[rel] || runstore.IsProtectedCoreStarterPath(rel) {
				continue
			}
			if !harness.MatchNodeDiagnosticPatternRelPath(pat, rel) {
				continue
			}
			st, lerr := dirRoot.Lstat(name)
			if lerr != nil {
				continue
			}
			contentHash, valid := verifyDiagnosticLeafHashInRoot(dirRoot, name, st, pat.Kind)
			if !valid {
				continue
			}
			addIfValid(rel, contentHash, pat.Kind)
		}
		closeDir()
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].PathHash != out[j].PathHash {
			return out[i].PathHash < out[j].PathHash
		}
		if out[i].ContentHash != out[j].ContentHash {
			return out[i].ContentHash < out[j].ContentHash
		}
		return out[i].Kind < out[j].Kind
	})
	return out
}

func mergeWorkspaceHomeRelDirs(lists ...[]string) []string {
	seen := map[string]bool{}
	for _, list := range lists {
		for _, raw := range list {
			rel, ok := normalizeWorkspaceHomeRelDir(raw)
			if !ok {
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

func validateNoProtectedCoreCollision(paths []string) error {
	for _, raw := range paths {
		rel, ok := normalizeWorkspaceRelPath(raw)
		if !ok {
			continue
		}
		if runstore.CoversProtectedCoreStarterPath(rel) {
			return fmt.Errorf("refusing workspace runtime config collision covering protected core file %q", rel)
		}
	}
	return nil
}

func validateGitExcludableRelPaths(lists ...[]string) error {
	for _, list := range lists {
		for _, p := range list {
			if strings.ContainsAny(p, "\n\r\x00") {
				return fmt.Errorf("cannot express newline or NUL in .git/info/exclude for workspace path %q", p)
			}
		}
	}
	return nil
}

func validateWorkspaceConfigPaths(relLists [][]string, homeLists [][]string) error {
	for _, list := range relLists {
		if err := validateNoProtectedCoreCollision(list); err != nil {
			return err
		}
		if err := validateGitExcludableRelPaths(list); err != nil {
			return err
		}
	}
	for _, list := range homeLists {
		if err := validateGitExcludableRelPaths(list); err != nil {
			return err
		}
	}
	return nil
}

func collectProtectedCoreInfosInRoot(root *os.Root) ([]os.FileInfo, error) {
	if root == nil {
		return nil, nil
	}
	var infos []os.FileInfo
	for _, top := range []string{"realism.json", "lmark.json", "src"} {
		st, err := root.Lstat(top)
		if err != nil {
			if isWorkspaceNotExistOrNotDir(err) {
				continue
			}
			return nil, fmt.Errorf("stat protected core entry %q: %w", top, err)
		}
		infos = append(infos, st)
	}
	srcRoot, closeSrc, serr := openRealSubdirRoot(root, []string{"src"})
	if serr == nil {
		if st, err := srcRoot.Lstat("main.js"); err == nil {
			infos = append(infos, st)
		} else if !isWorkspaceNotExistOrNotDir(err) {
			closeSrc()
			return nil, fmt.Errorf("stat protected core entry %q: %w", "src/main.js", err)
		}
		closeSrc()
	} else if !isWorkspaceNotExistOrNotDir(serr) {
		// If "src" is a symlink, it was already pinned above via root.Lstat("src"); ignore only symlink-ancestor refusal here.
		if !strings.Contains(serr.Error(), "refusing symlink ancestor") {
			return nil, fmt.Errorf("open protected core dir %q: %w", "src", serr)
		}
	}
	return infos, nil
}

func matchesProtectedCoreInfo(fi os.FileInfo, protectedInfos []os.FileInfo) bool {
	if fi == nil {
		return false
	}
	for _, coreInfo := range protectedInfos {
		if coreInfo != nil && os.SameFile(fi, coreInfo) {
			return true
		}
	}
	return false
}

// validateNoProtectedCoreInodeCollisionInRoot verifies through a pinned *os.Root handle that
// no existing workspace-root dotenv file, explicit exclusion candidate in relPaths, or existing
// Qwen home directory / sensitive entry inside homeRelDirs aliases a protected core starter entry
// (src/main.js, realism.json, lmark.json, or src/) by inode (os.SameFile).
func validateNoProtectedCoreInodeCollisionInRoot(wsRoot *os.Root, relPaths, homeRelDirs []string) error {
	if wsRoot == nil {
		return nil
	}
	protectedCoreInfos, err := collectProtectedCoreInfosInRoot(wsRoot)
	if err != nil {
		return err
	}
	if len(protectedCoreInfos) == 0 {
		return nil
	}

	rootDirFile, err := wsRoot.Open(".")
	if err != nil {
		return err
	}
	rootEntries, rerr := rootDirFile.ReadDir(-1)
	_ = rootDirFile.Close()
	if rerr != nil {
		return rerr
	}
	for _, e := range rootEntries {
		if !isWorkspaceDotEnvName(e.Name()) {
			continue
		}
		st, lerr := wsRoot.Lstat(e.Name())
		if lerr != nil {
			if isWorkspaceNotExistOrNotDir(lerr) {
				continue
			}
			return lerr
		}
		if matchesProtectedCoreInfo(st, protectedCoreInfos) {
			return fmt.Errorf("refusing workspace config path %q aliasing protected core starter entry", e.Name())
		}
	}

	extraRelSet := make(map[string]bool, len(relPaths))
	for _, rawRel := range relPaths {
		rel, ok := normalizeWorkspaceRelPath(rawRel)
		if !ok {
			continue
		}
		extraRelSet[rel] = true
		parts := strings.Split(rel, "/")
		parentRoot, closeParent, perr := openRealSubdirRoot(wsRoot, parts[:len(parts)-1])
		if perr != nil {
			if isWorkspaceNotExistOrNotDir(perr) {
				continue
			}
			return perr
		}
		st, lerr := parentRoot.Lstat(parts[len(parts)-1])
		closeParent()
		if lerr != nil {
			if isWorkspaceNotExistOrNotDir(lerr) {
				continue
			}
			return lerr
		}
		if matchesProtectedCoreInfo(st, protectedCoreInfos) {
			return fmt.Errorf("refusing workspace config path %q aliasing protected core starter entry", rel)
		}
	}

	for _, homeRel := range mergeWorkspaceHomeRelDirs([]string{".qwen"}, homeRelDirs) {
		var (
			dirRoot  *os.Root
			closeDir func()
			oerr     error
		)
		if homeRel == "." {
			dirRoot = wsRoot
			closeDir = func() {}
		} else {
			parts := strings.Split(homeRel, "/")
			if extraRelSet[homeRel] {
				if pRoot, closeP, perr := openRealSubdirRoot(wsRoot, parts[:len(parts)-1]); perr == nil {
					if lst, lerr := pRoot.Lstat(parts[len(parts)-1]); lerr == nil && lst.Mode()&os.ModeSymlink != 0 {
						closeP()
						continue
					}
					closeP()
				}
			}
			dirRoot, closeDir, oerr = openRealSubdirRoot(wsRoot, parts)
			if oerr != nil {
				if isWorkspaceNotExistOrNotDir(oerr) {
					continue
				}
				return oerr
			}
		}
		df, ferr := dirRoot.Open(".")
		if ferr != nil {
			closeDir()
			if isWorkspaceNotExistOrNotDir(ferr) {
				continue
			}
			return ferr
		}
		hEntries, rerr := df.ReadDir(-1)
		_ = df.Close()
		if rerr != nil {
			closeDir()
			if isWorkspaceNotExistOrNotDir(rerr) {
				continue
			}
			return rerr
		}
		for _, e := range hEntries {
			if !harness.IsQwenSensitiveConfigFileName(e.Name()) && !harness.IsQwenLockDirName(e.Name()) {
				continue
			}
			st, lerr := dirRoot.Lstat(e.Name())
			if lerr != nil {
				if isWorkspaceNotExistOrNotDir(lerr) {
					continue
				}
				closeDir()
				return lerr
			}
			if matchesProtectedCoreInfo(st, protectedCoreInfos) {
				rel := e.Name()
				if homeRel != "." {
					rel = homeRel + "/" + e.Name()
				}
				closeDir()
				return fmt.Errorf("refusing workspace config path %q aliasing protected core starter entry", rel)
			}
		}
		closeDir()
	}
	return nil
}

func closePinnedHomeRoots(roots map[string]*os.Root) {
	for rel, r := range roots {
		if r != nil {
			_ = r.Close()
		}
		delete(roots, rel)
	}
}

func verifyOpenedHomeAgainstPinned(rel string, curInfo os.FileInfo, preHomeRoots map[string]*os.Root) error {
	if len(preHomeRoots) == 0 {
		return nil
	}
	preRoot, ok := preHomeRoots[rel]
	if !ok {
		return nil
	}
	if preRoot == nil {
		return fmt.Errorf("pre-launch Qwen home directory %q pinned handle is missing", rel)
	}
	preInfo, err := preRoot.Stat(".")
	if err != nil {
		return fmt.Errorf("stat pinned pre-launch Qwen home directory %q: %w", rel, err)
	}
	if !preInfo.IsDir() || curInfo == nil || !curInfo.IsDir() || !os.SameFile(preInfo, curInfo) {
		return fmt.Errorf("pre-launch Qwen home directory %q was moved or replaced during run (directory identity mismatch)", rel)
	}
	return nil
}

// verifyPreLaunchHomeIdentitiesInRoot verifies through the pinned *os.Root handle that every
// physical Qwen home directory present before agent launch still exists at the exact same
// workspace-relative path as a real directory with the exact same inode as its still-open
// pinned *os.Root handle (os.SameFile). Retaining the open directory fd across the run prevents
// POSIX filesystems (including ext4) from recycling the deleted directory's inode.
// Refuses publication if any pre-launch home was renamed, moved, deleted, or swapped.
func verifyPreLaunchHomeIdentitiesInRoot(root *os.Root, preHomeRoots map[string]*os.Root) error {
	if root == nil || len(preHomeRoots) == 0 {
		return nil
	}
	homeRels := make([]string, 0, len(preHomeRoots))
	for rel := range preHomeRoots {
		homeRels = append(homeRels, rel)
	}
	sort.Strings(homeRels)
	for _, rel := range homeRels {
		preRoot := preHomeRoots[rel]
		if preRoot == nil {
			return fmt.Errorf("pre-launch Qwen home directory %q pinned handle is missing", rel)
		}
		preInfo, perr := preRoot.Stat(".")
		if perr != nil {
			return fmt.Errorf("stat pinned pre-launch Qwen home directory %q: %w", rel, perr)
		}
		if !preInfo.IsDir() {
			return fmt.Errorf("pinned pre-launch Qwen home directory %q is not a directory", rel)
		}
		if rel == "" || rel == "." {
			curInfo, err := root.Stat(".")
			if err != nil {
				return fmt.Errorf("pre-launch Qwen home directory %q could not be verified: %w", ".", err)
			}
			if !curInfo.IsDir() || !os.SameFile(preInfo, curInfo) {
				return fmt.Errorf("pre-launch Qwen home directory %q identity changed during run", ".")
			}
			continue
		}
		dirRoot, closeDir, oerr := openRealSubdirRoot(root, strings.Split(rel, "/"))
		if oerr != nil {
			return fmt.Errorf("pre-launch Qwen home directory %q is missing or no longer a real directory: %w", rel, oerr)
		}
		curInfo, serr := dirRoot.Stat(".")
		closeDir()
		if serr != nil {
			return fmt.Errorf("stat pre-launch Qwen home directory %q: %w", rel, serr)
		}
		if !curInfo.IsDir() || !os.SameFile(preInfo, curInfo) {
			return fmt.Errorf("pre-launch Qwen home directory %q was moved or replaced during run (directory identity mismatch)", rel)
		}
	}
	return nil
}

func removeEntryInRoot(root *os.Root, leaf, displayRel string, protectedCoreInfos []os.FileInfo) (bool, error) {
	if runstore.CoversProtectedCoreStarterPath(displayRel) {
		return false, fmt.Errorf("refusing removal of protected core starter path %q", displayRel)
	}
	st, err := root.Lstat(leaf)
	if err != nil {
		if isWorkspaceNotExistOrNotDir(err) {
			return false, nil
		}
		return false, err
	}
	if matchesProtectedCoreInfo(st, protectedCoreInfos) {
		return false, fmt.Errorf("refusing removal of %q aliasing protected core starter entry", displayRel)
	}
	if st.IsDir() {
		// Qwen Code 0.29.5's proper-lockfile wrapper creates lock directories
		// (<sensitive.json>.lock, e.g. subscription_credentials.json.lock). Because
		// pathname-based root.Remove(leaf) cannot atomically bind to an inspected
		// directory inode (os.Root.Remove removes both regular files and empty
		// directories), fail closed and refuse publication whenever a leftover Qwen
		// lock directory is present in the workspace after the agent exits.
		if !harness.IsQwenLockDirName(leaf) {
			return false, nil
		}
		return false, fmt.Errorf("leftover Qwen lock directory %q present in workspace; refusing publication because verified atomic directory removal cannot be guaranteed", displayRel)
	}
	if err := unlinkNonDirInRoot(root, leaf); err != nil {
		if isWorkspaceNotExistOrNotDir(err) {
			return false, nil
		}
		if harness.IsQwenLockDirName(leaf) && isUnlinkDirTypeErr(err) {
			return false, fmt.Errorf("leftover Qwen lock directory %q present in workspace; refusing publication because non-directory unlink was rejected: %w", displayRel, err)
		}
		return false, err
	}
	return true, nil
}

// openRealSubdirRoot steps strictly through real (non-symlink) directories beneath root using
// chained *os.Root handles, confirming directory identity via os.SameFile at every step so every
// subsequent Lstat, ReadDir, and Remove is descriptor-anchored by the kernel and can never escape
// workDir under concurrent directory or symlink swaps.
func openRealSubdirRoot(root *os.Root, segs []string) (*os.Root, func(), error) {
	if len(segs) == 0 {
		return root, func() {}, nil
	}
	opened := make([]*os.Root, 0, len(segs))
	closeAll := func() {
		for i := len(opened) - 1; i >= 0; i-- {
			_ = opened[i].Close()
		}
	}
	cur := root
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			closeAll()
			return nil, nil, fmt.Errorf("invalid workspace directory segment %q", seg)
		}
		st, err := cur.Lstat(seg)
		if err != nil {
			closeAll()
			if isWorkspaceNotExistOrNotDir(err) {
				return nil, nil, os.ErrNotExist
			}
			return nil, nil, err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			closeAll()
			return nil, nil, fmt.Errorf("refusing symlink ancestor %q during workspace scrub", seg)
		}
		if !st.IsDir() {
			closeAll()
			return nil, nil, os.ErrNotExist
		}
		next, err := cur.OpenRoot(seg)
		if err != nil {
			closeAll()
			if isWorkspaceNotExistOrNotDir(err) {
				return nil, nil, os.ErrNotExist
			}
			return nil, nil, err
		}
		opened = append(opened, next)
		nextSt, serr := next.Stat(".")
		if serr != nil {
			closeAll()
			if isWorkspaceNotExistOrNotDir(serr) {
				return nil, nil, os.ErrNotExist
			}
			return nil, nil, serr
		}
		if !os.SameFile(st, nextSt) {
			closeAll()
			return nil, nil, fmt.Errorf("workspace directory component %q changed during scrub", seg)
		}
		cur = next
	}
	return cur, closeAll, nil
}

// scrubWorkspaceRuntimeConfigInRoot removes staged Qwen runtime config, dotenv, credential cache
// files, and verified empty Qwen lock directories (.qwen/* sensitive entries, .env, .env.*, every
// retained physical Qwen home in homeRelDirs, plus any explicit paths in extraRelPaths) strictly
// through the caller's single pinned *os.Root workspace handle. Protected core scene files and
// ancestor directories are protected both case-insensitively by path and by inode (os.SameFile).
// Returns all workspace-relative paths discovered/removed during scrub so callers can include them
// in both Git verification and starter_excluded.json. Any failure other than os.ErrNotExist/ENOTDIR
// is returned so callers refuse to publish an unscrubbed run.
func scrubWorkspaceRuntimeConfigInRoot(root *os.Root, extraRelPaths, homeRelDirs []string, preHomeRoots map[string]*os.Root) ([]string, error) {
	if root == nil {
		return nil, nil
	}
	if err := validateNoProtectedCoreCollision(extraRelPaths); err != nil {
		return nil, err
	}
	if err := validateGitExcludableRelPaths(extraRelPaths, homeRelDirs); err != nil {
		return nil, err
	}

	protectedCoreInfos, err := collectProtectedCoreInfosInRoot(root)
	if err != nil {
		return nil, err
	}
	// Verify every physical Qwen home directory pinned before launch still has the exact same
	// directory inode at its original path BEFORE any removal or empty-directory pruning runs.
	if err := verifyPreLaunchHomeIdentitiesInRoot(root, preHomeRoots); err != nil {
		return nil, err
	}

	var errs []error
	scrubbedSet := map[string]bool{}
	recordScrubbed := func(rel string) {
		if norm, ok := normalizeWorkspaceRelPath(rel); ok {
			scrubbedSet[norm] = true
		}
	}

	rootDirFile, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	entries, err := rootDirFile.ReadDir(-1)
	_ = rootDirFile.Close()
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if isWorkspaceDotEnvName(e.Name()) {
			if removed, rerr := removeEntryInRoot(root, e.Name(), e.Name(), protectedCoreInfos); rerr != nil {
				errs = append(errs, rerr)
			} else if removed {
				recordScrubbed(e.Name())
			}
		}
	}

	if qst, lerr := root.Lstat(".qwen"); lerr != nil {
		if !isWorkspaceNotExistOrNotDir(lerr) {
			errs = append(errs, lerr)
		}
	} else if qst.Mode()&os.ModeSymlink != 0 {
		if matchesProtectedCoreInfo(qst, protectedCoreInfos) {
			errs = append(errs, fmt.Errorf("refusing removal of %q aliasing protected core starter entry", ".qwen"))
		} else if rerr := unlinkNonDirInRoot(root, ".qwen"); rerr != nil && !isWorkspaceNotExistOrNotDir(rerr) {
			errs = append(errs, rerr)
		} else if rerr == nil {
			recordScrubbed(".qwen")
		}
	} else if qst.IsDir() {
		qRoot, oerr := root.OpenRoot(".qwen")
		if oerr != nil {
			if !isWorkspaceNotExistOrNotDir(oerr) {
				errs = append(errs, oerr)
			}
		} else {
			qOpened, serr := qRoot.Stat(".")
			if serr != nil {
				if !isWorkspaceNotExistOrNotDir(serr) {
					errs = append(errs, serr)
				}
			} else if !os.SameFile(qst, qOpened) {
				errs = append(errs, fmt.Errorf("workspace directory component %q changed during scrub", ".qwen"))
			} else if verr := verifyOpenedHomeAgainstPinned(".qwen", qOpened, preHomeRoots); verr != nil {
				errs = append(errs, verr)
			} else {
				qf, ferr := qRoot.Open(".")
				if ferr != nil {
					if !isWorkspaceNotExistOrNotDir(ferr) {
						errs = append(errs, ferr)
					}
				} else {
					qEntries, rerr := qf.ReadDir(-1)
					_ = qf.Close()
					if rerr != nil {
						if !isWorkspaceNotExistOrNotDir(rerr) {
							errs = append(errs, rerr)
						}
					} else {
						for _, e := range qEntries {
							if harness.IsQwenSensitiveConfigFileName(e.Name()) || harness.IsQwenLockDirName(e.Name()) {
								rel := ".qwen/" + e.Name()
								if verr := validateNoProtectedCoreCollision([]string{rel}); verr != nil {
									errs = append(errs, verr)
									continue
								}
								if verr := validateGitExcludableRelPaths([]string{rel}); verr != nil {
									errs = append(errs, verr)
									continue
								}
								if removed, derr := removeEntryInRoot(qRoot, e.Name(), rel, protectedCoreInfos); derr != nil {
									errs = append(errs, derr)
								} else if removed {
									recordScrubbed(rel)
								}
							}
						}
					}
				}
			}
			_ = qRoot.Close()
		}
	}

	extraRelSet := make(map[string]bool, len(extraRelPaths))
	for _, rawRel := range extraRelPaths {
		if rel, ok := normalizeWorkspaceRelPath(rawRel); ok {
			extraRelSet[rel] = true
		}
	}

	// Re-enumerate every retained physical Qwen home (pre-run ∪ post-run HomeRelDirs) so
	// writer temps or lock entries created under a former home before a symlink retarget are
	// always discovered, validated, scrubbed, and recorded.
	for _, homeRel := range mergeWorkspaceHomeRelDirs(homeRelDirs) {
		if homeRel == ".qwen" {
			continue
		}
		var (
			dirRoot  *os.Root
			closeDir func()
			oerr     error
		)
		if homeRel == "." {
			dirRoot = root
			closeDir = func() {}
		} else {
			parts := strings.Split(homeRel, "/")
			// If homeRel itself was already validated by discovery as a workspace-internal
			// symlink (so it appears in extraRelSet and its physical target is also in
			// homeRelDirs), skip directory enumeration of the symlink itself — it will be
			// unlinked in the extraRelPaths pass below. Any unvalidated symlink (e.g. a former
			// physical home replaced by a symlink) still fails closed in openRealSubdirRoot.
			if extraRelSet[homeRel] {
				if pRoot, closeP, perr := openRealSubdirRoot(root, parts[:len(parts)-1]); perr == nil {
					if lst, lerr := pRoot.Lstat(parts[len(parts)-1]); lerr == nil && lst.Mode()&os.ModeSymlink != 0 {
						closeP()
						continue
					}
					closeP()
				}
			}
			dirRoot, closeDir, oerr = openRealSubdirRoot(root, parts)
			if oerr != nil {
				if !isWorkspaceNotExistOrNotDir(oerr) {
					errs = append(errs, oerr)
				}
				continue
			}
		}
		dirInfo, serr := dirRoot.Stat(".")
		if serr != nil {
			closeDir()
			if !isWorkspaceNotExistOrNotDir(serr) {
				errs = append(errs, serr)
			}
			continue
		}
		if verr := verifyOpenedHomeAgainstPinned(homeRel, dirInfo, preHomeRoots); verr != nil {
			closeDir()
			errs = append(errs, verr)
			continue
		}
		df, ferr := dirRoot.Open(".")
		if ferr != nil {
			closeDir()
			if !isWorkspaceNotExistOrNotDir(ferr) {
				errs = append(errs, ferr)
			}
			continue
		}
		hEntries, rerr := df.ReadDir(-1)
		_ = df.Close()
		if rerr != nil {
			closeDir()
			if !isWorkspaceNotExistOrNotDir(rerr) {
				errs = append(errs, rerr)
			}
			continue
		}
		for _, e := range hEntries {
			if !harness.IsQwenSensitiveConfigFileName(e.Name()) && !harness.IsQwenLockDirName(e.Name()) {
				continue
			}
			rel := e.Name()
			if homeRel != "." {
				rel = homeRel + "/" + e.Name()
			}
			if verr := validateNoProtectedCoreCollision([]string{rel}); verr != nil {
				errs = append(errs, verr)
				continue
			}
			if verr := validateGitExcludableRelPaths([]string{rel}); verr != nil {
				errs = append(errs, verr)
				continue
			}
			removed, derr := removeEntryInRoot(dirRoot, e.Name(), rel, protectedCoreInfos)
			if derr != nil {
				errs = append(errs, derr)
				continue
			}
			if removed {
				recordScrubbed(rel)
			}
		}
		closeDir()
	}

	for _, rawRel := range extraRelPaths {
		rel, ok := normalizeWorkspaceRelPath(rawRel)
		if !ok {
			continue
		}
		parts := strings.Split(rel, "/")
		parentRoot, closeParent, perr := openRealSubdirRoot(root, parts[:len(parts)-1])
		if perr != nil {
			if !isWorkspaceNotExistOrNotDir(perr) {
				errs = append(errs, perr)
			}
			continue
		}
		parentRel := "."
		if len(parts) > 1 {
			parentRel = strings.Join(parts[:len(parts)-1], "/")
		}
		if pInfo, serr := parentRoot.Stat("."); serr != nil {
			closeParent()
			if !isWorkspaceNotExistOrNotDir(serr) {
				errs = append(errs, serr)
			}
			continue
		} else if verr := verifyOpenedHomeAgainstPinned(parentRel, pInfo, preHomeRoots); verr != nil {
			closeParent()
			errs = append(errs, verr)
			continue
		}
		removed, rerr := removeEntryInRoot(parentRoot, parts[len(parts)-1], rel, protectedCoreInfos)
		closeParent()
		if rerr != nil {
			errs = append(errs, rerr)
			continue
		}
		if removed {
			recordScrubbed(rel)
		}
	}

	// Empty workspace-local home/config parent directories are intentionally preserved so
	// preHomeRoots stay pinned open across the entire scrub, Git check, and workspace-identity
	// verification without releasing pins early or removing directories by pathname.

	var scrubbed []string
	if len(scrubbedSet) > 0 {
		scrubbed = make([]string, 0, len(scrubbedSet))
		for rel := range scrubbedSet {
			scrubbed = append(scrubbed, rel)
		}
		sort.Strings(scrubbed)
	}
	return scrubbed, errors.Join(errs...)
}

func scrubWorkspaceRuntimeConfig(workDir string, extraRelPaths []string) error {
	root, err := os.OpenRoot(workDir)
	if err != nil {
		if isWorkspaceNotExistOrNotDir(err) {
			return nil
		}
		return err
	}
	defer root.Close()
	_, err = scrubWorkspaceRuntimeConfigInRoot(root, extraRelPaths, nil, nil)
	return err
}

func escapeGitExcludePattern(rel string) string {
	// Find start of any trailing space run so Git's gitignore parser never strips trailing spaces.
	trailSpaceStart := len(rel)
	for trailSpaceStart > 0 && rel[trailSpaceStart-1] == ' ' {
		trailSpaceStart--
	}
	var b strings.Builder
	b.WriteByte('/')
	for i := 0; i < len(rel); i++ {
		c := rel[i]
		switch c {
		case '\\', '*', '?', '[', ']':
			b.WriteByte('\\')
		case '#', '!':
			if i == 0 {
				b.WriteByte('\\')
			}
		case ' ':
			if i >= trailSpaceStart {
				b.WriteByte('\\')
			}
		}
		b.WriteByte(c)
	}
	return b.String()
}

func escapeGitExcludeDirPrefix(relDir string) string {
	var b strings.Builder
	b.WriteByte('/')
	for i := 0; i < len(relDir); i++ {
		c := relDir[i]
		switch c {
		case '\\', '*', '?', '[', ']':
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	return b.String()
}

func writeWorkspaceGitExclude(dir string, homeRelDirs, extraRelPaths []string) error {
	if err := validateGitExcludableRelPaths(homeRelDirs, extraRelPaths); err != nil {
		return err
	}
	infoDir := filepath.Join(dir, ".git", "info")
	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		return err
	}
	excludePath := filepath.Join(infoDir, "exclude")
	existing, _ := os.ReadFile(excludePath)
	var b strings.Builder
	b.Write(existing)
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		b.WriteByte('\n')
	}
	b.WriteString(".env\n.env.*\n")

	homePatterns := harness.QwenHomeGitExcludePatterns()
	for _, homeRel := range mergeWorkspaceHomeRelDirs([]string{".qwen"}, homeRelDirs) {
		prefix := ""
		if homeRel == "." {
			prefix = "/"
		} else {
			prefix = escapeGitExcludeDirPrefix(homeRel) + "/"
		}
		for _, pat := range homePatterns {
			b.WriteString(prefix)
			b.WriteString(pat)
			b.WriteByte('\n')
		}
	}
	for _, rel := range mergeWorkspaceRelPaths(extraRelPaths) {
		b.WriteString(escapeGitExcludePattern(rel))
		b.WriteByte('\n')
	}
	return os.WriteFile(excludePath, []byte(b.String()), 0o644)
}

const (
	workspaceGitResetAttributesRelPath = ".git/info/reset-attributes"
	workspaceGitResetAttributesContent = "* !text !eol !ident !filter !working-tree-encoding !crlf !diff !merge !binary !whitespace !export-ignore !export-subst !delta !encoding !conflict-marker-size\n"
	maxWorkspaceGitAttributesFileBytes = 100 << 20 // 100 MiB (Git 2.53.0 ATTR_MAX_FILE_SIZE)
)

var gitBuiltinNonBinaryAttrNames = []string{
	"text",
	"eol",
	"ident",
	"filter",
	"working-tree-encoding",
	"crlf",
	"diff",
	"merge",
	"whitespace",
	"export-ignore",
	"export-subst",
	"delta",
	"encoding",
	"conflict-marker-size",
}

var gitBuiltinAttrNames = map[string]bool{
	"text":                  true,
	"eol":                   true,
	"ident":                 true,
	"filter":                true,
	"working-tree-encoding": true,
	"crlf":                  true,
	"diff":                  true,
	"merge":                 true,
	"binary":                true,
	"whitespace":            true,
	"export-ignore":         true,
	"export-subst":          true,
	"delta":                 true,
	"encoding":              true,
	"conflict-marker-size":  true,
}

func isValidGitAttrName(name string) bool {
	if len(name) == 0 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlnum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !isAlnum && c != '_' && c != '.' {
				return false
			}
		} else {
			if !isAlnum && c != '_' && c != '.' && c != '-' {
				return false
			}
		}
	}
	return true
}

// isGitAttrBlank matches Git 2.53.0 attr.c BLANK (" \t\r") — NOT \v or \f.
func isGitAttrBlank(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r'
}

// skipGitCQuotedPattern attempts to advance past a Git C-quoted pattern starting at s[0] == '"',
// matching Git 2.53.0 quote.c unquote_c_style. On a valid C-quoted literal it returns the byte
// offset immediately after the closing '"' (preserving any adjacent non-blank attribute tokens
// such as `"a b"extra nested-id`) and true. On an unclosed quote or invalid escape sequence it
// returns (0, false) so parseGitAttributesLine falls back to unquoted BLANK-delimited scanning.
func skipGitCQuotedPattern(s string) (int, bool) {
	if len(s) == 0 || s[0] != '"' {
		return 0, false
	}
	i := 1
	for i < len(s) {
		switch s[i] {
		case '"':
			return i + 1, true
		case '\\':
			i++
			if i >= len(s) {
				return 0, false
			}
			switch s[i] {
			case 'a', 'b', 'f', 'n', 'r', 't', 'v', '\\', '"':
				i++
			case '0', '1', '2', '3':
				if i+2 >= len(s) || s[i+1] < '0' || s[i+1] > '7' || s[i+2] < '0' || s[i+2] > '7' {
					return 0, false
				}
				i += 3
			default:
				return 0, false
			}
		default:
			i++
		}
	}
	return 0, false
}

// parseGitAttributesLine extracts valid custom (non-built-in) Git attribute names
// from a single .gitattributes line, matching Git 2.53.0 attr.c tokenization.
func parseGitAttributesLine(line string, out map[string]struct{}) {
	line = strings.TrimSuffix(line, "\n")
	i := 0
	for i < len(line) && isGitAttrBlank(line[i]) {
		i++
	}
	if i >= len(line) || line[i] == '#' {
		return
	}
	// Skip the first field ([attr]<macro>, C-quoted pattern with unquoted fallback, or unquoted pattern).
	switch {
	case strings.HasPrefix(line[i:], "[attr]"):
		for i < len(line) && !isGitAttrBlank(line[i]) {
			i++
		}
	case line[i] == '"':
		if adv, ok := skipGitCQuotedPattern(line[i:]); ok {
			i += adv
		} else {
			for i < len(line) && !isGitAttrBlank(line[i]) {
				i++
			}
		}
	default:
		for i < len(line) && !isGitAttrBlank(line[i]) {
			i++
		}
	}
	// Split remaining attribute tokens strictly on BLANK (' ', '\t', '\r').
	for i < len(line) {
		for i < len(line) && isGitAttrBlank(line[i]) {
			i++
		}
		if i >= len(line) {
			break
		}
		start := i
		for i < len(line) && !isGitAttrBlank(line[i]) {
			i++
		}
		tok := line[start:i]
		if strings.Contains(tok, "=") {
			continue
		}
		if strings.HasPrefix(tok, "-") || strings.HasPrefix(tok, "!") {
			tok = tok[1:]
		}
		if !isValidGitAttrName(tok) || gitBuiltinAttrNames[tok] {
			continue
		}
		out[tok] = struct{}{}
	}
}

// parseGitAttributesCustomNames extracts all valid custom (non-built-in) Git attribute names
// referenced on rule or macro lines in raw .gitattributes bytes.
func parseGitAttributesCustomNames(raw []byte, out map[string]struct{}) {
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	for _, line := range strings.Split(string(raw), "\n") {
		parseGitAttributesLine(line, out)
	}
}

// scanGitAttributesFileInRoot streams a single .gitattributes or .git/info/attributes file
// strictly inside dirRoot using nonblocking regular-file opens up to Git's 100 MiB
// ATTR_MAX_FILE_SIZE limit, propagating all non-regular, unreadable, oversized, and read errors.
func scanGitAttributesFileInRoot(dirRoot *os.Root, leaf, displayPath string, out map[string]struct{}) error {
	st, err := dirRoot.Lstat(leaf)
	if err != nil {
		if isWorkspaceNotExistOrNotDir(err) {
			return nil
		}
		return fmt.Errorf("stat %s: %w", displayPath, err)
	}
	if st.IsDir() {
		// Git ignores directories named .gitattributes or .git/info/attributes.
		return nil
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return fmt.Errorf("refusing non-regular %s", displayPath)
	}
	f, info, _, err := tasks.OpenRegularFileNonBlockInRoot(dirRoot, leaf)
	if err != nil {
		return fmt.Errorf("open %s: %w", displayPath, err)
	}
	defer f.Close()
	if info.Size() > maxWorkspaceGitAttributesFileBytes {
		return fmt.Errorf("gitattributes file %q exceeds %d bytes (%d bytes)", displayPath, maxWorkspaceGitAttributesFileBytes, info.Size())
	}

	r := bufio.NewReaderSize(io.LimitReader(f, maxWorkspaceGitAttributesFileBytes+1), 64*1024)
	var totalBytes int64
	firstLine := true
	for {
		chunk, rerr := r.ReadBytes('\n')
		if len(chunk) > 0 {
			totalBytes += int64(len(chunk))
			if totalBytes > maxWorkspaceGitAttributesFileBytes {
				return fmt.Errorf("gitattributes file %q exceeds %d bytes", displayPath, maxWorkspaceGitAttributesFileBytes)
			}
			if firstLine {
				chunk = bytes.TrimPrefix(chunk, []byte{0xEF, 0xBB, 0xBF})
				firstLine = false
			}
			parseGitAttributesLine(string(chunk), out)
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return fmt.Errorf("read %s: %w", displayPath, rerr)
		}
	}
}

// collectWorkspaceGitAttributeNames walks the workspace using pinned *os.Root handles
// (skipping .git/ and never following symlinks) to gather sorted unique custom Git attribute
// names referenced in root and nested .gitattributes files (plus .git/info/attributes if present),
// failing closed on any unreadable, non-regular, oversized, or changed directory/attributes entry.
func collectWorkspaceGitAttributeNames(wsRoot *os.Root, workDir string) ([]string, error) {
	root := wsRoot
	if root == nil {
		var err error
		root, err = os.OpenRoot(workDir)
		if err != nil {
			return nil, fmt.Errorf("open workspace root for gitattributes scan: %w", err)
		}
		defer root.Close()
	}

	names := make(map[string]struct{})
	var walk func(cur *os.Root, relDir string) error
	walk = func(cur *os.Root, relDir string) error {
		df, err := cur.Open(".")
		if err != nil {
			return fmt.Errorf("open workspace dir %q for gitattributes scan: %w", relDir, err)
		}
		entries, rerr := df.ReadDir(-1)
		_ = df.Close()
		if rerr != nil {
			return fmt.Errorf("read workspace dir %q for gitattributes scan: %w", relDir, rerr)
		}
		for _, e := range entries {
			name := e.Name()
			if name == ".git" {
				continue
			}
			displayPath := name
			if relDir != "" {
				displayPath = relDir + "/" + name
			}
			st, lerr := cur.Lstat(name)
			if lerr != nil {
				if isWorkspaceNotExistOrNotDir(lerr) {
					continue
				}
				return fmt.Errorf("stat workspace entry %q for gitattributes scan: %w", displayPath, lerr)
			}
			if name == ".gitattributes" && !st.IsDir() {
				if err := scanGitAttributesFileInRoot(cur, name, displayPath, names); err != nil {
					return err
				}
				continue
			}
			if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
				continue
			}
			sub, oerr := cur.OpenRoot(name)
			if oerr != nil {
				return fmt.Errorf("open workspace subdir %q for gitattributes scan: %w", displayPath, oerr)
			}
			subSt, serr := sub.Stat(".")
			if serr != nil {
				_ = sub.Close()
				return fmt.Errorf("stat workspace subdir %q for gitattributes scan: %w", displayPath, serr)
			}
			if !os.SameFile(st, subSt) {
				_ = sub.Close()
				return fmt.Errorf("workspace subdir %q changed during gitattributes scan", displayPath)
			}
			werr := walk(sub, displayPath)
			_ = sub.Close()
			if werr != nil {
				return werr
			}
		}
		return nil
	}
	if err := walk(root, ""); err != nil {
		return nil, err
	}

	infoRoot, closeInfo, ierr := openRealSubdirRoot(root, []string{".git", "info"})
	if ierr != nil {
		if !isWorkspaceNotExistOrNotDir(ierr) {
			return nil, fmt.Errorf("open .git/info for gitattributes scan: %w", ierr)
		}
	} else {
		serr := scanGitAttributesFileInRoot(infoRoot, "attributes", ".git/info/attributes", names)
		closeInfo()
		if serr != nil {
			return nil, serr
		}
	}

	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

func buildWorkspaceGitResetAttributesContent(customAttrNames []string) string {
	var b strings.Builder
	b.WriteString("[attr]binary -diff -merge -text\n")
	for _, name := range gitBuiltinNonBinaryAttrNames {
		b.WriteString("[attr]")
		b.WriteString(name)
		b.WriteByte('\n')
	}
	for _, name := range customAttrNames {
		b.WriteString("[attr]")
		b.WriteString(name)
		b.WriteByte('\n')
	}
	b.WriteString(workspaceGitResetAttributesContent)
	return b.String()
}

func writeWorkspaceGitResetAttributesInRoot(wsRoot *os.Root, dir string, createInfoDir bool) error {
	root := wsRoot
	if root == nil {
		var err error
		root, err = os.OpenRoot(dir)
		if err != nil {
			return fmt.Errorf("open workspace root for reset-attributes: %w", err)
		}
		defer root.Close()
	}
	if createInfoDir {
		gitRoot, closeGit, gerr := openRealSubdirRoot(root, []string{".git"})
		if gerr != nil {
			return fmt.Errorf("open .git dir for reset-attributes: %w", gerr)
		}
		if err := gitRoot.Mkdir("info", 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			closeGit()
			return fmt.Errorf("create git info dir for reset-attributes: %w", err)
		}
		closeGit()
	}
	infoRoot, closeInfo, err := openRealSubdirRoot(root, []string{".git", "info"})
	if err != nil {
		if !createInfoDir && isWorkspaceNotExistOrNotDir(err) {
			return nil
		}
		return fmt.Errorf("open git info dir for reset-attributes: %w", err)
	}
	defer closeInfo()

	customAttrs, err := collectWorkspaceGitAttributeNames(root, dir)
	if err != nil {
		return err
	}
	content := buildWorkspaceGitResetAttributesContent(customAttrs)

	st, lerr := infoRoot.Lstat("reset-attributes")
	if lerr != nil && !isWorkspaceNotExistOrNotDir(lerr) {
		return fmt.Errorf("stat git reset-attributes: %w", lerr)
	}
	if lerr == nil && (st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular()) {
		return fmt.Errorf("refusing non-regular %s", workspaceGitResetAttributesRelPath)
	}

	var (
		tmpName string
		f       *os.File
	)
	for attempt := 0; attempt < 32; attempt++ {
		var rnd [6]byte
		if _, rerr := rand.Read(rnd[:]); rerr != nil {
			return fmt.Errorf("generate temp name for git reset-attributes: %w", rerr)
		}
		candidate := "reset-attributes." + hex.EncodeToString(rnd[:]) + ".tmp"
		tf, oerr := infoRoot.OpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if oerr != nil {
			if errors.Is(oerr, os.ErrExist) {
				continue
			}
			return fmt.Errorf("create temp git reset-attributes: %w", oerr)
		}
		tmpName = candidate
		f = tf
		break
	}
	if f == nil {
		return fmt.Errorf("create temp git reset-attributes: exhausted temp name attempts")
	}
	if _, err := io.WriteString(f, content); err != nil {
		_ = f.Close()
		_ = unlinkNonDirInRoot(infoRoot, tmpName)
		return fmt.Errorf("write git reset-attributes: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = unlinkNonDirInRoot(infoRoot, tmpName)
		return fmt.Errorf("close git reset-attributes: %w", err)
	}
	if err := infoRoot.Rename(tmpName, "reset-attributes"); err != nil {
		_ = unlinkNonDirInRoot(infoRoot, tmpName)
		return fmt.Errorf("replace git reset-attributes: %w", err)
	}
	return nil
}

func writeWorkspaceGitResetAttributes(dir string) error {
	return writeWorkspaceGitResetAttributesInRoot(nil, dir, true)
}

func initGitRepoWithHomesInRoot(wsRoot *os.Root, dir string, homeRelDirs, extraRelPaths []string) error {
	if err := validateNoProtectedCoreCollision(extraRelPaths); err != nil {
		return err
	}
	if err := validateGitExcludableRelPaths(homeRelDirs, extraRelPaths); err != nil {
		return err
	}
	if wsRoot != nil {
		if err := validateNoProtectedCoreInodeCollisionInRoot(wsRoot, extraRelPaths, homeRelDirs); err != nil {
			return err
		}
	} else {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return fmt.Errorf("open workspace root for git init validation: %w", err)
		}
		ierr := validateNoProtectedCoreInodeCollisionInRoot(root, extraRelPaths, homeRelDirs)
		_ = root.Close()
		if ierr != nil {
			return ierr
		}
	}
	if err := runGitChecked(dir, "init", "-q", "--template="); err != nil {
		return fmt.Errorf("git init: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".git", "hooks"), 0o755); err != nil {
		return fmt.Errorf("create empty git hooks dir: %w", err)
	}
	if err := runGitChecked(dir, "config", "core.hooksPath", ".git/hooks"); err != nil {
		return fmt.Errorf("git config core.hooksPath: %w", err)
	}
	if err := runGitChecked(dir, "config", "core.ignoreCase", "false"); err != nil {
		return fmt.Errorf("git config core.ignoreCase: %w", err)
	}
	if err := runGitChecked(dir, "config", "core.excludesFile", os.DevNull); err != nil {
		return fmt.Errorf("git config core.excludesFile: %w", err)
	}
	if err := writeWorkspaceGitResetAttributesInRoot(wsRoot, dir, true); err != nil {
		return err
	}
	if err := runGitChecked(dir, "config", "core.attributesFile", workspaceGitResetAttributesRelPath); err != nil {
		return fmt.Errorf("git config core.attributesFile: %w", err)
	}
	cleanHomes := mergeWorkspaceHomeRelDirs([]string{".qwen"}, homeRelDirs)
	cleanExtras := mergeWorkspaceRelPaths(extraRelPaths)
	if err := writeWorkspaceGitExclude(dir, cleanHomes, cleanExtras); err != nil {
		return err
	}
	if err := runGitChecked(dir, "config", "user.name", "lmark"); err != nil {
		return fmt.Errorf("git config user.name: %w", err)
	}
	if err := runGitChecked(dir, "config", "user.email", "lmark@local"); err != nil {
		return fmt.Errorf("git config user.email: %w", err)
	}
	if err := runGitChecked(dir, "config", "commit.gpgsign", "false"); err != nil {
		return fmt.Errorf("git config commit.gpgsign: %w", err)
	}
	if err := runGitChecked(dir, "config", "tag.gpgsign", "false"); err != nil {
		return fmt.Errorf("git config tag.gpgsign: %w", err)
	}
	lsArgs := []string{"-c", "core.ignoreCase=false", "--no-replace-objects", "ls-files", "--others", "--exclude-standard", "-z", "--", ".", ":(exclude,top).env", ":(exclude,top).env.*"}
	for _, rel := range cleanExtras {
		lsArgs = append(lsArgs, ":(exclude,top,literal)"+rel)
	}
	filesToStage, err := runGitCheckedOutput(dir, lsArgs...)
	if err != nil {
		return fmt.Errorf("git ls-files initial workspace: %w", err)
	}
	if len(filesToStage) > 0 {
		if err := runGitCheckedWithInput(dir, filesToStage, "--literal-pathspecs", "-c", "core.ignoreCase=false", "--no-replace-objects", "add", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
			return fmt.Errorf("git add initial workspace: %w", err)
		}
	}
	if err := runGitChecked(dir, "-c", "core.hooksPath=.git/hooks", "-c", "core.ignoreCase=false", "--no-replace-objects", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "lmark: initial workspace", "--allow-empty", "--no-verify"); err != nil {
		return fmt.Errorf("git commit initial workspace: %w", err)
	}
	objInfo, objErr := os.Stat(filepath.Join(dir, ".git", "objects"))
	if objErr != nil {
		return fmt.Errorf("verify initial git objects dir: %w", objErr)
	}
	if !objInfo.IsDir() {
		return fmt.Errorf("verify initial git objects dir: %q is not a directory", filepath.Join(dir, ".git", "objects"))
	}
	headOut, err := runGitCheckedOutput(dir, "-c", "core.ignoreCase=false", "--no-replace-objects", "rev-parse", "--verify", "-q", "HEAD")
	if err != nil {
		return fmt.Errorf("verify initial git HEAD: %w", err)
	}
	headSHA := strings.TrimSpace(headOut)
	if !isValidGitCommitSHA(headSHA) {
		return fmt.Errorf("verify initial git HEAD: unexpected commit SHA %q", headSHA)
	}
	if err := runGitChecked(dir, "-c", "core.ignoreCase=false", "--no-replace-objects", "cat-file", "-e", "HEAD^{tree}"); err != nil {
		return fmt.Errorf("verify initial git HEAD tree: %w", err)
	}
	return nil
}

func initGitRepoWithHomes(dir string, homeRelDirs, extraRelPaths []string) error {
	return initGitRepoWithHomesInRoot(nil, dir, homeRelDirs, extraRelPaths)
}

// verifyNoSensitivePathsInGit verifies that neither the Git index nor ANY retained Git history
// (refs, HEAD, reflogs, and every commit or standalone tree object in .git/objects/) contains any
// path in sensitiveRelPaths or any Qwen-sensitive entry inside any discovered Qwen home directory
// (preserving exact case and literal whitespace), and rejects repositories containing Git
// replacement refs (refs/replace/). Every git command disables replacement object processing
// (--no-replace-objects) and enforces case-sensitive path matching (-c core.ignoreCase=false).
// If .git exists and any git inspection command fails, returns an explicit error so callers fail closed.
func verifyNoSensitivePathsInGit(workDir string, sensitiveRelPaths, homeRelDirs []string) error {
	if _, err := os.Lstat(filepath.Join(workDir, ".git")); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat workspace .git: %w", err)
	}

	gitEnv := isolatedGitEnv()
	gitCmd := func(args ...string) *exec.Cmd {
		fullArgs := make([]string, 0, len(args)+7)
		fullArgs = append(fullArgs,
			"-c", "core.ignoreCase=false",
			"-c", "core.excludesFile="+os.DevNull,
			"-c", "core.attributesFile="+os.DevNull,
			"--no-replace-objects",
		)
		fullArgs = append(fullArgs, args...)
		cmd := exec.Command("git", fullArgs...)
		cmd.Dir = workDir
		cmd.Env = gitEnv
		return cmd
	}

	replaceOut, err := gitCmd("for-each-ref", "--format=%(refname)", "refs/replace").Output()
	if err != nil {
		return fmt.Errorf("verify git replace refs: %w", err)
	}
	if strings.TrimSpace(string(replaceOut)) != "" {
		return fmt.Errorf("refusing publication: workspace repository contains Git replace refs")
	}

	sensitiveSet := make(map[string]bool, len(sensitiveRelPaths))
	sensitiveList := make([]string, 0, len(sensitiveRelPaths))
	for _, raw := range sensitiveRelPaths {
		rel, ok := normalizeWorkspaceRelPath(raw)
		if !ok || sensitiveSet[rel] {
			continue
		}
		sensitiveSet[rel] = true
		sensitiveList = append(sensitiveList, rel)
	}
	homes := mergeWorkspaceHomeRelDirs([]string{".qwen"}, homeRelDirs)

	matchesSensitive := func(entry string) bool {
		if entry == "" {
			return false
		}
		p := filepath.ToSlash(entry)
		if isWorkspaceDotEnvName(p) {
			return true
		}
		if sensitiveSet[p] {
			return true
		}
		for _, s := range sensitiveList {
			if strings.HasPrefix(p, s+"/") {
				return true
			}
		}
		for _, h := range homes {
			if h == "." {
				if !strings.Contains(p, "/") && harness.IsQwenSensitiveConfigFileName(p) {
					return true
				}
				continue
			}
			if rest, ok := strings.CutPrefix(p, h+"/"); ok && !strings.Contains(rest, "/") && harness.IsQwenSensitiveConfigFileName(rest) {
				return true
			}
		}
		return false
	}

	idxOut, err := gitCmd("ls-files", "-z").Output()
	if err != nil {
		return fmt.Errorf("verify git index cleanliness: %w", err)
	}
	for _, entry := range strings.Split(string(idxOut), "\x00") {
		if matchesSensitive(entry) {
			return fmt.Errorf("refusing publication: sensitive workspace path %q is present in git index", entry)
		}
	}

	seenCommits := map[string]bool{}
	var commits []string
	addCommit := func(sha string) {
		if sha != "" && !seenCommits[sha] {
			seenCommits[sha] = true
			commits = append(commits, sha)
		}
	}

	revOut, err := gitCmd("rev-list", "--all", "--reflog").Output()
	if err != nil {
		return fmt.Errorf("verify git commit history and reflogs: %w", err)
	}
	for _, sha := range strings.Fields(string(revOut)) {
		addCommit(sha)
	}
	if headOut, herr := gitCmd("rev-parse", "--verify", "-q", "HEAD").Output(); herr == nil {
		addCommit(strings.TrimSpace(string(headOut)))
	}

	catOut, err := gitCmd("cat-file", "--batch-all-objects", "--batch-check=%(objecttype) %(objectname)").Output()
	if err != nil {
		return fmt.Errorf("verify git object store: %w", err)
	}
	seenTrees := map[string]bool{}
	var allTrees []string
	for _, line := range strings.Split(string(catOut), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		objType, sha := fields[0], fields[1]
		switch objType {
		case "commit":
			addCommit(sha)
		case "tree":
			if !seenTrees[sha] {
				seenTrees[sha] = true
				allTrees = append(allTrees, sha)
			}
		}
	}

	type lsTreeEntry struct {
		typ  string
		sha  string
		path string
	}
	parseLsTreeEntries := func(raw []byte) ([]lsTreeEntry, error) {
		var out []lsTreeEntry
		for _, rec := range strings.Split(string(raw), "\x00") {
			if rec == "" {
				continue
			}
			tab := strings.IndexByte(rec, '\t')
			if tab <= 0 {
				return nil, fmt.Errorf("unexpected git ls-tree record %q", rec)
			}
			meta := strings.Fields(rec[:tab])
			if len(meta) < 3 {
				return nil, fmt.Errorf("unexpected git ls-tree header %q", rec[:tab])
			}
			out = append(out, lsTreeEntry{
				typ:  meta[1],
				sha:  meta[2],
				path: rec[tab+1:],
			})
		}
		return out, nil
	}

	visitedTrees := map[string]bool{}
	for _, sha := range commits {
		rootTreeOut, rterr := gitCmd("rev-parse", "--verify", sha+"^{tree}").Output()
		if rterr != nil {
			return fmt.Errorf("verify git commit root tree %s: %w", sha, rterr)
		}
		if rt := strings.TrimSpace(string(rootTreeOut)); rt != "" {
			visitedTrees[rt] = true
		}

		treeOut, terr := gitCmd("ls-tree", "-r", "-t", "-z", sha).Output()
		if terr != nil {
			return fmt.Errorf("verify git commit tree %s: %w", sha, terr)
		}
		entries, perr := parseLsTreeEntries(treeOut)
		if perr != nil {
			return fmt.Errorf("parse git commit tree %s: %w", sha, perr)
		}
		for _, e := range entries {
			if e.typ == "tree" {
				visitedTrees[e.sha] = true
			}
			if matchesSensitive(e.path) {
				return fmt.Errorf("refusing publication: sensitive workspace path %q is present in git commit %s", e.path, sha)
			}
		}
	}

	var unvisitedTrees []string
	for _, tsha := range allTrees {
		if !visitedTrees[tsha] {
			unvisitedTrees = append(unvisitedTrees, tsha)
		}
	}
	if len(unvisitedTrees) > 0 {
		unvisitedEntries := make(map[string][]lsTreeEntry, len(unvisitedTrees))
		childOfUnvisited := map[string]bool{}
		for _, tsha := range unvisitedTrees {
			treeOut, terr := gitCmd("ls-tree", "-r", "-t", "-z", tsha).Output()
			if terr != nil {
				return fmt.Errorf("verify standalone git tree %s: %w", tsha, terr)
			}
			entries, perr := parseLsTreeEntries(treeOut)
			if perr != nil {
				return fmt.Errorf("parse standalone git tree %s: %w", tsha, perr)
			}
			unvisitedEntries[tsha] = entries
			for _, e := range entries {
				if e.typ == "tree" {
					childOfUnvisited[e.sha] = true
				}
			}
		}
		for _, tsha := range unvisitedTrees {
			if childOfUnvisited[tsha] {
				continue
			}
			for _, e := range unvisitedEntries[tsha] {
				if matchesSensitive(e.path) {
					return fmt.Errorf("refusing publication: sensitive workspace path %q is present in standalone git tree %s", e.path, tsha)
				}
			}
		}
	}
	return nil
}

func initGitRepo(dir string, extraRelPaths ...string) error {
	return initGitRepoWithHomes(dir, nil, extraRelPaths)
}

// isolatedGitEnv returns a copy of the process environment stripped of all GIT_*
// environment variables (repository redirection, object storage, hooks, config,
// pathspec modes, attributes, etc.), with system/global gitconfigs and system
// gitattributes explicitly disabled so runner-owned Git commands operate strictly
// on the workspace's own repository.
func isolatedGitEnv() []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+3)
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(k), "GIT_") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_ATTR_NOSYSTEM=1",
	)
	return out
}

// isolatedGitConfigArgs returns per-command Git config overrides that disable
// per-user excludes and attributes files ($XDG_CONFIG_HOME/git/{ignore,attributes},
// ~/.config/git/{ignore,attributes}) while keeping workspace-local .gitignore,
// .git/info/exclude, and .gitattributes active.
func isolatedGitConfigArgs() []string {
	return []string{
		"-c", "core.excludesFile=" + os.DevNull,
		"-c", "core.attributesFile=" + os.DevNull,
	}
}

func runGitCheckedOutput(dir string, args ...string) (string, error) {
	fullArgs := append(isolatedGitConfigArgs(), args...)
	c := exec.Command("git", fullArgs...)
	c.Dir = dir
	c.Env = isolatedGitEnv()
	var stdout, stderr strings.Builder
	c.Stdout = &stdout
	c.Stderr = &stderr
	if err := c.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return stdout.String(), nil
}

func runGitCheckedWithInput(dir, stdin string, args ...string) error {
	fullArgs := append(isolatedGitConfigArgs(), args...)
	c := exec.Command("git", fullArgs...)
	c.Dir = dir
	c.Env = isolatedGitEnv()
	c.Stdin = strings.NewReader(stdin)
	var stderr strings.Builder
	c.Stderr = &stderr
	if err := c.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func runGitChecked(dir string, args ...string) error {
	_, err := runGitCheckedOutput(dir, args...)
	return err
}

func isValidGitCommitSHA(sha string) bool {
	if len(sha) != 40 && len(sha) != 64 {
		return false
	}
	for i := 0; i < len(sha); i++ {
		c := sha[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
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
	var manifestHashes map[string]bool
	hasManifest := false
	cleanWorkDir := filepath.Clean(workDir)
	if filepath.Base(cleanWorkDir) == "workspace" {
		runDir := filepath.Dir(cleanWorkDir)
		if raw, err := tasks.ReadBoundedRegularFileInDir(runDir, runstore.StarterExcludedFile, runstore.MaxStarterExcludedManifestSize); err == nil {
			if parsed, perr := runstore.ParseStarterExcludedHashes(raw); perr == nil {
				manifestHashes = parsed
				hasManifest = true
			}
		}
	}
	extraIgnored := make(map[string]bool)
	if !hasManifest {
		for _, rel := range harness.QwenWorkspaceLocalConfigRelPaths(workDir) {
			extraIgnored[rel] = true
		}
	}
	isIgnored := func(p string) bool {
		if p == "" {
			return true
		}
		p = filepath.ToSlash(p)
		if p == "package-lock.json" || p == ".gitignore" || isWorkspaceDotEnvName(p) {
			return true
		}
		if hasManifest {
			if !runstore.IsProtectedStarterCoreRelPath(p) && manifestHashes[runstore.HashStarterExcludedRelPath(p)] {
				return true
			}
		} else if extraIgnored[p] {
			return true
		}
		for _, prefix := range []string{"node_modules/", "dist/", ".realism-bench/", ".git/", ".qwen/"} {
			if strings.HasPrefix(p, prefix) || p == strings.TrimSuffix(prefix, "/") {
				return true
			}
		}
		return false
	}

	gitEnv := isolatedGitEnv()
	// 1. Check committed changes since the initial workspace commit (NUL-delimited to preserve exact whitespace/special chars).
	revCmd := exec.Command("git", "-c", "core.ignoreCase=false", "-c", "core.excludesFile="+os.DevNull, "-c", "core.attributesFile="+os.DevNull, "--no-replace-objects", "rev-list", "--max-parents=0", "HEAD")
	revCmd.Dir = workDir
	revCmd.Env = gitEnv
	if rootOut, err := revCmd.Output(); err == nil {
		roots := strings.Fields(string(rootOut))
		if len(roots) > 0 {
			diffCmd := exec.Command("git", "-c", "core.ignoreCase=false", "-c", "core.excludesFile="+os.DevNull, "-c", "core.attributesFile="+os.DevNull, "--no-replace-objects", "diff", "--name-only", "-z", roots[0], "HEAD")
			diffCmd.Dir = workDir
			diffCmd.Env = gitEnv
			if diffOut, err := diffCmd.Output(); err == nil {
				for _, entry := range strings.Split(string(diffOut), "\x00") {
					if entry == "" {
						continue
					}
					if !isIgnored(entry) {
						return true
					}
				}
			}
		}
	}

	// 2. Check uncommitted tracked & untracked working-tree changes (NUL-delimited to preserve exact filenames).
	stCmd := exec.Command("git", "-c", "core.ignoreCase=false", "-c", "core.excludesFile="+os.DevNull, "-c", "core.attributesFile="+os.DevNull, "--no-replace-objects", "status", "--porcelain", "-z", "-uall")
	stCmd.Dir = workDir
	stCmd.Env = gitEnv
	stOut, err := stCmd.Output()
	if err != nil {
		return true
	}
	records := strings.Split(string(stOut), "\x00")
	for i := 0; i < len(records); i++ {
		rec := records[i]
		if len(rec) < 4 {
			continue
		}
		xy := rec[:2]
		p := rec[3:]
		if !isIgnored(p) {
			return true
		}
		// In porcelain -z mode, rename/copy entries emit a second NUL-delimited record for orig path.
		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			i++
		}
	}
	return false
}

func collectWorkspaceStats(root string) (files, loc, commits int) {
	revCountCmd := exec.Command("git", "-c", "core.ignoreCase=false", "-c", "core.excludesFile="+os.DevNull, "-c", "core.attributesFile="+os.DevNull, "--no-replace-objects", "rev-list", "--count", "HEAD")
	revCountCmd.Dir = root
	revCountCmd.Env = isolatedGitEnv()
	if out, err := revCountCmd.Output(); err == nil {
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
		if raw, err := scenefile.Read(path, scenefile.MaxBytes); err == nil {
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
