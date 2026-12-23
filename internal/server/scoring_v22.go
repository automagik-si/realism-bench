package server

import (
	"math"
	"sort"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

const (
	scoringVersionV22   = "v2.2"
	scoringVersionV10   = "v1.0"
	referenceKWhRateUSD = 0.15

	v22MaxGate       = 1600
	v22MaxPerfFPS    = 300
	v22MaxPerfRT     = 100
	v22MaxPerf       = 400
	v22MaxCraft      = 6200
	v22MaxTuring     = 400
	v22MaxSpeed      = 600
	v22MaxEfficiency = 800

	v22SpeedMinS = 180.0
	v22SpeedMaxS = 7200.0
	v22CostMin   = 0.0001
	v22CostMax   = 10.0

	v22BadgeScopeAllConfigs = "all_configurations"

	v22SelectionEarliestPinned = "earliest_pinned"
	v22SelectionBestOfHistory  = "best_of_history"
)

// OutlierCategoryWinner captures a configuration winning (or tying for) a pinned outlier category.
type OutlierCategoryWinner struct {
	SystemKey         string   `json:"system_key"`
	Model             string   `json:"model"`
	Effort            string   `json:"effort,omitempty"`
	Harness           string   `json:"harness"`
	Provider          string   `json:"provider,omitempty"`
	RecipeBadge       string   `json:"recipe_badge,omitempty"`
	HardwareGPU       string   `json:"hardware_gpu,omitempty"`
	ParallelSlots     int      `json:"parallel_slots,omitempty"`
	ContextWindow     int      `json:"context_window,omitempty"`
	LatestRunID       string   `json:"latest_run_id,omitempty"`
	SelectedRunIDs    []string `json:"selected_run_ids"`
	Score             int      `json:"score"`
	ScoreCraft        int      `json:"score_craft"`
	ScoreCraftCold    int      `json:"score_craft_cold"`
	ScoreAutomation   int      `json:"score_automation"`
	MeanCraftQ        float64  `json:"mean_craft_q,omitempty"`
	AvgJudgeScore     *float64 `json:"avg_judge_score"`
	AvgWallS          float64  `json:"avg_wall_s,omitempty"`
	MaxWallS          float64  `json:"max_wall_s,omitempty"`
	SuiteWallVerified bool     `json:"suite_wall_verified,omitempty"`
	SuiteWallS        float64  `json:"suite_wall_s,omitempty"`
	ThroughputPerHour float64  `json:"throughput_per_hour,omitempty"`
	AmortizedS        float64  `json:"amortized_s,omitempty"`
	Overlap           float64  `json:"overlap,omitempty"`
	TotalCostUSD      float64  `json:"total_cost_usd,omitempty"`
	AvgCostUSD        float64  `json:"avg_cost_usd,omitempty"`
	TotalEnergyWh     float64  `json:"total_energy_wh,omitempty"`
	CostBasis         string   `json:"cost_basis,omitempty"`
	CostSourceRaw     string   `json:"cost_source_raw,omitempty"`
	IsLocal           bool     `json:"is_local,omitempty"`
	IsOpenWeights     bool     `json:"is_open_weights,omitempty"`
}

// OutlierCategory represents a pinned outlier leaderboard category (zero extra index points).
type OutlierCategory struct {
	ID           string                  `json:"id"`
	Label        string                  `json:"label"`
	Metric       string                  `json:"metric"`
	QualityMin   float64                 `json:"quality_min,omitempty"`
	Provisional  bool                    `json:"provisional"`
	Scope        string                  `json:"scope"`
	VoteCutoffAt string                  `json:"vote_cutoff_at,omitempty"`
	Winners      []OutlierCategoryWinner `json:"winners"`
	ParetoCount  int                     `json:"pareto_count,omitempty"`
}

// --- Math primitives (RFC v2.2 Section 2) ---

func isFinite(x float64) bool {
	return !math.IsNaN(x) && !math.IsInf(x, 0)
}

func isFinitePos(x float64) bool {
	return isFinite(x) && x > 0
}

// roundHalfUp implements R(x) = floor(x + 0.5) for finite x >= 0.
func roundHalfUp(x float64) int {
	if !isFinite(x) || x <= 0 {
		return 0
	}
	return int(math.Floor(x + 0.5))
}

// clip01 implements clip(x) = min(1, max(0, x)).
func clip01(x float64) float64 {
	if !isFinite(x) || x <= 0 {
		return 0
	}
	if x >= 1 {
		return 1
	}
	return x
}

// logUtility implements L(x, a, b) = clip(ln(b/x)/ln(b/a)) for finite x > 0 and 0 < a < b.
func logUtility(x, a, b float64) float64 {
	if !isFinitePos(x) || !isFinitePos(a) || !isFinitePos(b) || a >= b {
		return 0
	}
	return clip01(math.Log(b/x) / math.Log(b/a))
}

func roundToDecimals(x float64, decimals int) float64 {
	if !isFinite(x) {
		return 0
	}
	pow := math.Pow(10, float64(decimals))
	return math.Round(x*pow) / pow
}

// --- Hardware partitioning & configuration keys (Suite 2.0) ---

func normalizeHardwareToken(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	fields := strings.Fields(s)
	return strings.Join(fields, "-")
}

// v22DisplayHardwareGPU returns the public human-readable GPU identity for a Suite 2.0 run.
func v22DisplayHardwareGPU(meta runstore.RunMeta) string {
	if meta.Recipe != nil && strings.TrimSpace(meta.Recipe.HardwareGPUs) != "" {
		return strings.TrimSpace(meta.Recipe.HardwareGPUs)
	}
	return strings.TrimSpace(meta.Hardware.GPU)
}

// v22HardwareIdentity produces a stable normalized hardware fingerprint so distinct GPUs
// sharing a recipe ID never merge into one Suite 2.0 configuration.
func v22HardwareIdentity(meta runstore.RunMeta) string {
	var recipeGPU, hostGPU string
	if meta.Recipe != nil {
		recipeGPU = normalizeHardwareToken(meta.Recipe.HardwareGPUs)
	}
	hostGPU = normalizeHardwareToken(meta.Hardware.GPU)
	switch {
	case recipeGPU != "" && hostGPU != "" && recipeGPU != hostGPU:
		return recipeGPU + "@" + hostGPU
	case recipeGPU != "":
		return recipeGPU
	case hostGPU != "":
		return hostGPU
	default:
		return ""
	}
}

// v22ConfigKey uniquely identifies a Suite 2.0 evaluated configuration, partitioning by
// hardware/GPU identity in addition to user, harness, model, effort, and recipe ID.
func v22ConfigKey(meta runstore.RunMeta) string {
	base := meta.SystemKey()
	if hw := v22HardwareIdentity(meta); hw != "" {
		return base + " / hw:" + hw
	}
	return base
}

// --- Deduplicated run-specific Reality vote ledger (Suite 2.0) ---

type v22RunVotes struct {
	TierCount      int
	TierSum        float64
	CraftHSum      float64
	RealityTotal   int
	FooledCount    int
	Voters         map[string]bool
	GiveawayCounts map[string]int
}

type v22RealityLedger struct {
	byRunID            map[string]*v22RunVotes
	realControlTotal   int
	realControlReal    int
	verifiedInputTotal int
	cutoffAt           time.Time
}

type v22RunIdentity struct {
	CanonicalID  string
	Task         string
	SuiteVersion string
}

func registerV22RunAliases(clipToRun map[string]v22RunIdentity, b runstore.RunBundle) {
	sv := effectiveSuiteVersion(b.Meta.SuiteVersion)
	if sv != tasks.SuiteVersionV2 || isPublishedFailure(b.Meta) { // v2.2 reads no failure records
		return
	}
	ident := v22RunIdentity{
		CanonicalID:  b.Meta.ID,
		Task:         strings.TrimSpace(b.Meta.Task),
		SuiteVersion: sv,
	}
	if ident.CanonicalID == "" || ident.Task == "" {
		return
	}
	clipToRun[ident.CanonicalID] = ident
	if pubID := strings.TrimSpace(runstore.PublicRunID(b.Meta)); pubID != "" && pubID != ident.CanonicalID {
		if _, exists := clipToRun[pubID]; !exists {
			clipToRun[pubID] = ident
		}
	}
	if pinnedPub := strings.TrimSpace(b.Meta.PublicID); pinnedPub != "" && pinnedPub != ident.CanonicalID {
		if _, exists := clipToRun[pinnedPub]; !exists {
			clipToRun[pinnedPub] = ident
		}
	}
}

// buildV22RealityLedger constructs one shared, deterministic, run-specific verified single-clip
// Reality vote ledger across all segments (ordered by created_at ASC, vote ID ASC), frozen at cutoff.
// Only verified single-clip Reality votes with non-empty matching task, non-empty matching suite ("2.0"),
// and matching canonical run ID (or public alias) enter; Arena votes and real reference clips are strictly
// excluded from AI run tallies.
func buildV22RealityLedger(runs []runstore.RunBundle, realityVotes []runstore.RealityVote, cutoff time.Time) *v22RealityLedger {
	ledger := &v22RealityLedger{
		byRunID:  map[string]*v22RunVotes{},
		cutoffAt: cutoff.UTC(),
	}
	clipToRun := make(map[string]v22RunIdentity, len(runs)*2)
	for _, b := range runs {
		registerV22RunAliases(clipToRun, b)
	}

	sorted := make([]runstore.RealityVote, len(realityVotes))
	copy(sorted, realityVotes)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].CreatedAt.Equal(sorted[j].CreatedAt) {
			return sorted[i].CreatedAt.Before(sorted[j].CreatedAt)
		}
		return sorted[i].ID < sorted[j].ID
	})

	type dedupKey struct {
		voter string
		runID string
	}
	seenAI := map[dedupKey]bool{}
	seenReal := map[dedupKey]bool{}

	for _, rv := range sorted {
		if !cutoff.IsZero() && !rv.CreatedAt.IsZero() && rv.CreatedAt.After(cutoff) {
			continue
		}
		if !runstore.IsVerifiedVoterTier(rv.VoterTier) {
			continue
		}
		voter := strings.TrimSpace(rv.Voter)
		if voter == "" {
			continue
		}
		rvTask := strings.TrimSpace(rv.Task)
		rvSuite := strings.TrimSpace(rv.SuiteVersion)
		if rvTask == "" || rvSuite != tasks.SuiteVersionV2 {
			continue
		}
		hasTier := rv.RealismTier >= 1 && rv.RealismTier <= 5
		isLegacyBinary := rv.RealismTier == 0 && (rv.Guess == "real" || rv.Guess == "ai")
		if !hasTier && !isLegacyBinary {
			continue
		}
		isFooled := rv.RealismTier == 5 || (rv.RealismTier == 0 && rv.Guess == "real")

		if rv.IsReal {
			rk := dedupKey{voter: voter, runID: rv.ClipID}
			if seenReal[rk] {
				continue
			}
			seenReal[rk] = true
			ledger.realControlTotal++
			if isFooled {
				ledger.realControlReal++
			}
			continue
		}

		ident, ok := clipToRun[rv.ClipID]
		if !ok {
			continue
		}
		if rvTask != ident.Task || rvSuite != ident.SuiteVersion {
			continue
		}

		dk := dedupKey{voter: voter, runID: ident.CanonicalID}
		if seenAI[dk] {
			continue
		}
		seenAI[dk] = true
		ledger.verifiedInputTotal++

		agg := ledger.byRunID[ident.CanonicalID]
		if agg == nil {
			agg = &v22RunVotes{
				Voters:         map[string]bool{},
				GiveawayCounts: map[string]int{},
			}
			ledger.byRunID[ident.CanonicalID] = agg
		}
		agg.RealityTotal++
		agg.Voters[voter] = true
		if isFooled {
			agg.FooledCount++
		}
		if hasTier {
			k := rv.RealismTier
			if k > 4 {
				k = 4
			}
			agg.TierCount++
			agg.TierSum += float64(rv.RealismTier)
			agg.CraftHSum += float64(k-1) / 3.0
		}
		if rv.GiveawayCue != "" {
			agg.GiveawayCounts[rv.GiveawayCue]++
		}
	}
	return ledger
}

