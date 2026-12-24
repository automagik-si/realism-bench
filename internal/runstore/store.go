// Package runstore manages runs, evaluations, judge reports, real camera takes, media, and votes under ~/.realism-bench.
package runstore

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/automagik-si/realism-bench/v2/internal/config"
)

type HardwareInfo struct {
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	CPU     string `json:"cpu,omitempty"`
	RAMGiB  int    `json:"ram_gib,omitempty"`
	GPU     string `json:"gpu,omitempty"`
	GPUVRAM string `json:"gpu_vram,omitempty"`
}

// UsageInfo records token volume and monetary cost for a run (measured from harness logs,
// vLLM /metrics deltas, pricing table fallback, or local electricity estimate).
type UsageInfo struct {
	InputTokens       int64   `json:"input_tokens,omitempty"`
	CachedInputTokens int64   `json:"cached_input_tokens,omitempty"`
	OutputTokens      int64   `json:"output_tokens,omitempty"`
	ReasoningTokens   int64   `json:"reasoning_tokens,omitempty"`
	TotalTokens       int64   `json:"total_tokens,omitempty"`
	CostUSD           float64 `json:"cost_usd,omitempty"`
	CostSource        string  `json:"cost_source,omitempty"`   // "harness" | "pricing_table" | "electricity" | "manual" | "hybrid"
	CostCoverage      string  `json:"cost_coverage,omitempty"` // "" | "complete" | "partial" | "incomplete"
	IsLocal           bool    `json:"is_local,omitempty"`
	// ModelsServed is the tokens per model name. A local run has the names of the session logs. In
	// public metadata, the run's own model has only its public name and those that the run declares.
	// It adds up to TotalTokens and is absent when no session log was read.
	ModelsServed map[string]int64 `json:"models_served,omitempty"`
}

// ModelsServed entries that are no model names.
const (
	UnknownModel = "unknown"     // tokens that the log gives no model name
	HiddenModel  = "hidden-name" // in public metadata: a name that could hold a path or a host
)

// CheckModelsServed reports what is wrong with ModelsServed. It must be called before the names
// are cleaned for the public, because cleaning adds up the entries whose names become the same.
func (u *UsageInfo) CheckModelsServed() error {
	if u == nil || u.ModelsServed == nil {
		return nil
	}
	left := u.TotalTokens
	for name, tokens := range u.ModelsServed {
		if strings.TrimSpace(name) == "" || tokens <= 0 {
			return errors.New("every entry of models_served needs a name and a positive number of tokens")
		}
		if tokens > left {
			return errors.New("models_served adds up to more than total_tokens")
		}
		left -= tokens
	}
	if left != 0 {
		return fmt.Errorf("models_served must add up to total_tokens; list tokens without a model name as %q", UnknownModel)
	}
	return nil
}

// SettleModelsServed makes ModelsServed fit a total that was counted in another way: tokens that
// no entry covers are unknown. Entries that exceed the total cannot be right and are dropped.
func (u *UsageInfo) SettleModelsServed() {
	if u.ModelsServed == nil {
		return
	}
	left := u.TotalTokens
	for _, tokens := range u.ModelsServed {
		left -= tokens
	}
	if left > 0 {
		u.ModelsServed[UnknownModel] += left
	} else if left < 0 {
		u.ModelsServed = nil
	}
}

// EnergyInfo records electrical power and energy spent during a run (primarily for local models).
type EnergyInfo struct {
	EnergyWh       float64 `json:"energy_wh,omitempty"`
	SuiteEnergyWh  float64 `json:"suite_energy_wh,omitempty"`
	SharedBatch    bool    `json:"shared_batch,omitempty"`
	AvgWatts       float64 `json:"avg_watts,omitempty"`
	PeakWatts      float64 `json:"peak_watts,omitempty"`
	Samples        int     `json:"samples,omitempty"`
	KWhRateUSD     float64 `json:"kwh_rate_usd,omitempty"`
	ElectricityUSD float64 `json:"electricity_usd,omitempty"`
	Source         string  `json:"source,omitempty"` // "nvidia-smi" | "rapl" | "hwmon" | "power-cmd" | "manual"
}

// OrchestrationInfo records parallel execution, subagent delegation, and modular architecture
// telemetry observed during a run (key metric for Realism-Bench Suite v2.0).
type OrchestrationInfo struct {
	SuiteID                 string  `json:"suite_id,omitempty"`
	SuiteConcurrency        int     `json:"suite_concurrency,omitempty"`
	SuiteWallSeconds        float64 `json:"suite_wall_s,omitempty"`
	SubagentsSpawned        int     `json:"subagents_spawned,omitempty"`
	MaxParallelSubagents    int     `json:"max_parallel_subagents,omitempty"`
	ParallelToolBatches     int     `json:"parallel_tool_batches,omitempty"`
	ToolCallsTotal          int     `json:"tool_calls_total,omitempty"`
	ModularFilesCreated     int     `json:"modular_files_created,omitempty"`
	EffectiveTokPerSec      float64 `json:"effective_tok_per_s,omitempty"`
	OrchestratorModel       string  `json:"orchestrator_model,omitempty"`
	OrchestratorModelSource string  `json:"orchestrator_model_source,omitempty"`
	WorkerModel             string  `json:"worker_model,omitempty"`
	VerifierModel           string  `json:"verifier_model,omitempty"`
	SubagentsSucceeded      int     `json:"subagents_succeeded,omitempty"`
	SubagentsFailed         int     `json:"subagents_failed,omitempty"`
	WorkerHandoffs          int     `json:"worker_handoffs,omitempty"`
	Escalations             int     `json:"escalations,omitempty"`
	VerifierRounds          int     `json:"verifier_rounds,omitempty"`
	VerifierRescues         int     `json:"verifier_rescues,omitempty"`
	Source                  string  `json:"source,omitempty"` // "omp" | "claude" | "codex" | "agy" | "alex" | "qwen" | "workspace"
}

// RecipeInfo records the exact reproducible inference stack (engine, quant, KV cache,
// hardware GPUs, harness config, and 1-click agent prompt) used to produce a run.
type RecipeInfo struct {
	ID              string   `json:"id"`
	Badge           string   `json:"badge,omitempty"`
	Status          string   `json:"status,omitempty"`
	Model           string   `json:"model,omitempty"`
	WeightsRepo     string   `json:"weights_repo,omitempty"`
	WeightsLicense  string   `json:"weights_license,omitempty"`
	WeightsQuant    string   `json:"weights_quant,omitempty"`
	PLETable        string   `json:"ple_table,omitempty"`
	Engine          string   `json:"engine,omitempty"`
	EngineVersion   string   `json:"engine_version,omitempty"`
	EngineRepo      string   `json:"engine_repo,omitempty"`
	EnginePatches   []string `json:"engine_patches,omitempty"`
	KVQuant         string   `json:"kv_quant,omitempty"`
	ContextWindow   int      `json:"context_window,omitempty"`
	ParallelSlots   int      `json:"parallel_slots,omitempty"`
	SpecDecode      string   `json:"spec_decode,omitempty"`
	Vision          bool     `json:"vision,omitempty"`
	HardwareGPUs    string   `json:"hardware_gpus,omitempty"`
	HardwareArch    string   `json:"hardware_arch,omitempty"`
	HardwareVRAMGiB int      `json:"hardware_vram_gib,omitempty"`
	ClientHarness   string   `json:"client_harness,omitempty"`
	RecipeCardURL   string   `json:"recipe_card_url,omitempty"`
	ProfileURL      string   `json:"profile_url,omitempty"`
	BenchmarksURL   string   `json:"benchmarks_url,omitempty"`
	DeployCmd       string   `json:"deploy_cmd,omitempty"`
	AgentPrompt     string   `json:"agent_prompt,omitempty"`
}

// Categories of a failed run.
const (
	FailureModel          = "model_failure"  // the scene broke a rule or did not work
	FailureLeftoverFiles  = "leftover_files" // only the agent's scratch files failed the check
	FailureInfrastructure = "infrastructure" // the attempt never reached a model
	FailureUnclassified   = "unclassified"   // nobody has decided yet
)

// FailureInfo says why a run failed. Only the server sets ReceivedAt, on a published record.
type FailureInfo struct {
	Category   string    `json:"category"`
	Reason     string    `json:"reason"`
	ReceivedAt time.Time `json:"received_at,omitzero"`
}

func ValidFailureCategory(c string) bool {
	return c == FailureModel || c == FailureLeftoverFiles || c == FailureInfrastructure || c == FailureUnclassified
}

type RunMeta struct {
	ID               string             `json:"id"`
	Task             string             `json:"task"`
	SuiteVersion     string             `json:"suite_version,omitempty"`
	TaskVersion      string             `json:"task_version,omitempty"`
	ProtocolVersion  string             `json:"protocol_version,omitempty"`
	User             string             `json:"user"`
	Harness          string             `json:"harness"`
	HarnessVersion   string             `json:"harness_version,omitempty"`
	Model            string             `json:"model"`
	IsLocal          bool               `json:"is_local,omitempty"`
	EndpointLocality string             `json:"endpoint_locality,omitempty"` // "" (unset) | "local" | "remote"
	Effort           string             `json:"effort,omitempty"`
	TrialIndex       int                `json:"trial_index,omitempty"`
	ShotsUsed        int                `json:"shots_used,omitempty"`
	AuthoringNetwork bool               `json:"authoring_network,omitempty"`
	Command          string             `json:"command,omitempty"`
	StartedAt        time.Time          `json:"started_at"`
	EndedAt          time.Time          `json:"ended_at"`
	WallSeconds      float64            `json:"wall_s"`
	ExitCode         int                `json:"exit_code"`
	FilesChanged     int                `json:"files_changed"`
	SourceLOC        int                `json:"source_loc"`
	Commits          int                `json:"commits"`
	Hardware         HardwareInfo       `json:"hardware"`
	Usage            *UsageInfo         `json:"usage,omitempty"`
	Energy           *EnergyInfo        `json:"energy,omitempty"`
	Orchestration    *OrchestrationInfo `json:"orchestration,omitempty"`
	Recipe           *RecipeInfo        `json:"recipe,omitempty"`
	Failure          *FailureInfo       `json:"failure,omitempty"`
	Sandbox          string             `json:"sandbox,omitempty"` // "bwrap" | "none"; empty when not recorded
	SubmittedURL     string             `json:"submitted_url,omitempty"`
	// PublicID pins the host-neutral alias a run was published under. The server records it
	// before a metadata change (such as PATCH /recipe) could alter what PublicRunID derives,
	// so a published link never changes or reverts to a host-bearing raw ID.
	PublicID string `json:"public_id,omitempty"`
	// ModelAliases are server-derived, host-neutral model identities the run was also known
	// by (e.g. the submitted route before a recipe's declared model replaced it). They exist
	// only to keep judge-independence checks complete and are never exposed publicly.
	ModelAliases []string `json:"model_aliases,omitempty"`
	// ProducingRoute is the host-neutral model route the run was produced through (e.g.
	// "local/alex-swarm" serving a recipe's declared weights). Unlike ModelAliases, which is a
	// sorted history, it names that one route, so it survives a later recipe replacement
	// (submit --recipe) and the client can upload it as the run's model. It is internal routing
	// metadata: the server derives its own and never exposes it publicly.
	ProducingRoute string `json:"producing_route,omitempty"`
}

