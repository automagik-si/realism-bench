package server

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"automagik.si/lmark/internal/runstore"
	"automagik.si/lmark/internal/tasks"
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
)

// OutlierCategoryWinner captures a configuration winning (or tying for) a pinned outlier category.
type OutlierCategoryWinner struct {
	SystemKey         string  `json:"system_key"`
	Model             string  `json:"model"`
	Effort            string  `json:"effort,omitempty"`
	Harness           string  `json:"harness"`
	Provider          string  `json:"provider,omitempty"`
	RecipeBadge       string  `json:"recipe_badge,omitempty"`
	LatestRunID       string  `json:"latest_run_id,omitempty"`
	Score             int     `json:"score"`
	ScoreCraft        int     `json:"score_craft"`
	MeanCraftQ        float64 `json:"mean_craft_q,omitempty"`
	AvgJudgeScore     float64 `json:"avg_judge_score,omitempty"`
	AvgWallS          float64 `json:"avg_wall_s,omitempty"`
	MaxWallS          float64 `json:"max_wall_s,omitempty"`
	SuiteWallS        float64 `json:"suite_wall_s,omitempty"`
	ThroughputPerHour float64 `json:"throughput_per_hour,omitempty"`
	AmortizedS        float64 `json:"amortized_s,omitempty"`
	Overlap           float64 `json:"overlap,omitempty"`
	TotalCostUSD      float64 `json:"total_cost_usd,omitempty"`
	AvgCostUSD        float64 `json:"avg_cost_usd,omitempty"`
	TotalEnergyWh     float64 `json:"total_energy_wh,omitempty"`
	CostBasis         string  `json:"cost_basis,omitempty"`
	IsLocal           bool    `json:"is_local,omitempty"`
	IsOpenWeights     bool    `json:"is_open_weights,omitempty"`
}

// OutlierCategory represents a pinned outlier leaderboard category (zero extra index points).
type OutlierCategory struct {
	ID          string                  `json:"id"`
	Label       string                  `json:"label"`
	Metric      string                  `json:"metric"`
	QualityMin  float64                 `json:"quality_min,omitempty"`
	Provisional bool                    `json:"provisional"`
	Scope       string                  `json:"scope"`
	Winners     []OutlierCategoryWinner `json:"winners"`
	ParetoCount int                     `json:"pareto_count,omitempty"`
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
}

type v22RunIdentity struct {
	CanonicalID  string
	Task         string
	SuiteVersion string
}