func (l *v22RealityLedger) forRun(canonicalRunID string) *v22RunVotes {
	if l == nil {
		return nil
	}
	return l.byRunID[canonicalRunID]
}

// --- Cost resolution & tariff normalization (RFC v2.2 Section 3.5) ---

type v22CostResolution struct {
	USD             float64
	Valid           bool   // whether E may be scored (false for partial/unverified/missing)
	Documented      bool   // whether cost provenance is documented for official awards (false for provisional_proxy)
	Basis           string // "billed" | "electricity" | "hybrid" | "provisional_proxy" | "partial" | "unverified" | "missing"
	SourceRaw       string
	KWhRateOriginal float64
	EnergyWh        float64
	SharedBatch     bool
	SuiteEnergyWh   float64
}

// isVerifiedLocalInference reports whether meta carries independent explicit structured local-only
// evidence. Explicit remote locality always returns false; bare energy_wh, recipe hardware_gpus
// strings, and model-name substrings alone are never accepted (RFC v2.2 HIGH #6 & #7).
func isVerifiedLocalInference(meta runstore.RunMeta) bool {
	if strings.EqualFold(strings.TrimSpace(meta.EndpointLocality), "remote") {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(meta.EndpointLocality), "local") {
		return true
	}
	if meta.IsLocal {
		return true
	}
	if meta.Usage != nil && meta.Usage.IsLocal {
		return true
	}
	return false
}

// hasExplicitLocalRoutePrefix reports whether meta carries an explicit "local/" route prefix
// without being marked remote (used ONLY for host-alias recipe sanitization, NEVER for
// row.IsLocal, deployment=local filtering, Wh electricity cost acceptance, or Best Local).
func hasExplicitLocalRoutePrefix(meta runstore.RunMeta) bool {
	if strings.EqualFold(strings.TrimSpace(meta.EndpointLocality), "remote") {
		return false
	}
	hasPrefix := func(s string) bool {
		return strings.HasPrefix(strings.ToLower(strings.TrimSpace(s)), "local/")
	}
	if hasPrefix(meta.Model) || hasPrefix(meta.ProducingRoute) {
		return true
	}
	if meta.Recipe != nil && hasPrefix(meta.Recipe.Model) {
		return true
	}
	return false
}