var knownPublicModelPrefixes = map[string]bool{
	"openai":            true,
	"anthropic":         true,
	"google":            true,
	"deepseek":          true,
	"qwen":              true,
	"meta-llama":        true,
	"meta":              true,
	"mistralai":         true,
	"mistral":           true,
	"x-ai":              true,
	"xai":               true,
	"moonshotai":        true,
	"kimi":              true,
	"nvidia":            true,
	"alibaba":           true,
	"thinking-machines": true,
	"thinkingmachines":  true,
	"huggingface":       true,
	"hf":                true,
	"local":             true,
	"ollama":            true,
	"vllm":              true,
	"sglang":            true,
	"strata":            true,
	"llamacpp":          true,
	"llama.cpp":         true,
	"mlx":               true,
	"lmstudio":          true,
	"alex":              true,
	"openrouter":        true,
}

// CanonicalModel returns a host-neutral public model identifier by stripping private
// local provider/host prefixes (e.g. "<host-alias>/Qwen/Qwen4-35B-A3B" -> "Qwen/Qwen4-35B-A3B",
// or "<host-alias>/Qwen4-35B-A3B" on a local run -> "local/Qwen4-35B-A3B").
func CanonicalModel(model string, recipe *RecipeInfo, isLocal bool) string {
	// An attached recipe's declared model is the authoritative public identity: the run's
	// own model string is often a LiteLLM route alias (e.g. "local/alex-swarm") that says
	// nothing about the weights served behind it.
	if recipe != nil && len(splitModelParts(recipe.Model)) > 0 {
		return CanonicalModel(recipe.Model, nil, isLocal)
	}

	// Trim whitespace and slashes around every "/"-separated segment and drop empty segments,
	// so outer slashes and spaces never survive into the identity (a first pass is a fixed point).
	parts := splitModelParts(model)
	if len(parts) == 0 {
		return "default"
	}
	m := strings.Join(parts, "/")

	// 3+ slash-separated segments (e.g. "<private-host>/<org>/<model>"):
	// preserve known public runtime/provider prefixes (e.g. "local/Qwen/Qwen4-35B-A3B"),
	// and strip unknown leading host/profile aliases.
	if len(parts) >= 3 {
		prefix := strings.ToLower(strings.TrimSpace(parts[0]))
		if knownPublicModelPrefixes[prefix] {
			return m
		}
		// Keep the trailing "<org>/<model>". On a local run whose org is not a known
		// public prefix, mark it "local/<org>/<model>" so a second pass is a fixed point
		// (a bare "<org>/<model>" would be rewritten to "local/<model>" and lose the org).
		tail := parts[len(parts)-2:]
		if isLocal && !knownPublicModelPrefixes[strings.ToLower(strings.TrimSpace(tail[0]))] {
			return "local/" + strings.Join(tail, "/")
		}
		return strings.Join(tail, "/")
	}

	// 2 segments on a local run with a non-standard prefix (likely a private machine/profile alias).
	if len(parts) == 2 && isLocal {
		prefix := strings.ToLower(strings.TrimSpace(parts[0]))
		if !knownPublicModelPrefixes[prefix] {
			return "local/" + parts[1]
		}
	}
	return m
}

// splitModelParts splits a model route on "/" after trimming whitespace and slashes from the
// whole string and from every segment, dropping empty segments: " / local / Weights / " yields
// ["local", "Weights"]. CanonicalModel and IsLocalModelHint share it so they agree on segments.
func splitModelParts(model string) []string {
	var parts []string
	for _, p := range strings.Split(strings.Trim(strings.TrimSpace(model), "/"), "/") {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	return parts
}

var placeholderModelNames = map[string]bool{
	"":        true,
	"default": true,
	"unknown": true,
	"none":    true,
	"null":    true,
	"n/a":     true,
}

// ModelEffortSuffixes are the reasoning efforts that harnesses append to a model name.
var ModelEffortSuffixes = []string{"-minimal", "-low", "-medium", "-high", "-xhigh", "-max", "-ultra", "-off", "-auto"}

// modelEffortSuffixes adds the speed suffix, which names the same model at another price.
var modelEffortSuffixes = append([]string{"-fast"}, ModelEffortSuffixes...)

func stripModelEffortSuffixes(v string) string {
	for changed := true; changed; {
		changed = false
		for _, suf := range modelEffortSuffixes {
			if len(v) > len(suf) && strings.HasSuffix(v, suf) {
				v = strings.TrimSuffix(v, suf)
				changed = true
			}
		}
	}
	return v
}

// IsPlaceholderModel reports whether model is empty, whitespace-only, slash-only, or names a
// non-specific placeholder ("default", "unknown", "none", "null", "n/a", a hidden name) either directly or as
// the leaf segment of a route (ignoring case and effort/speed suffixes).
func IsPlaceholderModel(model string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(model))
	if placeholderModelNames[trimmed] || IsHiddenModel(model) {
		return true
	}
	parts := splitModelParts(model)
	if len(parts) == 0 {
		return true
	}
	joined := strings.ToLower(strings.Join(parts, "/"))
	strippedJoined := stripModelEffortSuffixes(joined)
	if placeholderModelNames[joined] || placeholderModelNames[strippedJoined] ||
		strings.HasSuffix(joined, "/n/a") || strings.HasSuffix(strippedJoined, "/n/a") {
		return true
	}
	rawLeaf := strings.ToLower(parts[len(parts)-1])
	if placeholderModelNames[rawLeaf] || placeholderModelNames[stripModelEffortSuffixes(rawLeaf)] {
		return true
	}
	canon := strings.ToLower(CanonicalModel(model, nil, false))
	strippedCanon := stripModelEffortSuffixes(canon)
	if placeholderModelNames[canon] || placeholderModelNames[strippedCanon] ||
		strings.HasSuffix(canon, "/n/a") || strings.HasSuffix(strippedCanon, "/n/a") {
		return true
	}
	leaf := canon
	if i := strings.LastIndex(canon, "/"); i >= 0 {
		leaf = canon[i+1:]
	}
	if placeholderModelNames[stripModelEffortSuffixes(leaf)] {
		return true
	}
	return false
}

// localRuntimePrefixes are the leading route segments that name a local serving runtime.
var localRuntimePrefixes = map[string]bool{"local": true, "ollama": true, "vllm": true, "mlx": true, "lmstudio": true}

// IsLocalModelHint reports whether a model route names a local serving runtime
// (local/, ollama/, vllm/, mlx/ or lmstudio/ followed by a model), case-insensitively and
// regardless of surrounding whitespace or slashes.
func IsLocalModelHint(model string) bool {
	parts := splitModelParts(model)
	return len(parts) >= 2 && localRuntimePrefixes[strings.ToLower(parts[0])]
}

// ModelHintsLocal reports whether a declared model names a local runtime either as written or
// after host-alias stripping ("<host>/local/Weights" canonicalizes to "local/Weights"), so a
// hint that sanitization would surface is already honoured on the first pass.
func ModelHintsLocal(model string) bool {
	return modelHintsLocal(model)
}

// modelHintsLocal reports whether a declared model names a local runtime either as written or
// after host-alias stripping ("<host>/local/Weights" canonicalizes to "local/Weights"), so a
// hint that sanitization would surface is already honoured on the first pass.
func modelHintsLocal(model string) bool {
	return IsLocalModelHint(model) || IsLocalModelHint(CanonicalModel(model, nil, false))
}

// hasLocalModelHint reports whether meta carries a local-runtime route prefix (local/, ollama/,
// vllm/, mlx/, lmstudio/) without being explicitly marked remote. Used ONLY for host-alias
// stripping and display hints, NEVER to set IsLocal or grant verified local provenance on Suite 2.0.
func (m RunMeta) hasLocalModelHint() bool {
	if strings.EqualFold(strings.TrimSpace(m.EndpointLocality), "remote") {
		return false
	}
	if modelHintsLocal(m.Model) {
		return true
	}
	if m.Recipe != nil && modelHintsLocal(m.Recipe.Model) {
		return true
	}
	if modelHintsLocal(m.ProducingRoute) {
		return true
	}
	return false
}

// isLocalMeta resolves locality from every signal that SanitizeMetaForPublic preserves or
// rewrites. For Suite 2.0, bare energy_wh, recipe.hardware_gpus strings, and model-name prefixes
// (such as local/ or ollama/) NEVER promote a run to is_local=true — independent explicit
// structured local provenance is required (RFC v2.2 HIGH #6 & #7).
func (m RunMeta) isLocalMeta() bool {
	if strings.TrimSpace(m.SuiteVersion) == "2.0" {
		if strings.EqualFold(strings.TrimSpace(m.EndpointLocality), "remote") {
			return false
		}
		if strings.EqualFold(strings.TrimSpace(m.EndpointLocality), "local") {
			return true
		}
		if m.IsLocal {
			return true
		}
		if m.Usage != nil && m.Usage.IsLocal {
			return true
		}
		return false
	}
	if m.IsLocal {
		return true
	}
	if m.Usage != nil && m.Usage.IsLocal {
		return true
	}
	if m.Energy != nil && m.Energy.EnergyWh > 0 {
		return true
	}
	if m.Recipe != nil && strings.TrimSpace(m.Recipe.HardwareGPUs) != "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(m.EndpointLocality)) {
	case "remote":
		return false
	case "local":
		return true
	}
	if modelHintsLocal(m.Model) {
		return true
	}
	if m.Recipe != nil && modelHintsLocal(m.Recipe.Model) {
		return true
	}
	if modelHintsLocal(m.ProducingRoute) {
		return true
	}
	return false
}

// EffectiveIsLocal reports whether the run is local using the canonical runstore locality precedence.
func (m RunMeta) EffectiveIsLocal() bool {
	return m.isLocalMeta()
}