// buildV22RealityLedger constructs one shared, deterministic, run-specific verified single-clip
// Reality vote ledger across all segments (ordered by created_at ASC, vote ID ASC).
// Only verified single-clip Reality votes matching canonical run ID, task, and suite enter;
// Arena votes and real reference clips are strictly excluded from AI run tallies.
func buildV22RealityLedger(runs []runstore.RunBundle, realityVotes []runstore.RealityVote) *v22RealityLedger {
	ledger := &v22RealityLedger{
		byRunID: map[string]*v22RunVotes{},
	}
	clipToRun := make(map[string]v22RunIdentity, len(runs)*2)
	for _, b := range runs {
		sv := effectiveSuiteVersion(b.Meta.SuiteVersion)
		if sv != tasks.SuiteVersionV2 {
			continue
		}
		ident := v22RunIdentity{
			CanonicalID:  b.Meta.ID,
			Task:         b.Meta.Task,
			SuiteVersion: sv,
		}
		clipToRun[b.Meta.ID] = ident
		if pubID := runstore.PublicRunID(b.Meta); pubID != "" && pubID != b.Meta.ID {
			if _, exists := clipToRun[pubID]; !exists {
				clipToRun[pubID] = ident
			}
		}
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
		if !runstore.IsVerifiedVoterTier(rv.VoterTier) {
			continue
		}
		voter := strings.TrimSpace(rv.Voter)
		if voter == "" {
			continue
		}
		hasTier := rv.RealismTier >= 1 && rv.RealismTier <= 5
		isLegacyBinary := rv.RealismTier == 0 && (rv.Guess == "real" || rv.Guess == "ai")
		if !hasTier && !isLegacyBinary {
			continue
		}
		isFooled := rv.RealismTier == 5 || (rv.RealismTier == 0 && rv.Guess == "real")

		if rv.IsReal {
			if rv.SuiteVersion != "" && rv.SuiteVersion != tasks.SuiteVersionV2 {
				continue
			}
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
		if rv.Task != "" && rv.Task != ident.Task {
			continue
		}
		if rv.SuiteVersion != "" && rv.SuiteVersion != ident.SuiteVersion {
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

// --- Cost resolution & tariff normalization (RFC v2.2 Section 2.5) ---

type v22CostResolution struct {
	USD      float64
	Valid    bool
	Basis    string // "billed" | "electricity" | "hybrid" | "provisional_proxy" | "unverified" | "missing"
	EnergyWh float64
}

func isExplicitLocalInference(meta runstore.RunMeta) bool {
	if strings.EqualFold(strings.TrimSpace(meta.EndpointLocality), "remote") {
		return false
	}
	if meta.IsLocal {
		return true
	}
	if meta.Usage != nil && meta.Usage.IsLocal {
		return true
	}
	if meta.Recipe != nil && strings.TrimSpace(meta.Recipe.HardwareGPUs) != "" {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(meta.EndpointLocality), "local") {
		return true
	}
	if runstore.ModelHintsLocal(meta.Model) {
		return true
	}
	if meta.Recipe != nil && runstore.ModelHintsLocal(meta.Recipe.Model) {
		return true
	}
	if runstore.ModelHintsLocal(meta.ProducingRoute) {
		return true
	}
	return false
}

func resolveSceneCostV22(meta runstore.RunMeta) v22CostResolution {
	res := v22CostResolution{Basis: "missing"}
	usage := meta.Usage
	energy := meta.Energy
	if energy != nil && isFinitePos(energy.EnergyWh) {
		res.EnergyWh = energy.EnergyWh
	}

	costSource := ""
	hasPosUsageCost := false
	usageCost := 0.0
	if usage != nil {
		costSource = strings.ToLower(strings.TrimSpace(usage.CostSource))
		if isFinitePos(usage.CostUSD) {
			hasPosUsageCost = true
			usageCost = usage.CostUSD
		}
	}

	isLocal := isExplicitLocalInference(meta)

	// 1. Electricity-sourced local bill: always prioritize measured Wh * 0.15 / 1000 before stored amount.
	if costSource == "electricity" {
		if energy != nil && isFinitePos(energy.EnergyWh) {
			res.USD = energy.EnergyWh * referenceKWhRateUSD / 1000.0
			res.Valid = true
			res.Basis = "electricity"
			return res
		}
		if energy != nil && isFinitePos(energy.KWhRateUSD) {
			if isFinitePos(energy.ElectricityUSD) {
				res.USD = energy.ElectricityUSD * (referenceKWhRateUSD / energy.KWhRateUSD)
				res.Valid = true
				res.Basis = "electricity"
				return res
			}
			if hasPosUsageCost {
				res.USD = usageCost * (referenceKWhRateUSD / energy.KWhRateUSD)
				res.Valid = true
				res.Basis = "electricity"
				return res
			}
		}
		res.Basis = "unverified"
		return res
	}

	// 2. Documented positive non-electricity bill (billed, hybrid, or historical provisional proxy).
	if hasPosUsageCost {
		res.USD = usageCost
		res.Valid = true
		switch costSource {
		case "hybrid":
			res.Basis = "hybrid"
		case "harness", "pricing_table", "manual", "billed", "api":
			res.Basis = "billed"
		case "":
			res.Basis = "provisional_proxy"
		default:
			res.Basis = "billed"
		}
		return res
	}

	// 3. Local-only run lacking a bill: use measured Wh * 0.15 / 1000, or normalize positive ElectricityUSD
	// with known positive original tariff. Never substitute client Wh for a missing cloud/remote API bill.
	if isLocal {
		if energy != nil && isFinitePos(energy.EnergyWh) {
			res.USD = energy.EnergyWh * referenceKWhRateUSD / 1000.0
			res.Valid = true
			res.Basis = "electricity"
			return res
		}
		if energy != nil && isFinitePos(energy.ElectricityUSD) {
			if isFinitePos(energy.KWhRateUSD) {
				res.USD = energy.ElectricityUSD * (referenceKWhRateUSD / energy.KWhRateUSD)
				res.Valid = true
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

// --- Judge report validation on read ---

func validateStoredJudgeForV22(b *runstore.RunBundle) (valid bool, score float64, model string) {
	if b == nil || b.Judge == nil {
		return false, 0, ""
	}
	jr := *b.Judge
	if rid := strings.TrimSpace(jr.RunID); rid != "" {
		if rid != b.Meta.ID && rid != runstore.PublicRunID(b.Meta) {
			return false, 0, ""
		}
	}
	if err := validateJudgeReport(jr, b.Meta); err != nil {
		return false, 0, ""
	}
	return true, jr.Overall, strings.TrimSpace(jr.JudgeModel)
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
	Completed    bool
	Evaluated    bool
	Passed       bool
	Gate         int
	Perf         int
	Craft        int
	CraftHigh    int
	Turing       int
	Human        int
	Speed        int
	Efficiency   int
	Orch         int
	Total        int
	TotalLow     int
	TotalHigh    int
	CraftQ       float64
	CraftQHigh   float64
	CraftSource  string
	Realtime     bool
	RTSource     string
	AvgFPS       float64
	JudgeValid   bool
	JudgeScore   float64
	JudgeModel   string
	WallValid    bool
	WallS        float64
	Cost         v22CostResolution
	TierVotes    int
	AvgTier      float64
	RealityVotes int
	FooledCount  int
	DistinctVot  int
}

func scoreSceneV22(b *runstore.RunBundle, votes *v22RunVotes) v22SceneResult {
	var res v22SceneResult
	if b == nil {
		return res
	}
	res.Completed = true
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

	// Missing eval or passed != true -> ALL SIX AXES = 0 (including human points!).
	if !b.Eval.Passed {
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
	jValid, jScore, jModel := validateStoredJudgeForV22(b)
	res.JudgeValid = jValid
	res.JudgeScore = jScore
	res.JudgeModel = jModel

	jVal := 0.0
	if jValid {
		jVal = clip01(jScore / 100.0)
	}
	n := 0
	sumH := 0.0
	if votes != nil {
		n = votes.TierCount
		sumH = votes.CraftHSum
	}
	qLow := (8.0*jVal + sumH) / (8.0 + float64(n))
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
		qHigh := (8.0*1.0 + sumH) / (8.0 + float64(n))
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
	res.TotalLow = res.Total
	res.TotalHigh = res.Gate + res.Perf + res.CraftHigh + res.Turing + res.Speed + res.Efficiency
	return res
}

// isBetterSceneRunV22 orders Suite 2.0 candidate attempts strictly by each candidate's own
// scored evidence: passed DESC, total DESC, then stable canonical run ID ASC (no raw FPS / recency tie-break).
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

// --- Verified batch suite_wall_s (RFC v2.2 Section 2.4) ---

type v22SuiteWallResult struct {
	Verified          bool
	SuiteWallS        float64
	ThroughputPerHour float64
	AmortizedS        float64
	Overlap           float64
}

func verifySuiteWallV22(selectedByTask map[string]*runstore.RunBundle) v22SuiteWallResult {
	if len(canonicalV1Scenes) != 5 {
		return v22SuiteWallResult{}
	}
	var commonSuiteID, commonSysKey, commonVer string
	var commonW float64
	var maxW, sumW float64

	for i, sm := range canonicalV1Scenes {
		b := selectedByTask[sm.ID]
		if b == nil || b.Meta.Orchestration == nil {
			return v22SuiteWallResult{}
		}
		if !isFinitePos(b.Meta.WallSeconds) {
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
		sk := b.Meta.SystemKey()
		sv := effectiveSuiteVersion(b.Meta.SuiteVersion)
		if sv != tasks.SuiteVersionV2 {
			return v22SuiteWallResult{}
		}
		if i == 0 {
			commonSuiteID = sid
			commonSysKey = sk
			commonVer = sv
			commonW = wBatch
		} else {
			if sid != commonSuiteID || sk != commonSysKey || sv != commonVer {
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
	}

	// Consistency checks: W >= max(w) and sum(w) <= 5*W up to duration rounding (0.5s/slot).
	// Do NOT require W <= sum(w) since start gaps exist.
	const singleSlotRoundingTol = 0.5
	if commonW+singleSlotRoundingTol < maxW {
		return v22SuiteWallResult{}
	}
	if sumW > 5.0*commonW+5.0*singleSlotRoundingTol {
		return v22SuiteWallResult{}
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

// isOpenWeightsConfig determines whether a configuration uses independently verified open weights.
// Local execution alone does NOT establish an open license!
func isOpenWeightsConfig(r LeaderboardRow) bool {
	if r.IsReality {
		return false
	}
	if r.Recipe != nil && strings.TrimSpace(r.Recipe.WeightsRepo) != "" {
		return true
	}
	m := strings.ToLower(strings.TrimSpace(r.Model))
	if r.Recipe != nil && strings.TrimSpace(r.Recipe.Model) != "" {
		m = strings.ToLower(strings.TrimSpace(r.Recipe.Model))
	}
	openMarkers := []string{
		"qwen", "llama", "deepseek", "mistral", "mixtral", "devstral", "ministral",
		"gemma", "phi-", "nemotron", "kimi", "glm-", "olmo", "starcoder",
		"codellama", "command-r", "gpt-oss", "yi-", "falcon", "internlm",
	}
	for _, tok := range openMarkers {
		if strings.Contains(m, tok) {
			return true
		}
	}
	return false
}

func makeCategoryWinner(r LeaderboardRow) OutlierCategoryWinner {
	recipeBadge := ""
	if r.Recipe != nil {
		recipeBadge = strings.TrimSpace(r.Recipe.Badge)
		if recipeBadge == "" {
			recipeBadge = strings.TrimSpace(r.Recipe.ID)
		}
	}
	return OutlierCategoryWinner{
		SystemKey:         r.SystemKey,
		Model:             r.Model,
		Effort:            r.Effort,
		Harness:           r.Harness,
		Provider:          r.Provider,
		RecipeBadge:       recipeBadge,
		LatestRunID:       r.LatestRunID,
		Score:             r.Score,
		ScoreCraft:        r.ScoreCraft,
		MeanCraftQ:        r.MeanCraftQ,
		AvgJudgeScore:     r.AvgJudgeScore,
		AvgWallS:          r.AvgWallS,
		MaxWallS:          r.MaxWallS,
		SuiteWallS:        r.SuiteWallS,
		ThroughputPerHour: r.ThroughputPerHour,
		AmortizedS:        r.AmortizedS,
		Overlap:           r.Overlap,
		TotalCostUSD:      r.TotalCostUSD,
		AvgCostUSD:        r.AvgCostUSD,
		TotalEnergyWh:     r.TotalEnergyWh,
		CostBasis:         r.CostBasis,
		IsLocal:           r.IsLocal,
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

// computeV22OutlierCategoriesAndBadges computes pinned Outlier Category winners and Cost-Craft
// Pareto frontier on the FULL configuration set BEFORE collapsing to best_per_model.
// It annotates matching rows in-place with Badges, BadgeScope, and ParetoFrontier, and returns
// the structured OutlierCategory list for the leaderboard response.
func computeV22OutlierCategoriesAndBadges(
	rows []LeaderboardRow,
	scoreMode string,
	boardProvisional bool,
) []OutlierCategory {
	// Collect indices of Suite 2.0 competitive (non-reality) rows
	var v2Idx []int
	for i := range rows {
		if rows[i].IsReality || rows[i].ScoringVersion != scoringVersionV22 {
			continue
		}
		rows[i].BadgeScope = v22BadgeScopeAllConfigs
		v2Idx = append(v2Idx, i)
	}
	if len(v2Idx) == 0 {
		return nil
	}

	// Helper: canonical full-pass check (5/5 for suite_index, or all active canonical scenes)
	hasFullCanonicalPasses := func(r LeaderboardRow) bool {
		if r.ScenesTotal <= 0 || r.ScenesPassed < r.ScenesTotal {
			return false
		}
		for _, sc := range r.SceneScores {
			if !isCanonicalSceneID(sc.ID) {
				return false
			}
		}
		if scoreMode == "suite_index" && r.ScenesTotal != 5 {
			return false
		}
		return true
	}
	hasCompleteVerifiedCost := func(r LeaderboardRow) bool {
		return hasFullCanonicalPasses(r) &&
			r.CostCoverage == fmt.Sprintf("%d/%d", r.ScenesTotal, r.ScenesTotal) &&
			isFinitePos(r.TotalCostUSD)
	}
	hasCompleteWall := func(r LeaderboardRow) bool {
		return hasFullCanonicalPasses(r) &&
			r.WallCoverage == fmt.Sprintf("%d/%d", r.ScenesTotal, r.ScenesTotal) &&
			isFinitePos(r.AvgWallS)
	}
	hasComparableVisual := func(r LeaderboardRow) bool {
		return hasFullCanonicalPasses(r) &&
			r.JudgeCount == r.ScenesTotal &&
			len(r.JudgeModels) == 1
	}

	categories := make([]OutlierCategory, 0, 12)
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
			ID:          id,
			Label:       label,
			Metric:      metric,
			Provisional: provisional,
			Scope:       v22BadgeScopeAllConfigs,
			Winners:     winners,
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
			ID:          id,
			Label:       label,
			Metric:      metric,
			QualityMin:  qualityMin,
			Provisional: provisional,
			Scope:       v22BadgeScopeAllConfigs,
			Winners:     winners,
		})
	}

	// 1. Overall (eligible: 5/5 passes + 5 valid comparable judgments + complete time & cost)
	addMaxIntCategory("overall", "Overall", "score", boardProvisional,
		func(r LeaderboardRow) bool { return r.Eligible },
		func(r LeaderboardRow) int { return r.Score },
	)

	// 2. Visual Craft (highest C only, excluding T, FPS, cost, time)
	addMaxIntCategory("visual_craft", "Visual Craft", "score_craft", boardProvisional,
		func(r LeaderboardRow) bool { return hasComparableVisual(r) },
		func(r LeaderboardRow) int { return r.ScoreCraft },
	)

	// 3. Value presets (cheapest verified 5-pass suite meeting min mean Craft quality 40, 55 [default], 75)
	// Plus Cost-Craft Pareto frontier (A dominates B iff cost_A <= cost_B && craft_A >= craft_B with >=1 strict)
	var valuePool []int
	for _, i := range v2Idx {
		if hasCompleteVerifiedCost(rows[i]) && hasComparableVisual(rows[i]) {
			valuePool = append(valuePool, i)
		}
	}
	paretoCount := 0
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
			paretoCount++
		}
	}
	for _, preset := range []struct {
		id     string
		label  string
		minQ   float64
	}{
		{"value_55", "Best Value (Craft ≥ 55)", 55.0},
		{"value_40", "Best Value (Craft ≥ 40)", 40.0},
		{"value_75", "Best Value (Craft ≥ 75)", 75.0},
	} {
		minQ := preset.minQ
		addMinFloatCategory(preset.id, preset.label, "total_cost_usd", minQ, boardProvisional,
			func(r LeaderboardRow) bool {
				return hasCompleteVerifiedCost(r) && hasComparableVisual(r) && r.MeanCraftQ+1e-9 >= minQ
			},
			func(r LeaderboardRow) float64 { return r.TotalCostUSD },
		)
		categories[len(categories)-1].ParetoCount = paretoCount
	}

	// 4. Lowest Spend (overall, electricity-only, and billed/hybrid — measured-only, not judge-provisional)
	addMinFloatCategory("lowest_spend", "Lowest Spend", "total_cost_usd", 0, false,
		func(r LeaderboardRow) bool { return hasCompleteVerifiedCost(r) },
		func(r LeaderboardRow) float64 { return r.TotalCostUSD },
	)
	addMinFloatCategory("lowest_spend_electricity", "Lowest Spend (Electricity)", "total_cost_usd", 0, false,
		func(r LeaderboardRow) bool { return hasCompleteVerifiedCost(r) && r.CostBasis == "electricity" },
		func(r LeaderboardRow) float64 { return r.TotalCostUSD },
	)
	addMinFloatCategory("lowest_spend_billed", "Lowest Spend (Billed / Hybrid)", "total_cost_usd", 0, false,
		func(r LeaderboardRow) bool {
			return hasCompleteVerifiedCost(r) && (r.CostBasis == "billed" || r.CostBasis == "hybrid" || r.CostBasis == "provisional_proxy")
		},
		func(r LeaderboardRow) float64 { return r.TotalCostUSD },
	)

	// 5. Fastest Scene (lowest mean per-scene coding wall) & Fastest Suite (lowest verified 5-scene coding wall)
	addMinFloatCategory("fastest_scene", "Fastest Scene", "avg_wall_s", 0, false,
		func(r LeaderboardRow) bool { return hasCompleteWall(r) },
		func(r LeaderboardRow) float64 { return r.AvgWallS },
	)
	addMinFloatCategory("fastest_suite", "Fastest Suite (Batch)", "suite_wall_s", 0, false,
		func(r LeaderboardRow) bool { return hasFullCanonicalPasses(r) && r.SuiteWallVerified && isFinitePos(r.SuiteWallS) },
		func(r LeaderboardRow) float64 { return r.SuiteWallS },
	)

	// 6. Best Local & Best Open Weights (independently verified categories; local != open license)
	addMaxIntCategory("best_local", "Best Local", "score", boardProvisional,
		func(r LeaderboardRow) bool { return r.Eligible && r.IsLocal },
		func(r LeaderboardRow) int { return r.Score },
	)
	addMaxIntCategory("best_open_weights", "Best Open Weights", "score", boardProvisional,
		func(r LeaderboardRow) bool { return r.Eligible && r.IsOpenWeights },
		func(r LeaderboardRow) int { return r.Score },
	)

	return categories
}