func resolveSceneCostV22(meta runstore.RunMeta) v22CostResolution {
	res := v22CostResolution{Basis: "missing"}
	usage := meta.Usage
	energy := meta.Energy
	if energy != nil {
		if isFinitePos(energy.EnergyWh) {
			res.EnergyWh = energy.EnergyWh
		}
		if isFinitePos(energy.KWhRateUSD) {
			res.KWhRateOriginal = energy.KWhRateUSD
		}
		res.SharedBatch = energy.SharedBatch
		if isFinitePos(energy.SuiteEnergyWh) {
			res.SuiteEnergyWh = energy.SuiteEnergyWh
		}
	}

	costSource := ""
	costCoverage := ""
	hasPosUsageCost := false
	usageCost := 0.0
	if usage != nil {
		costSource = strings.ToLower(strings.TrimSpace(usage.CostSource))
		costCoverage = strings.ToLower(strings.TrimSpace(usage.CostCoverage))
		res.SourceRaw = strings.TrimSpace(usage.CostSource)
		if isFinitePos(usage.CostUSD) {
			hasPosUsageCost = true
			usageCost = usage.CostUSD
		}
	}
	if res.SourceRaw == "" && energy != nil && strings.TrimSpace(energy.Source) != "" {
		res.SourceRaw = strings.TrimSpace(energy.Source)
	}

	// 0. Reject partial / incomplete charges unconditionally -> E = 0, ineligible for awards.
	if (costCoverage != "" && costCoverage != "complete") || costSource == "partial" || costSource == "incomplete" {
		res.Basis = "partial"
		return res
	}

	isLocal := isVerifiedLocalInference(meta)

	// 1. Electricity-sourced local bill: REQUIRE verified local-only evidence before using measured Wh
	// or electricity amounts. Remote/cloud runs with electricity source or client Wh get E = 0!
	if costSource == "electricity" {
		if !isLocal {
			res.Basis = "unverified"
			return res
		}
		if energy != nil && isFinitePos(energy.EnergyWh) {
			res.USD = energy.EnergyWh * referenceKWhRateUSD / 1000.0
			res.Valid = true
			res.Documented = true
			res.Basis = "electricity"
			return res
		}
		if energy != nil && isFinitePos(energy.KWhRateUSD) {
			if isFinitePos(energy.ElectricityUSD) {
				res.USD = energy.ElectricityUSD * (referenceKWhRateUSD / energy.KWhRateUSD)
				res.Valid = true
				res.Documented = true
				res.Basis = "electricity"
				return res
			}
			if hasPosUsageCost {
				res.USD = usageCost * (referenceKWhRateUSD / energy.KWhRateUSD)
				res.Valid = true
				res.Documented = true
				res.Basis = "electricity"
				return res
			}
		}
		res.Basis = "unverified"
		return res
	}

	// 2. Positive non-electricity bill: strict allowlist separates documented bills/hybrid totals
	// from source-less provisional proxies and rejects unknown/unverified sources.
	if hasPosUsageCost {
		switch costSource {
		case "hybrid":
			res.USD = usageCost
			res.Valid = true
			res.Documented = true
			res.Basis = "hybrid"
			return res
		case "harness", "pricing_table", "manual", "billed", "api":
			res.USD = usageCost
			res.Valid = true
			res.Documented = true
			res.Basis = "billed"
			return res
		case "":
			// Historical source-less proxy: scored provisionally, NEVER eligible for documented awards.
			res.USD = usageCost
			res.Valid = true
			res.Documented = false
			res.Basis = "provisional_proxy"
			return res
		default:
			res.Basis = "unverified"
			return res
		}
	}

	// 3. Verified local-only run lacking a bill: use measured Wh * 0.15 / 1000, or normalize positive
	// ElectricityUSD with known positive original tariff. Never substitute client Wh for remote API runs.
	if isLocal {
		if energy != nil && isFinitePos(energy.EnergyWh) {
			res.USD = energy.EnergyWh * referenceKWhRateUSD / 1000.0
			res.Valid = true
			res.Documented = true
			res.Basis = "electricity"
			return res
		}
		if energy != nil && isFinitePos(energy.ElectricityUSD) {
			if isFinitePos(energy.KWhRateUSD) {
				res.USD = energy.ElectricityUSD * (referenceKWhRateUSD / energy.KWhRateUSD)
				res.Valid = true
				res.Documented = true
				res.Basis = "electricity"
				return res
			}
			res.Basis = "unverified"
			return res
		}
		res.Basis = "missing"
		return res
	}

	// 4. Remote/cloud run lacking a bill: missing (never substitute client Wh, never impute $1.00).
	res.Basis = "missing"
	return res
}

// --- Judge report validation on read (HIGH #4) ---

func validateStoredJudgeForV22(b *runstore.RunBundle) (valid bool, score float64, model string) {
	if b == nil || b.Judge == nil {
		return false, 0, ""
	}
	jr := *b.Judge
	if !isValidStoredReport(jr, b.Meta) {
		return false, 0, ""
	}
	return true, jr.Overall, strings.TrimSpace(jr.JudgeModel)
}

// isValidStoredReport reports whether a stored judge report has a score, belongs to the run and
// comes from another model.
func isValidStoredReport(jr runstore.JudgeReport, meta runstore.RunMeta) bool {
	rid := strings.TrimSpace(jr.RunID)
	return !jr.OverallMissing && rid != "" && (rid == meta.ID || rid == runstore.PublicRunID(meta)) &&
		validateJudgeReport(jr, meta) == nil
}

func canonicalJudgeCohortKey(model string) string {
	s := strings.TrimSpace(model)
	if s == "" {
		return ""
	}
	return runstore.CanonicalModel(s, nil, false)
}

// --- Per-scene audited v2.2 scoring ---

type v22SceneResult struct {
	Completed                bool
	Evaluated                bool
	Passed                   bool
	MissingStartedAt         bool
	GateVersion              int  // the version of the checks it passed, 0 if it did not
	WrongGate                bool // not the version that its start time asks for
	Gate                     int
	Perf                     int
	Craft                    int
	CraftCold                int
	CraftHigh                int
	Turing                   int
	Human                    int
	Speed                    int
	Efficiency               int
	Orch                     int
	Total                    int
	AutomationTotal          int
	TotalLow                 int
	TotalHigh                int
	CraftQ                   float64
	CraftQHigh               float64
	CraftSource              string
	Realtime                 bool
	RTSource                 string
	AvgFPS                   float64
	JudgeValid               bool
	JudgeScore               float64
	JudgeModel               string
	Judging                  judgeVerdict
	Mixed                    bool // v2.3: another model served part of the run
	WallValid                bool
	WallS                    float64
	Cost                     v22CostResolution
	UnreconciledSharedEnergy bool
	TierVotes                int
	AvgTier                  float64
	RealityVotes             int
	FooledCount              int
	DistinctVot              int
}