// PublicModel returns the host-neutral public model identifier for this run.
func (m RunMeta) PublicModel() string {
	return CanonicalModel(m.Model, m.Recipe, m.isLocalMeta() || m.hasLocalModelHint())
}

// SanitizeMetaForPublic returns a copy of RunMeta safe for public storage and HTTP APIs:
// private local host aliases are stripped from Model and the recipe's declared model, and local
// CLI invocations are omitted from Command. When an attached recipe's model replaces the
// submitted route, the route's host-neutral form is kept in ModelAliases (sorted, without
// duplicates) so judge-independence checks still see it; so is ProducingRoute (canonicalized in
// place) when it differs from the final model. It is idempotent on the whole struct:
// SanitizeMetaForPublic(SanitizeMetaForPublic(m)) == SanitizeMetaForPublic(m). On Suite 2.0,
// display/route hints strip host aliases without promoting m.IsLocal to true.
func SanitizeMetaForPublic(m RunMeta) RunMeta {
	if m.Usage != nil && m.Usage.ModelsServed != nil {
		m.ProducingRoute = m.Route() // as an upload does
	}
	switch strings.ToLower(strings.TrimSpace(m.EndpointLocality)) {
	case "local":
		m.EndpointLocality = "local"
	case "remote":
		m.EndpointLocality = "remote"
	default:
		m.EndpointLocality = ""
	}
	isLocal := m.isLocalMeta()
	m.IsLocal = isLocal
	sanitizeLocal := isLocal || m.hasLocalModelHint()
	final := CanonicalModel(m.Model, m.Recipe, sanitizeLocal)
	raw := m
	if strings.TrimSpace(m.ProducingRoute) == "" {
		m.ProducingRoute = ""
	} else if m.ProducingRoute = CanonicalModel(m.ProducingRoute, nil, sanitizeLocal); m.ProducingRoute == "default" {
		m.ProducingRoute = ""
	}
	var extra []string
	if orig := CanonicalModel(m.Model, nil, sanitizeLocal); orig != "" && orig != "default" && orig != final {
		extra = append(extra, orig)
	}
	if m.ProducingRoute != "" && m.ProducingRoute != final {
		extra = append(extra, m.ProducingRoute)
	}
	if len(extra) > 0 || len(m.ModelAliases) > 0 {
		m.ModelAliases = AddModelAliases(m.ModelAliases, extra...)
	}
	m.Model = final
	m.Recipe = SanitizeRecipeForPublic(m.Recipe, sanitizeLocal)
	m.Orchestration = SanitizeOrchestrationForPublic(m.Orchestration)
	m.Command = ""
	if m.Sandbox != "bwrap" && m.Sandbox != "none" {
		m.Sandbox = ""
	}
	if m.Usage != nil && m.Usage.ModelsServed != nil {
		own := raw.ownModel(final, sanitizeLocal)
		u := *m.Usage
		u.ModelsServed = map[string]int64{}
		for name, tokens := range m.Usage.ModelsServed {
			shown, isOwn := own(name)
			if !isOwn {
				if shown = publicServedName(name, sanitizeLocal); m.IsOwnModel(shown) {
					shown = HiddenModel // or it would be the run's own the next time
				}
			}
			u.ModelsServed[shown] += tokens
		}
		m.Usage = &u
	}
	return m
}