// The scoring version decides where the judge's verdict comes from, and only v2.3 labels mixed runs and
// knows the versions of the checks: the answers of v2.2 stay as they were published.
func scoreScene(version string, b *runstore.RunBundle, votes *v22RunVotes) v22SceneResult {
	var res v22SceneResult
	if b == nil {
		return res
	}
	res.Completed = true
	if version == scoringVersionV23 {
		res.Mixed = mixedModels(b.Meta)
		if hasPassed(*b) {
			res.GateVersion = b.Eval.Gate()
			res.WrongGate = res.GateVersion != expectedGate(b.Meta)
		}
	}
	res.MissingStartedAt = b.Meta.StartedAt.IsZero()
	if isFinitePos(b.Meta.WallSeconds) {
		res.WallValid = true
		res.WallS = b.Meta.WallSeconds
	}
	res.Cost = resolveSceneCostV22(b.Meta)

	if votes != nil {
		res.TierVotes = votes.TierCount
		if votes.TierCount > 0 {
			res.AvgTier = votes.TierSum / float64(votes.TierCount)
		}
		res.RealityVotes = votes.RealityTotal
		res.FooledCount = votes.FooledCount
		res.DistinctVot = len(votes.Voters)
	}

	if b.Eval == nil {
		res.Evaluated = false
		res.Passed = false
		res.CraftSource = "pending"
		return res
	}
	res.Evaluated = true
	if isFinitePos(b.Eval.AvgFPS) {
		res.AvgFPS = b.Eval.AvgFPS
	}
	if b.Eval.Realtime != nil {
		res.RTSource = "evaluator"
	} else {
		res.RTSource = "inferred"
	}

	// Missing eval, passed != true, or starter_unmodified == true -> ALL SIX AXES = 0 (including human points!).
	if !b.Eval.Passed || b.Eval.StarterUnmodified {
		res.Passed = false
		return res
	}
	res.Passed = true

	// 1. Gate G (max 1,600)
	res.Gate = v22MaxGate

	// 2. Rendering P (max 400)
	if !b.Eval.SoftwareGL && isFinitePos(b.Eval.AvgFPS) {
		rt := false
		if b.Eval.Realtime != nil {
			// Trust explicit evaluator RT (true or false) — NEVER override explicit false!
			rt = *b.Eval.Realtime
			res.RTSource = "evaluator"
		} else {
			// Legacy nil RT only: infer if FPS >= 30, 0 < p95 <= 50, p95 <= p99 <= 83.3 (all finite)
			res.RTSource = "inferred"
			p95 := b.Eval.P95FrameMs
			p99 := b.Eval.P99FrameMs
			if b.Eval.AvgFPS >= 30.0 &&
				isFinite(p95) && p95 > 0 && p95 <= 50.0 &&
				isFinite(p99) && p95 <= p99 && p99 <= 83.3 {
				rt = true
			}
		}
		res.Realtime = rt
		perf := roundHalfUp(float64(v22MaxPerfFPS) * clip01(b.Eval.AvgFPS/60.0))
		if rt {
			perf += v22MaxPerfRT
		}
		if perf > v22MaxPerf {
			perf = v22MaxPerf
		}
		res.Perf = perf
	}

	// 3. Visual Craft C (max 6,200)
	res.Judging = judgeVerdictFor(version, b)
	jValid, jScore := res.Judging.valid, res.Judging.score
	res.JudgeValid = jValid
	res.JudgeScore = jScore
	res.JudgeModel = strings.Join(res.Judging.models, ", ")

	jVal := 0.0
	if jValid {
		jVal = clip01(jScore / 100.0)
	}
	res.CraftCold = roundHalfUp(float64(v22MaxCraft) * jVal)

	n := 0
	sumH := 0.0
	if votes != nil {
		n = votes.TierCount
		sumH = votes.CraftHSum
	}
	var qLow float64
	if n == 0 {
		qLow = jVal
	} else {
		qLow = (8.0*jVal + sumH) / (8.0 + float64(n))
	}
	res.CraftQ = clip01(qLow)
	res.Craft = roundHalfUp(float64(v22MaxCraft) * res.CraftQ)

	if jValid {
		res.CraftQHigh = res.CraftQ
		res.CraftHigh = res.Craft
		if n == 0 {
			res.CraftSource = "judge"
		} else {
			res.CraftSource = "blended"
		}
	} else {
		qHigh := 1.0
		if n > 0 {
			qHigh = (8.0*1.0 + sumH) / (8.0 + float64(n))
		}
		res.CraftQHigh = clip01(qHigh)
		res.CraftHigh = roundHalfUp(float64(v22MaxCraft) * res.CraftQHigh)
		if n > 0 {
			res.CraftSource = "human_lower_bound"
		} else {
			res.CraftSource = "pending"
		}
	}

	// 4. Human Reality Test T (max 400)
	if votes != nil && votes.RealityTotal > 0 {
		m := float64(votes.RealityTotal)
		f := float64(votes.FooledCount)
		res.Turing = roundHalfUp(float64(v22MaxTuring) * clip01(2.0*f/(m+8.0)))
	}

	// 5. Delivery Speed S (max 600) — NO qualW multiplier!
	if res.WallValid {
		res.Speed = roundHalfUp(float64(v22MaxSpeed) * logUtility(res.WallS, v22SpeedMinS, v22SpeedMaxS))
	}

	// 6. Cost Efficiency E (max 800) — NO qualW multiplier!
	if res.Cost.Valid && isFinitePos(res.Cost.USD) {
		res.Efficiency = roundHalfUp(float64(v22MaxEfficiency) * logUtility(res.Cost.USD, v22CostMin, v22CostMax))
	}

	res.Orch = 0
	res.Human = res.Craft + res.Turing
	res.Total = res.Gate + res.Perf + res.Craft + res.Turing + res.Speed + res.Efficiency
	res.AutomationTotal = res.Gate + res.Perf + res.CraftCold + res.Speed + res.Efficiency
	res.TotalLow = res.Total
	res.TotalHigh = res.Gate + res.Perf + res.CraftHigh + res.Turing + res.Speed + res.Efficiency
	return res
}

// applyUnreconciledSharedEnergyV22 invalidates electricity-derived efficiency points when a
// shared_batch energy allocation fails to reconcile against the metered suite_energy_wh total.
func applyUnreconciledSharedEnergyV22(res *v22SceneResult) {
	if res == nil || res.Cost.Basis != "electricity" {
		return
	}
	res.UnreconciledSharedEnergy = true
	res.Cost.Valid = false
	res.Cost.Documented = false
	res.Cost.Basis = "unverified"
	res.Cost.USD = 0
	if res.Efficiency != 0 {
		res.Efficiency = 0
		res.Total = res.Gate + res.Perf + res.Craft + res.Turing + res.Speed + res.Efficiency
		res.AutomationTotal = res.Gate + res.Perf + res.CraftCold + res.Speed + res.Efficiency
		res.TotalLow = res.Total
		res.TotalHigh = res.Gate + res.Perf + res.CraftHigh + res.Turing + res.Speed + res.Efficiency
	}
}

type v22SuiteEnergyResolution struct {
	NeedsRecon  bool
	HasMeter    bool
	MeteredWh   float64
	Conflicting bool
	Reconciled  bool
}

func runSuiteIDV22(meta runstore.RunMeta) string {
	if meta.Orchestration == nil {
		return ""
	}
	return strings.TrimSpace(meta.Orchestration.SuiteID)
}

// resolveSuiteEnergyV22 resolves the single suite-wide energy meter and reconciliation verdict
// for (cfgKey, suiteID) across ALL Suite 2.0 runs sharing (cfgKey, suiteID) in allStoreRuns
// (including non-canonical custom tasks that may carry suite_energy_wh) plus suites/<suite_id>/suite.json.
// Only canonical 5-scene pinned allocations are summed against the resolved meter so every
// affected slot across board, task view, and detail gets one uniform verdict (RFC v2.2 HIGH #6).
func resolveSuiteEnergyV22(
	store *runstore.Store,
	batchCache map[string]*runstore.SuiteBatchRecord,
	keyOf func(runstore.RunMeta) string,
	cfgKey string,
	suiteID string,
	allStoreRuns []runstore.RunBundle,
) v22SuiteEnergyResolution {
	suiteID = strings.TrimSpace(suiteID)
	if suiteID == "" {
		return v22SuiteEnergyResolution{}
	}

	var res v22SuiteEnergyResolution
	hasRunSuiteWh := false
	baseRunSuiteWh := 0.0
	for i := range allStoreRuns {
		b := &allStoreRuns[i]
		if effectiveSuiteVersion(b.Meta.SuiteVersion) != tasks.SuiteVersionV2 {
			continue
		}
		if runSuiteIDV22(b.Meta) != suiteID || keyOf(b.Meta) != cfgKey {
			continue
		}
		en := b.Meta.Energy
		if en == nil {
			continue
		}
		if en.SharedBatch {
			res.NeedsRecon = true
		}
		if isFinitePos(en.SuiteEnergyWh) {
			res.NeedsRecon = true
			if !hasRunSuiteWh {
				hasRunSuiteWh = true
				baseRunSuiteWh = en.SuiteEnergyWh
			} else {
				suiteTol := math.Max(1e-3, 1e-4*baseRunSuiteWh)
				if math.Abs(en.SuiteEnergyWh-baseRunSuiteWh) > suiteTol {
					res.Conflicting = true
				}
				if en.SuiteEnergyWh > baseRunSuiteWh {
					baseRunSuiteWh = en.SuiteEnergyWh
				}
			}
		}
	}

	var batch *runstore.SuiteBatchRecord
	if store != nil {
		if batchCache != nil {
			var ok bool
			if batch, ok = batchCache[suiteID]; !ok {
				if loaded, err := store.LoadSuiteBatch(suiteID); err == nil {
					batch = loaded
				}
				batchCache[suiteID] = batch
			}
		} else if loaded, err := store.LoadSuiteBatch(suiteID); err == nil {
			batch = loaded
		}
	}
	hasBatchTotal := batch != nil && isFinitePos(batch.TotalEnergyWh)
	if hasBatchTotal {
		res.NeedsRecon = true
		if hasRunSuiteWh {
			batchTol := math.Max(0.05, 0.01*batch.TotalEnergyWh)
			if math.Abs(batch.TotalEnergyWh-baseRunSuiteWh) > batchTol {
				res.Conflicting = true
			}
		}
	}

	if !res.NeedsRecon {
		return res
	}
	if hasBatchTotal && hasRunSuiteWh {
		res.MeteredWh = math.Max(batch.TotalEnergyWh, baseRunSuiteWh)
	} else if hasBatchTotal {
		res.MeteredWh = batch.TotalEnergyWh
	} else if hasRunSuiteWh {
		res.MeteredWh = baseRunSuiteWh
	}
	res.HasMeter = isFinitePos(res.MeteredWh)
	if !res.HasMeter || res.Conflicting {
		return res
	}

	fullByTask := map[string]*runstore.RunBundle{}
	for i := range allStoreRuns {
		cand := allStoreRuns[i]
		if effectiveSuiteVersion(cand.Meta.SuiteVersion) != tasks.SuiteVersionV2 {
			continue
		}
		if !isCanonicalSceneID(cand.Meta.Task) || keyOf(cand.Meta) != cfgKey {
			continue
		}
		if isEarlierPinnedAttemptV22(fullByTask[cand.Meta.Task], cand) {
			cCopy := cand
			fullByTask[cand.Meta.Task] = &cCopy
		}
	}

	groupByScene := map[string]*runstore.RunBundle{}
	for _, b := range fullByTask {
		if b == nil || !isCanonicalSceneID(b.Meta.Task) {
			continue
		}
		if runSuiteIDV22(b.Meta) != suiteID || keyOf(b.Meta) != cfgKey {
			continue
		}
		if b.Meta.Energy == nil {
			continue
		}
		groupByScene[b.Meta.Task] = b
	}
	if len(groupByScene) == 0 {
		return res
	}

	allocSum := 0.0
	for _, sm := range canonicalV1Scenes {
		b := groupByScene[sm.ID]
		if b == nil {
			continue
		}
		if !isFinitePos(b.Meta.Energy.EnergyWh) {
			return res
		}
		allocSum += b.Meta.Energy.EnergyWh
	}
	reconTol := math.Max(0.05, 0.01*res.MeteredWh)
	if math.Abs(allocSum-res.MeteredWh) <= reconTol {
		res.Reconciled = true
	}
	return res
}

// isEarlierPinnedAttemptV22 pins the official Suite 2.0 attempt per (configuration, scene)
// strictly BEFORE UI filters and judging: valid StartedAt beats missing timestamp, then
// earliest StartedAt, then canonical run ID ASC.
func isEarlierPinnedAttemptV22(cur *runstore.RunBundle, cand runstore.RunBundle) bool {
	if cur == nil {
		return true
	}
	candHasTS := !cand.Meta.StartedAt.IsZero()
	curHasTS := !cur.Meta.StartedAt.IsZero()
	if candHasTS != curHasTS {
		return candHasTS
	}
	if candHasTS && !cand.Meta.StartedAt.Equal(cur.Meta.StartedAt) {
		return cand.Meta.StartedAt.Before(cur.Meta.StartedAt)
	}
	return cand.Meta.ID < cur.Meta.ID
}

// isBetterSceneRunV22 orders Suite 2.0 candidate attempts strictly for explicit exploratory
// best-of-history mode: passed DESC, total DESC, then stable canonical run ID ASC.
func isBetterSceneRunV22(cur *runstore.RunBundle, curRes v22SceneResult, cand runstore.RunBundle, candRes v22SceneResult) bool {
	if cur == nil {
		return true
	}
	if candRes.Passed != curRes.Passed {
		return candRes.Passed
	}
	if candRes.Total != curRes.Total {
		return candRes.Total > curRes.Total
	}
	return cand.Meta.ID < cur.Meta.ID
}

// --- Verified batch suite_wall_s (RFC v2.2 Section 3.4 + HIGH #7) ---

type v22SuiteWallResult struct {
	Verified          bool
	SuiteWallS        float64
	ThroughputPerHour float64
	AmortizedS        float64
	Overlap           float64
}