var (
	roleProviderPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	roleModelBasePattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	roleModelTagPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	roleHostnamePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,127}$`)
	privateRoleHostSuffix = []string{".home.arpa", ".local", ".localhost", ".internal", ".lan", ".home", ".corp", ".intranet", ".ts.net"}
	genericRolePathWords  = map[string]bool{
		"model": true, "models": true, "v1": true, "v2": true, "v3": true,
		"api": true, "users": true, "user": true, "home": true,
		"chat": true, "completions": true, "generate": true, "embeddings": true,
		"health": true, "status": true, "metrics": true, "runs": true,
		"admin": true, "root": true, "etc": true, "passwd": true,
		"tmp": true, "var": true, "bin": true, "usr": true,
		"secret": true, "share": true,
		"default": true, "unknown": true, "none": true, "null": true,
	}
)

func isDrivePrefix(s string) bool {
	return len(s) >= 2 && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z')) && s[1] == ':'
}

func isPrivateRoleHost(host string) bool {
	trimmed := strings.Trim(strings.TrimSuffix(host, "."), "[]")
	if trimmed == "" {
		return false
	}
	if net.ParseIP(trimmed) != nil {
		return true
	}
	low := strings.ToLower(trimmed)
	if low == "localhost" || low == "home.arpa" {
		return true
	}
	for _, suf := range privateRoleHostSuffix {
		if strings.HasSuffix(low, suf) {
			return true
		}
	}
	return false
}

func isPrivateAuthority(auth string) bool {
	if auth == "" {
		return false
	}
	if isPrivateRoleHost(auth) {
		return true
	}
	if colon := strings.LastIndexByte(auth, ':'); colon > 0 {
		host, port := auth[:colon], auth[colon+1:]
		if port != "" && len(port) <= 5 && strings.Trim(port, "0123456789") == "" {
			if isPrivateRoleHost(host) || roleHostnamePattern.MatchString(strings.TrimSuffix(host, ".")) {
				return true
			}
		}
	}
	return false
}

func isCleanRoleModelLeaf(seg string) bool {
	if seg == "" || len(seg) > 128 || strings.HasPrefix(seg, ".") || isDrivePrefix(seg) {
		return false
	}
	base, tag := seg, ""
	if colon := strings.LastIndexByte(seg, ':'); colon >= 0 {
		base, tag = seg[:colon], seg[colon+1:]
		if tag == "" || !roleModelTagPattern.MatchString(tag) || strings.HasSuffix(tag, ".") {
			return false
		}
		if strings.Trim(tag, "0123456789") == "" || isPrivateRoleHost(tag) {
			return false
		}
	}
	if base == "" || strings.HasSuffix(base, ".") || !roleModelBasePattern.MatchString(base) {
		return false
	}
	return !isPrivateRoleHost(base)
}

func extractPrivateRouteLeaf(s string) string {
	low := strings.ToLower(s)
	var parts []string
	var minParts int
	switch {
	case strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://"):
		rest := s[strings.Index(s, "://")+3:]
		if q := strings.IndexAny(rest, "?#"); q >= 0 {
			rest = rest[:q]
		}
		parts = strings.Split(rest, "/")
		if len(parts) < 2 || !isPrivateAuthority(parts[0]) {
			return ""
		}
		parts = parts[1:]
		minParts = 1
	case strings.Contains(s, "://"):
		return ""
	case strings.HasPrefix(s, "~/") || strings.HasPrefix(s, "/home/") || strings.HasPrefix(s, "/Users/"):
		rest := s
		if q := strings.IndexAny(rest, "?#"); q >= 0 {
			rest = rest[:q]
		}
		parts = strings.Split(strings.TrimPrefix(rest, "/"), "/")
		minParts = 2
		if !strings.HasPrefix(s, "~/") {
			minParts = 3
		}
	case strings.HasPrefix(s, "/"):
		return ""
	default:
		slash := strings.IndexByte(s, '/')
		if slash <= 0 || !isPrivateAuthority(s[:slash]) {
			return ""
		}
		rest := s[slash+1:]
		if q := strings.IndexAny(rest, "?#"); q >= 0 {
			rest = rest[:q]
		}
		parts = strings.Split(rest, "/")
		minParts = 1
	}
	if len(parts) < minParts {
		return ""
	}
	for _, p := range parts {
		if p == "" || isDrivePrefix(p) {
			return ""
		}
	}
	return parts[len(parts)-1]
}

// SanitizeRoleModelForPublic validates a role model identifier against a strict allowlist,
// projecting recognizable private-prefixed routes with a clean model leaf to "local/<leaf>"
// and returning "" for any drive path, IP, private host, or URL without a safe model leaf.
func SanitizeRoleModelForPublic(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.Contains(s, "\\") || strings.Contains(s, "..") || strings.Contains(s, "@") || isDrivePrefix(s) {
		return ""
	}
	for _, r := range s {
		if unicode.IsSpace(r) {
			return ""
		}
	}
	if !strings.ContainsAny(s, "?#") && !strings.Contains(s, "://") && !strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "~/") {
		segs := strings.Split(s, "/")
		if len(segs) == 1 && isCleanRoleModelLeaf(segs[0]) {
			return s
		}
		if len(segs) == 2 && roleProviderPattern.MatchString(segs[0]) && !isPrivateRoleHost(segs[0]) && isCleanRoleModelLeaf(segs[1]) {
			return s
		}
	}
	leaf := extractPrivateRouteLeaf(s)
	if leaf == "" || !isCleanRoleModelLeaf(leaf) || genericRolePathWords[strings.ToLower(leaf)] {
		return ""
	}
	return "local/" + leaf
}

// modelRegistries are the public prefixes under which anybody can publish a model.
var modelRegistries = map[string]bool{"openrouter": true, "huggingface": true, "hf": true}

var (
	// servedNameSuffix is what a model name can end with that is no part of a role model: the
	// marker of a long context, or a version of Bedrock.
	servedNameSuffix = regexp.MustCompile(`(\[1m\]|:\d)$`)
	modelTag         = regexp.MustCompile(`(?i)^(latest|free|cloud|[eq]?\d[\w.-]*)$`) // "gpt-oss:20b"; "user:word" can be a login
	revisionDate     = regexp.MustCompile(`^(\d{8}|\d{4}-\d{2}-\d{2})$`)
	vendorModel      = regexp.MustCompile(`(?i)^(claude|gemini|gemma|gpt|codex)-`)
	// modelDots are the dots that model names have: of a version, of a weights file, and Bedrock's.
	// Any other dot can belong to a host name.
	modelDots = regexp.MustCompile(`(?i)\d+(\.\d+){1,2}|\.(i?q\d\w*\.)?(gguf|safetensors)$|^((us|eu|apac|global)\.)?anthropic\.`)
)

// publicServedName returns what the public sees of a name from a session log that is not the run's
// own model. It shows only a name that reads as a model name throughout and still tells its vendor.
// Anything else becomes a hidden name. The run is mixed either way, so hiding too much costs no rank.
func publicServedName(name string, isLocal bool) string {
	name = strings.TrimSpace(name)
	if strings.EqualFold(name, UnknownModel) {
		return UnknownModel
	}
	families := ModelFamilies(name)
	if strings.Contains(name, "%") {
		families = nil // an encoded name can hold any vendor
	}
	suffix := servedNameSuffix.FindString(name)
	base, date, dated := strings.Cut(strings.TrimSuffix(name, suffix), "@")
	if dated {
		suffix = "@" + date + suffix
	}
	leaf := path.Base(base)
	_, tag, tagged := strings.Cut(leaf, ":")
	switch {
	case IsHiddenModel(name), strings.ContainsAny(name, "?#%"),
		tagged && !modelTag.MatchString(tag),
		strings.Contains(modelDots.ReplaceAllString(leaf, ""), "."),
		// Vertex AI's "claude-opus-5-6@20260101" is the only "@" that is no login.
		dated && (tagged || !revisionDate.MatchString(date) || !vendorModel.MatchString(leaf)):
		base = ""
	}
	clean := SanitizeRoleModelForPublic(base)
	if parts := strings.Split(base, "/"); clean == "" && len(parts) == 3 {
		prefix, org := strings.ToLower(parts[0]), strings.ToLower(parts[1])
		if tail := parts[1] + "/" + parts[2]; SanitizeRoleModelForPublic(tail) == tail && (modelRegistries[prefix] || knownPublicModelPrefixes[org]) {
			clean = base
		}
	}
	if clean != "" {
		if clean = CanonicalModel(clean, nil, isLocal) + suffix; maps.Equal(ModelFamilies(clean), families) {
			return clean
		}
	}
	if len(families) == 1 {
		for family := range families {
			return hiddenPrefix + family
		}
	}
	return HiddenModel
}

const hiddenPrefix = "hidden-"

var hiddenLike = regexp.MustCompile(`(?i)hidden[^a-z0-9]*(name|anthropic|google|openai)`)

// IsHiddenModel reports whether name stands for a name that public metadata cannot show, or only
// looks like it. Public metadata has exactly HiddenModel and one hidden name per vendor.
func IsHiddenModel(name string) bool { return hiddenLike.MatchString(name) }

var (
	judgeVendors = []string{"anthropic", "google", "openai"}
	// Product names of the vendors, wherever they stand in a name.
	vendorNames = map[string]string{"gemini": "google", "gemma": "google", "gpt": "openai", "codex": "openai", "claude": "anthropic"}
	// Vendors, short aliases and OpenAI's o series count as whole words only: "octopus" is no Opus.
	vendorWords = map[string]*regexp.Regexp{
		"anthropic": regexp.MustCompile(`\b(anthropic|(sonnet|opus|haiku|fable)\d*)\b`),
		"google":    regexp.MustCompile(`\bgoogle\b`),
		"openai":    regexp.MustCompile(`\b(openai|o[1-9][0-9]?(mini|pro)?)\b`),
	}
)

// ModelFamilies returns the judge vendors whose models a name mentions. A hidden name that is not
// exactly the one of a vendor could be of any.
func ModelFamilies(names ...string) map[string]bool {
	out := map[string]bool{}
	for _, name := range names {
		anyVendor := IsHiddenModel(name) && !slices.Contains(judgeVendors, strings.TrimPrefix(name, hiddenPrefix))
		name = strings.ReplaceAll(strings.ToLower(name), "_", "-") // "_" is a letter for \b
		for product, vendor := range vendorNames {
			if strings.Contains(name, product) {
				out[vendor] = true
			}
		}
		for _, vendor := range judgeVendors {
			if anyVendor || vendorWords[vendor].MatchString(name) {
				out[vendor] = true
			}
		}
	}
	return out
}

var (
	allowedOrchestrationSources = map[string]bool{
		"alex":      true,
		"omp":       true,
		"claude":    true,
		"codex":     true,
		"agy":       true,
		"qwen":      true,
		"workspace": true,
	}
	suiteVersionPattern = regexp.MustCompile(`^v?[0-9]+(\.[0-9]+){1,2}$`)
	suiteSlugPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
)

// SanitizeOrchestrationSourceForPublic allowlists known harness/workspace telemetry sources
// and drops unknown or path/host-bearing values.
func SanitizeOrchestrationSourceForPublic(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if allowedOrchestrationSources[s] {
		return s
	}
	return ""
}

// SanitizeSuiteIDForPublic retains only public-safe suite identifiers (a strict slug or
// version identifier without path separators, drive prefixes, colons/ports, IP literals,
// or private hostnames) and drops unsafe values.
func SanitizeSuiteIDForPublic(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 128 || strings.ContainsAny(s, "/\\:@?# \t\r\n") || strings.Contains(s, "..") || isDrivePrefix(s) {
		return ""
	}
	if suiteVersionPattern.MatchString(s) {
		return s
	}
	if suiteSlugPattern.MatchString(s) && !isPrivateRoleHost(s) {
		return s
	}
	return ""
}

// SanitizeOrchestrationForPublic returns a copy of orch with role model, source, and suite_id fields sanitized.
func SanitizeOrchestrationForPublic(orch *OrchestrationInfo) *OrchestrationInfo {
	if orch == nil {
		return nil
	}
	cp := *orch
	cp.Source = SanitizeOrchestrationSourceForPublic(cp.Source)
	cp.SuiteID = SanitizeSuiteIDForPublic(cp.SuiteID)
	cp.OrchestratorModel = SanitizeRoleModelForPublic(cp.OrchestratorModel)
	cp.OrchestratorModelSource = ""
	cp.WorkerModel = SanitizeRoleModelForPublic(cp.WorkerModel)
	cp.VerifierModel = SanitizeRoleModelForPublic(cp.VerifierModel)
	return &cp
}

// AddModelAliases returns aliases plus extra as a new sorted slice without blank entries or
// duplicates. It returns nil when nothing remains.
func AddModelAliases(aliases []string, extra ...string) []string {
	seen := map[string]bool{}
	var out []string
	for _, a := range append(append([]string(nil), aliases...), extra...) {
		if a = strings.TrimSpace(a); a != "" && !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	sort.Strings(out)
	return out
}

// SanitizeRecipeForPublic returns a copy of rec whose declared model is host-neutral.
// A blank, whitespace-only or slash-only declaration stays absent rather than becoming "default".
func SanitizeRecipeForPublic(rec *RecipeInfo, isLocal bool) *RecipeInfo {
	if rec == nil {
		return nil
	}
	recCopy := *rec
	if len(splitModelParts(recCopy.Model)) == 0 {
		recCopy.Model = ""
	} else {
		recCopy.Model = CanonicalModel(recCopy.Model, nil, isLocal)
	}
	return &recCopy
}

// runnerRunIDPattern matches runner- and server-minted run IDs:
// "<task>/<YYYYMMDD-HHMMSS>_<harness>_<modelSlug>" (the slug may carry a "-N" collision suffix),
// and the IDs of failure records, which start with failureIDPrefix.
var runnerRunIDPattern = regexp.MustCompile(`^([^/]+)/((?:failed_)?\d{8}-\d{6})_([a-z0-9.-]+)_([a-z0-9.-]+)$`)

// knownPublicSlugPrefixes are knownPublicModelPrefixes in run-ID slug form.
var knownPublicSlugPrefixes = func() []string {
	out := make([]string, 0, len(knownPublicModelPrefixes))
	for p := range knownPublicModelPrefixes {
		out = append(out, cleanSlug(p))
	}
	sort.Strings(out)
	return out
}()

// slugHasToken reports whether tok occurs in slug as a whole "-"-delimited token run.
func slugHasToken(slug, tok string) bool {
	return slug == tok || strings.HasPrefix(slug, tok+"-") || strings.HasSuffix(slug, "-"+tok) || strings.Contains(slug, "-"+tok+"-")
}

// PublicRunID returns the host-neutral identifier under which a run is published. Run IDs
// minted before host-alias stripping embed the raw model slug (e.g.
// "r-rain-window/20261205-223208_manual_test-rack-weights"); such an ID is rewritten to
// "<task>/<ts>_<harness>_run-<sha256(id)[:10]>". The alias is derived from the immutable stored
// ID alone, never from the mutable recipe, so a published link survives PATCH /recipe and
// PATCH /judge. An ID is returned unchanged only when its slug is already host-neutral: it
// equals the public model slug (optionally with a "-N" collision suffix), as every ID minted by
// the current runner and server does, or it starts with a known public provider/runtime prefix;
// and in either case it carries no segment of the declared models that the public identity
// dropped as a private host alias. IDs that are not runner-shaped are returned unchanged. The
// mapping is deterministic, so the server resolves a public ID back to its run by recomputing
// it over the task's runs. A pinned m.PublicID overrides the derivation, since the derivation
// reads mutable metadata (the declared models) when deciding whether the stored ID is public.
func PublicRunID(m RunMeta) string {
	if p := strings.TrimSpace(m.PublicID); p != "" {
		return p
	}
	sm := runnerRunIDPattern.FindStringSubmatch(m.ID)
	if sm == nil {
		return m.ID
	}
	task, ts, harness, modelSlug := sm[1], sm[2], sm[3], sm[4]
	if runSlugIsPublic(m, modelSlug) {
		return m.ID
	}
	sum := sha256.Sum256([]byte(m.ID))
	return fmt.Sprintf("%s/%s_%s_run-%s", task, ts, harness, hex.EncodeToString(sum[:])[:10])
}

// runSlugIsPublic reports whether a run-ID model slug is already host-neutral for m.
func runSlugIsPublic(m RunMeta, modelSlug string) bool {
	pub := m.PublicModel()
	pubSlug := cleanSlug(pub)
	public := modelSlug == pubSlug
	if collision := strings.TrimPrefix(modelSlug, pubSlug+"-"); !public && collision != modelSlug && collision != "" && strings.Trim(collision, "0123456789") == "" {
		public = true
	}
	for _, p := range knownPublicSlugPrefixes {
		if public {
			break
		}
		public = modelSlug == p || strings.HasPrefix(modelSlug, p+"-")
	}
	if !public {
		return false
	}
	// A matching or known-prefix slug still hides a private alias when it carries any segment
	// of the declared models that the public identity dropped (e.g. "local-ryzen-weights").
	pubParts := map[string]bool{}
	for _, p := range splitModelParts(pub) {
		pubParts[strings.ToLower(p)] = true
	}
	raw := []string{m.Model}
	if m.Recipe != nil {
		raw = append(raw, m.Recipe.Model)
	}
	for _, r := range raw {
		for _, p := range splitModelParts(r) {
			lp := strings.ToLower(p)
			if knownPublicModelPrefixes[lp] || pubParts[lp] {
				continue
			}
			if tok := cleanSlug(p); tok != "default" && slugHasToken(modelSlug, tok) {
				return false
			}
		}
	}
	return true
}

// RecipeID names the recipe of the run's setup. It is empty when the run has none, and also for a
// recipe without an ID, which says nothing about the setup.
func (m RunMeta) RecipeID() string {
	if m.Recipe == nil {
		return ""
	}
	return strings.TrimSpace(m.Recipe.ID)
}

// SystemKey uniquely identifies the evaluated configuration for leaderboard grouping.
// If Model already embeds the trailing "-<effort>" suffix (e.g. "model-high" with effort="high"),
// the redundant effort segment is omitted so identical configurations merge cleanly.
// When a Recipe ID is attached, it is included so different inference stacks for the same model
// compete side-by-side on the leaderboard.
func (m RunMeta) SystemKey() string {
	pubModel := m.PublicModel()
	parts := []string{m.User, m.Harness, pubModel}
	eff := strings.TrimSpace(m.Effort)
	if eff != "" && !strings.HasSuffix(strings.ToLower(strings.TrimSpace(pubModel)), "-"+strings.ToLower(eff)) {
		parts = append(parts, eff)
	}
	if id := m.RecipeID(); id != "" {
		parts = append(parts, "recipe:"+id)
	}
	return strings.Join(parts, " / ")
}

type FPSWindow struct {
	StartS     float64 `json:"start_s"`
	EndS       float64 `json:"end_s"`
	AvgFPS     float64 `json:"avg_fps"`
	P95FrameMs float64 `json:"p95_frame_ms"`
	P99FrameMs float64 `json:"p99_frame_ms,omitempty"`
	Delivered  int     `json:"delivered_frames"`
	Stalls     int     `json:"stalls"`
	SimPerWall float64 `json:"sim_s_per_wall_s"`
}

type BriefItemResult struct {
	ID      string `json:"id"`
	Present bool   `json:"present"`
}

type TemporalSpike struct {
	Frame   int     `json:"frame"`
	TimeS   float64 `json:"time_s"`
	TileMAE float64 `json:"tile_mae"`
}

// The versions of the checks that a scene must pass. A new check, or a stricter one, needs a new version. A
// verdict belongs to one version and is never read as one of another.
const (
	FirstGate = 1
	// SeasonGate also fails a scene that shows another picture for the same time after one more drawn frame,
	// whose play() fails, or whose seek one frame further fails, and it sees imports by a path into
	// node_modules.
	SeasonGate = 2
	LatestGate = SeasonGate
)

// Gate is the version of the checks behind the verdict. Reports from before the versions have the first.
func (r *EvalReport) Gate() int {
	if r.GateVersion == 0 {
		return FirstGate
	}
	return r.GateVersion
}

type EvalReport struct {
	RunID string `json:"run_id"`
	// GateVersion is the version of the checks behind Passed. Read it with Gate.
	GateVersion     int       `json:"gate_version,omitempty"`
	Task            string    `json:"task"`
	SuiteVersion    string    `json:"suite_version,omitempty"`
	ProtocolVersion string    `json:"protocol_version,omitempty"`
	EvaluatedAt     time.Time `json:"evaluated_at"`
	Passed          bool      `json:"passed"`
	FailureReason   string    `json:"failure_reason,omitempty"`
	BuildSHA256     string    `json:"build_sha256,omitempty"`
	EvalSeed        uint32    `json:"eval_seed,omitempty"`
	ThreeVersion    string    `json:"three_version,omitempty"`

	// Build & process
	InstallExit  int     `json:"install_exit"`
	BuildExit    int     `json:"build_exit"`
	BuildSeconds float64 `json:"build_s"`
	TestExit     int     `json:"test_exit"`
	TestsPassed  int     `json:"tests_passed"`
	TestsFailed  int     `json:"tests_failed"`
	HTTPStatus   int     `json:"http_status"`

	// Zero-asset & provenance audit
	StarterUnmodified     bool     `json:"starter_unmodified,omitempty"`
	ZeroAssetOK           *bool    `json:"zero_asset_ok,omitempty"`
	ZeroAssetViolations   []string `json:"zero_asset_violations,omitempty"`
	DepViolations         []string `json:"dep_violations,omitempty"`
	ImportViolations      []string `json:"import_violations,omitempty"`
	RuntimeHookHits       []string `json:"runtime_hook_hits,omitempty"`
	DisallowedRequests    []string `json:"disallowed_requests,omitempty"`
	LiteralOpaqueBytes    int      `json:"literal_opaque_bytes,omitempty"`
	LiteralArrayElements  int      `json:"literal_array_elements,omitempty"`
	FirstPartySourceBytes int      `json:"first_party_source_bytes,omitempty"`

	// Runtime errors & page metrics
	ConsoleErrors []string `json:"console_errors"`
	PageErrors    []string `json:"page_errors"`
	NonBlankRatio float64  `json:"non_blank_ratio"`
	DesktopOvfPx  int      `json:"desktop_overflow_px"`
	MobileOvfPx   int      `json:"mobile_overflow_px"`
	TransferKiB   float64  `json:"transfer_kib"`

	// Scene contract & tile-based probes (Axis 1)
	RailOK           *bool   `json:"rail_ok,omitempty"`
	DeterminismOK    *bool   `json:"determinism_ok,omitempty"`
	ReloadOK         *bool   `json:"reload_ok,omitempty"`
	SeedSensitiveOK  *bool   `json:"seed_sensitive_ok,omitempty"`
	ParityOK         *bool   `json:"parity_ok,omitempty"`
	CounterfactualOK *bool   `json:"counterfactual_ok,omitempty"`
	MotionOK         *bool   `json:"motion_ok,omitempty"`
	OffRailOK        *bool   `json:"offrail_ok,omitempty"`
	ParallaxFlag     bool    `json:"parallax_flag,omitempty"`
	MaxTileError     float64 `json:"max_tile_error,omitempty"`
	StepModeOK       *bool   `json:"step_mode_ok,omitempty"`

	Warnings   []string `json:"warnings,omitempty"`           // they do not change the verdict
	LostFrames int      `json:"lost_frame_redraws,omitempty"` // frames that Chrome lost and that were drawn again

	// Real-time performance (Axis 2)
	GPUAdapter        string      `json:"gpu_adapter,omitempty"`
	Renderer          string      `json:"renderer,omitempty"`
	SoftwareGL        bool        `json:"software_gl,omitempty"`
	AvgFPS            float64     `json:"avg_fps,omitempty"`
	P95FrameMs        float64     `json:"p95_frame_ms,omitempty"`
	P99FrameMs        float64     `json:"p99_frame_ms,omitempty"`
	StallCount        int         `json:"stall_count,omitempty"`
	StallTimestampsMs []float64   `json:"stall_timestamps_ms,omitempty"`
	WindowsCovered    int         `json:"windows_covered,omitempty"`
	FPSWindows        []FPSWindow `json:"fps_windows,omitempty"`
	Realtime          *bool       `json:"realtime,omitempty"`
	SeekStepMsP95     float64     `json:"seek_step_ms_p95,omitempty"`

	// Content & temporal telemetry
	BriefCoverage  *float64          `json:"brief_coverage,omitempty"`
	BriefItems     []BriefItemResult `json:"brief_items,omitempty"`
	JudgeModel     string            `json:"judge_model,omitempty"`
	TemporalSpikes []TemporalSpike   `json:"temporal_spikes,omitempty"`

	// Media artifacts
	VideoFile       string   `json:"video_file,omitempty"`
	SegmentVideos   []string `json:"segment_videos,omitempty"`
	Screenshots     []string `json:"screenshots,omitempty"`
	CheckpointShots []string `json:"checkpoint_shots,omitempty"`
	OffRailShots    []string `json:"offrail_shots,omitempty"`
}

type CriterionScore struct {
	ID       string   `json:"id"`
	Score    float64  `json:"score"` // 0..10
	Weight   float64  `json:"weight,omitempty"`
	Notes    string   `json:"notes"`
	Evidence []string `json:"evidence,omitempty"`
}

type JudgeReport struct {
	RunID          string           `json:"run_id"`
	JudgeHarness   string           `json:"judge_harness"`
	JudgeModel     string           `json:"judge_model"`
	JudgedAt       time.Time        `json:"judged_at"`
	Overall        float64          `json:"overall"` // 0..100
	OverallMissing bool             `json:"-"`       // true iff decoded JSON omitted "overall" or set it to null
	JudgeEffort    string           `json:"judge_effort,omitempty"`
	Blind          bool             `json:"blind,omitempty"` // the judge was not told who made the run
	Summary        string           `json:"summary"`
	Strengths      []string         `json:"strengths,omitempty"`
	Issues         []string         `json:"issues,omitempty"`
	Criteria       []CriterionScore `json:"criteria"`
}

// MarshalJSON preserves missing/null "overall" across serialization (e.g. client.Submit and
// SaveJudge) so a missing or null overall is never silently converted into a numeric 0.
func (j JudgeReport) MarshalJSON() ([]byte, error) {
	type judgeReportWire struct {
		RunID        string           `json:"run_id"`
		JudgeHarness string           `json:"judge_harness"`
		JudgeModel   string           `json:"judge_model"`
		JudgedAt     time.Time        `json:"judged_at"`
		Overall      *float64         `json:"overall"`
		Summary      string           `json:"summary"`
		Strengths    []string         `json:"strengths,omitempty"`
		Issues       []string         `json:"issues,omitempty"`
		Criteria     []CriterionScore `json:"criteria"`
		JudgeEffort  string           `json:"judge_effort,omitempty"`
		Blind        bool             `json:"blind,omitempty"`
	}
	var overallPtr *float64
	if !j.OverallMissing {
		v := j.Overall
		overallPtr = &v
	}
	return json.Marshal(judgeReportWire{
		RunID:        j.RunID,
		JudgeHarness: j.JudgeHarness,
		JudgeModel:   j.JudgeModel,
		JudgedAt:     j.JudgedAt,
		Overall:      overallPtr,
		Summary:      j.Summary,
		Strengths:    j.Strengths,
		Issues:       j.Issues,
		Criteria:     j.Criteria,
		JudgeEffort:  j.JudgeEffort,
		Blind:        j.Blind,
	})
}

// UnmarshalJSON decodes JudgeReport while recording whether "overall" was explicitly present
// as a JSON number so a missing or null field is never mistaken for a genuine measured zero.
func (j *JudgeReport) UnmarshalJSON(data []byte) error {
	type judgeReportAlias JudgeReport
	var alias judgeReportAlias
	if err := json.Unmarshal(data, &alias); err != nil {
		return err
	}
	var presence struct {
		Overall *float64 `json:"overall"`
	}
	if err := json.Unmarshal(data, &presence); err != nil {
		return err
	}
	*j = JudgeReport(alias)
	j.OverallMissing = presence.Overall == nil
	return nil
}

// SuiteBatchResult records one canonical scene's outcome inside a trusted suite.json batch record.
type SuiteBatchResult struct {
	Scene        string  `json:"scene"`
	RunID        string  `json:"run_id,omitempty"`
	SuiteVersion string  `json:"suite_version,omitempty"`
	Passed       bool    `json:"passed"`
	WallS        float64 `json:"wall_s,omitempty"`
	EnergyWh     float64 `json:"energy_wh,omitempty"`
}

// SuiteBatchRecord mirrors the trusted <store>/suites/<suite_id>/suite.json batch manifest
// written by the parallel suite runner.
type SuiteBatchRecord struct {
	SuiteID           string             `json:"suite_id"`
	SuiteVersion      string             `json:"suite_version"`
	Harness           string             `json:"harness,omitempty"`
	Model             string             `json:"model,omitempty"`
	Concurrency       int                `json:"concurrency,omitempty"`
	StartedAt         time.Time          `json:"started_at,omitempty"`
	EndedAt           time.Time          `json:"ended_at,omitempty"`
	CodingWallSeconds float64            `json:"coding_wall_s"`
	TotalWallSeconds  float64            `json:"total_wall_s,omitempty"`
	SumSceneWallS     float64            `json:"sum_scene_wall_s,omitempty"`
	TotalEnergyWh     float64            `json:"total_energy_wh,omitempty"`
	EnergySource      string             `json:"energy_source,omitempty"`
	Results           []SuiteBatchResult `json:"results"`
}

// Voter tiers recorded on human votes. A vote with an empty VoterTier predates verified judging
// and is unverified.
const (
	VoterTierPublicPasskey = "public-passkey"
	VoterTierUnverified    = "unverified"
)

// IsVerifiedVoterTier reports whether tier is the passkey-verified public tier.
func IsVerifiedVoterTier(tier string) bool { return tier == VoterTierPublicPasskey }

// VoteRecord stores a blind pairwise Arena vote (Model A vs Model B or Model vs Reality).
// Outcome reflects relative visual craft / closeness to photorealism only; FooledA / FooledB
// are explicit, opt-in flags indicating a clip actually fooled the judge for real camera footage.
type VoteRecord struct {
	ID           string    `json:"id"`
	SuiteVersion string    `json:"suite_version,omitempty"`
	Task         string    `json:"task"`
	Segment      string    `json:"segment,omitempty"`
	RunA         string    `json:"run_a"`
	RunB         string    `json:"run_b"`
	IsRealA      bool      `json:"is_real_a,omitempty"`
	IsRealB      bool      `json:"is_real_b,omitempty"`
	Outcome      string    `json:"outcome"` // "A" | "B" | "tie" | "both_bad"
	FooledA      bool      `json:"fooled_a,omitempty"`
	FooledB      bool      `json:"fooled_b,omitempty"`
	Voter        string    `json:"voter"`
	ArenaID      string    `json:"arena_id,omitempty"`
	VoterTier    string    `json:"voter_tier,omitempty"` // VoterTierPublicPasskey | VoterTierUnverified ("" = legacy unverified)
	Light        bool      `json:"light,omitempty"`      // the voter saw light clips, not the full segments
	CreatedAt    time.Time `json:"created_at"`

	// Votes from the feed only.
	Round   string `json:"round,omitempty"`    // "<kind>:<random>" or "daily:<date>"
	Pair    string `json:"pair,omitempty"`     // the random number of the pair: one vote for each
	Key     string `json:"key,omitempty"`      // sent with the vote; the same vote sent again has the same one
	Layout  string `json:"layout,omitempty"`   // "stacked" | "side"
	WatchMs int64  `json:"watch_ms,omitempty"` // how long both films had played
}

// RealityVote stores a single-clip human realism evaluation (1-5 Realism Ladder).
// RealismTier: 1=Broken/Abstract, 2=Early CGI/Game, 3=Good 3D/Cinematic CG,
// 4=Uncanny/Almost Real, 5=Fooled Me (Indistinguishable from Real Camera).
// Guess is "real" strictly when RealismTier == 5 (or legacy binary "real" vote).
type RealityVote struct {
	ID           string    `json:"id"`
	SuiteVersion string    `json:"suite_version"`
	Task         string    `json:"task"`
	Segment      string    `json:"segment,omitempty"`
	ClipID       string    `json:"clip_id"` // run ID or real_take ID
	IsReal       bool      `json:"is_real"`
	Guess        string    `json:"guess"`                  // "real" | "ai"
	RealismTier  int       `json:"realism_tier,omitempty"` // 1..5
	WatchMs      int64     `json:"watch_ms"`
	GiveawayCue  string    `json:"giveaway_cue,omitempty"`
	GiveawayAtS  float64   `json:"giveaway_at_s,omitempty"`
	Voter        string    `json:"voter"`
	ArenaID      string    `json:"arena_id,omitempty"`
	VoterTier    string    `json:"voter_tier,omitempty"` // VoterTierPublicPasskey | VoterTierUnverified ("" = legacy unverified)
	Light        bool      `json:"light,omitempty"`      // the voter saw light clips, not the full segments
	CreatedAt    time.Time `json:"created_at"`
}

// RealTake represents an authentic real-camera take stored in arena storage (never embedded in CLI).
type RealTake struct {
	ID           string    `json:"id"`
	SuiteVersion string    `json:"suite_version"`
	Task         string    `json:"task"`
	Segment      string    `json:"segment,omitempty"`
	VideoFile    string    `json:"video_file"` // relative to real_takes/<id>/
	CameraInfo   string    `json:"camera_info,omitempty"`
	License      string    `json:"license,omitempty"`
	SHA256       string    `json:"sha256,omitempty"`
	AddedAt      time.Time `json:"added_at"`
	Dir          string    `json:"-"`
}

type RunBundle struct {
	Meta  RunMeta      `json:"meta"`
	Eval  *EvalReport  `json:"eval,omitempty"`
	Judge *JudgeReport `json:"judge,omitempty"`
	// Judges are the panel reports of judges.json, scored by v2.3 only. They are not part of a
	// bundle's JSON, so no v2.2 response changes.
	Judges []JudgeReport `json:"-"`
	// JudgesErr is why an existing judges.json could not be read. It must not be overwritten then.
	JudgesErr error  `json:"-"`
	Dir       string `json:"-"`
}

type Store struct {
	Root string
}

// ErrUnreadable marks a store or run that exists but cannot be read. The error text names local
// paths, so a server must not publish it.
var ErrUnreadable = errors.New("run store cannot be read")

func OpenDefault() (*Store, error) {
	home, err := config.HomeDir()
	if err != nil {
		return nil, err
	}
	return Open(home)
}

func Open(root string) (*Store, error) {
	for _, sub := range []string{"runs", "real_takes"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			return nil, err
		}
	}
	return &Store{Root: root}, nil
}

func (s *Store) RunsDir() string {
	return filepath.Join(s.Root, "runs")
}

// Failures is the store of published failure records. It is a separate folder, so nothing that
// reads the runs can show, score or play one by mistake.
func (s *Store) Failures() *Store {
	return &Store{Root: filepath.Join(s.Root, "failures")}
}

func (s *Store) RealTakesDir() string {
	return filepath.Join(s.Root, "real_takes")
}

func (s *Store) SuitesDir() string {
	return filepath.Join(s.Root, "suites")
}

// SaveSuiteBatch writes a trusted suite batch manifest under suites/<suite_id>/suite.json.
func (s *Store) SaveSuiteBatch(rec SuiteBatchRecord) error {
	sid := strings.TrimSpace(rec.SuiteID)
	if !isStoreEntryName(sid) || strings.ContainsAny(sid, `/\`) {
		return fmt.Errorf("invalid suite_id %q", rec.SuiteID)
	}
	dir := filepath.Join(s.SuitesDir(), sid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return writeJSONAtomic(dir, "suite.json", rec, nil)
}

// LoadSuiteBatch loads the trusted suite batch manifest for suiteID if present and safe.
func (s *Store) LoadSuiteBatch(suiteID string) (*SuiteBatchRecord, error) {
	sid := strings.TrimSpace(suiteID)
	if !isStoreEntryName(sid) || strings.ContainsAny(sid, `/\`) {
		return nil, os.ErrNotExist
	}
	dir := filepath.Join(s.SuitesDir(), sid)
	if !isValidStoreDir(dir) {
		return nil, os.ErrNotExist
	}
	var rec SuiteBatchRecord
	if err := readJSON(filepath.Join(dir, "suite.json"), &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *Store) VotesPath() string {
	return filepath.Join(s.Root, "votes.jsonl")
}

func (s *Store) RealityVotesPath() string {
	return filepath.Join(s.Root, "votes_reality.jsonl")
}

// runSlugBase returns the leaf name a new run directory starts from: a timestamp, the harness
// and the host-neutral model slug.
func runSlugBase(harnessID, model string) string {
	ts := time.Now().Format("20060102-150405")
	return fmt.Sprintf("%s_%s_%s", ts, cleanSlug(harnessID), cleanSlug(CanonicalModel(model, nil, false)))
}

var safeTaskNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

// ValidTaskName reports whether taskID is a single safe path component for a task folder under
// RunsDir: non-empty, 1..128 ASCII letters/digits/'.'/'_'/'-', starting with a letter or digit,
// with no path separators, control/NUL bytes, leading dot, or ".." sequence.
func ValidTaskName(taskID string) bool {
	if !isStoreEntryName(taskID) || strings.Contains(taskID, "..") {
		return false
	}
	return safeTaskNamePattern.MatchString(taskID)
}

// isStrictlyWithinDir reports whether target resolves strictly beneath root (neither equal to
// root nor escaping it via "..").
func isStrictlyWithinDir(root, target string) bool {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return false
	}
	return rel != "" && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// validateDirComponent ensures name is a single plain directory entry (not empty, ".", "..",
// or containing path separators or NUL bytes).
func validateDirComponent(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("invalid directory component %q", name)
	}
	return nil
}

func (s *Store) NewRunDir(taskID, harnessID, model string) (string, string, error) {
	return s.newRunDir(taskID, runSlugBase(harnessID, model), "workspace", "screenshots", "offrail", "segments")
}

// failureIDPrefix starts the folder name of every failure record. The name of a run starts with
// its timestamp, so no run can have the ID of a record.
const failureIDPrefix = "failed_"

// IsFailureID reports whether id is the ID of a failure record and not of a run.
func IsFailureID(id string) bool {
	_, name, _ := strings.Cut(id, "/")
	return strings.HasPrefix(name, failureIDPrefix)
}

// NewFailureDir is NewRunDir for a failure record. It is metadata only, so it has no media folders.
func (s *Store) NewFailureDir(taskID, harnessID, model string) (string, string, error) {
	return s.newRunDir(taskID, failureIDPrefix+runSlugBase(harnessID, model))
}

func (s *Store) newRunDir(taskID, baseSlug string, subdirs ...string) (string, string, error) {
	if !ValidTaskName(taskID) {
		return "", "", fmt.Errorf("invalid task ID %q", taskID)
	}
	runsDir := s.RunsDir()
	taskDir := filepath.Join(runsDir, taskID)
	if !isStrictlyWithinDir(runsDir, taskDir) {
		return "", "", fmt.Errorf("invalid task ID %q", taskID)
	}
	rootHandle, err := openStoreRoot(s.Root)
	if err != nil {
		return "", "", err
	}
	defer rootHandle.Close()
	runsHandle, err := rootHandle.ensureDirNoFollow("runs", 0o755)
	if err != nil {
		return "", "", fmt.Errorf("runs folder %s is not a real directory: %w", runsDir, err)
	}
	defer runsHandle.Close()
	taskHandle, err := runsHandle.ensureDirNoFollow(taskID, 0o755)
	if err != nil {
		return "", "", fmt.Errorf("task folder %s is not a real directory: %w", taskDir, err)
	}
	defer taskHandle.Close()

	slug := baseSlug
	var runHandle *dirHandle
	var dir string
	for i := 2; ; i++ {
		if !isStoreEntryName(slug) {
			return "", "", fmt.Errorf("invalid run directory for %s/%s", taskID, slug)
		}
		dir = filepath.Join(taskDir, slug)
		if !isStrictlyWithinDir(runsDir, dir) {
			return "", "", fmt.Errorf("invalid run directory for %s/%s", taskID, slug)
		}
		var cerr error
		runHandle, cerr = taskHandle.createUniqueDirNoFollow(slug, 0o755)
		if cerr == nil {
			break
		}
		if !errors.Is(cerr, os.ErrExist) {
			return "", "", cerr
		}
		if i > maxRunSlugSuffix {
			return "", "", fmt.Errorf("no free run directory for %s/%s", taskID, baseSlug)
		}
		slug = fmt.Sprintf("%s-%d", baseSlug, i)
	}
	defer runHandle.Close()
	for _, sub := range subdirs {
		if err := runHandle.mkdirChild(sub, 0o755); err != nil {
			return "", "", err
		}
	}
	return taskID + "/" + slug, dir, nil
}

// maxRunSlugSuffix bounds the numeric suffixes tried for a run directory name.
const maxRunSlugSuffix = 10000

// StagingDir is the private folder under the store root (outside RunsDir) where a run lives
// while its agent works. Load and List never read it.
func (s *Store) StagingDir() string {
	return filepath.Join(s.Root, ".staging")
}

// ReserveStagingRunDir reserves a new run outside the readable store. It returns the run ID the
// run will be published under, a fresh private staging directory (mode 0700, under StagingDir,
// pre-populated with workspace, screenshots, offrail and segments) and the final directory
// under RunsDir that PublishStagedRunDir moves it to. The leaf name is unique among both
// published and staged runs of the task.
func (s *Store) ReserveStagingRunDir(taskID, harnessID, model string) (runID, stageDir, finalDir string, err error) {
	if !ValidTaskName(taskID) {
		return "", "", "", fmt.Errorf("invalid task ID %q", taskID)
	}
	rootHandle, err := openStoreRoot(s.Root)
	if err != nil {
		return "", "", "", err
	}
	defer rootHandle.Close()

	// Verify runs/ and runs/<taskID> (if already present) are real, accessible directories
	// before creating anything in .staging so a symlinked or unreadable runs path fails with
	// zero side effects.
	var runsTaskHandle *dirHandle
	runsHandle, rerr := rootHandle.openExistingDirNoFollow("runs")
	if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return "", "", "", fmt.Errorf("runs folder %s is not a real directory: %w", s.RunsDir(), rerr)
	}
	if runsHandle != nil {
		defer runsHandle.Close()
		rt, terr := runsHandle.openExistingDirNoFollow(taskID)
		if terr != nil && !errors.Is(terr, os.ErrNotExist) {
			return "", "", "", fmt.Errorf("task folder %s is not a real directory: %w", filepath.Join(s.RunsDir(), taskID), terr)
		}
		if rt != nil {
			runsTaskHandle = rt
			defer runsTaskHandle.Close()
		}
	}

	// Verify/ensure .staging before creating .staging/<taskID>, refusing symlinks and
	// tightening permissions directly on the pinned descriptor.
	stageRoot := s.StagingDir()
	stagingHandle, err := rootHandle.ensureDirNoFollow(".staging", 0o700)
	if err != nil {
		return "", "", "", fmt.Errorf("staging folder %s is not a real directory: %w", stageRoot, err)
	}
	defer stagingHandle.Close()
	if err := stagingHandle.chmod(0o700); err != nil {
		return "", "", "", err
	}

	stageTask := filepath.Join(stageRoot, taskID)
	stageTaskHandle, err := stagingHandle.ensureDirNoFollow(taskID, 0o700)
	if err != nil {
		return "", "", "", fmt.Errorf("staging folder %s is not a real directory: %w", stageTask, err)
	}
	defer stageTaskHandle.Close()
	if err := stageTaskHandle.chmod(0o700); err != nil {
		return "", "", "", err
	}

	baseSlug := runSlugBase(harnessID, model)
	slug := baseSlug
	var stageRunHandle *dirHandle
	for i := 2; ; i++ {
		if !isStoreEntryName(slug) {
			return "", "", "", fmt.Errorf("invalid run directory for %s/%s", taskID, slug)
		}
		finalDir = filepath.Join(s.RunsDir(), taskID, slug)
		taken := false
		if runsTaskHandle != nil {
			var serr error
			taken, serr = runsTaskHandle.entryExists(slug)
			if serr != nil {
				return "", "", "", serr
			}
		}
		if !taken {
			// mkdirat is the atomic claim on the staging slot: ErrExist is a collision with
			// another staged run, any other error is returned as is.
			var merr error
			stageRunHandle, merr = stageTaskHandle.createUniqueDirNoFollow(slug, 0o700)
			if merr == nil {
				stageDir = filepath.Join(stageTask, slug)
				break
			}
			if !errors.Is(merr, os.ErrExist) {
				return "", "", "", merr
			}
		}
		if i > maxRunSlugSuffix {
			return "", "", "", fmt.Errorf("no free run directory for %s/%s", taskID, baseSlug)
		}
		slug = fmt.Sprintf("%s-%d", baseSlug, i)
	}
	defer stageRunHandle.Close()
	for _, sub := range []string{"workspace", "screenshots", "offrail", "segments"} {
		if err := stageRunHandle.mkdirChild(sub, 0o755); err != nil {
			return "", "", "", err
		}
	}
	return taskID + "/" + slug, stageDir, finalDir, nil
}

// PublishStagedRunDir moves a staged run into the readable store at finalDir with one
// descriptor-relative rename, after giving it the permissions of an ordinary run directory.
// It refuses to follow symlinks on either side or to replace anything already at finalDir.
func (s *Store) PublishStagedRunDir(stageDir, finalDir string) error {
	rel, err := filepath.Rel(s.RunsDir(), finalDir)
	if err != nil {
		return fmt.Errorf("publish run: invalid destination %s: %w", finalDir, err)
	}
	segs := strings.Split(filepath.ToSlash(rel), "/")
	if len(segs) != 2 || !ValidTaskName(segs[0]) || !isStoreEntryName(segs[1]) {
		return fmt.Errorf("publish run: invalid destination %s", finalDir)
	}
	taskID, slug := segs[0], segs[1]
	expectedStage := filepath.Join(s.StagingDir(), taskID, slug)
	stageRel, err := filepath.Rel(s.StagingDir(), stageDir)
	if err != nil {
		return fmt.Errorf("publish run: invalid staged run %s: %w", stageDir, err)
	}
	stageSegs := strings.Split(filepath.ToSlash(stageRel), "/")
	if len(stageSegs) != 2 || stageSegs[0] != taskID || stageSegs[1] != slug || filepath.Clean(stageDir) != expectedStage {
		return fmt.Errorf("publish run: staged run %s does not match destination %s", stageDir, finalDir)
	}
	if !atomicNoReplaceSupported {
		return fmt.Errorf("publish run: atomic no-replace rename is unsupported on this platform: %w", errors.ErrUnsupported)
	}

	rootHandle, err := openStoreRoot(s.Root)
	if err != nil {
		return err
	}
	defer rootHandle.Close()

	// Pin the staging chain (root -> .staging -> <taskID> -> <slug>) with O_NOFOLLOW before
	// touching runs/ so a bad or symlinked staged run fails with zero destination side effects.
	stagingHandle, err := rootHandle.openExistingDirNoFollow(".staging")
	if err != nil {
		return fmt.Errorf("publish run: staging folder %s is not a real directory: %w", s.StagingDir(), err)
	}
	defer stagingHandle.Close()
	stageTaskHandle, err := stagingHandle.openExistingDirNoFollow(taskID)
	if err != nil {
		return fmt.Errorf("publish run: staging folder %s is not a real directory: %w", filepath.Join(s.StagingDir(), taskID), err)
	}
	defer stageTaskHandle.Close()
	stageRunHandle, err := stageTaskHandle.openExistingDirNoFollow(slug)
	if err != nil {
		return fmt.Errorf("publish run: staged run %s is not a real directory: %w", stageDir, err)
	}
	defer stageRunHandle.Close()

	// Pin the destination chain (root -> runs -> <taskID>) and check for collision BEFORE
	// widening staged permissions, so any failure keeps the staged run private (0700).
	runsHandle, err := rootHandle.ensureDirNoFollow("runs", 0o755)
	if err != nil {
		return fmt.Errorf("runs folder %s is not a real directory: %w", s.RunsDir(), err)
	}
	defer runsHandle.Close()
	taskHandle, err := runsHandle.ensureDirNoFollow(taskID, 0o755)
	if err != nil {
		return fmt.Errorf("task folder %s is not a real directory: %w", filepath.Join(s.RunsDir(), taskID), err)
	}
	defer taskHandle.Close()
	exists, err := taskHandle.entryExists(slug)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("publish run: %s already exists", finalDir)
	}

	if err := stageRunHandle.chmod(0o755); err != nil {
		return err
	}
	if err := renameAtNoReplace(stageTaskHandle, slug, taskHandle, slug); err != nil {
		_ = stageRunHandle.chmod(0o700)
		return err
	}
	return nil
}

// isValidStoreDir reports whether path is a real directory, not a symlink to one. Store lookups
// use it for every task and run root they resolve or enumerate.
func isValidStoreDir(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode().IsDir() && fi.Mode()&os.ModeSymlink == 0
}

// isStoreEntryName is the one component-validity rule for task and run folders, shared by
// RunDir, Load and List: non-empty, not "." or "..", not dot-prefixed (dot names hold
// quarantines, staging and other private state), free of "/", "\" and NUL, and without
// surrounding whitespace (so a padded ID or folder never stands for its unpadded sibling).
// Internal dots, including "..", are allowed in a name: only a whole ".." component is a
// path traversal.
func isStoreEntryName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.HasPrefix(name, ".") &&
		!strings.ContainsAny(name, "/\\\x00") && strings.TrimSpace(name) == name
}

// RunDir resolves a run ID to its directory. A run ID names a run root: "<task>/<run>" (two
// segments) or a single segment matched against stored IDs. Each segment must pass
// isStoreEntryName, the rule List applies: empty, "." or ".." segments, dot-prefixed segments (such as a run's .quarantine-* folder) and deeper paths are refused, so
// nothing nested inside a run directory can be loaded as a run. The task and run folders must be
// real directories (not symlinks), the same rule List applies, so a direct lookup and an
// abbreviated one (which goes through List) resolve the same set of runs.
func (s *Store) RunDir(runID string) (string, error) {
	// Only surrounding slashes are normalized: whitespace is validated as supplied, so a
	// padded ID is refused like the padded folder List skips, never resolved to its unpadded
	// sibling.
	runID = strings.Trim(filepath.ToSlash(runID), "/")
	segs := strings.Split(runID, "/")
	if len(segs) > 2 {
		return "", fmt.Errorf("invalid run ID %q", runID)
	}
	for _, seg := range segs {
		if !isStoreEntryName(seg) {
			return "", fmt.Errorf("invalid run ID %q", runID)
		}
	}
	if len(segs) == 2 {
		taskDir := filepath.Join(s.RunsDir(), segs[0])
		cand := filepath.Join(taskDir, segs[1])
		if isValidStoreDir(taskDir) && isValidStoreDir(cand) {
			return cand, nil
		}
	}
	runs, err := s.List("")
	if err != nil {
		return "", err
	}
	var matches []RunBundle
	for _, r := range runs {
		if r.Meta.ID == runID || strings.HasSuffix(r.Meta.ID, "/"+runID) || strings.Contains(r.Meta.ID, runID) {
			matches = append(matches, r)
		}
	}
	if len(matches) == 1 {
		return matches[0].Dir, nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("ambiguous run ID %q (%d matches)", runID, len(matches))
	}
	return "", fmt.Errorf("run %q not found", runID)
}

// SaveMeta writes dir/meta.json atomically: the JSON goes to a private temporary file in dir
// that is synced and then renamed over meta.json. The rename replaces whatever directory entry
// was there (a symlink or a hard link to a file outside the run) without writing through it.
func (s *Store) SaveMeta(dir string, m RunMeta) error {
	return writeJSONAtomic(dir, "meta.json", m, nil)
}

func (s *Store) SaveEval(dir string, e EvalReport) error {
	return writeJSON(filepath.Join(dir, "eval.json"), e)
}

// SaveJudge replaces dir/judge.json atomically: a save that fails part way (a full disk, a file
// size limit) leaves the earlier verdict byte-for-byte and no temp file behind.
func (s *Store) SaveJudge(dir string, j JudgeReport) error {
	return writeJSONAtomic(dir, "judge.json", j, nil)
}

// SaveJudges replaces the run's panel reports.
func (s *Store) SaveJudges(dir string, reports []JudgeReport) error {
	return writeJSONAtomic(dir, "judges.json", reports, nil)
}

// SaveJSON replaces dir/name atomically, unless check refuses the size that the file will have.
func (s *Store) SaveJSON(dir, name string, v any, check func(size int64) error) error {
	return writeJSONAtomic(dir, name, v, check)
}

func (s *Store) Load(runID string) (RunBundle, error) {
	dir, err := s.RunDir(runID)
	if err != nil {
		return RunBundle{}, err
	}
	return s.loadDir(dir)
}

func (s *Store) loadDir(dir string) (RunBundle, error) {
	var b RunBundle
	b.Dir = dir
	if err := readJSON(filepath.Join(dir, "meta.json"), &b.Meta); errors.Is(err, os.ErrNotExist) {
		return RunBundle{}, err
	} else if err != nil {
		return RunBundle{}, fmt.Errorf("%w: %w", ErrUnreadable, err)
	}
	if b.Meta.SuiteVersion == "" {
		b.Meta.SuiteVersion = "legacy-0.1"
	}
	var ev EvalReport
	if err := readJSON(filepath.Join(dir, "eval.json"), &ev); err == nil {
		b.Eval = &ev
	}
	var jr JudgeReport
	if err := readJSON(filepath.Join(dir, "judge.json"), &jr); err == nil {
		b.Judge = &jr
	}
	if err := readJSON(filepath.Join(dir, "judges.json"), &b.Judges); err != nil && !errors.Is(err, os.ErrNotExist) {
		b.Judges, b.JudgesErr = nil, err
	}
	return b, nil
}

// List loads every run under RunsDir, newest first. Like RunDir it only admits task and run
// folders that are real directories (not symlinks) with names that do not start with a dot.
func (s *Store) List(taskFilter string) ([]RunBundle, error) {
	root := s.RunsDir()
	taskDirs, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnreadable, err)
	}
	var out []RunBundle
	for _, td := range taskDirs {
		if !isStoreEntryName(td.Name()) || (taskFilter != "" && td.Name() != taskFilter) {
			continue
		}
		taskDir := filepath.Join(root, td.Name())
		if !isValidStoreDir(taskDir) {
			continue
		}
		runDirs, err := os.ReadDir(taskDir)
		if err != nil {
			continue
		}
		for _, rd := range runDirs {
			runDir := filepath.Join(taskDir, rd.Name())
			if !isStoreEntryName(rd.Name()) || !isValidStoreDir(runDir) {
				continue
			}
			b, err := s.loadDir(runDir)
			if err != nil {
				continue
			}
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Meta.StartedAt.After(out[j].Meta.StartedAt)
	})
	return out, nil
}

func (s *Store) ListRealTakes(taskFilter string) ([]RealTake, error) {
	entries, err := os.ReadDir(s.RealTakesDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []RealTake
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(s.RealTakesDir(), e.Name())
		var rt RealTake
		if err := readJSON(filepath.Join(dir, "take.json"), &rt); err != nil {
			continue
		}
		rt.Dir = dir
		if taskFilter != "" && rt.Task != taskFilter {
			continue
		}
		out = append(out, rt)
	}
	return out, nil
}

func (s *Store) AppendVote(v VoteRecord) error {
	return appendJSONL(s.VotesPath(), v)
}

func (s *Store) ListVotes(taskFilter string) ([]VoteRecord, error) {
	var out []VoteRecord
	err := readJSONL(s.VotesPath(), func(line []byte) {
		var v VoteRecord
		if json.Unmarshal(line, &v) == nil {
			if taskFilter == "" || v.Task == taskFilter {
				out = append(out, v)
			}
		}
	})
	return out, err
}

func (s *Store) AppendRealityVote(v RealityVote) error {
	return appendJSONL(s.RealityVotesPath(), v)
}

func (s *Store) ListRealityVotes(taskFilter string) ([]RealityVote, error) {
	var out []RealityVote
	err := readJSONL(s.RealityVotesPath(), func(line []byte) {
		var v RealityVote
		if json.Unmarshal(line, &v) == nil {
			if taskFilter == "" || v.Task == taskFilter {
				out = append(out, v)
			}
		}
	})
	return out, err
}

func appendJSONL(p string, v any) error {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	// A last line that was cut off, by a crash or a full disk, must not take the new one with it.
	last := make([]byte, 1)
	for {
		st, err := f.Stat()
		if err != nil {
			return err
		}
		if st.Size() == 0 {
			break
		}
		if _, err := f.ReadAt(last, st.Size()-1); errors.Is(err, io.EOF) {
			continue // another program has just made the file shorter
		} else if err != nil {
			return err
		}
		if last[0] != '\n' {
			b = append([]byte{'\n'}, b...)
		}
		break
	}
	_, err = f.Write(b)
	return err
}

// readJSONL calls fn with every non-blank line of the JSONL file at p. Lines have no length cap,
// so a record of any size that was once appended can always be read back (a capped scanner would
// brick every later duplicate check). A missing file is empty; a final line without a trailing
// newline is still delivered; any other read error is returned.
func readJSONL(p string, fn func([]byte)) error {
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	rd := bufio.NewReader(f)
	for {
		line, err := rd.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			fn(trimmed)
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func cleanSlug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return "default"
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	// Collapse every run of dots into "-" so a minted slug never contains "..", while single
	// dots (as in "gpt-6.2-sol") are kept. The builder only holds ASCII at this point.
	raw := b.String()
	var c strings.Builder
	for i := 0; i < len(raw); {
		if raw[i] != '.' {
			c.WriteByte(raw[i])
			i++
			continue
		}
		j := i
		for j < len(raw) && raw[j] == '.' {
			j++
		}
		if j-i > 1 {
			c.WriteByte('-')
		} else {
			c.WriteByte('.')
		}
		i = j
	}
	res := strings.Trim(c.String(), "-.")
	if len(res) > 36 {
		res = res[:36]
	}
	if res == "" {
		return "default"
	}
	return res
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// writeJSONAtomic writes v as indented JSON to dir/name through a temporary file in dir, so a
// reader never sees a partial file and an existing entry is replaced rather than written into.
func writeJSONAtomic(dir, name string, v any, check func(size int64) error) (err error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if check != nil {
		if err := check(int64(len(b)) + 1); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, "."+name+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err = tmp.Write(append(b, '\n')); err != nil {
		return err
	}
	if err = tmp.Chmod(0o644); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, filepath.Join(dir, name))
}

func readJSON(path string, dst any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}