func verifySuiteWallV22(store *runstore.Store, selectedByTask map[string]*runstore.RunBundle) v22SuiteWallResult {
	if len(canonicalV1Scenes) != 5 || store == nil {
		return v22SuiteWallResult{}
	}
	var commonSuiteID, commonCfgKey, commonHW, commonVer string
	var commonW float64
	var maxW, sumW float64
	var minStart, maxEnd, maxCodingEnd time.Time

	for i, sm := range canonicalV1Scenes {
		b := selectedByTask[sm.ID]
		if b == nil || b.Meta.Orchestration == nil || b.Eval == nil || !b.Eval.Passed || b.Eval.StarterUnmodified {
			return v22SuiteWallResult{}
		}
		if !isFinitePos(b.Meta.WallSeconds) {
			return v22SuiteWallResult{}
		}
		if b.Meta.StartedAt.IsZero() || b.Meta.EndedAt.IsZero() || b.Meta.EndedAt.Before(b.Meta.StartedAt) {
			return v22SuiteWallResult{}
		}
		// Require every run's [started_at, ended_at] clock duration to agree with wall_s.
		runClockS := b.Meta.EndedAt.Sub(b.Meta.StartedAt).Seconds()
		if math.Abs(runClockS-b.Meta.WallSeconds) > 2.0 {
			return v22SuiteWallResult{}
		}
		sid := strings.TrimSpace(b.Meta.Orchestration.SuiteID)
		if sid == "" {
			return v22SuiteWallResult{}
		}
		wBatch := b.Meta.Orchestration.SuiteWallSeconds
		if !isFinitePos(wBatch) {
			return v22SuiteWallResult{}
		}
		ck := v22ConfigKey(b.Meta)
		hw := v22HardwareIdentity(b.Meta)
		sv := effectiveSuiteVersion(b.Meta.SuiteVersion)
		if sv != tasks.SuiteVersionV2 {
			return v22SuiteWallResult{}
		}
		if i == 0 {
			commonSuiteID = sid
			commonCfgKey = ck
			commonHW = hw
			commonVer = sv
			commonW = wBatch
		} else {
			if sid != commonSuiteID || ck != commonCfgKey || hw != commonHW || sv != commonVer {
				return v22SuiteWallResult{}
			}
			// Must match recorded W at stored precision
			if math.Abs(wBatch-commonW) > 1e-6 {
				return v22SuiteWallResult{}
			}
		}
		w := b.Meta.WallSeconds
		if w > maxW {
			maxW = w
		}
		sumW += w
		codingEnd := b.Meta.StartedAt.Add(time.Duration(w * float64(time.Second)))
		if minStart.IsZero() || b.Meta.StartedAt.Before(minStart) {
			minStart = b.Meta.StartedAt
		}
		if maxEnd.IsZero() || b.Meta.EndedAt.After(maxEnd) {
			maxEnd = b.Meta.EndedAt
		}
		if maxCodingEnd.IsZero() || codingEnd.After(maxCodingEnd) {
			maxCodingEnd = codingEnd
		}
	}

	// Consistency checks: W >= max(w) and sum(w) <= 5*W up to duration rounding (0.5s/slot),
	// and W must be consistent with both the recorded EndedAt and StartedAt+WallSeconds spans.
	const singleSlotRoundingTol = 0.5
	if commonW+singleSlotRoundingTol < maxW {
		return v22SuiteWallResult{}
	}
	if sumW > 5.0*commonW+5.0*singleSlotRoundingTol {
		return v22SuiteWallResult{}
	}
	if codingSpan := maxCodingEnd.Sub(minStart).Seconds(); codingSpan > commonW+2.0 {
		return v22SuiteWallResult{}
	}
	if actualSpan := maxEnd.Sub(minStart).Seconds(); actualSpan > commonW+2.0 {
		return v22SuiteWallResult{}
	}

	// Require a trusted suite.json batch record matching Suite 2.0, harness/model config,
	// contiguous timestamps covering the 5 runs' coding window, and passed=true on all 5 canonical tasks.
	batch, err := store.LoadSuiteBatch(commonSuiteID)
	if err != nil || batch == nil {
		return v22SuiteWallResult{}
	}
	if strings.TrimSpace(batch.SuiteID) != commonSuiteID || strings.TrimSpace(batch.SuiteVersion) != tasks.SuiteVersionV2 {
		return v22SuiteWallResult{}
	}
	if !isFinitePos(batch.CodingWallSeconds) || math.Abs(batch.CodingWallSeconds-commonW) > 0.5 {
		return v22SuiteWallResult{}
	}
	// Verify harness and manifest model independently against every run's raw model identity.
	bh := strings.TrimSpace(batch.Harness)
	bm := strings.TrimSpace(batch.Model)
	if bh == "" || bm == "" {
		return v22SuiteWallResult{}
	}
	for _, sm := range canonicalV1Scenes {
		b := selectedByTask[sm.ID]
		if !strings.EqualFold(bh, strings.TrimSpace(b.Meta.Harness)) {
			return v22SuiteWallResult{}
		}
		if !batchModelMatchesRun(bm, b.Meta) {
			return v22SuiteWallResult{}
		}
	}
	// Require non-zero contiguous timestamps and require every run's coding interval
	// to fit inside both [batch.started_at, batch.ended_at] and [batch.started_at, batch.started_at + suite_wall_s].
	if batch.StartedAt.IsZero() || batch.EndedAt.IsZero() || batch.EndedAt.Before(batch.StartedAt) {
		return v22SuiteWallResult{}
	}
	if batch.EndedAt.Sub(batch.StartedAt).Seconds()+1.0 < commonW {
		return v22SuiteWallResult{}
	}
	const batchWindowTol = 5 * time.Second
	batchCodingEnd := batch.StartedAt.Add(time.Duration(commonW * float64(time.Second)))
	if minStart.Before(batch.StartedAt.Add(-batchWindowTol)) ||
		maxEnd.After(batch.EndedAt.Add(batchWindowTol)) ||
		maxCodingEnd.After(batch.EndedAt.Add(batchWindowTol)) ||
		maxEnd.After(batchCodingEnd.Add(batchWindowTol)) ||
		maxCodingEnd.After(batchCodingEnd.Add(batchWindowTol)) {
		return v22SuiteWallResult{}
	}
	batchByScene := make(map[string]runstore.SuiteBatchResult, len(batch.Results))
	for _, res := range batch.Results {
		sc := strings.TrimSpace(res.Scene)
		if sc == "" {
			continue
		}
		if _, dup := batchByScene[sc]; dup {
			return v22SuiteWallResult{}
		}
		batchByScene[sc] = res
	}
	for _, sm := range canonicalV1Scenes {
		b := selectedByTask[sm.ID]
		br, ok := batchByScene[sm.ID]
		if !ok {
			return v22SuiteWallResult{}
		}
		if !br.Passed {
			return v22SuiteWallResult{}
		}
		if brSV := strings.TrimSpace(br.SuiteVersion); brSV != "" && brSV != tasks.SuiteVersionV2 {
			return v22SuiteWallResult{}
		}
		brID := strings.TrimSpace(br.RunID)
		if brID == "" || (brID != b.Meta.ID && brID != runstore.PublicRunID(b.Meta)) {
			return v22SuiteWallResult{}
		}
		if br.WallS != 0 {
			if !isFinitePos(br.WallS) || math.Abs(br.WallS-b.Meta.WallSeconds) > 0.5 {
				return v22SuiteWallResult{}
			}
		}
	}

	return v22SuiteWallResult{
		Verified:          true,
		SuiteWallS:        roundToDecimals(commonW, 1),
		ThroughputPerHour: roundToDecimals((5.0*3600.0)/commonW, 2),
		AmortizedS:        roundToDecimals(commonW/5.0, 1),
		Overlap:           roundToDecimals(sumW/commonW, 2),
	}
}

func effectiveSuiteVersion(sv string) string {
	sv = strings.TrimSpace(sv)
	if sv == "" {
		return "1.0"
	}
	return sv
}

func isCanonicalSceneID(id string) bool {
	for _, sm := range canonicalV1Scenes {
		if sm.ID == id {
			return true
		}
	}
	return false
}

// allowlistedOpenWeightsLicenses lists normalized license identifiers accepted as independently
// verified open weights. Exact match only (never substring).
var allowlistedOpenWeightsLicenses = map[string]bool{
	"apache-2.0":             true,
	"apache 2.0":             true,
	"mit":                    true,
	"bsd-2-clause":           true,
	"bsd-3-clause":           true,
	"cc-by-4.0":              true,
	"cc0-1.0":                true,
	"mpl-2.0":                true,
	"gpl-3.0":                true,
	"lgpl-3.0":               true,
	"agpl-3.0":               true,
	"isc":                    true,
	"zlib":                   true,
	"unlicense":              true,
	"openrail":               true,
	"openrail++":             true,
	"open-weights":           true,
	"osi-approved":           true,
	"llama-3":                true,
	"llama-3.1":              true,
	"llama-3.2":              true,
	"llama-3.3":              true,
	"llama-4":                true,
	"llama3":                 true,
	"llama3.1":               true,
	"llama3.2":               true,
	"llama3.3":               true,
	"gemma":                  true,
	"qwen":                   true,
	"qwen-research":          true,
	"deepseek":               true,
	"mistral-non-production": true,
	"mistral-research":       true,
}

func isVerifiedOpenWeightsLicense(lic string) bool {
	norm := strings.ToLower(strings.TrimSpace(lic))
	if norm == "" {
		return false
	}
	return allowlistedOpenWeightsLicenses[norm]
}

// batchModelMatchesRun compares a suite.json manifest model directly against a run's raw model
// identity (meta.Model or meta.ProducingRoute), preserving full org/model namespaces and NEVER
// letting CanonicalModel, meta.Recipe, or meta.ModelAliases certify a different model (RFC v2.2 HIGH #7).
func batchModelMatchesRun(batchModel string, meta runstore.RunMeta) bool {
	bm := strings.ToLower(strings.TrimSpace(batchModel))
	if bm == "" {
		return false
	}
	if m := strings.ToLower(strings.TrimSpace(meta.Model)); m != "" && bm == m {
		return true
	}
	if pr := strings.ToLower(strings.TrimSpace(meta.ProducingRoute)); pr != "" && bm == pr {
		return true
	}
	return false
}

// isVerifiedOpenWeightsRun reports whether a run carries an explicit allowlisted OSI/open-weights
// license in recipe.weights_license. An unlicensed weights_repo string (e.g. "private/paid"),
// local execution, or model-name substring NEVER grants Open Weights (RFC v2.2 HIGH #7).
func isVerifiedOpenWeightsRun(meta runstore.RunMeta) bool {
	if meta.Recipe == nil {
		return false
	}
	return isVerifiedOpenWeightsLicense(meta.Recipe.WeightsLicense)
}

// isOpenWeightsConfig determines whether a configuration uses independently verified open weights
// from an explicit allowlisted license in recipe.weights_license.
func isOpenWeightsConfig(r LeaderboardRow) bool {
	if r.IsReality || r.Recipe == nil {
		return false
	}
	return isVerifiedOpenWeightsLicense(r.Recipe.WeightsLicense)
}

func makeCategoryWinner(r LeaderboardRow) OutlierCategoryWinner {
	recipeBadge := ""
	parallelSlots := 0
	contextWindow := 0
	if r.Recipe != nil {
		recipeBadge = strings.TrimSpace(r.Recipe.Badge)
		if recipeBadge == "" {
			recipeBadge = strings.TrimSpace(r.Recipe.ID)
		}
		parallelSlots = r.Recipe.ParallelSlots
		contextWindow = r.Recipe.ContextWindow
	}
	selIDs := make([]string, len(r.SelectedRunIDs))
	copy(selIDs, r.SelectedRunIDs)
	var avgJudgePtr *float64
	if r.avgJudgeScoreSet {
		v := r.AvgJudgeScore
		avgJudgePtr = &v
	}
	return OutlierCategoryWinner{
		SystemKey:         r.SystemKey,
		Model:             r.Model,
		Effort:            r.Effort,
		Harness:           r.Harness,
		Provider:          r.Provider,
		RecipeBadge:       recipeBadge,
		HardwareGPU:       r.HardwareGPU,
		ParallelSlots:     parallelSlots,
		ContextWindow:     contextWindow,
		LatestRunID:       r.LatestRunID,
		SelectedRunIDs:    selIDs,
		Score:             r.Score,
		ScoreCraft:        r.ScoreCraft,
		ScoreCraftCold:    r.ScoreCraftCold,
		ScoreAutomation:   r.ScoreAutomation,
		MeanCraftQ:        r.MeanCraftQ,
		AvgJudgeScore:     avgJudgePtr,
		AvgWallS:          r.AvgWallS,
		MaxWallS:          r.MaxWallS,
		SuiteWallVerified: r.SuiteWallVerified,
		SuiteWallS:        r.SuiteWallS,
		ThroughputPerHour: r.ThroughputPerHour,
		AmortizedS:        r.AmortizedS,
		Overlap:           r.Overlap,
		TotalCostUSD:      r.TotalCostUSD,
		AvgCostUSD:        r.AvgCostUSD,
		TotalEnergyWh:     r.TotalEnergyWh,
		CostBasis:         r.CostBasis,
		CostSourceRaw:     r.CostSourceRaw,
		IsLocal:           r.verifiedLocal,
		IsOpenWeights:     r.IsOpenWeights,
	}
}

func appendUniqueBadge(badges []string, id string) []string {
	for _, existing := range badges {
		if existing == id {
			return badges
		}
	}
	return append(badges, id)
}

func isDocumentedCostBasis(basis string) bool {
	return basis == "billed" || basis == "electricity" || basis == "hybrid"
}

// computeV22OutlierCategoriesAndBadges computes pinned Outlier Category winners and the full
// Cost-Craft Pareto frontier on the FULL Suite 2.0 configuration set BEFORE collapsing to
// best_per_model. Suite awards strictly require 5/5 canonical passes (scoreMode == "suite_index")
// and documented cost provenance where spend is involved.
func computeV22OutlierCategoriesAndBadges(
	rows []LeaderboardRow,
	scoreMode string,
	crossJudgeHeterogeneous bool,
	voteCutoffAt string,
) ([]OutlierCategory, []OutlierCategoryWinner) {
	// Suite awards require all 5 canonical scenes — a filtered single-scene or partial tier view
	// never awards suite-level badges (so 1 filtered pass can never win Overall!).
	if scoreMode != "suite_index" {
		return []OutlierCategory{}, []OutlierCategoryWinner{}
	}

	var v2Idx []int
	for i := range rows {
		if rows[i].IsReality || rows[i].ScoringVersion != scoringVersionV22 {
			continue
		}
		rows[i].BadgeScope = v22BadgeScopeAllConfigs
		if !rows[i].MixedModels && !rows[i].needsReview() && !rows[i].wrongGate { // the first two never in v2.2
			v2Idx = append(v2Idx, i)
		}
	}
	if len(v2Idx) == 0 {
		return []OutlierCategory{}, []OutlierCategoryWinner{}
	}

	hasFullCanonicalPasses := func(r LeaderboardRow) bool {
		if r.ScenesTotal != 5 || r.ScenesPassed != 5 || len(r.SceneScores) != 5 {
			return false
		}
		for _, sc := range r.SceneScores {
			if !isCanonicalSceneID(sc.ID) || !sc.Passed {
				return false
			}
		}
		return true
	}
	hasCompleteDocumentedCost := func(r LeaderboardRow) bool {
		return hasFullCanonicalPasses(r) &&
			r.CostCoverage == "5/5" &&
			isFinitePos(r.TotalCostUSD) &&
			isDocumentedCostBasis(r.CostBasis)
	}
	hasCompleteWall := func(r LeaderboardRow) bool {
		return hasFullCanonicalPasses(r) &&
			r.WallCoverage == "5/5" &&
			isFinitePos(r.AvgWallS)
	}
	hasComparableVisual := func(r LeaderboardRow) bool {
		return hasFullCanonicalPasses(r) &&
			r.JudgeCount == 5 &&
			(len(r.JudgeModels) == 1 || r.JudgePanel != "")
	}

	categories := make([]OutlierCategory, 0, 13)
	addMaxIntCategory := func(id, label, metric string, provisional bool, eligibleFn func(LeaderboardRow) bool, valFn func(LeaderboardRow) int) {
		best := -1
		var winIdx []int
		for _, i := range v2Idx {
			r := rows[i]
			if !eligibleFn(r) {
				continue
			}
			v := valFn(r)
			if len(winIdx) == 0 || v > best {
				best = v
				winIdx = []int{i}
			} else if v == best {
				winIdx = append(winIdx, i)
			}
		}
		sort.Slice(winIdx, func(a, b int) bool { return rows[winIdx[a]].SystemKey < rows[winIdx[b]].SystemKey })
		winners := make([]OutlierCategoryWinner, 0, len(winIdx))
		for _, i := range winIdx {
			rows[i].Badges = appendUniqueBadge(rows[i].Badges, id)
			winners = append(winners, makeCategoryWinner(rows[i]))
		}
		categories = append(categories, OutlierCategory{
			ID:           id,
			Label:        label,
			Metric:       metric,
			Provisional:  provisional,
			Scope:        v22BadgeScopeAllConfigs,
			VoteCutoffAt: voteCutoffAt,
			Winners:      winners,
		})
	}
	addMinFloatCategory := func(id, label, metric string, qualityMin float64, provisional bool, eligibleFn func(LeaderboardRow) bool, valFn func(LeaderboardRow) float64) {
		const tieEps = 1e-9
		best := math.Inf(1)
		var winIdx []int
		for _, i := range v2Idx {
			r := rows[i]
			if !eligibleFn(r) {
				continue
			}
			v := valFn(r)
			if !isFinitePos(v) {
				continue
			}
			if len(winIdx) == 0 || v < best-tieEps {
				best = v
				winIdx = []int{i}
			} else if math.Abs(v-best) <= tieEps {
				winIdx = append(winIdx, i)
			}
		}
		sort.Slice(winIdx, func(a, b int) bool { return rows[winIdx[a]].SystemKey < rows[winIdx[b]].SystemKey })
		winners := make([]OutlierCategoryWinner, 0, len(winIdx))
		for _, i := range winIdx {
			rows[i].Badges = appendUniqueBadge(rows[i].Badges, id)
			winners = append(winners, makeCategoryWinner(rows[i]))
		}
		categories = append(categories, OutlierCategory{
			ID:           id,
			Label:        label,
			Metric:       metric,
			QualityMin:   qualityMin,
			Provisional:  provisional,
			Scope:        v22BadgeScopeAllConfigs,
			VoteCutoffAt: voteCutoffAt,
			Winners:      winners,
		})
	}

	// 1. Overall (eligible: 5/5 canonical passes + 5 valid single-judge reports + complete wall & documented cost)
	addMaxIntCategory("overall", "Overall", "score", crossJudgeHeterogeneous,
		func(r LeaderboardRow) bool { return r.Eligible && hasFullCanonicalPasses(r) },
		func(r LeaderboardRow) int { return r.Score },
	)

	// 2. Visual Craft (highest C only, excluding T, FPS, cost, time)
	addMaxIntCategory("visual_craft", "Visual Craft", "score_craft", crossJudgeHeterogeneous,
		func(r LeaderboardRow) bool { return hasComparableVisual(r) },
		func(r LeaderboardRow) int { return r.ScoreCraft },
	)

	// 3. Value presets (cheapest verified 5-pass suite meeting RAW unrounded min mean Craft quality 40, 55, 75)
	// Plus full Cost-Craft Pareto frontier (A dominates B iff cost_A <= cost_B && craft_A >= craft_B with >=1 strict)
	var valuePool []int
	for _, i := range v2Idx {
		if hasCompleteDocumentedCost(rows[i]) && hasComparableVisual(rows[i]) {
			valuePool = append(valuePool, i)
		}
	}
	paretoConfigs := make([]OutlierCategoryWinner, 0)
	const paretoEps = 1e-9
	for _, i := range valuePool {
		dominated := false
		ci := rows[i].TotalCostUSD
		qi := rows[i].ScoreCraft
		for _, j := range valuePool {
			if i == j {
				continue
			}
			cj := rows[j].TotalCostUSD
			qj := rows[j].ScoreCraft
			if cj <= ci+paretoEps && qj >= qi && (cj < ci-paretoEps || qj > qi) {
				dominated = true
				break
			}
		}
		if !dominated {
			rows[i].ParetoFrontier = true
			rows[i].Badges = appendUniqueBadge(rows[i].Badges, "pareto_frontier")
			paretoConfigs = append(paretoConfigs, makeCategoryWinner(rows[i]))
		}
	}
	sort.Slice(paretoConfigs, func(a, b int) bool {
		if math.Abs(paretoConfigs[a].TotalCostUSD-paretoConfigs[b].TotalCostUSD) > 1e-9 {
			return paretoConfigs[a].TotalCostUSD < paretoConfigs[b].TotalCostUSD
		}
		if paretoConfigs[a].ScoreCraft != paretoConfigs[b].ScoreCraft {
			return paretoConfigs[a].ScoreCraft > paretoConfigs[b].ScoreCraft
		}
		return paretoConfigs[a].SystemKey < paretoConfigs[b].SystemKey
	})

	for _, preset := range []struct {
		id    string
		label string
		minQ  float64
	}{
		{"value_55", "Best Value (Craft ≥ 55)", 55.0},
		{"value_40", "Best Value (Craft ≥ 40)", 40.0},
		{"value_75", "Best Value (Craft ≥ 75)", 75.0},
	} {
		minQ := preset.minQ
		addMinFloatCategory(preset.id, preset.label, "total_cost_usd", minQ, crossJudgeHeterogeneous,
			func(r LeaderboardRow) bool {
				// Compare RAW unrounded meanCraftQRaw (so 54.999% does NOT qualify for >= 55!)
				return hasCompleteDocumentedCost(r) && hasComparableVisual(r) && r.meanCraftQRaw >= minQ
			},
			func(r LeaderboardRow) float64 { return r.TotalCostUSD },
		)
		categories[len(categories)-1].ParetoCount = len(paretoConfigs)
	}

	// 4. Lowest Spend (overall, electricity-only, billed-only, and hybrid-only — documented spend only)
	addMinFloatCategory("lowest_spend", "Lowest Spend", "total_cost_usd", 0, false,
		func(r LeaderboardRow) bool { return hasCompleteDocumentedCost(r) },
		func(r LeaderboardRow) float64 { return r.TotalCostUSD },
	)
	addMinFloatCategory("lowest_spend_electricity", "Lowest Spend (Electricity)", "total_cost_usd", 0, false,
		func(r LeaderboardRow) bool { return hasCompleteDocumentedCost(r) && r.CostBasis == "electricity" },
		func(r LeaderboardRow) float64 { return r.TotalCostUSD },
	)
	addMinFloatCategory("lowest_spend_billed", "Lowest Spend (Billed API)", "total_cost_usd", 0, false,
		func(r LeaderboardRow) bool { return hasCompleteDocumentedCost(r) && r.CostBasis == "billed" },
		func(r LeaderboardRow) float64 { return r.TotalCostUSD },
	)
	addMinFloatCategory("lowest_spend_hybrid", "Lowest Spend (Hybrid)", "total_cost_usd", 0, false,
		func(r LeaderboardRow) bool { return hasCompleteDocumentedCost(r) && r.CostBasis == "hybrid" },
		func(r LeaderboardRow) float64 { return r.TotalCostUSD },
	)

	// 5. Fastest Scene (lowest mean per-scene coding wall) & Fastest Suite (lowest trusted batch wall)
	addMinFloatCategory("fastest_scene", "Fastest Scene", "avg_wall_s", 0, false,
		func(r LeaderboardRow) bool { return hasCompleteWall(r) },
		func(r LeaderboardRow) float64 { return r.AvgWallS },
	)
	addMinFloatCategory("fastest_suite", "Fastest Suite (Batch)", "suite_wall_s", 0, false,
		func(r LeaderboardRow) bool {
			return hasFullCanonicalPasses(r) && r.SuiteWallVerified && isFinitePos(r.SuiteWallS)
		},
		func(r LeaderboardRow) float64 { return r.SuiteWallS },
	)

	// 6. Best Local & Best Open Weights (independently verified; local != open license)
	addMaxIntCategory("best_local", "Best Local", "score", crossJudgeHeterogeneous,
		func(r LeaderboardRow) bool { return r.Eligible && hasFullCanonicalPasses(r) && r.verifiedLocal },
		func(r LeaderboardRow) int { return r.Score },
	)
	addMaxIntCategory("best_open_weights", "Best Open Weights", "score", crossJudgeHeterogeneous,
		func(r LeaderboardRow) bool { return r.Eligible && hasFullCanonicalPasses(r) && r.IsOpenWeights },
		func(r LeaderboardRow) int { return r.Score },
	)

	return categories, paretoConfigs
}
