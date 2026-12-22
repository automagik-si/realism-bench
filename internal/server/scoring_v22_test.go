package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/client"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

var canonicalV2Scenes = []string{
	"r-rain-window",
	"r-glass-counter",
	"r-wet-lot",
	"dusk-regatta",
	"last-call",
}

type v22FixtureOpts struct {
	Task             string
	SuiteVersion     string
	User             string
	Harness          string
	Model            string
	Effort           string
	IsLocal          bool
	EndpointLocality string
	WallS            float64
	Usage            *runstore.UsageInfo
	Energy           *runstore.EnergyInfo
	Orchestration    *runstore.OrchestrationInfo
	Recipe           *runstore.RecipeInfo
	Eval             *runstore.EvalReport // nil => pending evaluation
	Judge            *runstore.JudgeReport
	StartedAt        time.Time
	EndedAt          time.Time
}

func seedV22Run(t *testing.T, st *runstore.Store, opts v22FixtureOpts) string {
	t.Helper()
	if opts.SuiteVersion == "" {
		opts.SuiteVersion = "2.0"
	}
	if opts.User == "" {
		opts.User = "bench"
	}
	if opts.Harness == "" {
		opts.Harness = "harness-a"
	}
	now := opts.EndedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	start := opts.StartedAt
	if start.IsZero() {
		start = now.Add(-time.Duration(math.Max(1, opts.WallS)) * time.Second)
	}
	id, dir, err := st.NewRunDir(opts.Task, opts.Harness, opts.Model)
	if err != nil {
		t.Fatal(err)
	}
	meta := runstore.RunMeta{
		ID:               id,
		Task:             opts.Task,
		SuiteVersion:     opts.SuiteVersion,
		User:             opts.User,
		Harness:          opts.Harness,
		Model:            opts.Model,
		Effort:           opts.Effort,
		IsLocal:          opts.IsLocal,
		EndpointLocality: opts.EndpointLocality,
		StartedAt:        start,
		EndedAt:          now,
		WallSeconds:      opts.WallS,
		Usage:            opts.Usage,
		Energy:           opts.Energy,
		Orchestration:    opts.Orchestration,
		Recipe:           opts.Recipe,
	}
	if err := st.SaveMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	if opts.Eval != nil {
		ev := *opts.Eval
		ev.RunID = id
		ev.Task = opts.Task
		ev.SuiteVersion = opts.SuiteVersion
		if ev.EvaluatedAt.IsZero() {
			ev.EvaluatedAt = now
		}
		if err := st.SaveEval(dir, ev); err != nil {
			t.Fatal(err)
		}
	}
	if opts.Judge != nil {
		jr := *opts.Judge
		if jr.RunID == "" {
			jr.RunID = id
		}
		if jr.JudgedAt.IsZero() {
			jr.JudgedAt = now
		}
		if err := st.SaveJudge(dir, jr); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

type v22LBResp struct {
	ActiveSuite           string                         `json:"active_suite"`
	ScoringVersion        string                         `json:"scoring_version"`
	Provisional           bool                           `json:"provisional"`
	ProvisionalReason     string                         `json:"provisional_reason"`
	JudgeModels           []string                       `json:"judge_models"`
	BadgeScope            string                         `json:"badge_scope"`
	VoteCutoffAt          string                         `json:"vote_cutoff_at"`
	RealControlVotes      int                            `json:"real_control_votes"`
	Categories            []server.OutlierCategory       `json:"categories"`
	ParetoFrontierConfigs []server.OutlierCategoryWinner `json:"pareto_frontier_configs"`
	Rows                  []server.LeaderboardRow        `json:"rows"`
}

func fetchV22LB(t *testing.T, tsURL, query string) (v22LBResp, map[string]any) {
	t.Helper()
	resp, err := http.Get(tsURL + "/api/v1/leaderboard" + query + "&scoring=v2.2")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/leaderboard%s status = %d", query, resp.StatusCode)
	}
	var raw map[string]any
	var typed v22LBResp
	decBytes := func() []byte {
		var tmp json.RawMessage
		if err := json.NewDecoder(resp.Body).Decode(&tmp); err != nil {
			t.Fatal(err)
		}
		return tmp
	}()
	if err := json.Unmarshal(decBytes, &typed); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(decBytes, &raw); err != nil {
		t.Fatal(err)
	}
	return typed, raw
}

func boolPtr(b bool) *bool { return &b }

func TestRFCv22AdversarialArchetypesAndGuards(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	judgeModel := "third-party/evaluator-judge-v1"

	seedFullSuite := func(model string, j, wallS, usd, fps float64, rtCount int, softGL bool, suiteID string, suiteWallS float64, isLocal bool) []string {
		var ids []string
		var batchResults []runstore.SuiteBatchResult
		batchStart := now.Add(-time.Duration(math.Max(wallS, suiteWallS)+60) * time.Second)
		for i, sc := range canonicalV2Scenes {
			rt := i < rtCount
			var usage *runstore.UsageInfo
			if usd > 0 {
				usage = &runstore.UsageInfo{CostUSD: usd, CostSource: "harness", IsLocal: isLocal}
			}
			var orch *runstore.OrchestrationInfo
			if suiteID != "" {
				orch = &runstore.OrchestrationInfo{SuiteID: suiteID, SuiteWallSeconds: suiteWallS}
			}
			id := seedV22Run(t, st, v22FixtureOpts{
				Task:          sc,
				Model:         model,
				IsLocal:       isLocal,
				WallS:         wallS,
				StartedAt:     batchStart,
				EndedAt:       batchStart.Add(time.Duration(math.Max(1, wallS)) * time.Second),
				Usage:         usage,
				Orchestration: orch,
				Eval: &runstore.EvalReport{
					Passed:     true,
					SoftwareGL: softGL,
					AvgFPS:     fps,
					Realtime:   &rt,
				},
				Judge: &runstore.JudgeReport{
					JudgeModel: judgeModel,
					Overall:    j,
					Summary:    "archetype",
				},
			})
			ids = append(ids, id)
			batchResults = append(batchResults, runstore.SuiteBatchResult{
				Scene: sc, RunID: id, SuiteVersion: "2.0", Passed: true, WallS: wallS,
			})
		}
		if suiteID != "" && suiteWallS > 0 {
			if err := st.SaveSuiteBatch(runstore.SuiteBatchRecord{
				SuiteID:           suiteID,
				SuiteVersion:      "2.0",
				Harness:           "harness-a",
				Model:             model,
				Concurrency:       5,
				StartedAt:         batchStart,
				EndedAt:           batchStart.Add(time.Duration(suiteWallS) * time.Second),
				CodingWallSeconds: suiteWallS,
				TotalWallSeconds:  suiteWallS,
				Results:           batchResults,
			}); err != nil {
				t.Fatal(err)
			}
		}
		return ids
	}

	// 1. Adversarial Junk (J=18, max P=400, max T=400, max S=600, max E=800 -> 4,916)
	// vs Solid J=55 with ZERO bonuses (SoftwareGL P=0, 0 votes T=0, missing wall S=0, missing cost E=0 -> 5,010)
	junkIDs := seedFullSuite("archetype-junk", 18, 120, 0.0001, 800, 5, false, "", 0, false)
	// Give Junk 8/8 verified legacy binary "real" responses per scene so T=400 while Craft remains J=18 (C=1116)!
	// (Note: legacy binary votes affect T without moving Craft q from 0.18!)
	for idx, rid := range junkIDs {
		for v := 0; v < 8; v++ {
			if err := st.AppendRealityVote(runstore.RealityVote{
				ID:           fmt.Sprintf("junk-%s-%d", rid, v),
				SuiteVersion: "2.0",
				Task:         canonicalV2Scenes[idx],
				ClipID:       rid,
				Guess:        "real",
				RealismTier:  0,
				Voter:        fmt.Sprintf("person-%d", v),
				VoterTier:    runstore.VoterTierPublicPasskey,
				CreatedAt:    now.Add(-time.Duration(10-v) * time.Second),
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	seedFullSuite("archetype-j55-zero-bonus", 55, 0, 0, 0, 0, true, "", 0, false)

	// 2. Future local (J=58, $0.002, 900s -> 6,526) vs Cloud J=60 ($1, $2, $10 at 900s -> 6,218 / 6,170 / 6,058)
	seedFullSuite("archetype-future-local", 58, 900, 0.002, 60, 5, false, "", 0, true)
	seedFullSuite("archetype-cloud-1usd", 60, 900, 1.0, 60, 5, false, "", 0, false)
	seedFullSuite("archetype-cloud-2usd", 60, 900, 2.0, 60, 5, false, "", 0, false)
	seedFullSuite("archetype-cloud-10usd", 60, 900, 10.0, 60, 5, false, "", 0, false)

	// 3. Artist (J=92, $5, 2400s -> 7,931) vs Surgical (J=84, $0.14, 500s -> 7,939)
	seedFullSuite("archetype-artist", 92, 2400, 5.0, 60, 5, false, "", 0, false)
	seedFullSuite("archetype-surgical", 84, 500, 0.14, 190, 5, false, "", 0, false)

	// 4. Workhorse (J=42, $0.001, 1857s, batch W=2280s -> 5,464) vs Fast-Weak Baseline (J=26.5, $0.286, 744s, 4/5 RT -> 4,239)
	seedFullSuite("archetype-workhorse", 42, 1857, 0.001, 60, 5, false, "batch-workhorse-1", 2280, true)
	seedFullSuite("archetype-fast-weak", 26.5, 744, 0.286, 375.9, 4, false, "", 0, false)

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	lb, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
	if lb.ScoringVersion != "v2.2" {
		t.Fatalf("scoring_version = %q, want v2.2", lb.ScoringVersion)
	}
	byModel := map[string]server.LeaderboardRow{}
	for _, r := range lb.Rows {
		byModel[r.Model] = r
		// Exact row axis sum invariant on every single row
		sum := r.ScoreGate + r.ScorePerf + r.ScoreCraft + r.ScoreTuring + r.ScoreSpeed + r.ScoreEfficiency
		if r.Score != sum || r.ScoreHuman != r.ScoreCraft+r.ScoreTuring || r.ScoreOrch != 0 {
			t.Fatalf("%s axis invariant violated: total=%d sum=%d human=%d orch=%d", r.Model, r.Score, sum, r.ScoreHuman, r.ScoreOrch)
		}
	}

	// Check 1: Junk (4,916) NEVER beats J=55 zero-bonus (5,010)
	junk := byModel["archetype-junk"]
	j55 := byModel["archetype-j55-zero-bonus"]
	if junk.Score != 4916 || junk.ScoreGate != 1600 || junk.ScorePerf != 400 || junk.ScoreCraft != 1116 || junk.ScoreTuring != 400 || junk.ScoreSpeed != 600 || junk.ScoreEfficiency != 800 {
		t.Fatalf("Junk exact breakdown mismatch: %+v", junk)
	}
	if j55.Score != 5010 || j55.ScoreGate != 1600 || j55.ScorePerf != 0 || j55.ScoreCraft != 3410 || j55.ScoreTuring != 0 || j55.ScoreSpeed != 0 || j55.ScoreEfficiency != 0 {
		t.Fatalf("J=55 zero-bonus exact breakdown mismatch: %+v", j55)
	}
	if junk.Score >= j55.Score {
		t.Fatalf("Junk (%d) must NEVER beat J=55 zero-bonus (%d)", junk.Score, j55.Score)
	}
	// Junk must fail every Value preset (40, 55, 75)
	for _, badBadge := range []string{"value_40", "value_55", "value_75"} {
		if slices.Contains(junk.Badges, badBadge) {
			t.Fatalf("Junk (J=18) must not win %s, badges=%v", badBadge, junk.Badges)
		}
	}

	// Check 2: Future local (6,526) beats $1 (6,218), $2 (6,170), and $10 (6,058) J=60 cloud
	fl := byModel["archetype-future-local"]
	c1 := byModel["archetype-cloud-1usd"]
	c2 := byModel["archetype-cloud-2usd"]
	c10 := byModel["archetype-cloud-10usd"]
	if fl.Score != 6526 || fl.ScoreCraft != 3596 || fl.ScoreSpeed != 338 || fl.ScoreEfficiency != 592 {
		t.Fatalf("Future local exact breakdown mismatch: %+v", fl)
	}
	if c1.Score != 6218 || c2.Score != 6170 || c10.Score != 6058 {
		t.Fatalf("Cloud J=60 scores = (%d, %d, %d), want (6218, 6170, 6058)", c1.Score, c2.Score, c10.Score)
	}
	if !(fl.Score > c1.Score && fl.Score > c2.Score && fl.Score > c10.Score) {
		t.Fatalf("Future local (%d) must beat cloud ($1=%d, $2=%d, $10=%d)", fl.Score, c1.Score, c2.Score, c10.Score)
	}

	// Check 3: Artist (7,931, Craft 5,704) vs Surgical (7,939, Craft 5,208)
	artist := byModel["archetype-artist"]
	surgical := byModel["archetype-surgical"]
	if artist.Score != 7931 || artist.ScoreCraft != 5704 || artist.ScoreSpeed != 179 || artist.ScoreEfficiency != 48 {
		t.Fatalf("Artist exact breakdown mismatch: %+v", artist)
	}
	if surgical.Score != 7939 || surgical.ScoreCraft != 5208 || surgical.ScoreSpeed != 434 || surgical.ScoreEfficiency != 297 {
		t.Fatalf("Surgical exact breakdown mismatch: %+v", surgical)
	}
	if !slices.Contains(artist.Badges, "visual_craft") {
		t.Fatalf("Artist must win visual_craft badge, got %v", artist.Badges)
	}
	if !slices.Contains(surgical.Badges, "value_75") {
		t.Fatalf("Surgical must win value_75 badge, got %v", surgical.Badges)
	}

	// Check 4: Workhorse (5,464 + verified batch throughput 7.89/hr) beats Fast-Weak (4,239)
	wh := byModel["archetype-workhorse"]
	fw := byModel["archetype-fast-weak"]
	if wh.Score != 5464 || wh.ScoreCraft != 2604 || wh.ScoreSpeed != 220 || wh.ScoreEfficiency != 640 {
		t.Fatalf("Workhorse exact breakdown mismatch: %+v", wh)
	}
	if !wh.SuiteWallVerified || wh.ThroughputPerHour != 7.89 || wh.AmortizedS != 456 || !slices.Contains(wh.Badges, "fastest_suite") {
		t.Fatalf("Workhorse verified batch metrics mismatch: verified=%v tput=%.2f amort=%.1f badges=%v",
			wh.SuiteWallVerified, wh.ThroughputPerHour, wh.AmortizedS, wh.Badges)
	}
	if fw.Score != 4239 || fw.ScorePerf != 380 || fw.ScoreCraft != 1643 || fw.ScoreSpeed != 369 || fw.ScoreEfficiency != 247 {
		t.Fatalf("Fast-weak baseline exact breakdown mismatch: %+v", fw)
	}
	if wh.Score-fw.Score != 1225 {
		t.Fatalf("Workhorse - FastWeak = %d, want 1225", wh.Score-fw.Score)
	}
}

func TestRFCv22OrthogonalityAndPermutationInvariance(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	judge := &runstore.JudgeReport{JudgeModel: "third-party/neutral-judge", Overall: 70.0}
	rt := true

	// Baseline
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", User: "u1", Harness: "h1", Model: "alpha/model-one", Effort: "low",
		WallS: 1000, Usage: &runstore.UsageInfo{CostUSD: 0.50, CostSource: "harness"},
		Orchestration: &runstore.OrchestrationInfo{SubagentsSpawned: 1, MaxParallelSubagents: 1, ModularFilesCreated: 1, EffectiveTokPerSec: 20},
		Eval:          &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge:         judge,
	})
	// Identical outcomes, completely permuted metadata (user, harness, model, effort, orch, tok/s, 800 FPS > 60)
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", User: "u2", Harness: "h2", Model: "omega/model-two", Effort: "xhigh",
		WallS: 1000, Usage: &runstore.UsageInfo{CostUSD: 0.50, CostSource: "harness"},
		Orchestration: &runstore.OrchestrationInfo{SubagentsSpawned: 12, MaxParallelSubagents: 8, ModularFilesCreated: 40, EffectiveTokPerSec: 999},
		Eval:          &runstore.EvalReport{Passed: true, AvgFPS: 800, Realtime: &rt},
		Judge:         judge,
	})
	// Improved speed & cost ONLY -> Craft MUST NOT change!
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", User: "u1", Harness: "h1", Model: "alpha/faster-cheaper",
		WallS: 180, Usage: &runstore.UsageInfo{CostUSD: 0.0001, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge: judge,
	})
	// Changed J (70 -> 15 and 70 -> 95) ONLY -> Speed and Cost MUST NOT change!
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", User: "u1", Harness: "h1", Model: "alpha/low-j",
		WallS: 1000, Usage: &runstore.UsageInfo{CostUSD: 0.50, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge: &runstore.JudgeReport{JudgeModel: "third-party/neutral-judge", Overall: 15.0},
	})
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", User: "u1", Harness: "h1", Model: "alpha/high-j",
		WallS: 1000, Usage: &runstore.UsageInfo{CostUSD: 0.50, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge: &runstore.JudgeReport{JudgeModel: "third-party/neutral-judge", Overall: 95.0},
	})

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	lbBefore, _ := fetchV22LB(t, ts.URL, "?suite=2.0&task=r-rain-window")
	byModelBefore := map[string]server.LeaderboardRow{}
	for _, r := range lbBefore.Rows {
		byModelBefore[r.Model] = r
	}

	base := byModelBefore["alpha/model-one"]
	perm := byModelBefore["omega/model-two"]
	fastCheap := byModelBefore["alpha/faster-cheaper"]
	lowJ := byModelBefore["alpha/low-j"]
	highJ := byModelBefore["alpha/high-j"]

	// Identity / metadata permutation invariance
	if base.Score != perm.Score || base.ScoreGate != perm.ScoreGate || base.ScorePerf != perm.ScorePerf ||
		base.ScoreCraft != perm.ScoreCraft || base.ScoreTuring != perm.ScoreTuring ||
		base.ScoreSpeed != perm.ScoreSpeed || base.ScoreEfficiency != perm.ScoreEfficiency {
		t.Fatalf("metadata permutation changed scores: base=%+v perm=%+v", base, perm)
	}
	// Orthogonality: improving speed/cost never changes Craft
	if fastCheap.ScoreCraft != base.ScoreCraft {
		t.Fatalf("improving speed/cost changed Craft: %d -> %d", base.ScoreCraft, fastCheap.ScoreCraft)
	}
	// Orthogonality: changing J never changes Speed or Cost
	if lowJ.ScoreSpeed != base.ScoreSpeed || highJ.ScoreSpeed != base.ScoreSpeed ||
		lowJ.ScoreEfficiency != base.ScoreEfficiency || highJ.ScoreEfficiency != base.ScoreEfficiency {
		t.Fatalf("changing J altered speed/cost: base=(%d,%d) lowJ=(%d,%d) highJ=(%d,%d)",
			base.ScoreSpeed, base.ScoreEfficiency, lowJ.ScoreSpeed, lowJ.ScoreEfficiency, highJ.ScoreSpeed, highJ.ScoreEfficiency)
	}

	// Adding an extreme competitor MUST NEVER rescale any existing frozen score
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", User: "u9", Harness: "h9", Model: "extreme/competitor",
		WallS: 1, Usage: &runstore.UsageInfo{CostUSD: 0.000001, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 1200, Realtime: &rt},
		Judge: &runstore.JudgeReport{JudgeModel: "third-party/neutral-judge", Overall: 100.0},
	})
	lbAfter, _ := fetchV22LB(t, ts.URL, "?suite=2.0&task=r-rain-window")
	for _, r := range lbAfter.Rows {
		if prev, ok := byModelBefore[r.Model]; ok {
			if r.Score != prev.Score || r.ScoreCraft != prev.ScoreCraft || r.ScoreSpeed != prev.ScoreSpeed || r.ScoreEfficiency != prev.ScoreEfficiency {
				t.Fatalf("adding competitor rescaled %s: before=%d after=%d", r.Model, prev.Score, r.Score)
			}
		}
	}
}

func TestRFCv22GenuineZeroVsMissingJudgeAndBoundsAndFailedPending(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true
	judgeModel := "third-party/neutral-judge"

	// 1. Genuine J=0 (counts as judged!)
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "genuine-zero-j", WallS: 180,
		Usage: &runstore.UsageInfo{CostUSD: 0.0001, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge: &runstore.JudgeReport{JudgeModel: judgeModel, Overall: 0.0, Summary: "genuine zero"},
	})
	// 2. Missing judge, 0 votes (pending, score_low < score_high by 6200)
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "missing-judge-no-votes", WallS: 180,
		Usage: &runstore.UsageInfo{CostUSD: 0.0001, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
	})
	// 3. Missing judge + 1 tier-4 vote (human_lower_bound: q_low=1/9, q_high=9/9=1.0)
	hlbID := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "missing-judge-with-human", WallS: 180,
		Usage: &runstore.UsageInfo{CostUSD: 0.0001, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
	})
	_ = st.AppendRealityVote(runstore.RealityVote{
		ID: "hlb-v1", SuiteVersion: "2.0", Task: "r-rain-window", ClipID: hlbID,
		RealismTier: 4, Guess: "ai", Voter: "p1", VoterTier: runstore.VoterTierPublicPasskey, CreatedAt: now,
	})
	// 4. Failed-but-rendered scene with high FPS, RT=true, J=95, and verified tier-5 human vote -> ALL SIX AXES = 0!
	failID := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "failed-rendered", WallS: 180,
		Usage: &runstore.UsageInfo{CostUSD: 0.0001, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: false, FailureReason: "zero-asset violation", AvgFPS: 240, Realtime: &rt},
		Judge: &runstore.JudgeReport{JudgeModel: judgeModel, Overall: 95.0},
	})
	_ = st.AppendRealityVote(runstore.RealityVote{
		ID: "fail-v1", SuiteVersion: "2.0", Task: "r-rain-window", ClipID: failID,
		RealismTier: 5, Guess: "real", Voter: "p2", VoterTier: runstore.VoterTierPublicPasskey, CreatedAt: now,
	})
	// 5. Pending (unevaluated) scene -> ALL SIX AXES = 0, evaluated=false, craft_source=pending
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "pending-eval", WallS: 180,
		Usage: &runstore.UsageInfo{CostUSD: 0.0001, CostSource: "harness"},
		Eval:  nil,
	})

	// 6. Partial suite (3 judged + 2 missing, matching audit bounds 5,864..8,344)
	partialGrades := []float64{80.0, 89.4, 83.4}
	for i, sc := range canonicalV2Scenes {
		var jr *runstore.JudgeReport
		if i < len(partialGrades) {
			jr = &runstore.JudgeReport{JudgeModel: judgeModel, Overall: partialGrades[i]}
		}
		seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "partial-suite-bounds", WallS: 513,
			Usage: &runstore.UsageInfo{CostUSD: 0.135, CostSource: "harness"},
			Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 189.7, Realtime: &rt},
			Judge: jr,
		})
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	lb1, raw1 := fetchV22LB(t, ts.URL, "?suite=2.0&task=r-rain-window")
	byModel := map[string]server.LeaderboardRow{}
	for _, r := range lb1.Rows {
		byModel[r.Model] = r
	}

	// Verify zero-valued score axes are ALWAYS present in JSON (no omitempty!)
	rawRows := raw1["rows"].([]any)
	for _, rr := range rawRows {
		m := rr.(map[string]any)
		for _, key := range []string{"score_gate", "score_perf", "score_craft", "score_turing", "score_speed", "score_efficiency", "score_orch", "score_human"} {
			if _, ok := m[key]; !ok {
				t.Fatalf("row %v missing zero-preserving JSON axis key %q", m["model"], key)
			}
		}
	}

	gz := byModel["genuine-zero-j"]
	if gz.JudgeCount != 1 || gz.CraftSource != "judge" || gz.ScoreCraft != 0 || gz.ScoreLow != gz.Score || gz.ScoreHigh != gz.Score || gz.Eligible || gz.Competitive || gz.Rank != 0 {
		t.Fatalf("genuine J=0 on single-task view must count as judged with tight bounds, and stay preview (eligible=false competitive=false rank=0): %+v", gz)
	}
	mj := byModel["missing-judge-no-votes"]
	if mj.JudgeCount != 0 || mj.CraftSource != "pending" || mj.ScoreCraft != 0 || mj.ScoreLow != 3400 || mj.ScoreHigh != 9600 || mj.Eligible {
		t.Fatalf("missing judge must be pending with bounds 3400..9600 and ineligible: %+v", mj)
	}
	hlb := byModel["missing-judge-with-human"]
	// q_low = 1/9 -> C = R(6200/9) = 689; q_high = 9/9 = 1 -> C_high = 6200
	if hlb.CraftSource != "human_lower_bound" || hlb.ScoreCraft != 689 || hlb.ScoreLow != 4089 || hlb.ScoreHigh != 9600 {
		t.Fatalf("missing judge + 1 tier-4 vote mismatch: %+v", hlb)
	}
	fr := byModel["failed-rendered"]
	if fr.Score != 0 || fr.ScoreGate != 0 || fr.ScorePerf != 0 || fr.ScoreCraft != 0 || fr.ScoreTuring != 0 || fr.ScoreSpeed != 0 || fr.ScoreEfficiency != 0 || fr.ScoreHuman != 0 {
		t.Fatalf("failed-but-rendered scene must get 6 zeros (including human): %+v", fr)
	}
	if len(fr.SceneScores) != 1 || !fr.SceneScores[0].Evaluated || fr.SceneScores[0].Passed {
		t.Fatalf("failed scene metadata must distinguish evaluated=true passed=false: %+v", fr.SceneScores)
	}
	pe := byModel["pending-eval"]
	if pe.Score != 0 || len(pe.SceneScores) != 1 || pe.SceneScores[0].Evaluated || pe.SceneScores[0].CraftSource != "pending" || !slices.Contains(pe.ExclusionReasons, "pending_eval") {
		t.Fatalf("pending eval scene must stay distinct from failed: %+v", pe)
	}

	// Suite-level heterogeneous craft_source ("mixed") and exact bounds 5,864..8,344
	lbSuite, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
	var ps server.LeaderboardRow
	for _, r := range lbSuite.Rows {
		if r.Model == "partial-suite-bounds" {
			ps = r
		}
	}
	if ps.Score != 5864 || ps.ScoreLow != 5864 || ps.ScoreHigh != 8344 || ps.CraftSource != "mixed" || ps.JudgeCount != 3 || ps.JudgeStatus != "partial" {
		t.Fatalf("partial suite bounds/mixed source mismatch: score=%d low=%d high=%d src=%q jcnt=%d jst=%q",
			ps.Score, ps.ScoreLow, ps.ScoreHigh, ps.CraftSource, ps.JudgeCount, ps.JudgeStatus)
	}
}

func TestRFCv22RealtimeTrustExplicitFalseVsLegacyNilAndLogClampsAndTariff(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	judge := &runstore.JudgeReport{JudgeModel: "third-party/neutral-judge", Overall: 50.0}

	// 1. Explicit realtime=false with smooth p95=17, p99=31 -> MUST NOT override! P=300, rt_source="evaluator"
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "explicit-rt-false", WallS: 180,
		Usage: &runstore.UsageInfo{CostUSD: 0.0001, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 100, P95FrameMs: 17, P99FrameMs: 31, Realtime: boolPtr(false)},
		Judge: judge,
	})
	// 2. Legacy nil RT with qualifying smooth metrics (FPS=30, p95=50, p99=83.3) -> inferred RT=true! P=150+100=250, rt_source="inferred"
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "legacy-nil-rt-ok", WallS: 10, // clamp below 180s -> S=600
		Usage: &runstore.UsageInfo{CostUSD: 0.00001, CostSource: "harness"}, // clamp below $0.0001 -> E=800
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 30, P95FrameMs: 50.0, P99FrameMs: 83.3, Realtime: nil},
		Judge: judge,
	})
	// 3. Legacy nil RT failing p99 > 83.3 or p95 > p99 -> inferred RT=false, P=300
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "legacy-nil-rt-bad", WallS: 20000, // clamp above 7200s -> S=0
		Usage: &runstore.UsageInfo{CostUSD: 25.0, CostSource: "harness"}, // clamp above $10 -> E=0
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, P95FrameMs: 40.0, P99FrameMs: 83.4, Realtime: nil},
		Judge: judge,
	})
	// 4. Tariff normalization: electricity bill with measured Wh=20 and stored $0.006 @ $0.30/kWh -> MUST use Wh*0.15/1000 = $0.003!
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "elec-wh-first", IsLocal: true, WallS: 7200, // exact upper clamp -> S=0
		Usage:  &runstore.UsageInfo{CostUSD: 0.006, CostSource: "electricity", IsLocal: true},
		Energy: &runstore.EnergyInfo{EnergyWh: 20.0, KWhRateUSD: 0.30, ElectricityUSD: 0.006},
		Eval:   &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: boolPtr(true)},
		Judge:  judge,
	})
	// 5. Tariff normalization: electricity bill with Wh absent, stored $0.006 @ known $0.30/kWh -> normalized $0.003!
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "elec-tariff-norm", IsLocal: true, WallS: 180,
		Usage:  &runstore.UsageInfo{CostUSD: 0.006, CostSource: "electricity", IsLocal: true},
		Energy: &runstore.EnergyInfo{EnergyWh: 0, KWhRateUSD: 0.30, ElectricityUSD: 0.006},
		Eval:   &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: boolPtr(true)},
		Judge:  judge,
	})
	// 6. Electricity bill with Wh absent & tariff unknown -> unverified, E=0!
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "elec-unverified", IsLocal: true, WallS: 180,
		Usage:  &runstore.UsageInfo{CostUSD: 0.006, CostSource: "electricity", IsLocal: true},
		Energy: &runstore.EnergyInfo{EnergyWh: 0, KWhRateUSD: 0, ElectricityUSD: 0.006},
		Eval:   &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: boolPtr(true)},
		Judge:  judge,
	})
	// 7. Remote/cloud API run lacking bill, even with client EnergyWh=20 -> NEVER substitute client Wh! E=0, missing, IsLocal=false
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "remote-missing-bill-client-wh", EndpointLocality: "remote", WallS: 180,
		Energy: &runstore.EnergyInfo{EnergyWh: 20.0, Source: "rapl"},
		Eval:   &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: boolPtr(true)},
		Judge:  judge,
	})

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	lb, _ := fetchV22LB(t, ts.URL, "?suite=2.0&task=r-rain-window")
	byModel := map[string]server.LeaderboardRow{}
	for _, r := range lb.Rows {
		byModel[r.Model] = r
	}

	if r := byModel["explicit-rt-false"]; r.ScorePerf != 300 || r.IsRealtime || r.RTSource != "evaluator" {
		t.Fatalf("explicit realtime=false was overridden: perf=%d rt=%v src=%q", r.ScorePerf, r.IsRealtime, r.RTSource)
	}
	if r := byModel["legacy-nil-rt-ok"]; r.ScorePerf != 250 || !r.IsRealtime || r.RTSource != "inferred" || r.ScoreSpeed != 600 || r.ScoreEfficiency != 800 {
		t.Fatalf("legacy nil RT + lower clamps mismatch: %+v", r)
	}
	if r := byModel["legacy-nil-rt-bad"]; r.ScorePerf != 300 || r.IsRealtime || r.RTSource != "inferred" || r.ScoreSpeed != 0 || r.ScoreEfficiency != 0 {
		t.Fatalf("legacy nil RT fail + upper clamps mismatch: %+v", r)
	}
	// $0.003 -> E = R(800 * ln(10/0.003)/ln(100000)) = R(563.658) = 564
	if r := byModel["elec-wh-first"]; r.ScoreEfficiency != 564 || r.AvgCostUSD != 0.003 || r.CostBasis != "electricity" || r.ScoreSpeed != 0 {
		t.Fatalf("elec Wh-first normalization mismatch: eff=%d usd=%v basis=%q speed=%d", r.ScoreEfficiency, r.AvgCostUSD, r.CostBasis, r.ScoreSpeed)
	}
	if r := byModel["elec-tariff-norm"]; r.ScoreEfficiency != 564 || r.AvgCostUSD != 0.003 || r.CostBasis != "electricity" {
		t.Fatalf("elec tariff normalization mismatch: eff=%d usd=%v basis=%q", r.ScoreEfficiency, r.AvgCostUSD, r.CostBasis)
	}
	if r := byModel["elec-unverified"]; r.ScoreEfficiency != 0 || r.CostBasis != "unverified" || r.Eligible {
		t.Fatalf("elec without Wh or tariff must be unverified E=0: %+v", r)
	}
	if r := byModel["remote-missing-bill-client-wh"]; r.ScoreEfficiency != 0 || r.CostBasis != "missing" || r.IsLocal || r.Eligible {
		t.Fatalf("remote run must never substitute client Wh for missing API bill: eff=%d basis=%q local=%v eligible=%v",
			r.ScoreEfficiency, r.CostBasis, r.IsLocal, r.Eligible)
	}
}

func TestRFCv22DeduplicatedRealityVotesArenaIsolationAndDetailParity(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true

	runA := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "model-reality-votes", WallS: 513,
		Usage: &runstore.UsageInfo{CostUSD: 0.135, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge: &runstore.JudgeReport{JudgeModel: "third-party/neutral-judge", Overall: 84.3},
	})
	// Second attempt for SAME system & scene (lower judge, higher FPS): must NOT receive votes from runA!
	_ = seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "model-reality-votes", WallS: 513,
		Usage: &runstore.UsageInfo{CostUSD: 0.135, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 400, Realtime: &rt},
		Judge: &runstore.JudgeReport{JudgeModel: "third-party/neutral-judge", Overall: 50.0},
	})
	runB := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "model-arena-only", WallS: 513,
		Usage: &runstore.UsageInfo{CostUSD: 0.135, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge: &runstore.JudgeReport{JudgeModel: "third-party/neutral-judge", Overall: 84.3},
	})

	// Person "alice" votes TWICE on runA across different segments:
	// First (earlier timestamp): tier=5; Second (later timestamp): tier=1. ONLY first must count!
	_ = st.AppendRealityVote(runstore.RealityVote{
		ID: "rv-late", SuiteVersion: "2.0", Task: "r-rain-window", Segment: "seg1", ClipID: runA,
		RealismTier: 1, Guess: "ai", Voter: "alice", VoterTier: runstore.VoterTierPublicPasskey, CreatedAt: now.Add(10 * time.Second),
	})
	_ = st.AppendRealityVote(runstore.RealityVote{
		ID: "rv-first", SuiteVersion: "2.0", Task: "r-rain-window", Segment: "seg0", ClipID: runA,
		RealismTier: 5, Guess: "real", Voter: "alice", VoterTier: runstore.VoterTierPublicPasskey, CreatedAt: now,
	})
	// Unverified vote on runA must be excluded!
	_ = st.AppendRealityVote(runstore.RealityVote{
		ID: "rv-unverified", SuiteVersion: "2.0", Task: "r-rain-window", ClipID: runA,
		RealismTier: 1, Guess: "ai", Voter: "bot", VoterTier: runstore.VoterTierUnverified, CreatedAt: now,
	})
	// Real reference clip Reality vote must be excluded from AI Craft/Turing!
	rtDir := filepath.Join(st.RealTakesDir(), "real-1")
	_ = os.MkdirAll(rtDir, 0o755)
	rtJSON, _ := json.Marshal(runstore.RealTake{ID: "real-1", SuiteVersion: "2.0", Task: "r-rain-window", VideoFile: "v.mp4", AddedAt: now})
	_ = os.WriteFile(filepath.Join(rtDir, "take.json"), rtJSON, 0o644)
	_ = st.AppendRealityVote(runstore.RealityVote{
		ID: "rv-real-ref", SuiteVersion: "2.0", Task: "r-rain-window", ClipID: "real-1", IsReal: true,
		RealismTier: 5, Guess: "real", Voter: "alice", VoterTier: runstore.VoterTierPublicPasskey, CreatedAt: now,
	})

	// Arena-only votes on runB (including FooledB=true!) must NEVER change C or T or fooling_total!
	for i := 0; i < 6; i++ {
		_ = st.AppendVote(runstore.VoteRecord{
			ID: fmt.Sprintf("av-%d", i), SuiteVersion: "2.0", Task: "r-rain-window",
			RunA: runA, RunB: runB, Outcome: "B", FooledA: false, FooledB: true,
			Voter: fmt.Sprintf("voter-%d", i), VoterTier: runstore.VoterTierPublicPasskey, CreatedAt: now,
		})
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	lb, _ := fetchV22LB(t, ts.URL, "?suite=2.0&task=r-rain-window")
	byModel := map[string]server.LeaderboardRow{}
	for _, r := range lb.Rows {
		byModel[r.Model] = r
	}

	// Audit exact example: J=84.3 + 1 verified tier-5 -> C = 5335, T = 89!
	rowA := byModel["model-reality-votes"]
	if rowA.ScoreCraft != 5335 || rowA.ScoreTuring != 89 || rowA.CraftSource != "blended" ||
		rowA.TierVotes != 1 || rowA.RealityVotes != 1 || rowA.FooledCount != 1 || rowA.DistinctVoters != 1 {
		t.Fatalf("deduplicated Reality vote scoring mismatch for runA: %+v", rowA)
	}
	// Arena-only runB: cold J=84.3 -> C = R(6200*0.843) = 5227, T = 0, FoolingTotal = 0!
	rowB := byModel["model-arena-only"]
	if rowB.ScoreCraft != 5227 || rowB.ScoreTuring != 0 || rowB.CraftSource != "judge" || rowB.FoolingTotal != 0 || rowB.Votes != 6 {
		t.Fatalf("Arena-only votes must not alter Craft/Turing/FoolingTotal: %+v", rowB)
	}

	// HTTP detail MUST match selected leaderboard scene identically & preserve short aliases
	for _, tc := range []struct {
		id  string
		row server.LeaderboardRow
	}{
		{runA, rowA},
		{runB, rowB},
	} {
		resp, err := http.Get(ts.URL + "/api/v1/runs/" + tc.id + "?scoring=v2.2")
		if err != nil {
			t.Fatal(err)
		}
		var det struct {
			Score map[string]any `json:"score"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&det); err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		checkInt := func(k string, want int) {
			t.Helper()
			v, ok := det.Score[k]
			if !ok {
				t.Fatalf("detail(%s) missing key %q", tc.id, k)
			}
			if int(v.(float64)) != want {
				t.Fatalf("detail(%s)[%q] = %v, want %d", tc.id, k, v, want)
			}
		}
		checkInt("total", tc.row.Score)
		checkInt("gate", tc.row.ScoreGate)
		checkInt("perf", tc.row.ScorePerf)
		checkInt("craft", tc.row.ScoreCraft)
		checkInt("turing", tc.row.ScoreTuring)
		checkInt("human", tc.row.ScoreHuman)
		checkInt("speed", tc.row.ScoreSpeed)
		checkInt("efficiency", tc.row.ScoreEfficiency)
		checkInt("orch", 0)
		checkInt("score_gate", tc.row.ScoreGate)
		checkInt("score_perf", tc.row.ScorePerf)
		checkInt("score_craft", tc.row.ScoreCraft)
		checkInt("score_turing", tc.row.ScoreTuring)
		checkInt("score_speed", tc.row.ScoreSpeed)
		checkInt("score_efficiency", tc.row.ScoreEfficiency)
		checkInt("score_orch", 0)
		if det.Score["scoring_version"] != "v2.2" || det.Score["craft_source"] != tc.row.CraftSource {
			t.Fatalf("detail(%s) metadata mismatch: %+v", tc.id, det.Score)
		}
	}

	// Verify 8 tier-4 vs 8 tier-5 give identical C=5713, while T=0 vs T=400!
	runC := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "model-eight-tier4", WallS: 513,
		Usage: &runstore.UsageInfo{CostUSD: 0.135, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge: &runstore.JudgeReport{JudgeModel: "third-party/neutral-judge", Overall: 84.3},
	})
	runD := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "model-eight-tier5", WallS: 513,
		Usage: &runstore.UsageInfo{CostUSD: 0.135, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge: &runstore.JudgeReport{JudgeModel: "third-party/neutral-judge", Overall: 84.3},
	})
	for i := 0; i < 8; i++ {
		_ = st.AppendRealityVote(runstore.RealityVote{
			ID: fmt.Sprintf("t4-%d", i), SuiteVersion: "2.0", Task: "r-rain-window", ClipID: runC,
			RealismTier: 4, Guess: "ai", Voter: fmt.Sprintf("u4-%d", i), VoterTier: runstore.VoterTierPublicPasskey, CreatedAt: now,
		})
		_ = st.AppendRealityVote(runstore.RealityVote{
			ID: fmt.Sprintf("t5-%d", i), SuiteVersion: "2.0", Task: "r-rain-window", ClipID: runD,
			RealismTier: 5, Guess: "real", Voter: fmt.Sprintf("u5-%d", i), VoterTier: runstore.VoterTierPublicPasskey, CreatedAt: now,
		})
	}
	lb2, _ := fetchV22LB(t, ts.URL, "?suite=2.0&task=r-rain-window")
	byModel2 := map[string]server.LeaderboardRow{}
	for _, r := range lb2.Rows {
		byModel2[r.Model] = r
	}
	if byModel2["model-eight-tier4"].ScoreCraft != 5713 || byModel2["model-eight-tier4"].ScoreTuring != 0 {
		t.Fatalf("8 tier-4 votes: want C=5713 T=0, got %+v", byModel2["model-eight-tier4"])
	}
	if byModel2["model-eight-tier5"].ScoreCraft != 5713 || byModel2["model-eight-tier5"].ScoreTuring != 400 {
		t.Fatalf("8 tier-5 votes: want C=5713 T=400, got %+v", byModel2["model-eight-tier5"])
	}
}

func TestRFCv22DisjointJudgesProvisionalSuiteWallTieSplitAndPreCollapseBadges(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true

	seedConfig := func(model, harness, judgeModel string, j, wallS, usd float64, isLocal bool, recipe *runstore.RecipeInfo, suiteID string, suiteWallS float64, extraCustom bool) {
		batchStart := time.Now().UTC().Add(-time.Duration(math.Max(wallS, suiteWallS)+60) * time.Second)
		var batchResults []runstore.SuiteBatchResult
		for _, sc := range canonicalV2Scenes {
			var orch *runstore.OrchestrationInfo
			if suiteID != "" {
				orch = &runstore.OrchestrationInfo{SuiteID: suiteID, SuiteWallSeconds: suiteWallS}
			}
			id := seedV22Run(t, st, v22FixtureOpts{
				Task: sc, Model: model, Harness: harness, IsLocal: isLocal, WallS: wallS,
				StartedAt:     batchStart,
				EndedAt:       batchStart.Add(time.Duration(math.Max(1, wallS)) * time.Second),
				Usage:         &runstore.UsageInfo{CostUSD: usd, CostSource: "harness", IsLocal: isLocal},
				Orchestration: orch,
				Recipe:        recipe,
				Eval:          &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
				Judge:         &runstore.JudgeReport{JudgeModel: judgeModel, Overall: j},
			})
			batchResults = append(batchResults, runstore.SuiteBatchResult{
				Scene: sc, RunID: id, SuiteVersion: "2.0", Passed: true, WallS: wallS,
			})
		}
		if suiteID != "" && suiteWallS > 0 {
			if err := st.SaveSuiteBatch(runstore.SuiteBatchRecord{
				SuiteID:           suiteID,
				SuiteVersion:      "2.0",
				Harness:           harness,
				Model:             model,
				Concurrency:       5,
				StartedAt:         batchStart,
				EndedAt:           batchStart.Add(time.Duration(suiteWallS) * time.Second),
				CodingWallSeconds: suiteWallS,
				TotalWallSeconds:  suiteWallS,
				Results:           batchResults,
			}); err != nil {
				t.Fatal(err)
			}
		}
		if extraCustom {
			// Custom task must NEVER inflate canonical 5-slot totals!
			seedV22Run(t, st, v22FixtureOpts{
				Task: "custom-bonus-scene", Model: model, Harness: harness, IsLocal: isLocal, WallS: 10,
				Usage: &runstore.UsageInfo{CostUSD: 0.0001, CostSource: "harness", IsLocal: isLocal},
				Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 120, Realtime: &rt},
				Judge: &runstore.JudgeReport{JudgeModel: judgeModel, Overall: 100},
			})
		}
	}

	// Config A1 & A2 share the same canonical model ("openai/shared-alpha") so best_per_model=1 collapses A2!
	// A1 is higher-index expensive cloud; A2 is cheaper local open-weights that wins lowest_spend & value_55!
	seedConfig("openai/shared-alpha", "h-cloud", "judge/panel-one", 80, 500, 1.00, false,
		&runstore.RecipeInfo{ID: "stack-cloud", Badge: "Cloud", Model: "openai/shared-alpha"}, "batch-valid", 600, true)
	seedConfig("openai/shared-alpha", "h-local", "judge/panel-one", 60, 1000, 0.001, true,
		&runstore.RecipeInfo{ID: "stack-local", Badge: "Local", Model: "openai/shared-alpha", WeightsRepo: "org/shared-alpha", WeightsLicense: "Apache-2.0"}, "batch-local", 1200, false)

	// Config B: exact tie in Score with A1 (identical inputs, different model + different judge -> disjoint judges -> provisional=true!)
	// Uses inconsistent suite_wall_s (W < max(w)) -> MUST NOT be suite_wall_verified!
	seedConfig("rival/model-beta", "h-cloud", "judge/panel-two", 80, 500, 1.00, false, nil, "batch-bad", 400, false)

	// Config C: local proprietary (IsLocal=true, NO open weights repo/marker) -> eligible for best_local, NOT best_open_weights!
	seedConfig("proprietary/closed-local", "h-local", "judge/panel-one", 70, 800, 0.05, true, nil, "", 0, false)

	// Also seed a Suite 1.0 run under the exact same SystemKey as rival/model-beta to test suite=all partitioning
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", SuiteVersion: "1.0", Model: "rival/model-beta", Harness: "h-cloud", WallS: 500,
		Eval: &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
	})

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Disjoint judges => provisional=true
	lbCollapsed, _ := fetchV22LB(t, ts.URL, "?suite=2.0&best_per_model=1")
	if !lbCollapsed.Provisional || len(lbCollapsed.JudgeModels) != 2 {
		t.Fatalf("disjoint judges must mark leaderboard provisional with 2 judge_models: prov=%v judges=%v",
			lbCollapsed.Provisional, lbCollapsed.JudgeModels)
	}
	// Disjoint cross-judge panel is provisional and non-competitive (Rank=0, Competitive=false) while still cleanly sorted!
	if len(lbCollapsed.Rows) != 3 {
		t.Fatalf("expected 3 collapsed rows under best_per_model=1, got %d", len(lbCollapsed.Rows))
	}
	if lbCollapsed.Rows[0].Score != lbCollapsed.Rows[1].Score ||
		lbCollapsed.Rows[0].Rank != 0 || lbCollapsed.Rows[1].Rank != 0 || lbCollapsed.Rows[2].Rank != 0 ||
		lbCollapsed.Rows[0].Competitive || lbCollapsed.Rows[1].Competitive || lbCollapsed.Rows[2].Competitive {
		t.Fatalf("disjoint cross-judge board must stay provisional non-competitive (rank=0): rows=(%d/%v, %d/%v, %d/%v)",
			lbCollapsed.Rows[0].Rank, lbCollapsed.Rows[0].Competitive,
			lbCollapsed.Rows[1].Rank, lbCollapsed.Rows[1].Competitive,
			lbCollapsed.Rows[2].Rank, lbCollapsed.Rows[2].Competitive)
	}
	// Verify custom task on A1 was excluded (scenes_completed=5, score <= 10000)
	if lbCollapsed.Rows[0].ScenesCompleted != 5 || lbCollapsed.Rows[0].Score > 10000 {
		t.Fatalf("custom task contaminated canonical 5-slot total: %+v", lbCollapsed.Rows[0])
	}
	// Verify W < max(w) on B is NOT verified while W=600 >= 500 on A1 IS verified
	for _, r := range lbCollapsed.Rows {
		if r.Model == "rival/model-beta" && r.SuiteWallVerified {
			t.Fatalf("invalid W=400 < max(w)=500 must not be suite_wall_verified")
		}
		if r.Model == "openai/shared-alpha" && !r.SuiteWallVerified {
			t.Fatalf("valid W=600 >= max(w)=500 must be suite_wall_verified")
		}
	}

	// 2. Badges MUST be computed BEFORE best_per_model collapse:
	// A2 (stack-local, $0.001) was collapsed out of rows, yet categories MUST still award lowest_spend & value_55 to A2!
	catByID := map[string]server.OutlierCategory{}
	for _, c := range lbCollapsed.Categories {
		catByID[c.ID] = c
	}
	if len(catByID["lowest_spend"].Winners) != 1 || catByID["lowest_spend"].Winners[0].RecipeBadge != "Local" {
		t.Fatalf("lowest_spend must be won by collapsed A2 (stack-local), got %+v", catByID["lowest_spend"])
	}
	if len(catByID["value_55"].Winners) != 1 || catByID["value_55"].Winners[0].RecipeBadge != "Local" {
		t.Fatalf("value_55 must be won by collapsed A2 (stack-local), got %+v", catByID["value_55"])
	}
	// C ($0.05) must NOT falsely get lowest_spend after A2 was collapsed!
	if slices.Contains(lbCollapsed.Rows[2].Badges, "lowest_spend") {
		t.Fatalf("collapsing A2 must not falsely grant lowest_spend to C: %+v", lbCollapsed.Rows[2].Badges)
	}
	// Local proprietary C wins best_local (70 > 60), while open-weights A2 wins best_open_weights!
	if len(catByID["best_local"].Winners) != 1 || catByID["best_local"].Winners[0].Model != "local/closed-local" || catByID["best_local"].Winners[0].IsOpenWeights {
		t.Fatalf("best_local mismatch: %+v", catByID["best_local"])
	}
	if len(catByID["best_open_weights"].Winners) != 1 || catByID["best_open_weights"].Winners[0].RecipeBadge != "Local" {
		t.Fatalf("best_open_weights must require verified open weights (not just is_local): %+v", catByID["best_open_weights"])
	}

	// 3. suite=all MUST partition Suite 1.0 and Suite 2.0 rows separately even with identical SystemKey!
	lbAll, _ := fetchV22LB(t, ts.URL, "?suite=all")
	betaV1, betaV2 := 0, 0
	for _, r := range lbAll.Rows {
		if r.Model == "rival/model-beta" {
			if r.SuiteVersion == "1.0" {
				betaV1++
			} else if r.SuiteVersion == "2.0" {
				betaV2++
			}
		}
	}
	if betaV1 != 1 || betaV2 != 1 {
		t.Fatalf("suite=all must partition by suite version (got v1=%d v2=%d)", betaV1, betaV2)
	}
}

func TestRFCv22CanonicalCompletionScalingMixedSuiteIDAndSingleJudgeNonProvisional(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true
	judge := &runstore.JudgeReport{JudgeModel: "third-party/common-judge", Overall: 100.0}

	// Seed 1/5 through 5/5 canonical completion runs (no second completion penalty: k/5 * 9600 cold)
	for k := 1; k <= 5; k++ {
		model := fmt.Sprintf("completion-%d-of-5", k)
		for i := 0; i < k; i++ {
			sid := "common-batch"
			if k == 5 && i == 4 {
				// Mixed SuiteID on the 5/5 run must fail suite_wall_verified!
				sid = "different-batch"
			}
			seedV22Run(t, st, v22FixtureOpts{
				Task: canonicalV2Scenes[i], Model: model, WallS: 180,
				Usage:         &runstore.UsageInfo{CostUSD: 0.0001, CostSource: "harness"},
				Orchestration: &runstore.OrchestrationInfo{SuiteID: sid, SuiteWallSeconds: 200},
				Eval:          &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
				Judge:         judge,
			})
		}
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	lb, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
	byModel := map[string]server.LeaderboardRow{}
	for _, r := range lb.Rows {
		byModel[r.Model] = r
	}

	wantCold := map[int]int{1: 1920, 2: 3840, 3: 5760, 4: 7680, 5: 9600}
	for k, want := range wantCold {
		r := byModel[fmt.Sprintf("completion-%d-of-5", k)]
		if r.Score != want || r.ScenesPassed != k {
			t.Fatalf("%d/5 cold max: got score=%d passed=%d, want score=%d passed=%d", k, r.Score, r.ScenesPassed, want, k)
		}
	}
	// 5/5 row with common single judge has Eligible=true and Provisional=false,
	// while mixed SuiteID across the 5 scenes yields SuiteWallVerified=false!
	r5 := byModel["completion-5-of-5"]
	if !r5.Eligible || r5.Provisional {
		t.Fatalf("5/5 row with common single judge & complete time/cost must be eligible and non-provisional: %+v", r5)
	}
	if r5.SuiteWallVerified {
		t.Fatalf("mixed SuiteID across 5 scenes must NOT be suite_wall_verified")
	}
}

// --- Fix Round 1 Regression Tests (Closing ALL 8 HIGH + MEDIUM #1 findings from review-v22-6e30-a63.md) ---

func fetchRawJSONMap(t *testing.T, urlStr string) map[string]any {
	t.Helper()
	resp, err := http.Get(urlStr)
	if err != nil {
		t.Fatalf("GET %s: %v", urlStr, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status=%d", urlStr, resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode %s: %v", urlStr, err)
	}
	return out
}

func TestFix1High1Suite10FullJSONGoldenAndPrecision(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true

	// Seed a Suite 1.0 local run with ElectricityUSD = 0.000867 (must round to 0.00087 on Suite 1.0!)
	v1ID, v1Dir, err := st.NewRunDir("r-rain-window", "codex", "local/qwen-v1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(v1Dir, runstore.RunMeta{
		ID:           v1ID,
		Task:         "r-rain-window",
		SuiteVersion: "1.0",
		User:         "bench",
		Harness:      "codex",
		Model:        "local/qwen-v1",
		IsLocal:      true,
		StartedAt:    now.Add(-5 * time.Minute),
		EndedAt:      now,
		WallSeconds:  300,
		Energy: &runstore.EnergyInfo{
			EnergyWh:       5.78,
			AvgWatts:       70,
			KWhRateUSD:     0.15,
			ElectricityUSD: 0.000867,
			Source:         "nvidia-smi",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(v1Dir, runstore.EvalReport{
		RunID:        v1ID,
		Task:         "r-rain-window",
		SuiteVersion: "1.0",
		Passed:       true,
		AvgFPS:       60,
		Realtime:     &rt,
	}); err != nil {
		t.Fatal(err)
	}

	// Also seed a Suite 2.0 local run with the SAME 0.000867 electricity_usd (must preserve 6-decimal 0.000867 on Suite 2.0!)
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", SuiteVersion: "2.0", Model: "local/qwen-v2", IsLocal: true, WallS: 300,
		Energy: &runstore.EnergyInfo{
			EnergyWh:       5.78,
			AvgWatts:       70,
			KWhRateUSD:     0.15,
			ElectricityUSD: 0.000867,
			Source:         "nvidia-smi",
		},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge: &runstore.JudgeReport{JudgeModel: "third-party/judge-1", Overall: 75},
	})

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Top-level Suite 1.0 leaderboard MUST contain ZERO v2.2 keys!
	v1Raw := fetchRawJSONMap(t, ts.URL+"/api/v1/leaderboard?suite=1.0&task=r-rain-window")
	allowedTopV1 := map[string]bool{
		"active_suite": true, "suite_versions": true, "task": true, "mode": true,
		"scenes_total": true, "has_real_takes": true, "total_runs": true,
		"total_votes": true, "total_reality_votes": true, "vote_tier": true,
		"verified_votes": true, "unverified_votes": true,
		"verified_reality_votes": true, "unverified_reality_votes": true, "rows": true,
	}
	for k := range v1Raw {
		if !allowedTopV1[k] {
			t.Fatalf("Suite 1.0 top-level JSON leaked unexpected v2.2 key %q", k)
		}
	}

	// 2. Suite 1.0 row MUST contain ZERO v2.2 keys and preserve 5-decimal electricity_usd = 0.00087!
	v1Rows := v1Raw["rows"].([]any)
	if len(v1Rows) != 1 {
		t.Fatalf("expected 1 Suite 1.0 row, got %d", len(v1Rows))
	}
	rowMap := v1Rows[0].(map[string]any)
	forbiddenV2RowKeys := []string{
		"scoring_version", "score_efficiency", "score_craft_cold", "score_automation",
		"score_low", "score_high", "craft_source", "judge_count", "judge_models",
		"judge_status", "provisional", "eligible", "exclusion_reasons", "cost_basis",
		"cost_source_raw", "cost_coverage", "wall_coverage", "suite_wall_verified",
		"throughput_per_hour", "amortized_s", "overlap", "max_wall_s", "rt_source",
		"distinct_voters", "mean_craft_q", "is_open_weights", "pareto_frontier",
		"badge_scope", "badges", "competitive", "selected_run_ids", "hardware_gpu",
		"score_speed", "score_orch", // omitempty when 0 on Suite 1.0!
	}
	for _, fk := range forbiddenV2RowKeys {
		if _, present := rowMap[fk]; present {
			t.Fatalf("Suite 1.0 row leaked forbidden key %q (value=%v)", fk, rowMap[fk])
		}
	}
	if elec := rowMap["electricity_usd"].(float64); elec != 0.00087 {
		t.Fatalf("Suite 1.0 electricity_usd = %v, want frozen 0.00087", elec)
	}

	// 3. Suite 1.0 scene_scores[] MUST contain ZERO v2.2 keys!
	sceneList := rowMap["scene_scores"].([]any)
	sceneMap := sceneList[0].(map[string]any)
	forbiddenV2SceneKeys := []string{
		"scoring_version", "score_efficiency", "score_craft_cold", "score_automation",
		"score_low", "score_high", "craft_source", "rt_source", "cost_basis",
		"cost_source_raw", "cost_effective_usd", "wall_valid", "cost_valid",
		"cost_documented", "judge_valid", "reality_votes", "fooled_count",
		"distinct_voters", "missing_reasons", "score_speed", "score_orch",
	}
	for _, fk := range forbiddenV2SceneKeys {
		if _, present := sceneMap[fk]; present {
			t.Fatalf("Suite 1.0 scene leaked forbidden key %q (value=%v)", fk, sceneMap[fk])
		}
	}

	// 4. Suite 1.0 RunDetail score map MUST contain ONLY the exact 14 frozen keys!
	detRaw := fetchRawJSONMap(t, ts.URL+"/api/v1/runs/"+v1ID)
	scoreMap := detRaw["score"].(map[string]any)
	wantDetailKeys := map[string]bool{
		"total": true, "human": true, "craft": true, "turing": true,
		"gate": true, "perf": true, "speed": true, "orch": true,
		"avg_realism_tier": true, "tier_votes": true, "fooling_rate": true,
		"fooling_ci_low": true, "fooling_ci_high": true, "reality_votes": true,
	}
	if len(scoreMap) != len(wantDetailKeys) {
		t.Fatalf("Suite 1.0 detail score key count = %d, want %d (keys=%v)", len(scoreMap), len(wantDetailKeys), scoreMap)
	}
	for k := range scoreMap {
		if !wantDetailKeys[k] {
			t.Fatalf("Suite 1.0 detail score leaked unexpected key %q", k)
		}
	}

	// 5. Suite 2.0 preserves sub-millidollar 6-decimal precision (0.000867)!
	v2Raw := fetchRawJSONMap(t, ts.URL+"/api/v1/leaderboard?suite=2.0&scoring=v2.2&task=r-rain-window")
	v2Row := v2Raw["rows"].([]any)[0].(map[string]any)
	if elec := v2Row["electricity_usd"].(float64); elec != 0.000867 {
		t.Fatalf("Suite 2.0 electricity_usd = %v, want 0.000867", elec)
	}
}

func TestFix1High2MixedSuiteAllBoardIsolationAndArenaRoster(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true

	seedV2Full := func(model, judge string, j float64) []string {
		var ids []string
		for _, sc := range canonicalV2Scenes {
			id := seedV22Run(t, st, v22FixtureOpts{
				Task: sc, Model: model, WallS: 500, StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-2 * time.Minute),
				Usage: &runstore.UsageInfo{CostUSD: 0.25, CostSource: "harness"},
				Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
				Judge: &runstore.JudgeReport{JudgeModel: judge, Overall: j},
			})
			ids = append(ids, id)
		}
		return ids
	}

	// Two tied Suite 2.0 models (alpha & beta) + higher-scoring leader (apex) on one comparable judge panel + 8 verified Arena votes between alpha & beta
	_ = seedV2Full("org/apex", "judge/panel-a", 90)
	alphaIDs := seedV2Full("org/tied-alpha", "judge/panel-a", 75)
	betaIDs := seedV2Full("org/tied-beta", "judge/panel-a", 75)

	for i := 0; i < 8; i++ {
		if err := st.AppendVote(runstore.VoteRecord{
			ID:           fmt.Sprintf("v2-arena-%d", i),
			SuiteVersion: "2.0",
			Task:         canonicalV2Scenes[0],
			RunA:         alphaIDs[0],
			RunB:         betaIDs[0],
			Outcome:      "A",
			Voter:        fmt.Sprintf("voter-%d", i),
			VoterTier:    runstore.VoterTierPublicPasskey,
			CreatedAt:    now.Add(-time.Duration(20-i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	before, _ := fetchV22LB(t, ts.URL, "?suite=all")

	// Now add a Suite 1.0 run! This MUST NOT change ANY Suite 2.0 rank, tie, category, judge_models, provisional flag, or Arena votes!
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", SuiteVersion: "1.0", Model: "legacy/v1-model", WallS: 100,
		Eval: &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
	})

	after, _ := fetchV22LB(t, ts.URL, "?suite=all")
	if after.Provisional || len(after.JudgeModels) != 1 || len(after.Categories) == 0 {
		t.Fatalf("adding Suite 1.0 run lost Suite 2.0 provenance/categories on suite=all: prov=%v judges=%v cats=%d",
			after.Provisional, after.JudgeModels, len(after.Categories))
	}

	v2Before := map[string]server.LeaderboardRow{}
	for _, r := range before.Rows {
		if r.SuiteVersion == "2.0" {
			v2Before[r.Model] = r
		}
	}
	v2After := map[string]server.LeaderboardRow{}
	for _, r := range after.Rows {
		if r.SuiteVersion == "2.0" {
			v2After[r.Model] = r
		}
	}
	for m, bRow := range v2Before {
		aRow, ok := v2After[m]
		if !ok {
			t.Fatalf("missing Suite 2.0 model %s after adding Suite 1.0 run", m)
		}
		if aRow.Rank != bRow.Rank || aRow.RankBest != bRow.RankBest || aRow.RankWorst != bRow.RankWorst || aRow.Votes != bRow.Votes {
			t.Fatalf("Suite 1.0 run mutated Suite 2.0 row %s: before=(rank=%d[%d-%d] votes=%d) after=(rank=%d[%d-%d] votes=%d)",
				m, bRow.Rank, bRow.RankBest, bRow.RankWorst, bRow.Votes, aRow.Rank, aRow.RankBest, aRow.RankWorst, aRow.Votes)
		}
	}
	if v2After["org/tied-alpha"].Rank != 2 || v2After["org/tied-beta"].Rank != 2 ||
		v2After["org/tied-alpha"].RankWorst != 3 || v2After["org/tied-beta"].RankWorst != 3 {
		t.Fatalf("tied Suite 2.0 rows lost tie-split on mixed suite=all: alpha=%+v beta=%+v",
			v2After["org/tied-alpha"].Rank, v2After["org/tied-beta"].Rank)
	}

	// Filtering by model on mixed suite=all MUST keep all 8 Suite 2.0 Arena votes (never drop to 0)!
	filtered, _ := fetchV22LB(t, ts.URL, "?suite=all&model=tied-alpha")
	if len(filtered.Rows) != 1 || filtered.Rows[0].Votes != 8 {
		t.Fatalf("filtering model on mixed suite=all dropped Arena votes: rows=%d votes=%d (want 8)",
			len(filtered.Rows), func() int {
				if len(filtered.Rows) > 0 {
					return filtered.Rows[0].Votes
				}
				return -1
			}())
	}
}

func TestFix1High3AttemptPinningBeforeFiltersJudgingAndClipParity(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rtTrue := true
	rtFalse := false

	// Config 1: Earlier attempt FAILED, later attempt PASSED -> default earliest_pinned MUST pin the earlier FAIL!
	earlyFailID := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "cfg-early-fail", WallS: 200,
		StartedAt: now.Add(-30 * time.Minute), EndedAt: now.Add(-25 * time.Minute),
		Usage: &runstore.UsageInfo{CostUSD: 0.10, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: false, FailureReason: "build failed"},
		Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 10},
	})
	latePassID := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "cfg-early-fail", WallS: 200,
		StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
		Usage: &runstore.UsageInfo{CostUSD: 0.10, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rtTrue},
		Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 95},
	})

	// Config 2: Earlier attempt PASSED (RT=false, high score), later attempt PASSED (RT=true, lower score).
	// Toggling realtime=1 MUST NEVER swap the pinned run or mutate the score!
	earlyNonRTID := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "cfg-rt-flip", WallS: 200,
		StartedAt: now.Add(-40 * time.Minute), EndedAt: now.Add(-35 * time.Minute),
		Usage: &runstore.UsageInfo{CostUSD: 0.10, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rtFalse, VideoFile: "video.mp4"},
		Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 90},
	})
	lateRTID := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "cfg-rt-flip", WallS: 200,
		StartedAt: now.Add(-5 * time.Minute), EndedAt: now.Add(-1 * time.Minute),
		Usage: &runstore.UsageInfo{CostUSD: 0.10, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 240, Realtime: &rtTrue, VideoFile: "video.mp4"},
		Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 40},
	})
	// Create valid dummy mp4 files with distinct payloads so blind Reality video_url proves which clip was selected!
	for _, pair := range []struct {
		rid string
		tag string
	}{
		{earlyNonRTID, "EARLY-PINNED-CLIP"},
		{lateRTID, "LATE-RERUN-CLIP"},
	} {
		dir, err := st.RunDir(pair.rid)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "video.mp4"), []byte("0000ftypmp42"+pair.tag+strings.Repeat("x", 2048)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Config 3: Missing StartedAt (zero time) vs valid StartedAt -> valid timestamp wins pinning!
	// Config 4: Only missing StartedAt -> flagged with missing_started_at!
	noTSID, noTSDir, err := st.NewRunDir("r-rain-window", "harness-a", "cfg-missing-ts")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(noTSDir, runstore.RunMeta{
		ID: noTSID, Task: "r-rain-window", SuiteVersion: "2.0", User: "bench", Harness: "harness-a",
		Model: "cfg-missing-ts", WallSeconds: 200,
		Usage: &runstore.UsageInfo{CostUSD: 0.10, CostSource: "harness"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(noTSDir, runstore.EvalReport{RunID: noTSID, Task: "r-rain-window", SuiteVersion: "2.0", Passed: true, AvgFPS: 60, Realtime: &rtTrue}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveJudge(noTSDir, runstore.JudgeReport{RunID: noTSID, JudgeModel: "judge/neutral", Overall: 80}); err != nil {
		t.Fatal(err)
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Default earliest_pinned pins earlyFailID (Score=0, Passed=false) and earlyNonRTID (LatestRunID == pinned run!)
	lbDefault, _ := fetchV22LB(t, ts.URL, "?suite=2.0&task=r-rain-window")
	byModel := map[string]server.LeaderboardRow{}
	for _, r := range lbDefault.Rows {
		byModel[r.Model] = r
	}
	if r := byModel["cfg-early-fail"]; r.Score != 0 || r.ScenesPassed != 0 || r.LatestRunID != earlyFailID {
		t.Fatalf("default earliest_pinned must pin earlier fail (%s), got score=%d passed=%d latest=%s",
			earlyFailID, r.Score, r.ScenesPassed, r.LatestRunID)
	}
	if r := byModel["cfg-rt-flip"]; r.LatestRunID != earlyNonRTID || r.IsRealtime {
		t.Fatalf("cfg-rt-flip must pin earlier non-RT run (%s) and link LatestRunID to it, got latest=%s rt=%v",
			earlyNonRTID, r.LatestRunID, r.IsRealtime)
	}
	if r := byModel["cfg-missing-ts"]; !r.MissingStartedAt || r.Eligible || !slices.Contains(r.ExclusionReasons, "missing_started_at") {
		t.Fatalf("missing StartedAt must be flagged and ineligible: missing=%v eligible=%v reasons=%v",
			r.MissingStartedAt, r.Eligible, r.ExclusionReasons)
	}

	// 2. Switching on realtime=1 MUST hide cfg-rt-flip (never substitute lateRTID or mutate score!)
	lbRT, _ := fetchV22LB(t, ts.URL, "?suite=2.0&task=r-rain-window&realtime=1")
	for _, r := range lbRT.Rows {
		if r.Model == "cfg-rt-flip" {
			t.Fatalf("realtime=1 substituted later RT attempt instead of preserving pinned attempt: %+v", r)
		}
	}

	// 3. Explicit exploratory best_of_history selects latePassID and marks exploratory=true, provisional=true
	rawExp := fetchRawJSONMap(t, ts.URL+"/api/v1/leaderboard?suite=2.0&scoring=v2.2&task=r-rain-window&selection=best_of_history")
	if rawExp["exploratory"] != true || rawExp["attempt_selection"] != "best_of_history" || rawExp["provisional"] != true {
		t.Fatalf("best_of_history must be explicitly marked exploratory & provisional: %v %v %v",
			rawExp["exploratory"], rawExp["attempt_selection"], rawExp["provisional"])
	}
	lbExp, _ := fetchV22LB(t, ts.URL, "?suite=2.0&task=r-rain-window&selection=best_of_history")
	for _, r := range lbExp.Rows {
		if r.Model == "cfg-early-fail" && (r.LatestRunID != latePassID || r.ScenesPassed != 1) {
			t.Fatalf("exploratory best_of_history expected latePassID (%s), got %s passed=%d", latePassID, r.LatestRunID, r.ScenesPassed)
		}
	}

	// 4. Reality clip selection (/api/v1/reality/next) MUST serve pinned earlyNonRTID, NOT later 240 FPS lateRTID!
	nextRaw := fetchRawJSONMap(t, ts.URL+"/api/v1/reality/next?suite=2.0&task=r-rain-window")
	if nextRaw["available"] != true {
		t.Fatalf("expected available reality clip, got %v", nextRaw)
	}
	videoURL, _ := nextRaw["video_url"].(string)
	vResp, err := http.Get(ts.URL + videoURL)
	if err != nil {
		t.Fatal(err)
	}
	defer vResp.Body.Close()
	buf := make([]byte, 128)
	n, _ := vResp.Body.Read(buf)
	if !strings.Contains(string(buf[:n]), "EARLY-PINNED-CLIP") {
		t.Fatalf("Reality clip selection served %q instead of pinned EARLY-PINNED-CLIP", string(buf[:n]))
	}
}

func TestFix1High4MissingJudgeOverallVsMeasuredZeroAndRunIDMatch(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true

	seedRawJudgeSuite := func(model string, makeJudgeJSON func(runID string) string) {
		for _, sc := range canonicalV2Scenes {
			id := seedV22Run(t, st, v22FixtureOpts{
				Task: sc, Model: model, WallS: 500, StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-2 * time.Minute),
				Usage: &runstore.UsageInfo{CostUSD: 0.25, CostSource: "harness"},
				Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			})
			dir, err := st.RunDir(id)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "judge.json"), []byte(makeJudgeJSON(id)), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	// 1. Missing "overall" key in stored judge.json -> MUST be unjudged with 6,200-pt bounds spread!
	seedRawJudgeSuite("missing-overall-key", func(runID string) string {
		return fmt.Sprintf(`{"run_id":%q,"judge_model":"judge/neutral","summary":"no overall field"}`, runID)
	})
	// 2. Explicit "overall": 0 in stored judge.json -> valid measured zero!
	seedRawJudgeSuite("explicit-zero-overall", func(runID string) string {
		return fmt.Sprintf(`{"run_id":%q,"judge_model":"judge/neutral","overall":0,"summary":"measured zero"}`, runID)
	})
	// 3. Blank run_id in stored judge.json -> MUST be rejected (require matching run_id)!
	seedRawJudgeSuite("blank-judge-runid", func(runID string) string {
		return `{"run_id":"","judge_model":"judge/neutral","overall":85,"summary":"missing run_id"}`
	})

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	lb, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
	rawLB := fetchRawJSONMap(t, ts.URL+"/api/v1/leaderboard?suite=2.0&scoring=v2.2")
	rawByModel := map[string]map[string]any{}
	for _, item := range rawLB["rows"].([]any) {
		rm := item.(map[string]any)
		rawByModel[rm["model"].(string)] = rm
	}
	byModel := map[string]server.LeaderboardRow{}
	for _, r := range lb.Rows {
		byModel[r.Model] = r
	}

	miss := byModel["missing-overall-key"]
	if miss.JudgeCount != 0 || miss.Eligible || miss.JudgeStatus != "pending" || miss.ScoreHigh-miss.ScoreLow != 6200 {
		t.Fatalf("missing overall must be unjudged with 6200 spread: jcnt=%d eligible=%v status=%q low=%d high=%d",
			miss.JudgeCount, miss.Eligible, miss.JudgeStatus, miss.ScoreLow, miss.ScoreHigh)
	}
	if rawByModel["missing-overall-key"]["avg_judge_score"] != nil {
		t.Fatalf("unjudged row avg_judge_score must be JSON null, got %v", rawByModel["missing-overall-key"]["avg_judge_score"])
	}

	zero := byModel["explicit-zero-overall"]
	if zero.JudgeCount != 5 || !zero.Eligible || zero.JudgeStatus != "complete" || zero.ScoreLow != zero.ScoreHigh {
		t.Fatalf("explicit overall=0 must be judged & eligible: jcnt=%d eligible=%v status=%q low=%d high=%d",
			zero.JudgeCount, zero.Eligible, zero.JudgeStatus, zero.ScoreLow, zero.ScoreHigh)
	}
	// Explicit measured J=0 MUST serialize as numeric 0 in raw JSON (NOT null, NOT omitted)!
	if val, present := rawByModel["explicit-zero-overall"]["avg_judge_score"]; !present || val == nil || val.(float64) != 0 {
		t.Fatalf("explicit J=0 avg_judge_score must serialize as 0, got present=%v val=%v", present, val)
	}
	firstScene := rawByModel["explicit-zero-overall"]["scene_scores"].([]any)[0].(map[string]any)
	if val, present := firstScene["judge_score"]; !present || val == nil || val.(float64) != 0 {
		t.Fatalf("explicit J=0 scene judge_score must serialize as 0, got present=%v val=%v", present, val)
	}

	blank := byModel["blank-judge-runid"]
	if blank.JudgeCount != 0 || blank.Eligible {
		t.Fatalf("judge.json with empty run_id must be rejected: jcnt=%d eligible=%v", blank.JudgeCount, blank.Eligible)
	}
}

func TestFix1High5VoteEvidenceParityBlankTaskSuiteAndCutoff(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true

	runID := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "vote-parity-model", WallS: 300,
		StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
		Usage: &runstore.UsageInfo{CostUSD: 0.10, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 70},
	})

	// 1. Blank Task AND blank SuiteVersion verified binary votes MUST earn T=0 across ALL endpoints!
	for _, bad := range []runstore.RealityVote{
		{ID: "bad-blank-task", SuiteVersion: "2.0", Task: "", ClipID: runID, Guess: "real", Voter: "p-blank-task", VoterTier: runstore.VoterTierPublicPasskey, CreatedAt: now.Add(-3 * time.Minute)},
		{ID: "bad-blank-suite", SuiteVersion: "", Task: "r-rain-window", ClipID: runID, Guess: "real", Voter: "p-blank-suite", VoterTier: runstore.VoterTierPublicPasskey, CreatedAt: now.Add(-3 * time.Minute)},
	} {
		if err := st.AppendRealityVote(bad); err != nil {
			t.Fatal(err)
		}
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	lbFull, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
	lbTask, _ := fetchV22LB(t, ts.URL, "?suite=2.0&task=r-rain-window")
	detRaw := fetchRawJSONMap(t, ts.URL+"/api/v1/runs/"+runID+"?scoring=v2.2")
	detScore := detRaw["score"].(map[string]any)

	if lbFull.Rows[0].ScoreTuring != 0 || lbTask.Rows[0].ScoreTuring != 0 || detScore["turing"].(float64) != 0 {
		t.Fatalf("blank task/suite vote leaked T>0: full=%d task=%d detail=%v",
			lbFull.Rows[0].ScoreTuring, lbTask.Rows[0].ScoreTuring, detScore["turing"])
	}

	// 2. Valid votes before vs after explicit frozen vote_cutoff timestamp
	cutoff := now.Add(-2 * time.Minute).Truncate(time.Second)
	if err := st.AppendRealityVote(runstore.RealityVote{
		ID: "good-before", SuiteVersion: "2.0", Task: "r-rain-window", ClipID: runID,
		RealismTier: 5, Guess: "real", Voter: "voter-before", VoterTier: runstore.VoterTierPublicPasskey,
		CreatedAt: cutoff.Add(-10 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendRealityVote(runstore.RealityVote{
		ID: "good-after", SuiteVersion: "2.0", Task: "r-rain-window", ClipID: runID,
		RealismTier: 5, Guess: "real", Voter: "voter-after", VoterTier: runstore.VoterTierPublicPasskey,
		CreatedAt: cutoff.Add(10 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	qCut := url.QueryEscape(cutoff.Format(time.RFC3339))
	lbTaskCut, _ := fetchV22LB(t, ts.URL, "?suite=2.0&task=r-rain-window&vote_cutoff="+qCut)
	detCut := fetchRawJSONMap(t, ts.URL+"/api/v1/runs/"+runID+"?scoring=v2.2&vote_cutoff="+qCut)
	detCutScore := detCut["score"].(map[string]any)
	// 1 fooled out of 1 vote before cutoff => T = R(400 * 2 / 9) = 89 (NOT 2 votes => 160!)
	if lbTaskCut.Rows[0].ScoreTuring != 89 || int(detCutScore["turing"].(float64)) != 89 {
		t.Fatalf("vote_cutoff snapshot mismatch: taskT=%d detailT=%v (want 89)", lbTaskCut.Rows[0].ScoreTuring, detCutScore["turing"])
	}
	if detCutScore["vote_cutoff_at"] != cutoff.Format(time.RFC3339) {
		t.Fatalf("detail vote_cutoff_at=%v, want %s", detCutScore["vote_cutoff_at"], cutoff.Format(time.RFC3339))
	}
}

func TestFix1High6UnverifiedSpendRemoteWhPartialAndProxyRejection(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true

	seedSuite := func(model, locality string, isLocal bool, usage *runstore.UsageInfo, energy *runstore.EnergyInfo) {
		for _, sc := range canonicalV2Scenes {
			seedV22Run(t, st, v22FixtureOpts{
				Task: sc, Model: model, EndpointLocality: locality, IsLocal: isLocal, WallS: 300,
				StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
				Usage: usage, Energy: energy,
				Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
				Judge: &runstore.JudgeReport{JudgeModel: "judge/single-panel", Overall: 80},
			})
		}
	}

	// 1. Explicit remote run with cost_source="electricity" + 10 client Wh -> MUST earn E=0, unverified!
	seedSuite("remote-elec-spoof", "remote", false,
		&runstore.UsageInfo{CostSource: "electricity"},
		&runstore.EnergyInfo{EnergyWh: 10.0, Source: "rapl"},
	)
	// 2. Partial charge ($0.002 with cost_coverage="partial") -> MUST earn E=0, partial, ineligible!
	seedSuite("partial-charge-cov", "remote", false,
		&runstore.UsageInfo{CostUSD: 0.002, CostSource: "harness", CostCoverage: "partial"},
		nil,
	)
	// 3. Partial charge ($0.002 with cost_source="partial") -> MUST earn E=0, partial, ineligible!
	seedSuite("partial-charge-src", "remote", false,
		&runstore.UsageInfo{CostUSD: 0.002, CostSource: "partial"},
		nil,
	)
	// 4. Source-less proxy ($0.001 with CostSource="") on single-panel board -> provisional, ineligible for awards!
	seedSuite("sourceless-proxy", "remote", false,
		&runstore.UsageInfo{CostUSD: 0.001, CostSource: ""},
		nil,
	)
	// 5. Legitimate documented billed run ($1.00, CostSource="harness") -> ONLY eligible winner!
	seedSuite("documented-billed", "remote", false,
		&runstore.UsageInfo{CostUSD: 1.00, CostSource: "harness"},
		nil,
	)
	// Add a failed retry attempt on documented-billed to verify separate attempted-spend accounting
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "documented-billed", EndpointLocality: "remote", WallS: 100,
		StartedAt: now.Add(-1 * time.Minute), EndedAt: now,
		Usage: &runstore.UsageInfo{CostUSD: 0.50, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: false, FailureReason: "retry fail"},
	})

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	lb, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
	byModel := map[string]server.LeaderboardRow{}
	for _, r := range lb.Rows {
		byModel[r.Model] = r
	}

	if r := byModel["remote-elec-spoof"]; r.ScoreEfficiency != 0 || r.CostBasis != "unverified" || r.Eligible {
		t.Fatalf("remote run with electricity+Wh must earn E=0 unverified: eff=%d basis=%q eligible=%v", r.ScoreEfficiency, r.CostBasis, r.Eligible)
	}
	for _, pm := range []string{"partial-charge-cov", "partial-charge-src"} {
		if r := byModel[pm]; r.ScoreEfficiency != 0 || r.CostBasis != "partial" || r.Eligible {
			t.Fatalf("%s must earn E=0 partial ineligible: eff=%d basis=%q eligible=%v", pm, r.ScoreEfficiency, r.CostBasis, r.Eligible)
		}
	}
	if r := byModel["sourceless-proxy"]; r.Eligible || !r.Provisional || r.CostBasis != "provisional_proxy" ||
		!slices.Contains(r.ExclusionReasons, "unverified_cost_provenance") {
		t.Fatalf("sourceless proxy must be provisional & ineligible for awards: eligible=%v prov=%v basis=%q reasons=%v",
			r.Eligible, r.Provisional, r.CostBasis, r.ExclusionReasons)
	}

	// Overall, Value >=55, Lowest Spend, and Lowest Spend (Billed) MUST all go to documented-billed (NOT proxy or partial!)
	catByID := map[string]server.OutlierCategory{}
	for _, c := range lb.Categories {
		catByID[c.ID] = c
	}
	for _, cid := range []string{"overall", "value_55", "lowest_spend", "lowest_spend_billed"} {
		c := catByID[cid]
		if len(c.Winners) != 1 || c.Winners[0].Model != "documented-billed" {
			t.Fatalf("category %s must be won by documented-billed (not proxy/partial), got %+v", cid, c.Winners)
		}
	}

	// Verify separate attempted spend accounting on documented-billed (5 * $1.00 pinned + $0.50 retry = $5.50 attempted)
	doc := byModel["documented-billed"]
	if doc.TotalCostUSD != 5.0 || doc.TotalAttemptedCostUSD != 5.5 || doc.RetryRunsCount != 1 {
		t.Fatalf("attempted/retry spend accounting mismatch: pinned=%v attempted=%v retries=%d",
			doc.TotalCostUSD, doc.TotalAttemptedCostUSD, doc.RetryRunsCount)
	}
}

func TestFix1High7HardwareSplitOpenWeightsNoSubstringAndTrustedBatch(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true

	// 1. Five DIFFERENT GPUs sharing the exact same Recipe ID -> MUST partition into 5 configs (NONE eligible Best Local!)
	gpus := []string{"1x RTX 4090", "1x RTX 5090", "1x A100-80G", "1x H100-80G", "1x B200"}
	for i, sc := range canonicalV2Scenes {
		seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "org/multi-gpu-model", IsLocal: true, WallS: 300,
			StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
			Usage:  &runstore.UsageInfo{CostUSD: 0.01, CostSource: "harness", IsLocal: true},
			Recipe: &runstore.RecipeInfo{ID: "shared-local-recipe", HardwareGPUs: gpus[i]},
			Eval:   &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge:  &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 85},
		})
	}

	// 2. Model named "not-llama" with matching self-reported SuiteID & SuiteWallSeconds (NO trusted suite.json!)
	//    -> MUST NOT win Open Weights (no naive substring!) AND MUST NOT win Fastest Suite (no trusted batch record!)
	for _, sc := range canonicalV2Scenes {
		seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "proprietary/not-llama", IsLocal: true, WallS: 200,
			StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-6 * time.Minute),
			Usage:         &runstore.UsageInfo{CostUSD: 0.02, CostSource: "harness", IsLocal: true},
			Orchestration: &runstore.OrchestrationInfo{SuiteID: "self-reported-batch", SuiteWallSeconds: 210},
			Recipe:        &runstore.RecipeInfo{ID: "closed-local", HardwareGPUs: "1x RTX 5090"},
			Eval:          &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge:         &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 80},
		})
	}

	// 3. Legitimate open-weights config with explicit allowlisted WeightsLicense="Apache-2.0"
	for _, sc := range canonicalV2Scenes {
		seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "org/verified-open-model", IsLocal: true, WallS: 400,
			StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-3 * time.Minute),
			Usage:  &runstore.UsageInfo{CostUSD: 0.05, CostSource: "harness", IsLocal: true},
			Recipe: &runstore.RecipeInfo{ID: "open-recipe", WeightsLicense: "Apache-2.0", HardwareGPUs: "1x RTX 4090"},
			Eval:   &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge:  &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 70},
		})
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	lb, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
	multiGPUCount := 0
	var notLlama, verifiedOpen server.LeaderboardRow
	for _, r := range lb.Rows {
		if strings.Contains(r.Model, "multi-gpu-model") {
			multiGPUCount++
			if r.ScenesCompleted != 1 || r.Eligible {
				t.Fatalf("multi-GPU config should only have 1/5 scenes and be ineligible: %+v", r)
			}
		}
		if r.Model == "local/not-llama" || r.Model == "proprietary/not-llama" {
			notLlama = r
		}
		if r.Model == "local/verified-open-model" || r.Model == "org/verified-open-model" {
			verifiedOpen = r
		}
	}
	if multiGPUCount != 5 {
		t.Fatalf("expected 5 hardware-partitioned configs for 5 different GPUs, got %d", multiGPUCount)
	}
	if notLlama.IsOpenWeights {
		t.Fatalf("model named not-llama must NOT be marked is_open_weights via substring match")
	}
	if notLlama.SuiteWallVerified {
		t.Fatalf("self-reported SuiteID/SuiteWallSeconds without trusted suite.json must NOT be suite_wall_verified")
	}
	if !verifiedOpen.IsOpenWeights {
		t.Fatalf("explicit Apache-2.0 WeightsLicense must be marked is_open_weights=true")
	}

	catByID := map[string]server.OutlierCategory{}
	for _, c := range lb.Categories {
		catByID[c.ID] = c
	}
	if len(catByID["fastest_suite"].Winners) != 0 {
		t.Fatalf("fastest_suite must have 0 winners without a trusted suite.json batch record, got %+v", catByID["fastest_suite"].Winners)
	}
	if len(catByID["best_open_weights"].Winners) != 1 || !strings.Contains(catByID["best_open_weights"].Winners[0].Model, "verified-open-model") {
		t.Fatalf("best_open_weights must be won by verified Apache-2.0 config, NOT not-llama: %+v", catByID["best_open_weights"].Winners)
	}
}

func TestFix1High8PreviewRankZeroSingleFilteredPassRawValueThresholdAndArenaTieSplit(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true

	// 1. Five pending evals (Eval == nil) -> MUST get rank=0 (NOT competitive rank!)
	for _, sc := range canonicalV2Scenes {
		seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "five-pending-evals", WallS: 300,
			StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
			Usage: &runstore.UsageInfo{CostUSD: 0.10, CostSource: "harness"},
			Eval:  nil,
		})
	}

	// 2. Mean q = 54.999% (rounds to 55.00% for display!) -> MUST NOT qualify for Value >= 55!
	for _, sc := range canonicalV2Scenes {
		seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "almost-55-cheap", WallS: 300,
			StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
			Usage: &runstore.UsageInfo{CostUSD: 0.001, CostSource: "harness"},
			Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 54.999},
		})
	}

	// 3. Two tied competitive configs (exact same J=55.0, same wall, same cost) with Arena votes giving different BT ranks!
	var tieAIDs, tieBIDs []string
	for _, sc := range canonicalV2Scenes {
		idA := seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "exact-55-tie-a", WallS: 300,
			StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
			Usage: &runstore.UsageInfo{CostUSD: 0.50, CostSource: "harness"},
			Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 55.0},
		})
		idB := seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "exact-55-tie-b", WallS: 300,
			StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
			Usage: &runstore.UsageInfo{CostUSD: 0.50, CostSource: "harness"},
			Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 55.0},
		})
		tieAIDs = append(tieAIDs, idA)
		tieBIDs = append(tieBIDs, idB)
	}
	for i := 0; i < 6; i++ {
		if err := st.AppendVote(runstore.VoteRecord{
			ID: fmt.Sprintf("tie-arena-%d", i), SuiteVersion: "2.0", Task: canonicalV2Scenes[0],
			RunA: tieAIDs[0], RunB: tieBIDs[0], Outcome: "A",
			Voter: fmt.Sprintf("arena-v-%d", i), VoterTier: runstore.VoterTierPublicPasskey,
			CreatedAt: now.Add(-time.Duration(10-i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 4. Single-scene partial run (1/5) to verify missing slots have bounds AND single-scene filter never awards Overall!
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "one-scene-only", WallS: 180,
		StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
		Usage: &runstore.UsageInfo{CostUSD: 0.0001, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 100.0},
	})

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	lb, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
	rawLB := fetchRawJSONMap(t, ts.URL+"/api/v1/leaderboard?suite=2.0&scoring=v2.2")
	byModel := map[string]server.LeaderboardRow{}
	for _, r := range lb.Rows {
		byModel[r.Model] = r
	}

	// A. Pending evals MUST get rank=0, competitive=false!
	pend := byModel["five-pending-evals"]
	if pend.Rank != 0 || pend.RankBest != 0 || pend.RankWorst != 0 || pend.Competitive || pend.Eligible {
		t.Fatalf("pending evals must receive rank=0 non-competitive preview: rank=%d[%d-%d] comp=%v elig=%v",
			pend.Rank, pend.RankBest, pend.RankWorst, pend.Competitive, pend.Eligible)
	}

	// B. Raw Value threshold: 54.999% MUST NOT win value_55 (even though rounded MeanCraftQ == 55.00)!
	catByID := map[string]server.OutlierCategory{}
	for _, c := range lb.Categories {
		catByID[c.ID] = c
	}
	v55 := catByID["value_55"]
	for _, w := range v55.Winners {
		if w.Model == "almost-55-cheap" {
			t.Fatalf("mean q=54.999%% must NOT qualify for value_55 after rounding!")
		}
	}
	if len(v55.Winners) != 2 {
		t.Fatalf("expected both exact-55 tied models to win value_55, got %+v", v55.Winners)
	}

	// C. Arena BT intervals MUST NOT corrupt score-tie RankBest/RankWorst on exact-55-tie-a & exact-55-tie-b!
	tieA := byModel["exact-55-tie-a"]
	tieB := byModel["exact-55-tie-b"]
	if tieA.Score != tieB.Score || tieA.Rank != tieB.Rank || tieA.RankBest != tieA.Rank || tieA.RankWorst != tieA.Rank+1 ||
		tieB.RankBest != tieB.Rank || tieB.RankWorst != tieB.Rank+1 {
		t.Fatalf("Arena BT interval corrupted score tie bounds: A=(rank=%d[%d-%d]) B=(rank=%d[%d-%d])",
			tieA.Rank, tieA.RankBest, tieA.RankWorst, tieB.Rank, tieB.RankBest, tieB.RankWorst)
	}

	// D. Single-scene filtered board MUST NOT award Overall (or any suite award) for 1 filtered pass!
	lbSingle, _ := fetchV22LB(t, ts.URL, "?suite=2.0&task=r-rain-window")
	if len(lbSingle.Categories) != 0 {
		t.Fatalf("single-scene filter must not award suite categories (got %d categories)", len(lbSingle.Categories))
	}

	// E. API Missingness (MEDIUM #1): missing canonical slots include score_low/score_high, and empty lists serialize as [] (not null)
	for _, item := range rawLB["rows"].([]any) {
		rm := item.(map[string]any)
		if rm["model"] == "one-scene-only" {
			scs := rm["scene_scores"].([]any)
			missingSlot := scs[1].(map[string]any) // r-glass-counter is missing
			if _, okLo := missingSlot["score_low"]; !okLo {
				t.Fatalf("missing canonical slot omitted score_low: %v", missingSlot)
			}
			if _, okHi := missingSlot["score_high"]; !okHi {
				t.Fatalf("missing canonical slot omitted score_high: %v", missingSlot)
			}
			if badges, ok := rm["badges"].([]any); !ok || badges == nil {
				t.Fatalf("empty badges must serialize as JSON array [], got %T %v", rm["badges"], rm["badges"])
			}
		}
	}
}

// =========================================================================
// Surgical Fix Round 2 Regression Tests (ALL 8 HIGH + ALL 3 MEDIUM Findings)
// =========================================================================

// HIGH #1: Freeze nested Suite 1.0 serialization (strip recipe.weights_license,
// usage.cost_coverage, energy.shared_batch, energy.suite_energy_wh on 1.0 responses).
func TestFix2High1Suite10NestedWireFreeze(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true
	id := seedV22Run(t, st, v22FixtureOpts{
		Task:         "r-rain-window",
		SuiteVersion: "1.0",
		Model:        "legacy/extended-v1",
		IsLocal:      true,
		WallS:        120,
		StartedAt:    now.Add(-3 * time.Minute),
		EndedAt:      now.Add(-1 * time.Minute),
		Usage: &runstore.UsageInfo{
			CostUSD:      0.00087,
			CostSource:   "electricity",
			CostCoverage: "complete",
			IsLocal:      true,
		},
		Energy: &runstore.EnergyInfo{
			EnergyWh:       5.8,
			SuiteEnergyWh:  29.0,
			SharedBatch:    true,
			AvgWatts:       174,
			KWhRateUSD:     0.15,
			ElectricityUSD: 0.00087,
			Source:         "nvidia-smi",
		},
		Recipe: &runstore.RecipeInfo{
			ID:             "legacy-rec",
			Badge:          "Legacy",
			Model:          "legacy/extended-v1",
			WeightsRepo:    "org/legacy",
			WeightsLicense: "Apache-2.0",
			HardwareGPUs:   "1x RTX 4090",
		},
		Eval: &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
	})

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Suite 1.0 leaderboard row must NOT emit recipe.weights_license
	_, rawLB := fetchV22LB(t, ts.URL, "?suite=1.0")
	rows := rawLB["rows"].([]any)
	if len(rows) != 1 {
		t.Fatalf("expected 1 Suite 1.0 row, got %d", len(rows))
	}
	rowMap := rows[0].(map[string]any)
	recMap := rowMap["recipe"].(map[string]any)
	if _, leaked := recMap["weights_license"]; leaked {
		t.Fatalf("Suite 1.0 leaderboard row leaked recipe.weights_license: %v", recMap)
	}

	// 2. Suite 1.0 run detail must NOT emit recipe.weights_license, usage.cost_coverage,
	//    energy.shared_batch, or energy.suite_energy_wh
	resp, err := http.Get(ts.URL + "/api/v1/runs/" + id + "?scoring=v2.2")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var detail map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		t.Fatal(err)
	}
	metaMap := detail["meta"].(map[string]any)
	if rec, ok := metaMap["recipe"].(map[string]any); ok {
		if _, leaked := rec["weights_license"]; leaked {
			t.Fatalf("Suite 1.0 detail leaked recipe.weights_license: %v", rec)
		}
	}
	if usg, ok := metaMap["usage"].(map[string]any); ok {
		if _, leaked := usg["cost_coverage"]; leaked {
			t.Fatalf("Suite 1.0 detail leaked usage.cost_coverage: %v", usg)
		}
	}
	if en, ok := metaMap["energy"].(map[string]any); ok {
		if _, leaked := en["shared_batch"]; leaked {
			t.Fatalf("Suite 1.0 detail leaked energy.shared_batch: %v", en)
		}
		if _, leaked := en["suite_energy_wh"]; leaked {
			t.Fatalf("Suite 1.0 detail leaked energy.suite_energy_wh: %v", en)
		}
	}
}

// HIGH #2: Symmetric mixed Arena isolation on suite=all&model=old AND strict within-version pairing.
func TestFix2High2SymmetricMixedArenaAndWithinVersionPairing(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true
	writeFakeMP4 := func(runID string) {
		t.Helper()
		b, err := st.Load(runID)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(b.Dir, "showcase.mp4"), []byte("ftypmp42fakevideo"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Suite 1.0: "old" vs "opp" with 8 Arena votes won by "old"
	oldID := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", SuiteVersion: "1.0", Model: "legacy/old", WallS: 100,
		Eval: &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt, VideoFile: "showcase.mp4"},
	})
	oppID := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", SuiteVersion: "1.0", Model: "legacy/opp", WallS: 100,
		Eval: &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt, VideoFile: "showcase.mp4"},
	})
	for i := 0; i < 8; i++ {
		if err := st.AppendVote(runstore.VoteRecord{
			ID:           fmt.Sprintf("v1-vote-%d", i),
			SuiteVersion: "1.0",
			Task:         "r-rain-window",
			RunA:         oldID,
			RunB:         oppID,
			Outcome:      "A",
			Voter:        fmt.Sprintf("v1-voter-%d", i),
			VoterTier:    runstore.VoterTierPublicPasskey,
			CreatedAt:    now.Add(-time.Duration(10-i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Suite 2.0 run on the same task
	v2ID := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", SuiteVersion: "2.0", Model: "modern/new", WallS: 200,
		StartedAt: now.Add(-5 * time.Minute), EndedAt: now.Add(-1 * time.Minute),
		Usage: &runstore.UsageInfo{CostUSD: 0.2, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt, VideoFile: "showcase.mp4"},
		Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 80},
	})

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. On mixed suite=all&model=old, Suite 1.0 MUST preserve all 8/8 Arena votes (never drop to 0)!
	lbUnfiltered, _ := fetchV22LB(t, ts.URL, "?suite=all")
	var oldUnf server.LeaderboardRow
	for _, r := range lbUnfiltered.Rows {
		if r.Model == "legacy/old" {
			oldUnf = r
		}
	}
	lbFiltered, _ := fetchV22LB(t, ts.URL, "?suite=all&model=old")
	if len(lbFiltered.Rows) != 1 {
		t.Fatalf("expected 1 row for suite=all&model=old, got %d", len(lbFiltered.Rows))
	}
	oldFilt := lbFiltered.Rows[0]
	if oldFilt.Votes != 8 || oldFilt.Score != oldUnf.Score {
		t.Fatalf("suite=all&model=old dropped Suite 1.0 Arena votes or score: filt=(votes=%d score=%d) unf=(votes=%d score=%d)",
			oldFilt.Votes, oldFilt.Score, oldUnf.Votes, oldUnf.Score)
	}

	// 2. Arena pairing with ONLY 1 playable 1.0 clip + 1 playable 2.0 clip MUST NOT offer a cross-version pair!
	writeFakeMP4(oldID)
	writeFakeMP4(v2ID)
	// Do NOT write mp4 for oppID so there is strictly 1 playable 1.0 clip and 1 playable 2.0 clip.
	pairResp, err := http.Get(ts.URL + "/api/v1/arena/pair?suite=all")
	if err != nil {
		t.Fatal(err)
	}
	defer pairResp.Body.Close()
	var pair struct {
		Available  bool `json:"available"`
		TotalPairs int  `json:"total_pairs"`
	}
	if err := json.NewDecoder(pairResp.Body).Decode(&pair); err != nil {
		t.Fatal(err)
	}
	if pair.Available || pair.TotalPairs != 0 {
		t.Fatalf("Arena offered cross-version 1.0-vs-2.0 pair: %+v", pair)
	}
}

// HIGH #3: Pin attempts BEFORE public visibility, search, and route-alias filters.
// Hidden failed earliest attempts must suppress private evidence WITHOUT promoting retries.
func TestFix2High3PinBeforeVisibilitySearchAndAliasFilters(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true
	rec := &runstore.RecipeInfo{ID: "shared-rec", Model: "org/shared-model"}

	// Scene 1: attempt 1 (earliest, FAILED, $1, route-a) + attempt 2 (later retry, PASSED, $1, route-b)
	failID := seedV22Run(t, st, v22FixtureOpts{
		Task: canonicalV2Scenes[0], Model: "route-a", WallS: 300,
		StartedAt: now.Add(-30 * time.Minute), EndedAt: now.Add(-25 * time.Minute),
		Usage:  &runstore.UsageInfo{CostUSD: 1.00, CostSource: "harness"},
		Recipe: rec,
		Eval:   &runstore.EvalReport{Passed: false, FailureReason: "build failed (exit 2)", VideoFile: "showcase.mp4"},
	})
	retryID := seedV22Run(t, st, v22FixtureOpts{
		Task: canonicalV2Scenes[0], Model: "route-b", WallS: 300,
		StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
		Usage:  &runstore.UsageInfo{CostUSD: 1.00, CostSource: "harness"},
		Recipe: rec,
		Eval:   &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt, VideoFile: "showcase.mp4"},
		Judge:  &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 92},
	})
	// Write playable videos for both attempts on scene 1
	for _, rid := range []string{failID, retryID} {
		b, _ := st.Load(rid)
		_ = os.WriteFile(filepath.Join(b.Dir, "showcase.mp4"), []byte("ftypmp42fakevideo"), 0o644)
	}
	// Scenes 2..5: all pass on attempt 1 ($1 each, route-b) -> total attempted = $6
	for _, sc := range canonicalV2Scenes[1:] {
		seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "route-b", WallS: 300,
			StartedAt: now.Add(-20 * time.Minute), EndedAt: now.Add(-15 * time.Minute),
			Usage:  &runstore.UsageInfo{CostUSD: 1.00, CostSource: "harness"},
			Recipe: rec,
			Eval:   &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge:  &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 90},
		})
	}

	// Public mode (ValidRunsOnly: true)
	srv := server.New(server.Options{Store: st, ValidRunsOnly: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Public leaderboard MUST keep 4/5 passed, rank=0, not eligible, $6 attempted, and suppress hidden failID!
	lbPub, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
	if len(lbPub.Rows) != 1 {
		t.Fatalf("expected 1 row in public mode, got %d", len(lbPub.Rows))
	}
	row := lbPub.Rows[0]
	if row.ScenesPassed != 4 || row.Rank != 0 || row.Competitive || row.Eligible || len(row.Badges) > 0 {
		t.Fatalf("public mode promoted retry into failed earliest slot: passed=%d rank=%d comp=%v elig=%v badges=%v",
			row.ScenesPassed, row.Rank, row.Competitive, row.Eligible, row.Badges)
	}
	if math.Abs(row.TotalAttemptedCostUSD-6.0) > 1e-6 {
		t.Fatalf("public mode dropped hidden failed attempt from attempted cost: got $%.4f, want $6.00", row.TotalAttemptedCostUSD)
	}
	if slices.Contains(row.SelectedRunIDs, failID) || slices.Contains(row.SelectedRunIDs, retryID) {
		t.Fatalf("selected_run_ids leaked hidden failID or promoted retryID: %v", row.SelectedRunIDs)
	}
	sc0 := row.SceneScores[0]
	if sc0.Passed || sc0.RunID != "" || sc0.ScreenshotURL != "" || sc0.FailureReason != "" {
		t.Fatalf("hidden pinned failure leaked evidence or passed: %+v", sc0)
	}

	// 2. Filtering by later route alias (?model=route-b) MUST NOT replace the failed earliest attempt!
	lbAlias, _ := fetchV22LB(t, ts.URL, "?suite=2.0&model=route-b")
	if len(lbAlias.Rows) != 1 || lbAlias.Rows[0].ScenesPassed != 4 || lbAlias.Rows[0].Rank != 0 {
		t.Fatalf("route-alias filter replaced failed earliest attempt: %+v", lbAlias.Rows)
	}

	// 3. Blind Reality & Arena in public mode MUST suppress hidden failID WITHOUT offering retryID!
	rResp, err := http.Get(ts.URL + "/api/v1/reality/next?suite=2.0&task=" + canonicalV2Scenes[0])
	if err != nil {
		t.Fatal(err)
	}
	defer rResp.Body.Close()
	var rNext struct {
		Available bool `json:"available"`
	}
	_ = json.NewDecoder(rResp.Body).Decode(&rNext)
	if rNext.Available {
		t.Fatalf("Reality offered later retry when pinned earliest attempt was hidden/failed")
	}
}

// HIGH #4: Preserve null/missing judge overall across JudgeReport serialization & client.Submit,
// and validate source run_id binding on upload before assigning a new cloud run ID.
func TestFix2High4NullJudgeSerializationAndSourceRunIDBinding(t *testing.T) {
	src, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dst, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true

	// Create 5 local passing Suite 2.0 runs with {"overall": null} judge.json
	var srcIDs []string
	for _, sc := range canonicalV2Scenes {
		id := seedV22Run(t, src, v22FixtureOpts{
			Task: sc, Model: "org/null-judge-upload", WallS: 300,
			StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
			Usage: &runstore.UsageInfo{CostUSD: 0.2, CostSource: "harness"},
			Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		})
		b, err := src.Load(id)
		if err != nil {
			t.Fatal(err)
		}
		rawNullJudge := fmt.Sprintf(`{"run_id":%q,"judge_model":"judge/neutral","overall":null,"summary":"incomplete"}`, id)
		if err := os.WriteFile(filepath.Join(b.Dir, "judge.json"), []byte(rawNullJudge), 0o644); err != nil {
			t.Fatal(err)
		}
		srcIDs = append(srcIDs, id)
	}

	// Verify JudgeReport MarshalJSON preserves "overall": null losslessly
	b0, err := src.Load(srcIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if b0.Judge == nil || !b0.Judge.OverallMissing {
		t.Fatalf("expected OverallMissing=true on loaded null judge, got %+v", b0.Judge)
	}
	wireBytes, err := json.Marshal(b0.Judge)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wireBytes), `"overall":null`) {
		t.Fatalf("JudgeReport.MarshalJSON lost null overall: %s", string(wireBytes))
	}

	// Start cloud destination server
	cloudSrv := server.New(server.Options{Store: dst, AllowSubmit: true})
	defer cloudSrv.Close()
	cloudTS := httptest.NewServer(cloudSrv.Handler())
	defer cloudTS.Close()

	// 1. Submitting a bundle with null judge via client.Submit MUST fail with HTTP 400 (never become 5/5 judged!)
	if _, err := client.Submit(cloudTS.URL, "", b0); err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("expected client.Submit of null judge to fail with HTTP 400, got %v", err)
	}

	// 2. Submitting a bundle with a mismatched judge run_id MUST fail with HTTP 400 before assigning a new ID!
	bWrong := b0
	bWrong.Judge = &runstore.JudgeReport{
		RunID:      "r-rain-window/some-other-run",
		JudgeModel: "judge/neutral",
		Overall:    95,
		Summary:    "stolen report",
	}
	if _, err := client.Submit(cloudTS.URL, "", bWrong); err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("expected client.Submit with mismatched judge run_id to fail with HTTP 400, got %v", err)
	}

	// 3. Submitting 5 unjudged bundles (Judge: nil) stays 0/5 judged with full bounds (2,677..8,877 or 6,200 wide)!
	for _, id := range srcIDs {
		b, err := src.Load(id)
		if err != nil {
			t.Fatal(err)
		}
		b.Judge = nil
		if _, err := client.Submit(cloudTS.URL, "", b); err != nil {
			t.Fatalf("unjudged client.Submit(%s) failed: %v", id, err)
		}
	}
	lbCloud, _ := fetchV22LB(t, cloudTS.URL, "?suite=2.0")
	if len(lbCloud.Rows) != 1 {
		t.Fatalf("expected 1 cloud row, got %d", len(lbCloud.Rows))
	}
	r := lbCloud.Rows[0]
	if r.JudgeCount != 0 || r.ScoreHigh-r.ScoreLow != 6200 || r.Eligible ||
		slices.Contains(r.Badges, "overall") || slices.Contains(r.Badges, "visual_craft") || slices.Contains(r.Badges, "value_55") {
		t.Fatalf("unjudged cloud row should stay 0/5 judged with full 6200 bounds and no overall/craft/value badges: %+v", r)
	}
}

// HIGH #5: RFC3339Nano replayable vote cutoffs & consistent whitespace trimming on task/suite.
func TestFix2High5RFC3339NanoCutoffReplayAndConsistentTaskTrimming(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	rt := true
	id := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "org/subsec-model", WallS: 300,
		StartedAt: base.Add(-10 * time.Minute), EndedAt: base.Add(-5 * time.Minute),
		Usage: &runstore.UsageInfo{CostUSD: 0.2, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 80},
	})

	// Vote at +250ms with space-padded task & suite_version
	if err := st.AppendRealityVote(runstore.RealityVote{
		ID:           "rv-subsec",
		SuiteVersion: " 2.0 ",
		Task:         " r-rain-window ",
		ClipID:       id,
		Guess:        "real",
		Voter:        "v-subsec",
		VoterTier:    runstore.VoterTierPublicPasskey,
		CreatedAt:    base.Add(250 * time.Millisecond),
	}); err != nil {
		t.Fatal(err)
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Query at +500ms -> published vote_cutoff_at MUST include sub-second precision (.5Z)
	cutoff500 := base.Add(500 * time.Millisecond).Format(time.RFC3339Nano)
	lbFull, _ := fetchV22LB(t, ts.URL, "?suite=2.0&vote_cutoff="+url.QueryEscape(cutoff500))
	if !strings.Contains(lbFull.VoteCutoffAt, ".") {
		t.Fatalf("published vote_cutoff_at truncated sub-second precision: %q", lbFull.VoteCutoffAt)
	}
	if len(lbFull.Rows) != 1 || lbFull.Rows[0].SceneScores[0].ScoreTuring != 89 {
		t.Fatalf("expected T=89 on full board at +500ms, got %+v", lbFull.Rows)
	}

	// Replay the published vote_cutoff_at on task view (normal + space-padded) and run detail -> MUST stay T=89!
	for _, q := range []string{
		"?suite=2.0&task=r-rain-window&vote_cutoff=" + url.QueryEscape(lbFull.VoteCutoffAt),
		"?suite=2.0&task=" + url.QueryEscape(" r-rain-window ") + "&vote_cutoff=" + url.QueryEscape(lbFull.VoteCutoffAt),
	} {
		lbTask, _ := fetchV22LB(t, ts.URL, q)
		if len(lbTask.Rows) != 1 || lbTask.Rows[0].ScoreTuring != 89 {
			t.Fatalf("replayed cutoff on %s lost sub-second/padded vote: %+v", q, lbTask.Rows)
		}
	}

	resp, err := http.Get(ts.URL + "/api/v1/runs/" + id + "?scoring=v2.2&vote_cutoff=" + url.QueryEscape(lbFull.VoteCutoffAt))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var detail struct {
		Score struct {
			Turing       int    `json:"turing"`
			VoteCutoffAt string `json:"vote_cutoff_at"`
		} `json:"score"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		t.Fatal(err)
	}
	if detail.Score.Turing != 89 || !strings.Contains(detail.Score.VoteCutoffAt, ".") {
		t.Fatalf("detail replay lost T=89 or sub-second cutoff: %+v", detail.Score)
	}
}

// HIGH #6: Independent local-only evidence on upload (bare energy_wh never becomes local) AND
// shared_batch energy reconciliation against suite_energy_wh.
func TestFix2High6IndependentLocalEvidenceAndSharedEnergyReconciliation(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: st, AllowSubmit: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	now := time.Now().UTC()
	rt := true

	// 1. Upload 5 Suite 2.0 runs via HTTP POST with ONLY energy_wh=10 (no is_local / endpoint_locality!)
	for _, sc := range canonicalV2Scenes {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		metaJSON, _ := json.Marshal(runstore.RunMeta{
			Task:         sc,
			SuiteVersion: "2.0",
			User:         "u1",
			Harness:      "h1",
			Model:        "acme/cloud-with-bare-wh",
			StartedAt:    now.Add(-10 * time.Minute),
			EndedAt:      now.Add(-5 * time.Minute),
			WallSeconds:  300,
			Energy:       &runstore.EnergyInfo{EnergyWh: 10},
		})
		evalJSON, _ := json.Marshal(runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt})
		judgeJSON, _ := json.Marshal(runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 85, Summary: "ok"})
		_ = mw.WriteField("meta", string(metaJSON))
		_ = mw.WriteField("eval", string(evalJSON))
		_ = mw.WriteField("judge", string(judgeJSON))
		_ = mw.Close()
		resp, err := http.Post(ts.URL+"/api/v1/submissions", mw.FormDataContentType(), &body)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("upload bare-wh scene %s failed: HTTP %d", sc, resp.StatusCode)
		}
	}

	// 2. Seed 5 verified-local runs in shared_batch with 5x1 Wh allocations against 100 Wh suite_energy_wh (UNRECONCILED!)
	var unrecIDs []string
	for _, sc := range canonicalV2Scenes {
		id := seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "org/unreconciled-shared", IsLocal: true, EndpointLocality: "local", WallS: 300,
			StartedAt:     now.Add(-10 * time.Minute),
			EndedAt:       now.Add(-5 * time.Minute),
			Orchestration: &runstore.OrchestrationInfo{SuiteID: "shared-unrec"},
			Energy:        &runstore.EnergyInfo{EnergyWh: 1.0, SuiteEnergyWh: 100.0, SharedBatch: true, Source: "nvidia-smi"},
			Eval:          &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge:         &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 85},
		})
		unrecIDs = append(unrecIDs, id)
	}

	// 3. Control: 5 verified-local runs in shared_batch with 5x20 Wh allocations against 100 Wh suite_energy_wh (RECONCILED!)
	for _, sc := range canonicalV2Scenes {
		seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "org/reconciled-shared", IsLocal: true, EndpointLocality: "local", WallS: 300,
			StartedAt:     now.Add(-10 * time.Minute),
			EndedAt:       now.Add(-5 * time.Minute),
			Orchestration: &runstore.OrchestrationInfo{SuiteID: "shared-ok"},
			Energy:        &runstore.EnergyInfo{EnergyWh: 20.0, SuiteEnergyWh: 100.0, SharedBatch: true, Source: "nvidia-smi"},
			Eval:          &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge:         &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 85},
		})
	}

	lb, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
	byModel := map[string]server.LeaderboardRow{}
	for _, r := range lb.Rows {
		byModel[r.Model] = r
	}

	bare := byModel["acme/cloud-with-bare-wh"]
	if bare.IsLocal || bare.ScoreEfficiency != 0 || bare.Eligible ||
		slices.Contains(bare.Badges, "overall") || slices.Contains(bare.Badges, "value_55") ||
		slices.Contains(bare.Badges, "lowest_spend") || slices.Contains(bare.Badges, "best_local") {
		t.Fatalf("bare energy_wh upload must NOT become local or earn E/Overall/Value/Spend/BestLocal: local=%v E=%d elig=%v badges=%v",
			bare.IsLocal, bare.ScoreEfficiency, bare.Eligible, bare.Badges)
	}

	unrec := byModel["local/unreconciled-shared"]
	if unrec.SystemKey == "" {
		t.Fatalf("missing local/unreconciled-shared row in %v", byModel)
	}
	if unrec.ScoreEfficiency != 0 || unrec.CostBasis != "unverified" || unrec.CostCoverage != "0/5" || unrec.Eligible ||
		slices.Contains(unrec.Badges, "overall") || slices.Contains(unrec.Badges, "value_55") ||
		slices.Contains(unrec.Badges, "lowest_spend") || slices.Contains(unrec.Badges, "lowest_spend_electricity") {
		t.Fatalf("unreconciled 5x1Wh vs 100Wh shared batch must get E=0 unverified & no Spend/Value/Overall awards: E=%d basis=%q cov=%q elig=%v badges=%v",
			unrec.ScoreEfficiency, unrec.CostBasis, unrec.CostCoverage, unrec.Eligible, unrec.Badges)
	}
	if math.Abs(unrec.TotalEnergyWh-100.0) > 1e-6 || math.Abs(unrec.TotalAttemptedEnergyWh-100.0) > 1e-6 || math.Abs(unrec.TotalAttemptedCostUSD-0.015) > 1e-6 {
		t.Fatalf("unreconciled shared batch must expose true metered 100Wh / $0.015 attempted: totalWh=%v attWh=%v attUSD=%v",
			unrec.TotalEnergyWh, unrec.TotalAttemptedEnergyWh, unrec.TotalAttemptedCostUSD)
	}

	// Detail endpoint must also flag unreconciled shared batch as E=0 unverified
	dResp, err := http.Get(ts.URL + "/api/v1/runs/" + unrecIDs[0] + "?scoring=v2.2")
	if err != nil {
		t.Fatal(err)
	}
	defer dResp.Body.Close()
	var dOut struct {
		Score struct {
			Efficiency int    `json:"efficiency"`
			CostBasis  string `json:"cost_basis"`
			CostValid  bool   `json:"cost_valid"`
		} `json:"score"`
	}
	_ = json.NewDecoder(dResp.Body).Decode(&dOut)
	if dOut.Score.Efficiency != 0 || dOut.Score.CostValid || dOut.Score.CostBasis != "unverified" {
		t.Fatalf("detail endpoint failed to reject unreconciled shared batch: %+v", dOut.Score)
	}

	rec := byModel["local/reconciled-shared"]
	if rec.SystemKey == "" {
		t.Fatalf("missing local/reconciled-shared row in %v", byModel)
	}
	if !rec.Eligible || rec.ScoreEfficiency == 0 || math.Abs(rec.TotalCostUSD-0.015) > 1e-6 {
		t.Fatalf("reconciled 5x20Wh == 100Wh shared batch should be eligible at $0.015: elig=%v E=%d cost=%v",
			rec.Eligible, rec.ScoreEfficiency, rec.TotalCostUSD)
	}
}

// HIGH #7: Strict Open Weights license (reject unlicensed private/paid repo), verified local across
// all selected runs (reject GPU string alone), and strict SuiteBatchRecord verification.
func TestFix2High7StrictOpenWeightsLocalityAndBatchManifestVerification(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true

	// 1. Unlicensed private/paid repo + HardwareGPUs string alone (NO WeightsLicense, NO IsLocal/EndpointLocality!)
	for _, sc := range canonicalV2Scenes {
		seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "vendor/paid-model", WallS: 300,
			StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
			Usage:  &runstore.UsageInfo{CostUSD: 0.25, CostSource: "harness"},
			Recipe: &runstore.RecipeInfo{ID: "paid-rec", WeightsRepo: "private/paid", HardwareGPUs: "1x RTX 4090"},
			Eval:   &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge:  &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 90},
		})
	}

	// 2. Partial license: only 4/5 scenes carry Apache-2.0 -> MUST NOT be IsOpenWeights!
	for i, sc := range canonicalV2Scenes {
		lic := "Apache-2.0"
		if i == 4 {
			lic = ""
		}
		seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "org/partial-lic-model", IsLocal: true, EndpointLocality: "local", WallS: 300,
			StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
			Usage:  &runstore.UsageInfo{CostUSD: 0.25, CostSource: "harness", IsLocal: true},
			Recipe: &runstore.RecipeInfo{ID: "part-rec", WeightsLicense: lic},
			Eval:   &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge:  &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 85},
		})
	}

	// 3. Contradictory SuiteBatchRecord manifests:
	//    (a) failed 1.0 result, (b) mismatched harness/model, (c) disjoint time window
	seedBadBatch := func(model, suiteID string, mutate func(*runstore.SuiteBatchRecord)) {
		batchStart := now.Add(-10 * time.Minute)
		var results []runstore.SuiteBatchResult
		for _, sc := range canonicalV2Scenes {
			id := seedV22Run(t, st, v22FixtureOpts{
				Task: sc, Harness: "harness-real", Model: model, WallS: 200,
				StartedAt:     batchStart,
				EndedAt:       batchStart.Add(200 * time.Second),
				Usage:         &runstore.UsageInfo{CostUSD: 0.2, CostSource: "harness"},
				Orchestration: &runstore.OrchestrationInfo{SuiteID: suiteID, SuiteWallSeconds: 210},
				Eval:          &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
				Judge:         &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 80},
			})
			results = append(results, runstore.SuiteBatchResult{
				Scene: sc, RunID: id, SuiteVersion: "2.0", Passed: true, WallS: 200,
			})
		}
		rec := runstore.SuiteBatchRecord{
			SuiteID:           suiteID,
			SuiteVersion:      "2.0",
			Harness:           "harness-real",
			Model:             model,
			Concurrency:       5,
			StartedAt:         batchStart,
			EndedAt:           batchStart.Add(210 * time.Second),
			CodingWallSeconds: 210,
			Results:           results,
		}
		mutate(&rec)
		if err := st.SaveSuiteBatch(rec); err != nil {
			t.Fatal(err)
		}
	}
	seedBadBatch("org/bad-batch-v1fail", "batch-v1fail", func(r *runstore.SuiteBatchRecord) {
		r.Results[0].Passed = false
		r.Results[0].SuiteVersion = "1.0"
	})
	seedBadBatch("org/bad-batch-mismatch", "batch-mismatch", func(r *runstore.SuiteBatchRecord) {
		r.Harness = "other-harness"
		r.Model = "other/model"
	})
	seedBadBatch("org/bad-batch-disjoint", "batch-disjoint", func(r *runstore.SuiteBatchRecord) {
		r.StartedAt = now.Add(-5 * time.Hour)
		r.EndedAt = now.Add(-5*time.Hour + 210*time.Second)
	})

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	lb, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
	byModel := map[string]server.LeaderboardRow{}
	for _, r := range lb.Rows {
		byModel[r.Model] = r
	}
	catByID := map[string]server.OutlierCategory{}
	for _, c := range lb.Categories {
		catByID[c.ID] = c
	}

	paid := byModel["vendor/paid-model"]
	if paid.IsOpenWeights || paid.IsLocal {
		t.Fatalf("unlicensed private/paid repo + GPU string must NOT be OpenWeights or Local: open=%v local=%v",
			paid.IsOpenWeights, paid.IsLocal)
	}
	if len(catByID["best_open_weights"].Winners) != 0 {
		t.Fatalf("best_open_weights must have 0 winners when no config has allowlisted license across all 5 runs: %+v",
			catByID["best_open_weights"].Winners)
	}
	for _, w := range catByID["best_local"].Winners {
		if w.Model == "vendor/paid-model" {
			t.Fatalf("GPU string alone must NOT win best_local: %+v", w)
		}
	}
	if byModel["org/partial-lic-model"].IsOpenWeights {
		t.Fatalf("4/5 licensed config must NOT be IsOpenWeights")
	}
	for _, badM := range []string{"org/bad-batch-v1fail", "org/bad-batch-mismatch", "org/bad-batch-disjoint"} {
		if byModel[badM].SuiteWallVerified {
			t.Fatalf("contradictory manifest %s must NOT be suite_wall_verified", badM)
		}
	}
	if len(catByID["fastest_suite"].Winners) != 0 {
		t.Fatalf("contradictory manifests must NOT win fastest_suite: %+v", catByID["fastest_suite"].Winners)
	}
}

// HIGH #8: Official competitive ranks (>=1) strictly require 5/5 canonical passes in a non-provisional
// comparable cohort (single-task previews and disjoint cross-panel boards stay rank=0, competitive=false).
func TestFix2High8CompetitiveRanksRequire5CanonicalPassesAndComparableCohort(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rt := true

	// 1. Single stored passing run queried via ?task=r-rain-window -> MUST be preview (eligible=false, competitive=false, rank=0)
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "org/single-pass", WallS: 300,
		StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
		Usage: &runstore.UsageInfo{CostUSD: 0.2, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge: &runstore.JudgeReport{JudgeModel: "judge/panel-a", Overall: 85},
	})

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	lbSingle, _ := fetchV22LB(t, ts.URL, "?suite=2.0&task=r-rain-window")
	if len(lbSingle.Rows) != 1 {
		t.Fatalf("expected 1 row on single-task view, got %d", len(lbSingle.Rows))
	}
	sr := lbSingle.Rows[0]
	if sr.Eligible || sr.Competitive || sr.Rank != 0 || sr.RankBest != 0 || sr.RankWorst != 0 {
		t.Fatalf("single-task preview must NOT receive official rank: elig=%v comp=%v rank=%d[%d-%d]",
			sr.Eligible, sr.Competitive, sr.Rank, sr.RankBest, sr.RankWorst)
	}

	// 2. Two full 5/5 configs with DISJOINT judge panels -> provisional=true, competitive=false, rank=0!
	for _, cfg := range []struct {
		model, judge string
		j            float64
	}{
		{"org/full-a", "judge/panel-a", 90},
		{"org/full-b", "judge/panel-b", 80},
	} {
		for _, sc := range canonicalV2Scenes {
			seedV22Run(t, st, v22FixtureOpts{
				Task: sc, Model: cfg.model, WallS: 300,
				StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
				Usage: &runstore.UsageInfo{CostUSD: 0.2, CostSource: "harness"},
				Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
				Judge: &runstore.JudgeReport{JudgeModel: cfg.judge, Overall: cfg.j},
			})
		}
	}
	lbCross, _ := fetchV22LB(t, ts.URL, "?suite=2.0&complete=1")
	if !lbCross.Provisional || len(lbCross.Rows) != 2 {
		t.Fatalf("expected provisional cross-panel board with 2 complete rows, got prov=%v rows=%d", lbCross.Provisional, len(lbCross.Rows))
	}
	if lbCross.Rows[0].Score <= lbCross.Rows[1].Score {
		t.Fatalf("provisional cross-panel rows should still be sorted by score DESC")
	}
	for _, r := range lbCross.Rows {
		if r.Competitive || r.Rank != 0 || r.RankBest != 0 || r.RankWorst != 0 {
			t.Fatalf("provisional cross-panel row %s must stay rank=0 competitive=false: comp=%v rank=%d[%d-%d]",
				r.Model, r.Competitive, r.Rank, r.RankBest, r.RankWorst)
		}
	}
}

// MEDIUM #1, #2, #3: Nullable missing row telemetry on Suite 2.0, validated detail judge & binary Reality
// evidence, and RT / verified-batch filtering applied BEFORE categories and Pareto frontier.
func TestFix2Medium1To3APIMissingnessDetailEvidenceAndCategoryControls(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	rtFalse := false

	// 1. Suite 2.0 run missing wall, FPS, energy, and cost -> explicit JSON nulls (NOT 0 or omitted!)
	idMiss := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "org/all-missing", WallS: 0,
		StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
		Eval: &runstore.EvalReport{Passed: true, AvgFPS: 0, Realtime: &rtFalse},
	})
	// Attach a null-overall judge.json directly on disk + a verified binary Reality vote
	bMiss, _ := st.Load(idMiss)
	_ = os.WriteFile(filepath.Join(bMiss.Dir, "judge.json"),
		[]byte(fmt.Sprintf(`{"run_id":%q,"judge_model":"judge/neutral","overall":null,"summary":"null grade"}`, idMiss)), 0o644)
	_ = st.AppendRealityVote(runstore.RealityVote{
		ID: "rv-bin-1", SuiteVersion: "2.0", Task: "r-rain-window", ClipID: idMiss,
		Guess: "real", Voter: "v-bin", VoterTier: runstore.VoterTierPublicPasskey, CreatedAt: now.Add(-1 * time.Minute),
	})

	// 2. Full 5/5 non-RT, non-batch config that would win Value & Pareto on unfiltered board
	for _, sc := range canonicalV2Scenes {
		seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "org/slow-non-rt-no-batch", WallS: 300,
			StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-5 * time.Minute),
			Usage: &runstore.UsageInfo{CostUSD: 0.25, CostSource: "harness"},
			Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 20, Realtime: &rtFalse},
			Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 80},
		})
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// MEDIUM #1: Check raw JSON for org/all-missing on Suite 2.0
	_, rawLB := fetchV22LB(t, ts.URL, "?suite=2.0")
	foundMiss := false
	for _, item := range rawLB["rows"].([]any) {
		rm := item.(map[string]any)
		if rm["model"] != "org/all-missing" {
			continue
		}
		foundMiss = true
		for _, field := range []string{"avg_wall_s", "total_wall_s", "avg_fps", "p95_frame_ms", "avg_energy_wh", "total_energy_wh", "avg_cost_usd", "total_cost_usd"} {
			val, exists := rm[field]
			if !exists {
				t.Fatalf("MEDIUM #1: Suite 2.0 row omitted missing field %q", field)
			}
			if val != nil {
				t.Fatalf("MEDIUM #1: Suite 2.0 row field %q = %v, want explicit null", field, val)
			}
		}
	}
	if !foundMiss {
		t.Fatalf("expected org/all-missing row in leaderboard")
	}

	// MEDIUM #2: Run detail must return judge=null (not Rubric 0.0) and positive binary Reality evidence (T=89, reality_votes=1)
	dResp, err := http.Get(ts.URL + "/api/v1/runs/" + idMiss + "?scoring=v2.2")
	if err != nil {
		t.Fatal(err)
	}
	defer dResp.Body.Close()
	var detail map[string]any
	if err := json.NewDecoder(dResp.Body).Decode(&detail); err != nil {
		t.Fatal(err)
	}
	if detail["judge"] != nil {
		t.Fatalf("MEDIUM #2: Suite 2.0 detail must return judge=null for invalid/null judge report, got %v", detail["judge"])
	}
	scMap := detail["score"].(map[string]any)
	if scMap["judge_valid"] != false || scMap["judge_score"] != nil {
		t.Fatalf("MEDIUM #2: expected judge_valid=false judge_score=null, got %v", scMap)
	}
	if scMap["reality_votes"] != float64(1) || scMap["fooled_count"] != float64(1) || scMap["turing"] != float64(89) {
		t.Fatalf("MEDIUM #2: expected binary Reality vote evidence (reality_votes=1 fooled=1 turing=89), got %v", scMap)
	}

	// MEDIUM #3: ?realtime=1 and ?batch_only=1 match 0 AI rows -> categories & pareto_frontier_configs MUST be empty!
	for _, q := range []string{"?suite=2.0&realtime=1", "?suite=2.0&batch_only=1"} {
		lbEmpty, _ := fetchV22LB(t, ts.URL, q)
		if len(lbEmpty.Rows) != 0 {
			t.Fatalf("MEDIUM #3: expected 0 AI rows for %s, got %d", q, len(lbEmpty.Rows))
		}
		if len(lbEmpty.Categories) != 0 || len(lbEmpty.ParetoFrontierConfigs) != 0 {
			t.Fatalf("MEDIUM #3: %s returned 0 AI rows but retained categories=%d pareto=%d",
				q, len(lbEmpty.Categories), len(lbEmpty.ParetoFrontierConfigs))
		}
	}
}

func TestV22Round3HiddenAndStarterUnmodifiedSuppression(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	rt := true
	judge := &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 92}

	// Config A: first attempt on scene 0 has Passed=true AND StarterUnmodified=true + visible retry + 4 passing scenes.
	seedV22Run(t, st, v22FixtureOpts{
		Task: canonicalV2Scenes[0], Model: "org/starter-trick", WallS: 200,
		StartedAt: now.Add(-20 * time.Minute), EndedAt: now.Add(-20*time.Minute + 200*time.Second),
		Usage:  &runstore.UsageInfo{CostUSD: 2.0, CostSource: "harness"},
		Energy: &runstore.EnergyInfo{EnergyWh: 9.0, Source: "nvidia-smi"},
		Eval:   &runstore.EvalReport{Passed: true, StarterUnmodified: true, AvgFPS: 120, Realtime: &rt},
		Judge:  judge,
	})
	// Visible passing retry on scene 0 (must NOT replace earlier pinned starter_unmodified attempt!)
	seedV22Run(t, st, v22FixtureOpts{
		Task: canonicalV2Scenes[0], Model: "org/starter-trick", WallS: 210,
		StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-10*time.Minute + 210*time.Second),
		Usage: &runstore.UsageInfo{CostUSD: 1.0, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge: judge,
	})
	for _, sc := range canonicalV2Scenes[1:] {
		seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "org/starter-trick", WallS: 200,
			StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-10*time.Minute + 200*time.Second),
			Usage: &runstore.UsageInfo{CostUSD: 1.0, CostSource: "harness"},
			Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge: judge,
		})
	}

	// Config B: normal hidden failure on scene 0 with 127 FPS, 428s, $7, 15 Wh + visible retry ($1) + 4 passing scenes.
	seedV22Run(t, st, v22FixtureOpts{
		Task: canonicalV2Scenes[0], Model: "org/hidden-fail", WallS: 428,
		StartedAt: now.Add(-20 * time.Minute), EndedAt: now.Add(-20*time.Minute + 428*time.Second),
		Usage:  &runstore.UsageInfo{CostUSD: 7.0, CostSource: "harness"},
		Energy: &runstore.EnergyInfo{EnergyWh: 15.0, Source: "nvidia-smi"},
		Eval:   &runstore.EvalReport{Passed: false, AvgFPS: 127, Realtime: &rt, FailureReason: "secret fail"},
	})
	seedV22Run(t, st, v22FixtureOpts{
		Task: canonicalV2Scenes[0], Model: "org/hidden-fail", WallS: 200,
		StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-10*time.Minute + 200*time.Second),
		Usage: &runstore.UsageInfo{CostUSD: 1.0, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge: judge,
	})
	for _, sc := range canonicalV2Scenes[1:] {
		seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "org/hidden-fail", WallS: 200,
			StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-10*time.Minute + 200*time.Second),
			Usage: &runstore.UsageInfo{CostUSD: 1.0, CostSource: "harness"},
			Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge: judge,
		})
	}

	// 1. Public mode (ValidRunsOnly=true)
	pubSrv := server.New(server.Options{Store: st, ValidRunsOnly: true})
	defer pubSrv.Close()
	pubTS := httptest.NewServer(pubSrv.Handler())
	defer pubTS.Close()

	pubLB, rawMap := fetchV22LB(t, pubTS.URL, "?suite=2.0")
	for _, cat := range pubLB.Categories {
		if cat.ID == "overall" && len(cat.Winners) > 0 {
			t.Fatalf("hidden/starter_unmodified rows must NOT win Overall: %+v", cat.Winners)
		}
	}
	for _, rawRow := range rawMap["rows"].([]any) {
		rm := rawRow.(map[string]any)
		model := rm["model"].(string)
		if rm["scenes_passed"] != float64(4) || rm["eligible"] != false || rm["competitive"] != false || rm["rank"] != float64(0) {
			t.Fatalf("%s in public mode: passed=%v eligible=%v competitive=%v rank=%v, want 4/false/false/0",
				model, rm["scenes_passed"], rm["eligible"], rm["competitive"], rm["rank"])
		}
		selIDs := rm["selected_run_ids"].([]any)
		if len(selIDs) != 4 {
			t.Fatalf("%s expected 4 visible selected_run_ids, got %d", model, len(selIDs))
		}
		sc0 := rm["scene_scores"].([]any)[0].(map[string]any)
		if sc0["completed"] != true || sc0["passed"] != false || sc0["score"] != float64(0) {
			t.Fatalf("%s hidden slot 0 must stay pinned with score=0 passed=false: %v", model, sc0)
		}
		for _, field := range []string{"avg_fps", "wall_s", "cost_usd", "cost_effective_usd", "energy_wh", "judge_score"} {
			if sc0[field] != nil {
				t.Fatalf("%s hidden slot 0 leaked measurement %q = %v (want null)", model, field, sc0[field])
			}
		}
		if model == "org/hidden-fail" {
			if rm["total_attempted_cost_usd"] != float64(12) {
				t.Fatalf("org/hidden-fail total_attempted_cost_usd=%v, want 12", rm["total_attempted_cost_usd"])
			}
			if rm["total_attempted_energy_wh"] != float64(15) {
				t.Fatalf("org/hidden-fail total_attempted_energy_wh=%v, want 15", rm["total_attempted_energy_wh"])
			}
		}
	}

	// 2. Non-public mode (ValidRunsOnly=false): starter_unmodified=true MUST STILL not pass or win!
	devSrv := server.New(server.Options{Store: st, ValidRunsOnly: false})
	defer devSrv.Close()
	devTS := httptest.NewServer(devSrv.Handler())
	defer devTS.Close()

	devLB, _ := fetchV22LB(t, devTS.URL, "?suite=2.0")
	for _, r := range devLB.Rows {
		if r.Model == "org/starter-trick" {
			if r.ScenesPassed != 4 || r.Eligible || r.Competitive || r.Rank != 0 {
				t.Fatalf("starter_unmodified=true must NOT pass even in non-public mode: %+v", r)
			}
		}
	}
}

func TestV22Round3UnboundJudgeUploadStaysUnjudged(t *testing.T) {
	src, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dst, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srcSrv := server.New(server.Options{Store: src})
	defer srcSrv.Close()
	srcTS := httptest.NewServer(srcSrv.Handler())
	defer srcTS.Close()

	dstSrv := server.New(server.Options{Store: dst, AllowSubmit: true})
	defer dstSrv.Close()
	dstTS := httptest.NewServer(dstSrv.Handler())
	defer dstTS.Close()

	now := time.Now().UTC().Truncate(time.Second)
	rt := true
	var unboundBundles []runstore.RunBundle
	var boundBundles []runstore.RunBundle

	for _, sc := range canonicalV2Scenes {
		// Unbound judge: source meta has ID, judge.run_id is blank!
		idU := seedV22Run(t, src, v22FixtureOpts{
			Task: sc, Model: "org/unbound-judge", WallS: 200,
			StartedAt: now.Add(-5 * time.Minute), EndedAt: now.Add(-5*time.Minute + 200*time.Second),
			Usage: &runstore.UsageInfo{CostUSD: 0.2, CostSource: "harness"},
			Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		})
		bU, _ := src.Load(idU)
		_ = src.SaveJudge(bU.Dir, runstore.JudgeReport{
			RunID: "", JudgeModel: "judge/neutral", Overall: 95, Summary: "unbound",
		})
		bU, _ = src.Load(idU)
		unboundBundles = append(unboundBundles, bU)

		// Bound judge: judge.run_id matches source meta.ID!
		idB := seedV22Run(t, src, v22FixtureOpts{
			Task: sc, Model: "org/bound-judge", WallS: 200,
			StartedAt: now.Add(-5 * time.Minute), EndedAt: now.Add(-5*time.Minute + 200*time.Second),
			Usage: &runstore.UsageInfo{CostUSD: 0.2, CostSource: "harness"},
			Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 85, Summary: "bound"},
		})
		bB, _ := src.Load(idB)
		boundBundles = append(boundBundles, bB)
	}

	// Local check: unbound-judge is 0/5 judged
	localLB, _ := fetchV22LB(t, srcTS.URL, "?suite=2.0")
	for _, r := range localLB.Rows {
		if r.Model == "org/unbound-judge" && (r.JudgeCount != 0 || r.Eligible || r.Rank != 0) {
			t.Fatalf("expected 0/5 judged locally for unbound-judge, got %+v", r)
		}
	}

	// Upload all unbound bundles via client.Submit
	for _, b := range unboundBundles {
		if _, err := client.Submit(dstTS.URL, "", b); err != nil {
			t.Fatalf("client.Submit unbound: %v", err)
		}
	}
	// Cloud check: MUST STILL be 0/5 judged, rank 0, NOT Overall!
	cloudLB1, _ := fetchV22LB(t, dstTS.URL, "?suite=2.0")
	if len(cloudLB1.Rows) != 1 || cloudLB1.Rows[0].JudgeCount != 0 || cloudLB1.Rows[0].Eligible || cloudLB1.Rows[0].Rank != 0 {
		t.Fatalf("blank judge.run_id MUST NOT become valid on upload: %+v", cloudLB1.Rows)
	}
	for _, cat := range cloudLB1.Categories {
		if cat.ID == "overall" && len(cat.Winners) > 0 {
			t.Fatalf("unbound uploaded judge won Overall: %+v", cat.Winners)
		}
	}

	// Upload all properly bound bundles via client.Submit -> rebinds and scores 5/5!
	for _, b := range boundBundles {
		if _, err := client.Submit(dstTS.URL, "", b); err != nil {
			t.Fatalf("client.Submit bound: %v", err)
		}
	}
	cloudLB2, _ := fetchV22LB(t, dstTS.URL, "?suite=2.0")
	var foundBound bool
	for _, r := range cloudLB2.Rows {
		if r.Model == "org/bound-judge" {
			foundBound = true
			if r.JudgeCount != 5 || !r.Eligible || r.Rank != 1 {
				t.Fatalf("bound uploaded judge should score 5/5 rank 1, got %+v", r)
			}
		}
	}
	if !foundBound {
		t.Fatalf("expected org/bound-judge on cloud leaderboard")
	}
}

func TestV22Round3ModelPrefixLocalityDoesNotPromoteOnUpload(t *testing.T) {
	src, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dst, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dstSrv := server.New(server.Options{Store: dst, AllowSubmit: true})
	defer dstSrv.Close()
	dstTS := httptest.NewServer(dstSrv.Handler())
	defer dstTS.Close()

	now := time.Now().UTC().Truncate(time.Second)
	rt := true
	for _, model := range []string{"local/prefix-only", "ollama/prefix-only"} {
		for _, sc := range canonicalV2Scenes {
			id := seedV22Run(t, src, v22FixtureOpts{
				Task: sc, Model: model, IsLocal: false, WallS: 200,
				StartedAt: now.Add(-5 * time.Minute), EndedAt: now.Add(-5*time.Minute + 200*time.Second),
				Energy: &runstore.EnergyInfo{EnergyWh: 10.0, Source: "nvidia-smi"},
				Eval:   &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
				Judge:  &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 85},
			})
			b, _ := src.Load(id)
			res, err := client.Submit(dstTS.URL, "", b)
			if err != nil || !res.OK {
				t.Fatalf("Submit(%s): err=%v res=%+v", model, err, res)
			}
			stored, err := dst.Load(res.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.Meta.IsLocal {
				t.Fatalf("upload promoted %s meta.IsLocal to true without explicit local provenance", model)
			}
		}
	}

	lb, _ := fetchV22LB(t, dstTS.URL, "?suite=2.0")
	for _, r := range lb.Rows {
		if r.ScoreEfficiency != 0 || r.CostBasis != "missing" || r.Eligible || r.Rank != 0 {
			t.Fatalf("prefix-only %s changed scoring on upload: E=%d basis=%q eligible=%v rank=%d",
				r.Model, r.ScoreEfficiency, r.CostBasis, r.Eligible, r.Rank)
		}
	}
	for _, cat := range lb.Categories {
		if (cat.ID == "best_local" || strings.HasPrefix(cat.ID, "value_") || cat.ID == "overall") && len(cat.Winners) > 0 {
			t.Fatalf("prefix-only uploaded run must NOT win %s: %+v", cat.ID, cat.Winners)
		}
	}
}

func TestV22Round3CanonicalSharedEnergyReconciliationSuiteJSONAndCustomMask(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	rt := true
	judge := &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 85}

	// 1. Explicit 5x1 Wh vs 100 Wh + 95 Wh custom task in the SAME suite_id -> MUST STAY UNRECONCILED!
	var customMaskFirstID string
	for i, sc := range canonicalV2Scenes {
		id := seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "org/custom-mask", IsLocal: true, EndpointLocality: "local", WallS: 200,
			StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-10*time.Minute + 200*time.Second),
			Energy:        &runstore.EnergyInfo{EnergyWh: 1.0, SuiteEnergyWh: 100.0, SharedBatch: true, Source: "nvidia-smi"},
			Orchestration: &runstore.OrchestrationInfo{SuiteID: "suite-custom-mask", SuiteWallSeconds: 200},
			Eval:          &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge:         judge,
		})
		if i == 0 {
			customMaskFirstID = id
		}
	}
	// Custom task trying to absorb the 95 Wh deficit
	seedV22Run(t, st, v22FixtureOpts{
		Task: "custom-pad", Model: "org/custom-mask", IsLocal: true, EndpointLocality: "local", WallS: 200,
		StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-10*time.Minute + 200*time.Second),
		Energy:        &runstore.EnergyInfo{EnergyWh: 95.0, SuiteEnergyWh: 100.0, SharedBatch: true, Source: "nvidia-smi"},
		Orchestration: &runstore.OrchestrationInfo{SuiteID: "suite-custom-mask", SuiteWallSeconds: 200},
		Eval:          &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge:         judge,
	})

	// 2. Runner suite.json format omitting shared_batch & suite_energy_wh: 5x1 Wh vs suite.json 100 Wh -> UNRECONCILED!
	var runnerUnrecFirstID string
	var runnerUnrecRes []runstore.SuiteBatchResult
	for i, sc := range canonicalV2Scenes {
		id := seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "org/runner-unrec", IsLocal: true, EndpointLocality: "local", WallS: 200,
			StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-10*time.Minute + 200*time.Second),
			Energy:        &runstore.EnergyInfo{EnergyWh: 1.0, Source: "nvidia-smi"},
			Orchestration: &runstore.OrchestrationInfo{SuiteID: "suite-runner-unrec", SuiteWallSeconds: 200},
			Eval:          &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge:         judge,
		})
		if i == 0 {
			runnerUnrecFirstID = id
		}
		runnerUnrecRes = append(runnerUnrecRes, runstore.SuiteBatchResult{Scene: sc, RunID: id, SuiteVersion: "2.0", Passed: true, WallS: 200})
	}
	if err := st.SaveSuiteBatch(runstore.SuiteBatchRecord{
		SuiteID: "suite-runner-unrec", SuiteVersion: "2.0", Harness: "harness-a", Model: "org/runner-unrec",
		StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-10*time.Minute + 200*time.Second),
		CodingWallSeconds: 200, TotalWallSeconds: 200, TotalEnergyWh: 100.0, Results: runnerUnrecRes,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Valid runner suite.json format: 5x20 Wh == suite.json 100 Wh -> RECONCILED!
	var runnerOKRes []runstore.SuiteBatchResult
	for _, sc := range canonicalV2Scenes {
		id := seedV22Run(t, st, v22FixtureOpts{
			Task: sc, Model: "org/runner-ok", IsLocal: true, EndpointLocality: "local", WallS: 200,
			StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-10*time.Minute + 200*time.Second),
			Energy:        &runstore.EnergyInfo{EnergyWh: 20.0, Source: "nvidia-smi"},
			Orchestration: &runstore.OrchestrationInfo{SuiteID: "suite-runner-ok", SuiteWallSeconds: 200},
			Eval:          &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
			Judge:         judge,
		})
		runnerOKRes = append(runnerOKRes, runstore.SuiteBatchResult{Scene: sc, RunID: id, SuiteVersion: "2.0", Passed: true, WallS: 200})
	}
	if err := st.SaveSuiteBatch(runstore.SuiteBatchRecord{
		SuiteID: "suite-runner-ok", SuiteVersion: "2.0", Harness: "harness-a", Model: "org/runner-ok",
		StartedAt: now.Add(-10 * time.Minute), EndedAt: now.Add(-10*time.Minute + 200*time.Second),
		CodingWallSeconds: 200, TotalWallSeconds: 200, TotalEnergyWh: 100.0, Results: runnerOKRes,
	}); err != nil {
		t.Fatal(err)
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	lb, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
	byModel := map[string]server.LeaderboardRow{}
	for _, r := range lb.Rows {
		byModel[r.Model] = r
	}
	for _, badModel := range []string{"local/custom-mask", "local/runner-unrec"} {
		r, ok := byModel[badModel]
		if !ok {
			t.Fatalf("missing expected row %q in leaderboard (got keys: %v)", badModel, byModel)
		}
		if r.ScoreEfficiency != 0 || r.Eligible || r.CostBasis != "unverified" {
			t.Fatalf("%s must be unreconciled (E=0, unverified, ineligible), got E=%d basis=%q eligible=%v",
				badModel, r.ScoreEfficiency, r.CostBasis, r.Eligible)
		}
		if math.Abs(r.TotalAttemptedEnergyWh-100.0) > 1e-6 || math.Abs(r.TotalAttemptedCostUSD-0.015) > 1e-6 {
			t.Fatalf("%s must expose true metered 100 Wh / $0.015 attempted, got wh=%v usd=%v",
				badModel, r.TotalAttemptedEnergyWh, r.TotalAttemptedCostUSD)
		}
	}
	okRow, okFound := byModel["local/runner-ok"]
	if !okFound || okRow.ScoreEfficiency <= 0 || !okRow.Eligible || okRow.CostBasis != "electricity" {
		t.Fatalf("local/runner-ok should reconcile cleanly, got found=%v E=%d basis=%q eligible=%v",
			okFound, okRow.ScoreEfficiency, okRow.CostBasis, okRow.Eligible)
	}

	// Single-task & detail views must also reject both unreconciled batches!
	taskLB, _ := fetchV22LB(t, ts.URL, "?suite=2.0&task=r-rain-window")
	for _, r := range taskLB.Rows {
		if (r.Model == "local/custom-mask" || r.Model == "local/runner-unrec") && r.ScoreEfficiency != 0 {
			t.Fatalf("task view leaked E=%d for unreconciled %s", r.ScoreEfficiency, r.Model)
		}
	}
	for _, rid := range []string{customMaskFirstID, runnerUnrecFirstID} {
		resp, err := http.Get(ts.URL + "/api/v1/runs/" + rid + "?scoring=v2.2")
		if err != nil {
			t.Fatal(err)
		}
		var det struct {
			Score struct {
				Efficiency int    `json:"efficiency"`
				CostBasis  string `json:"cost_basis"`
			} `json:"score"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&det)
		_ = resp.Body.Close()
		if det.Score.Efficiency != 0 || det.Score.CostBasis != "unverified" {
			t.Fatalf("detail for %s leaked E=%d basis=%q", rid, det.Score.Efficiency, det.Score.CostBasis)
		}
	}
}

func TestV22Round3BatchManifestModelAndClockConsistency(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	rt := true
	judge := &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 85}
	batchStart := now.Add(-30 * time.Minute)

	seedCase := func(model, suiteID string, rec *runstore.RecipeInfo, runStart, runEnd time.Time, runWall float64, batchModel string, batchEnd time.Time) {
		var results []runstore.SuiteBatchResult
		for _, sc := range canonicalV2Scenes {
			id := seedV22Run(t, st, v22FixtureOpts{
				Task: sc, Model: model, WallS: runWall,
				StartedAt: runStart, EndedAt: runEnd,
				Usage:         &runstore.UsageInfo{CostUSD: 0.2, CostSource: "harness"},
				Recipe:        rec,
				Orchestration: &runstore.OrchestrationInfo{SuiteID: suiteID, SuiteWallSeconds: 300},
				Eval:          &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
				Judge:         judge,
			})
			results = append(results, runstore.SuiteBatchResult{Scene: sc, RunID: id, SuiteVersion: "2.0", Passed: true, WallS: runWall})
		}
		if err := st.SaveSuiteBatch(runstore.SuiteBatchRecord{
			SuiteID: suiteID, SuiteVersion: "2.0", Harness: "harness-a", Model: batchModel,
			StartedAt: batchStart, EndedAt: batchEnd,
			CodingWallSeconds: 300, TotalWallSeconds: batchEnd.Sub(batchStart).Seconds(), Results: results,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Recipe present, manifest names different weights -> MUST BE REJECTED!
	seedCase("org/recipe-model", "b-diff-weights",
		&runstore.RecipeInfo{ID: "r1", Model: "org/recipe-model", WeightsLicense: "apache-2.0"},
		batchStart, batchStart.Add(300*time.Second), 300,
		"org/completely-different-weights", batchStart.Add(300*time.Second))

	// 2. 300s run ending after 1s -> MUST BE REJECTED!
	seedCase("org/short-clock", "b-short-clock", nil,
		batchStart, batchStart.Add(1*time.Second), 300,
		"org/short-clock", batchStart.Add(300*time.Second))

	// 3. 300s run starting at the END of the 300s coding window (inside 700s total batch) -> MUST BE REJECTED!
	seedCase("org/late-start", "b-late-start", nil,
		batchStart.Add(300*time.Second), batchStart.Add(600*time.Second), 300,
		"org/late-start", batchStart.Add(700*time.Second))

	// 4. Valid batch (coding fits [batchStart, batchStart+300s], total batch ended after eval at +600s) -> ACCEPTED!
	seedCase("org/valid-batch", "b-valid",
		&runstore.RecipeInfo{ID: "r-ok", Model: "org/valid-batch", WeightsLicense: "mit"},
		batchStart, batchStart.Add(300*time.Second), 300,
		"org/valid-batch", batchStart.Add(600*time.Second))

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	lb, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
	byModel := map[string]server.LeaderboardRow{}
	for _, r := range lb.Rows {
		byModel[r.Model] = r
	}
	for _, bad := range []string{"org/recipe-model", "org/short-clock", "org/late-start"} {
		if byModel[bad].SuiteWallVerified {
			t.Fatalf("invalid batch %s MUST NOT be suite_wall_verified", bad)
		}
	}
	if !byModel["org/valid-batch"].SuiteWallVerified {
		t.Fatalf("valid batch org/valid-batch should be suite_wall_verified")
	}
	for _, cat := range lb.Categories {
		if cat.ID == "fastest_suite" {
			if len(cat.Winners) != 1 || cat.Winners[0].Model != "org/valid-batch" {
				t.Fatalf("fastest_suite winners = %+v, want only org/valid-batch", cat.Winners)
			}
		}
	}
}

func TestV22Round3LegacyV1DetailAndVoteParity(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	rt := true

	// Seed Suite 1.0 run with a null-overall judge.json and a padded-task Reality vote
	id1, dir1, err := st.NewRunDir("r-rain-window", "h1", "org/v1-legacy")
	if err != nil {
		t.Fatal(err)
	}
	_ = st.SaveMeta(dir1, runstore.RunMeta{
		ID: id1, Task: "r-rain-window", SuiteVersion: "1.0", User: "u", Harness: "h1", Model: "org/v1-legacy",
		StartedAt: now.Add(-5 * time.Minute), EndedAt: now, WallSeconds: 300,
	})
	_ = st.SaveEval(dir1, runstore.EvalReport{RunID: id1, Task: "r-rain-window", SuiteVersion: "1.0", Passed: true, AvgFPS: 60, Realtime: &rt})
	_ = os.WriteFile(filepath.Join(dir1, "judge.json"),
		[]byte(`{"run_id":"`+id1+`","judge_harness":"j","judge_model":"judge/neutral","overall":null,"summary":"null grade"}`), 0o644)
	_ = st.AppendRealityVote(runstore.RealityVote{
		ID: "rv-v1-padded", Task: " r-rain-window ", SuiteVersion: "1.0", ClipID: id1,
		Voter: "v1", VoterTier: runstore.VoterTierPublicPasskey, RealismTier: 5, Guess: "real", CreatedAt: now,
	})

	// Seed Suite 2.0 run with a padded-task verified Reality vote (Suite 2.0 SHOULD trim and count it!)
	id2 := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "org/v2-padded", WallS: 200,
		StartedAt: now.Add(-5 * time.Minute), EndedAt: now.Add(-5*time.Minute + 200*time.Second),
		Usage: &runstore.UsageInfo{CostUSD: 0.2, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
		Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 80},
	})
	_ = st.AppendRealityVote(runstore.RealityVote{
		ID: "rv-v2-padded", Task: " r-rain-window ", SuiteVersion: "2.0", ClipID: id2,
		Voter: "v2", VoterTier: runstore.VoterTierPublicPasskey, Guess: "real", CreatedAt: now,
	})

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Suite 1.0 detail: exact task match ignores padded vote, AND null overall projects as legacy numeric 0!
	resp1, err := http.Get(ts.URL + "/api/v1/runs/" + id1 + "?scoring=v2.2")
	if err != nil {
		t.Fatal(err)
	}
	defer resp1.Body.Close()
	var det1 map[string]any
	if err := json.NewDecoder(resp1.Body).Decode(&det1); err != nil {
		t.Fatal(err)
	}
	j1 := det1["judge"].(map[string]any)
	if j1["overall"] != float64(0) {
		t.Fatalf("Suite 1.0 legacy detail must project absent/null judge.overall as numeric 0, got %#v", j1["overall"])
	}
	sc1 := det1["score"].(map[string]any)
	if sc1["reality_votes"] != float64(0) || sc1["total"] != float64(4000) {
		t.Fatalf("Suite 1.0 detail must NOT trim padded vote tasks (want reality_votes=0 total=4000), got %v", sc1)
	}

	// Suite 2.0 detail + board + task view: padded Reality vote IS counted (T=89)!
	resp2, err := http.Get(ts.URL + "/api/v1/runs/" + id2 + "?scoring=v2.2")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var det2 map[string]any
	_ = json.NewDecoder(resp2.Body).Decode(&det2)
	sc2 := det2["score"].(map[string]any)
	if sc2["reality_votes"] != float64(1) || sc2["turing"] != float64(89) {
		t.Fatalf("Suite 2.0 detail should still count trimmed padded Reality vote (T=89), got %v", sc2)
	}
	lb2, _ := fetchV22LB(t, ts.URL, "?suite=2.0&task=r-rain-window")
	if len(lb2.Rows) != 1 || lb2.Rows[0].ScoreTuring != 89 {
		t.Fatalf("Suite 2.0 task view should still count trimmed padded Reality vote (T=89), got %+v", lb2.Rows)
	}
}

func TestV22Round3CameraClipSuiteVersionIsolation(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	rt := true

	// 1 Suite 2.0 AI clip with valid showcase.mp4
	id2 := seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "org/v2-ai", WallS: 200,
		StartedAt: now.Add(-5 * time.Minute), EndedAt: now,
		Eval: &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt, VideoFile: "showcase.mp4"},
	})
	b2, _ := st.Load(id2)
	_ = os.WriteFile(filepath.Join(b2.Dir, "showcase.mp4"), []byte("mp4-v2"), 0o644)

	// 1 blank-version real camera take (effective version 1.0!)
	rtDir := filepath.Join(st.RealTakesDir(), "blank-ver-take")
	_ = os.MkdirAll(rtDir, 0o755)
	_ = os.WriteFile(filepath.Join(rtDir, "take.mp4"), []byte("mp4-real"), 0o644)
	takeBytes, _ := json.Marshal(runstore.RealTake{
		ID: "blank-ver-take", SuiteVersion: "", Task: "r-rain-window", VideoFile: "take.mp4", AddedAt: now,
	})
	_ = os.WriteFile(filepath.Join(rtDir, "take.json"), takeBytes, 0o644)

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Both suite=all and suite=2.0 MUST NOT pair the blank-version (1.0) camera take with the 2.0 AI clip!
	for _, q := range []string{"?suite=all&task=r-rain-window", "?suite=2.0&task=r-rain-window"} {
		resp, err := http.Get(ts.URL + "/api/v1/arena/pair" + q)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Available  bool `json:"available"`
			TotalPairs int  `json:"total_pairs"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		_ = resp.Body.Close()
		if out.Available || out.TotalPairs != 0 {
			t.Fatalf("%s paired blank-version take with Suite 2.0 AI clip: %+v", q, out)
		}
	}

	// Adding a Suite 1.0 AI clip SHOULD pair with the blank-version (1.0) take on suite=1.0 and suite=all!
	id1, dir1, _ := st.NewRunDir("r-rain-window", "h1", "org/v1-ai")
	_ = st.SaveMeta(dir1, runstore.RunMeta{
		ID: id1, Task: "r-rain-window", SuiteVersion: "1.0", User: "u", Harness: "h1", Model: "org/v1-ai",
		StartedAt: now.Add(-5 * time.Minute), EndedAt: now, WallSeconds: 200,
	})
	_ = st.SaveEval(dir1, runstore.EvalReport{RunID: id1, Task: "r-rain-window", SuiteVersion: "1.0", Passed: true, AvgFPS: 60, Realtime: &rt, VideoFile: "showcase.mp4"})
	_ = os.WriteFile(filepath.Join(dir1, "showcase.mp4"), []byte("mp4-v1"), 0o644)

	resp, err := http.Get(ts.URL + "/api/v1/arena/pair?suite=1.0&task=r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	var out1 struct {
		Available  bool `json:"available"`
		TotalPairs int  `json:"total_pairs"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out1)
	_ = resp.Body.Close()
	if !out1.Available || out1.TotalPairs != 1 {
		t.Fatalf("suite=1.0 should pair blank-version take with Suite 1.0 AI clip, got %+v", out1)
	}
}

func TestV22Round3SnapshotCutoffOnCameraControlsAndMissingReasons(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	rtFalse := false

	// Passing Suite 2.0 run missing FPS and Energy -> check individual missing_fps & missing_energy reasons!
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "org/missing-fps-energy", WallS: 200,
		StartedAt: t0.Add(-5 * time.Minute), EndedAt: t0.Add(-5*time.Minute + 200*time.Second),
		Usage: &runstore.UsageInfo{CostUSD: 0.2, CostSource: "harness"},
		Eval:  &runstore.EvalReport{Passed: true, AvgFPS: 0, Realtime: &rtFalse},
		Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 80},
	})

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	cutoffStr := t0.Format(time.RFC3339Nano)
	lbBefore, beforeMap := fetchV22LB(t, ts.URL, "?suite=2.0&vote_cutoff="+url.QueryEscape(cutoffStr))
	for _, r := range lbBefore.Rows {
		if r.IsReality {
			t.Fatalf("unexpected Reality reference row before any camera vote: %+v", r)
		}
	}

	// Verify MEDIUM #1: individual missing_fps and missing_energy reasons on scene slot!
	sc0 := beforeMap["rows"].([]any)[0].(map[string]any)["scene_scores"].([]any)[0].(map[string]any)
	hasReason := func(want string) bool {
		for _, r := range sc0["missing_reasons"].([]any) {
			if r.(string) == want {
				return true
			}
		}
		return false
	}
	if !hasReason("missing_fps") || !hasReason("missing_energy") {
		t.Fatalf("MEDIUM #1: expected missing_fps and missing_energy in missing_reasons, got %v", sc0["missing_reasons"])
	}

	// Append a POST-CUTOFF verified real-camera control vote at t0 + 5s
	_ = st.AppendRealityVote(runstore.RealityVote{
		ID: "rv-post-cutoff-cam", Task: "r-rain-window", SuiteVersion: "2.0",
		ClipID: "real:cam-1", IsReal: true, Voter: "v1", VoterTier: runstore.VoterTierPublicPasskey,
		RealismTier: 5, Guess: "real", CreatedAt: t0.Add(5 * time.Second),
	})

	// Re-querying the SAME frozen snapshot MUST NOT add a Reality reference row or mutate real_control_votes!
	for _, suiteQ := range []string{"2.0", "all"} {
		lbFrozen, _ := fetchV22LB(t, ts.URL, "?suite="+suiteQ+"&vote_cutoff="+url.QueryEscape(cutoffStr))
		for _, r := range lbFrozen.Rows {
			if r.IsReality {
				t.Fatalf("post-cutoff camera vote mutated frozen suite=%s snapshot: %+v", suiteQ, r)
			}
		}
		if lbFrozen.RealControlVotes != 0 {
			t.Fatalf("post-cutoff camera vote mutated real_control_votes=%d on suite=%s", lbFrozen.RealControlVotes, suiteQ)
		}
	}

	// Querying AFTER t0 + 5s DOES show the Reality reference row with 100% real!
	afterStr := t0.Add(10 * time.Second).Format(time.RFC3339Nano)
	lbAfter, _ := fetchV22LB(t, ts.URL, "?suite=2.0&vote_cutoff="+url.QueryEscape(afterStr))
	if lbAfter.RealControlVotes != 1 || len(lbAfter.Rows) < 2 || !lbAfter.Rows[0].IsReality || lbAfter.Rows[0].FoolingRate != 100 {
		t.Fatalf("post-cutoff query at t0+10s should include real camera control: votes=%d rows=%+v", lbAfter.RealControlVotes, lbAfter.Rows)
	}
}

// TestV22Round4RunnerMeterUploadAndSuiteWideReconciliation reproduces Round 4 HIGH #6a and HIGH #6b:
//  1. Uploading an existing runner batch (5x1 Wh + suite.json total_energy_wh=100) via client.Submit
//     to a fresh server carries the meter so E=0, TotalAttemptedEnergyWh=100, TotalAttemptedCostUSD=0.015,
//     no rank 1 / Overall / Lowest Spend.
//  2. Partial meter metadata (only 1 of 5 scenes carrying suite_energy_wh=100) denies E uniformly across
//     ALL 5 slots on board, task view, and detail, with TotalAttemptedEnergyWh=100 (NOT 104).
//  3. Balanced 5 Wh meter carried on only 1 of 5 scenes reconciles ALL 5 slots and counts 5 Wh ONCE
//     (TotalAttemptedEnergyWh=5, TotalEnergyWh=5, NOT 9 Wh).
//  4. Meter carried ONLY on a 95 Wh custom task in the same (config, suite_id) reconciles ONLY canonical
//     allocations (5 Wh vs 100 Wh -> unreconciled) across board, task view, and detail, denying Lowest Spend!
func TestV22Round4RunnerMeterUploadAndSuiteWideReconciliation(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	rtTrue := true
	passEval := &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rtTrue}

	// --- Subtest 1: HIGH #6a — existing runner batch uploaded via client.Submit to a fresh server ---
	t.Run("runner_meter_carried_on_upload", func(t *testing.T) {
		srcStore, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		const sid = "runner-upload-unrec"
		var bundles []runstore.RunBundle
		var batchResults []runstore.SuiteBatchResult
		for i, sc := range canonicalV2Scenes {
			id := seedV22Run(t, srcStore, v22FixtureOpts{
				Task: sc, Model: "org/runner-upload", IsLocal: true, EndpointLocality: "local", WallS: 200,
				StartedAt:     t0.Add(time.Duration(i) * time.Second),
				EndedAt:       t0.Add(time.Duration(i)*time.Second + 200*time.Second),
				Usage:         &runstore.UsageInfo{CostUSD: 0.00015, CostSource: "electricity", IsLocal: true},
				Energy:        &runstore.EnergyInfo{EnergyWh: 1.0, Source: "nvidia-smi"}, // legacy runner: no suite_energy_wh in meta
				Orchestration: &runstore.OrchestrationInfo{SuiteID: sid, SuiteConcurrency: 5, SuiteWallSeconds: 210},
				Eval:          passEval,
				Judge:         &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 90},
			})
			b, err := srcStore.Load(id)
			if err != nil {
				t.Fatal(err)
			}
			bundles = append(bundles, b)
			batchResults = append(batchResults, runstore.SuiteBatchResult{
				Scene: sc, RunID: id, SuiteVersion: "2.0", Passed: true, WallS: 200, EnergyWh: 1.0,
			})
		}
		if err := srcStore.SaveSuiteBatch(runstore.SuiteBatchRecord{
			SuiteID: sid, SuiteVersion: "2.0", Harness: "harness-a", Model: "org/runner-upload",
			StartedAt: t0, EndedAt: t0.Add(220 * time.Second), CodingWallSeconds: 210, TotalEnergyWh: 100.0,
			Results: batchResults,
		}); err != nil {
			t.Fatal(err)
		}

		// Upload all 5 stored bundles to a fresh server with NO local suite.json!
		dstStore, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		srv := server.New(server.Options{Store: dstStore, AllowSubmit: true, SubmitToken: "tok"})
		defer srv.Close()
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		for _, b := range bundles {
			if _, err := client.Submit(ts.URL, "tok", b); err != nil {
				t.Fatalf("client.Submit(%s): %v", b.Meta.Task, err)
			}
		}

		lb, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
		if len(lb.Rows) != 1 {
			t.Fatalf("expected 1 row on fresh server, got %d", len(lb.Rows))
		}
		r := lb.Rows[0]
		if r.ScoreEfficiency != 0 || r.Rank != 0 || r.Eligible || slices.Contains(r.Badges, "overall") || slices.Contains(r.Badges, "lowest_spend") {
			t.Fatalf("HIGH #6a: uploaded runner batch bypassed meter reconciliation: E=%d rank=%d eligible=%v badges=%v",
				r.ScoreEfficiency, r.Rank, r.Eligible, r.Badges)
		}
		if math.Abs(r.TotalAttemptedEnergyWh-100.0) > 0.05 || math.Abs(r.TotalAttemptedCostUSD-0.015) > 0.0005 {
			t.Fatalf("HIGH #6a: expected attempted energy=100 Wh and cost=$0.015, got energy=%.2f cost=%.6f",
				r.TotalAttemptedEnergyWh, r.TotalAttemptedCostUSD)
		}
	})

	// --- Subtest 2: HIGH #6b — partial meter, balanced partial meter, and custom-task-only meter ---
	t.Run("suite_wide_meter_resolution_and_verdict", func(t *testing.T) {
		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		// Config A: 5x1 Wh sharing suite "s-part-100", ONLY scene 0 carries suite_energy_wh=100.
		var partIDs []string
		for i, sc := range canonicalV2Scenes {
			en := &runstore.EnergyInfo{EnergyWh: 1.0, Source: "nvidia-smi"}
			if i == 0 {
				en.SuiteEnergyWh = 100.0
				en.SharedBatch = true
			}
			id := seedV22Run(t, st, v22FixtureOpts{
				Task: sc, Model: "org/partial-100", IsLocal: true, EndpointLocality: "local", WallS: 200,
				StartedAt:     t0,
				EndedAt:       t0.Add(200 * time.Second),
				Usage:         &runstore.UsageInfo{CostUSD: 0.00015, CostSource: "electricity", IsLocal: true},
				Energy:        en,
				Orchestration: &runstore.OrchestrationInfo{SuiteID: "s-part-100"},
				Eval:          passEval,
				Judge:         &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 90},
			})
			partIDs = append(partIDs, id)
		}

		// Config B: Balanced 5 Wh meter: 5x1 Wh sharing suite "s-bal-5", ONLY scene 0 carries suite_energy_wh=5.
		for i, sc := range canonicalV2Scenes {
			en := &runstore.EnergyInfo{EnergyWh: 1.0, Source: "nvidia-smi"}
			if i == 0 {
				en.SuiteEnergyWh = 5.0
				en.SharedBatch = true
			}
			seedV22Run(t, st, v22FixtureOpts{
				Task: sc, Model: "org/balanced-5", IsLocal: true, EndpointLocality: "local", WallS: 200,
				StartedAt:     t0,
				EndedAt:       t0.Add(200 * time.Second),
				Usage:         &runstore.UsageInfo{CostUSD: 0.00015, CostSource: "electricity", IsLocal: true},
				Energy:        en,
				Orchestration: &runstore.OrchestrationInfo{SuiteID: "s-bal-5"},
				Eval:          passEval,
				Judge:         &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 85},
			})
		}

		// Config C: Meter ONLY on a 95 Wh custom task; 5 canonical scenes have 1 Wh and NO suite_energy_wh!
		var customCanonIDs []string
		for _, sc := range canonicalV2Scenes {
			id := seedV22Run(t, st, v22FixtureOpts{
				Task: sc, Model: "org/custom-only-meter", IsLocal: true, EndpointLocality: "local", WallS: 200,
				StartedAt:     t0,
				EndedAt:       t0.Add(200 * time.Second),
				Usage:         &runstore.UsageInfo{CostUSD: 0.00015, CostSource: "electricity", IsLocal: true},
				Energy:        &runstore.EnergyInfo{EnergyWh: 1.0, Source: "nvidia-smi"},
				Orchestration: &runstore.OrchestrationInfo{SuiteID: "s-custom-meter"},
				Eval:          passEval,
				Judge:         &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 92},
			})
			customCanonIDs = append(customCanonIDs, id)
		}
		seedV22Run(t, st, v22FixtureOpts{
			Task: "custom-sink", Model: "org/custom-only-meter", IsLocal: true, EndpointLocality: "local", WallS: 200,
			StartedAt:     t0,
			EndedAt:       t0.Add(200 * time.Second),
			Usage:         &runstore.UsageInfo{CostUSD: 0.01425, CostSource: "electricity", IsLocal: true},
			Energy:        &runstore.EnergyInfo{EnergyWh: 95.0, SuiteEnergyWh: 100.0, SharedBatch: true, Source: "nvidia-smi"},
			Orchestration: &runstore.OrchestrationInfo{SuiteID: "s-custom-meter"},
			Eval:          passEval,
			Judge:         &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 92},
		})

		srv := server.New(server.Options{Store: st})
		defer srv.Close()
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		lb, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
		byModel := map[string]server.LeaderboardRow{}
		for _, r := range lb.Rows {
			byModel[r.Model] = r
		}

		// Verify Config A (partial 100 Wh meter)
		rowA := byModel["local/partial-100"]
		if rowA.ScoreEfficiency != 0 || rowA.Eligible {
			t.Fatalf("HIGH #6b partial-100: expected E=0 ineligible, got E=%d eligible=%v", rowA.ScoreEfficiency, rowA.Eligible)
		}
		for _, ss := range rowA.SceneScores {
			if ss.ScoreEfficiency != 0 || (ss.CostValid != nil && *ss.CostValid) {
				t.Fatalf("HIGH #6b partial-100 scene %s leaked E=%d costValid=%v", ss.ID, ss.ScoreEfficiency, ss.CostValid)
			}
		}
		if math.Abs(rowA.TotalAttemptedEnergyWh-100.0) > 0.05 || math.Abs(rowA.TotalAttemptedCostUSD-0.015) > 0.0005 {
			t.Fatalf("HIGH #6b partial-100: expected attempted=100 Wh / $0.015 (not 104 Wh), got %.2f Wh / $%.6f",
				rowA.TotalAttemptedEnergyWh, rowA.TotalAttemptedCostUSD)
		}

		// Verify Config B (balanced 5 Wh meter on 1 of 5 scenes)
		rowB := byModel["local/balanced-5"]
		if rowB.ScoreEfficiency <= 0 || !rowB.Eligible {
			t.Fatalf("HIGH #6b balanced-5: expected reconciled E>0 eligible, got E=%d eligible=%v", rowB.ScoreEfficiency, rowB.Eligible)
		}
		if math.Abs(rowB.TotalAttemptedEnergyWh-5.0) > 0.05 || math.Abs(rowB.TotalEnergyWh-5.0) > 0.05 {
			t.Fatalf("HIGH #6b balanced-5: expected energy=5 Wh (not 9 Wh), got attempted=%.2f total=%.2f",
				rowB.TotalAttemptedEnergyWh, rowB.TotalEnergyWh)
		}

		// Verify Config C (meter only on 95 Wh custom task)
		rowC := byModel["local/custom-only-meter"]
		if rowC.ScoreEfficiency != 0 || rowC.Eligible || slices.Contains(rowC.Badges, "lowest_spend") {
			t.Fatalf("HIGH #6b custom-only-meter: expected E=0 ineligible no lowest_spend, got E=%d eligible=%v badges=%v",
				rowC.ScoreEfficiency, rowC.Eligible, rowC.Badges)
		}
		if math.Abs(rowC.TotalAttemptedEnergyWh-100.0) > 0.05 {
			t.Fatalf("HIGH #6b custom-only-meter: expected attempted=100 Wh, got %.2f", rowC.TotalAttemptedEnergyWh)
		}

		// Verify task view (?task=r-glass-counter, which carried NO suite_energy_wh) agrees with board for A and C!
		taskLB, _ := fetchV22LB(t, ts.URL, "?suite=2.0&task=r-glass-counter")
		for _, r := range taskLB.Rows {
			if (r.Model == "local/partial-100" || r.Model == "local/custom-only-meter") && r.ScoreEfficiency != 0 {
				t.Fatalf("HIGH #6b task view leaked E=%d for %s", r.ScoreEfficiency, r.Model)
			}
		}

		// Verify handleRunDetail agrees for scene 1 (r-glass-counter, which carried NO suite_energy_wh) of both A and C!
		for _, runID := range []string{partIDs[1], customCanonIDs[1]} {
			resp, err := http.Get(ts.URL + "/api/v1/runs/" + runID + "?scoring=v2.2")
			if err != nil {
				t.Fatal(err)
			}
			var detail struct {
				Score struct {
					Efficiency int    `json:"efficiency"`
					CostValid  bool   `json:"cost_valid"`
					CostBasis  string `json:"cost_basis"`
				} `json:"score"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&detail)
			_ = resp.Body.Close()
			if detail.Score.Efficiency != 0 || detail.Score.CostValid || detail.Score.CostBasis != "unverified" {
				t.Fatalf("HIGH #6b detail(%s) leaked E=%d valid=%v basis=%q",
					runID, detail.Score.Efficiency, detail.Score.CostValid, detail.Score.CostBasis)
			}
		}
	})
}

// TestV22Round4ListRunsJudgeExportAndRawModelBatchMatch reproduces Round 4 HIGH #4 and HIGH #7:
//   - HIGH #4: GET /api/v1/runs?suite=2.0 MUST validate stored judges BEFORE projecting public run_id,
//     omitting unbound/invalid reports (judge=nil) so re-submitting exported bundles cannot launder
//     0/5 judged into 5/5 judged.
//   - HIGH #7: batchModelMatchesRun MUST NOT accept historical meta.ModelAliases to verify a suite.json
//     manifest for a different model (only raw meta.Model or meta.ProducingRoute may match).
func TestV22Round4ListRunsJudgeExportAndRawModelBatchMatch(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	rtTrue := true
	passEval := &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rtTrue}

	t.Run("list_runs_omits_unbound_judges", func(t *testing.T) {
		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		// Seed 5 Suite 2.0 runs with UNBOUND stored judges (run_id=""), plus 1 validly bound run.
		for _, sc := range canonicalV2Scenes {
			id := seedV22Run(t, st, v22FixtureOpts{
				Task: sc, Model: "org/unbound-export", WallS: 200,
				StartedAt: t0, EndedAt: t0.Add(200 * time.Second),
				Usage: &runstore.UsageInfo{CostUSD: 0.25, CostSource: "harness"},
				Eval:  passEval,
			})
			b, _ := st.Load(id)
			_ = st.SaveJudge(b.Dir, runstore.JudgeReport{RunID: "", JudgeModel: "judge/neutral", Overall: 95})
		}
		seedV22Run(t, st, v22FixtureOpts{
			Task: "r-rain-window", Model: "org/bound-export", WallS: 200,
			StartedAt: t0, EndedAt: t0.Add(200 * time.Second),
			Usage: &runstore.UsageInfo{CostUSD: 0.25, CostSource: "harness"},
			Eval:  passEval,
			Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 88},
		})

		srv := server.New(server.Options{Store: st})
		defer srv.Close()
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		resp, err := http.Get(ts.URL + "/api/v1/runs?suite=2.0")
		if err != nil {
			t.Fatal(err)
		}
		var listResp struct {
			Runs []runstore.RunBundle `json:"runs"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&listResp); err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()

		var unboundExported []runstore.RunBundle
		sawBoundJudge := false
		for _, b := range listResp.Runs {
			if b.Meta.Model == "org/unbound-export" {
				if b.Judge != nil {
					t.Fatalf("HIGH #4: GET /api/v1/runs stamped/projected unbound judge on %s: %+v", b.Meta.ID, b.Judge)
				}
				unboundExported = append(unboundExported, b)
			}
			if b.Meta.Model == "org/bound-export" && b.Judge != nil && b.Judge.RunID == b.Meta.ID {
				sawBoundJudge = true
			}
		}
		if len(unboundExported) != 5 || !sawBoundJudge {
			t.Fatalf("expected 5 unbound runs (judge=nil) and 1 bound run (judge!=nil), got unbound=%d sawBound=%v",
				len(unboundExported), sawBoundJudge)
		}

		// Re-submitting the exported bundles unchanged to a fresh server MUST keep 0/5 judged!
		dstStore, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		dstSrv := server.New(server.Options{Store: dstStore, AllowSubmit: true, SubmitToken: "tok"})
		defer dstSrv.Close()
		dstTS := httptest.NewServer(dstSrv.Handler())
		defer dstTS.Close()

		for _, b := range unboundExported {
			if _, err := client.Submit(dstTS.URL, "tok", b); err != nil {
				t.Fatalf("re-submit exported bundle: %v", err)
			}
		}
		lb, _ := fetchV22LB(t, dstTS.URL, "?suite=2.0")
		if len(lb.Rows) != 1 || lb.Rows[0].JudgeCount != 0 || lb.Rows[0].Rank != 0 || slices.Contains(lb.Rows[0].Badges, "overall") {
			t.Fatalf("HIGH #4: re-submitted exported bundles laundered judge status: %+v", lb.Rows)
		}
	})

	t.Run("historical_model_aliases_never_certify_batch_manifest", func(t *testing.T) {
		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		const sid = "alias-spoof-suite"
		var batchResults []runstore.SuiteBatchResult
		for i, sc := range canonicalV2Scenes {
			start := t0.Add(time.Duration(i) * time.Second)
			id := seedV22Run(t, st, v22FixtureOpts{
				Task: sc, Model: "org/model", WallS: 100,
				StartedAt:     start,
				EndedAt:       start.Add(100 * time.Second),
				Usage:         &runstore.UsageInfo{CostUSD: 0.25, CostSource: "harness"},
				Orchestration: &runstore.OrchestrationInfo{SuiteID: sid, SuiteConcurrency: 5, SuiteWallSeconds: 110},
				Eval:          passEval,
				Judge:         &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 90},
			})
			// Attach ONLY a historical alias org/previous-weights (NOT raw meta.Model or ProducingRoute).
			b, _ := st.Load(id)
			b.Meta.ModelAliases = []string{"org/previous-weights"}
			b.Meta.ProducingRoute = ""
			_ = st.SaveMeta(b.Dir, b.Meta)
			batchResults = append(batchResults, runstore.SuiteBatchResult{
				Scene: sc, RunID: id, SuiteVersion: "2.0", Passed: true, WallS: 100,
			})
		}
		if err := st.SaveSuiteBatch(runstore.SuiteBatchRecord{
			SuiteID: sid, SuiteVersion: "2.0", Harness: "harness-a", Model: "org/previous-weights",
			StartedAt: t0, EndedAt: t0.Add(110 * time.Second), CodingWallSeconds: 110,
			Results: batchResults,
		}); err != nil {
			t.Fatal(err)
		}

		srv := server.New(server.Options{Store: st})
		defer srv.Close()
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		lb, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
		if len(lb.Rows) != 1 {
			t.Fatalf("expected 1 row, got %d", len(lb.Rows))
		}
		if lb.Rows[0].SuiteWallVerified || slices.Contains(lb.Rows[0].Badges, "fastest_suite") {
			t.Fatalf("HIGH #7: historical alias certified wrong-model batch manifest: verified=%v badges=%v",
				lb.Rows[0].SuiteWallVerified, lb.Rows[0].Badges)
		}

		// Positive control: updating manifest model to raw meta.Model ("org/model") verifies cleanly!
		if err := st.SaveSuiteBatch(runstore.SuiteBatchRecord{
			SuiteID: sid, SuiteVersion: "2.0", Harness: "harness-a", Model: "org/model",
			StartedAt: t0, EndedAt: t0.Add(110 * time.Second), CodingWallSeconds: 110,
			Results: batchResults,
		}); err != nil {
			t.Fatal(err)
		}
		lbOK, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
		if len(lbOK.Rows) != 1 || !lbOK.Rows[0].SuiteWallVerified || !slices.Contains(lbOK.Rows[0].Badges, "fastest_suite") {
			t.Fatalf("HIGH #7 positive control: raw model manifest should verify, got %+v", lbOK.Rows)
		}
	})
}

// TestV22Round4VerifiedLocalityReferenceRosterAndCutoffCounts reproduces the 3 Round 4 MEDIUM residuals:
//   - MEDIUM #6/#7: local/ model prefix alone sets is_local=false and fails deployment=local on Suite 2.0.
//   - MEDIUM #2: blank/1.0 real camera takes do NOT trigger has_real_takes or Reality reference row on Suite 2.0.
//   - MEDIUM #5: vote_cutoff freezes total_reality_votes and verified_reality_votes on Suite 2.0.
func TestV22Round4VerifiedLocalityReferenceRosterAndCutoffCounts(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 14, 17, 0, 0, 0, time.UTC)
	rtTrue := true
	passEval := &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rtTrue}

	// 1. Prefix-only billed row ("local/billed-prefix", IsLocal=false) vs genuinely local row.
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "local/billed-prefix", IsLocal: false, WallS: 200,
		StartedAt: t0, EndedAt: t0.Add(200 * time.Second),
		Usage: &runstore.UsageInfo{CostUSD: 0.25, CostSource: "harness", IsLocal: false},
		Eval:  passEval,
		Judge: &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 85},
	})
	seedV22Run(t, st, v22FixtureOpts{
		Task: "r-rain-window", Model: "org/verified-local", IsLocal: true, EndpointLocality: "local", WallS: 200,
		StartedAt: t0, EndedAt: t0.Add(200 * time.Second),
		Usage:  &runstore.UsageInfo{CostUSD: 0.005, CostSource: "electricity", IsLocal: true},
		Energy: &runstore.EnergyInfo{EnergyWh: 30, Source: "nvidia-smi"},
		Eval:   passEval,
		Judge:  &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 85},
	})

	// 2. Seed blank-version and 1.0 real camera takes ONLY (no 2.0 takes!).
	for _, tk := range []struct{ id, ver string }{{"take-blank", ""}, {"take-v1", "1.0"}} {
		rtDir := filepath.Join(st.RealTakesDir(), tk.id)
		_ = os.MkdirAll(rtDir, 0o755)
		_ = os.WriteFile(filepath.Join(rtDir, "take.mp4"), []byte("mp4"), 0o644)
		raw, _ := json.Marshal(runstore.RealTake{
			ID: tk.id, SuiteVersion: tk.ver, Task: "r-rain-window", VideoFile: "take.mp4", AddedAt: t0,
		})
		_ = os.WriteFile(filepath.Join(rtDir, "take.json"), raw, 0o644)
	}

	srv := server.New(server.Options{Store: st})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Check MEDIUM #6/#7: prefix-only row has is_local=false and is excluded from deployment=local!
	cutoffStr := t0.Format(time.RFC3339Nano)
	lbAll, rawAll := fetchV22LB(t, ts.URL, "?suite=2.0&vote_cutoff="+url.QueryEscape(cutoffStr))
	for _, r := range lbAll.Rows {
		if r.IsReality {
			t.Fatalf("MEDIUM #2: blank/1.0 camera takes leaked Reality reference row onto suite=2.0: %+v", r)
		}
		if r.Model == "local/billed-prefix" && r.IsLocal {
			t.Fatalf("MEDIUM #6/#7: prefix-only billed row got is_local=true on suite=2.0")
		}
		if r.Model == "local/verified-local" && !r.IsLocal {
			t.Fatalf("MEDIUM #6/#7: verified local row got is_local=false on suite=2.0")
		}
	}
	if hasReal, _ := rawAll["has_real_takes"].(bool); hasReal {
		t.Fatalf("MEDIUM #2: suite=2.0 reported has_real_takes=true with only blank/1.0 takes")
	}

	lbLocal, _ := fetchV22LB(t, ts.URL, "?suite=2.0&deployment=local")
	for _, r := range lbLocal.Rows {
		if r.Model == "local/billed-prefix" {
			t.Fatalf("MEDIUM #6/#7: prefix-only billed row passed deployment=local filter")
		}
	}
	if len(lbLocal.Rows) != 1 || lbLocal.Rows[0].Model != "local/verified-local" {
		t.Fatalf("MEDIUM #6/#7: deployment=local expected only local/verified-local, got %+v", lbLocal.Rows)
	}

	// Check MEDIUM #5: later camera vote MUST NOT raise total_reality_votes or verified_reality_votes on frozen snapshot!
	_ = st.AppendRealityVote(runstore.RealityVote{
		ID: "rv-late-cam", Task: "r-rain-window", SuiteVersion: "2.0",
		ClipID: "real:cam-2", IsReal: true, Voter: "v1", VoterTier: runstore.VoterTierPublicPasskey,
		RealismTier: 5, Guess: "real", CreatedAt: t0.Add(5 * time.Second),
	})
	_, rawFrozen := fetchV22LB(t, ts.URL, "?suite=2.0&vote_cutoff="+url.QueryEscape(cutoffStr))
	if rawFrozen["total_reality_votes"].(float64) != 0 || rawFrozen["verified_reality_votes"].(float64) != 0 {
		t.Fatalf("MEDIUM #5: post-cutoff vote leaked into counts: total=%v verified=%v",
			rawFrozen["total_reality_votes"], rawFrozen["verified_reality_votes"])
	}
	_, rawLive := fetchV22LB(t, ts.URL, "?suite=2.0&vote_cutoff="+url.QueryEscape(t0.Add(10*time.Second).Format(time.RFC3339Nano)))
	if rawLive["total_reality_votes"].(float64) != 1 || rawLive["verified_reality_votes"].(float64) != 1 {
		t.Fatalf("MEDIUM #5: post-cutoff live query expected 1/1 reality votes, got total=%v verified=%v",
			rawLive["total_reality_votes"], rawLive["verified_reality_votes"])
	}

	// Check MEDIUM #2 positive case: adding a Suite 2.0 real take yields has_real_takes=true & runs_count=1!
	rt2Dir := filepath.Join(st.RealTakesDir(), "take-v2")
	_ = os.MkdirAll(rt2Dir, 0o755)
	_ = os.WriteFile(filepath.Join(rt2Dir, "take.mp4"), []byte("mp4-v2"), 0o644)
	raw2, _ := json.Marshal(runstore.RealTake{
		ID: "take-v2", SuiteVersion: "2.0", Task: "r-rain-window", VideoFile: "take.mp4", AddedAt: t0,
	})
	_ = os.WriteFile(filepath.Join(rt2Dir, "take.json"), raw2, 0o644)

	lbWithV2Take, rawWithV2Take := fetchV22LB(t, ts.URL, "?suite=2.0&vote_cutoff="+url.QueryEscape(cutoffStr))
	if hasReal, _ := rawWithV2Take["has_real_takes"].(bool); !hasReal {
		t.Fatalf("MEDIUM #2: expected has_real_takes=true after adding 2.0 take")
	}
	if len(lbWithV2Take.Rows) == 0 || !lbWithV2Take.Rows[0].IsReality || lbWithV2Take.Rows[0].RunsCount != 1 {
		t.Fatalf("MEDIUM #2: expected Reality row with runs_count=1 (2.0 take only), got %+v", lbWithV2Take.Rows)
	}
}

// TestV22Round5RegressionFixtures reproduces the 3 Round 5 findings end-to-end:
//  1. HIGH #6a: conflicting 5 Wh meta vs 100 Wh suite.json is rejected on upload (never downgraded),
//     and nil Energy against a 100 Wh suite.json carries 100 Wh attempted on fresh server with E=0.
//  2. HIGH #7: local raw model "org/model" with no producing route MUST NOT verify against
//     manifest model "otherorg/model" (or "local/model"); only direct raw match verifies.
//  3. MEDIUM #6b: exploratory board, exploratory task board, and run detail MUST agree 100% on
//     shared-batch reconciliation using earliest canonical pins, and reconcile BEFORE comparing
//     exploratory candidates.
func TestV22Round5RegressionFixtures(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 19, 0, 0, 0, time.UTC)
	rtTrue := true
	passEval := &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rtTrue}
	failEval := &runstore.EvalReport{Passed: false, AvgFPS: 0}

	// 1. HIGH #6a — conflicting 5 Wh vs 100 Wh upload rejected + nil Energy carries 100 Wh attempted
	t.Run("high_6a_conflicting_upload_and_nil_energy", func(t *testing.T) {
		srcConflict, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		const sidConflict = "r5-conflict-suite"
		var conflictBundles []runstore.RunBundle
		var conflictRes []runstore.SuiteBatchResult
		for i, sc := range canonicalV2Scenes {
			id := seedV22Run(t, srcConflict, v22FixtureOpts{
				Task: sc, Model: "org/conflict-local", IsLocal: true, EndpointLocality: "local", WallS: 200,
				StartedAt:     t0.Add(time.Duration(i) * time.Second),
				EndedAt:       t0.Add(time.Duration(i)*time.Second + 200*time.Second),
				Usage:         &runstore.UsageInfo{CostUSD: 0.00015, CostSource: "electricity", IsLocal: true},
				Energy:        &runstore.EnergyInfo{EnergyWh: 1.0, SuiteEnergyWh: 5.0, SharedBatch: true, Source: "nvidia-smi"},
				Orchestration: &runstore.OrchestrationInfo{SuiteID: sidConflict, SuiteConcurrency: 5, SuiteWallSeconds: 210},
				Eval:          passEval,
				Judge:         &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 90},
			})
			b, err := srcConflict.Load(id)
			if err != nil {
				t.Fatal(err)
			}
			conflictBundles = append(conflictBundles, b)
			conflictRes = append(conflictRes, runstore.SuiteBatchResult{
				Scene: sc, RunID: id, SuiteVersion: "2.0", Passed: true, WallS: 200, EnergyWh: 1.0,
			})
		}
		if err := srcConflict.SaveSuiteBatch(runstore.SuiteBatchRecord{
			SuiteID: sidConflict, SuiteVersion: "2.0", Harness: "harness-a", Model: "org/conflict-local",
			StartedAt: t0, EndedAt: t0.Add(220 * time.Second), CodingWallSeconds: 210, TotalEnergyWh: 100.0,
			Results: conflictRes,
		}); err != nil {
			t.Fatal(err)
		}

		// Local server baseline: E=0, 100 Wh, $0.015 attempted.
		localSrv := server.New(server.Options{Store: srcConflict})
		defer localSrv.Close()
		localTS := httptest.NewServer(localSrv.Handler())
		defer localTS.Close()
		localLB, _ := fetchV22LB(t, localTS.URL, "?suite=2.0")
		if len(localLB.Rows) != 1 || localLB.Rows[0].ScoreEfficiency != 0 ||
			math.Abs(localLB.Rows[0].TotalAttemptedEnergyWh-100.0) > 0.05 ||
			math.Abs(localLB.Rows[0].TotalAttemptedCostUSD-0.015) > 0.0005 {
			t.Fatalf("local baseline unexpected: %+v", localLB.Rows)
		}

		// Fresh remote server: submitting unchanged conflicting bundles MUST fail (never yield E=772 / 5 Wh).
		dstStore, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		dstSrv := server.New(server.Options{Store: dstStore, AllowSubmit: true, SubmitToken: "tok"})
		defer dstSrv.Close()
		dstTS := httptest.NewServer(dstSrv.Handler())
		defer dstTS.Close()
		for _, b := range conflictBundles {
			if _, err := client.Submit(dstTS.URL, "tok", b); err == nil {
				t.Fatalf("HIGH #6a: conflicting 5 Wh meta vs 100 Wh suite.json was NOT rejected on upload for %s", b.Meta.Task)
			}
		}

		// nil Energy on all five with 100 Wh manifest: upload carries 100 Wh attempted without inventing allocations.
		srcNil, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		const sidNil = "r5-nil-energy-suite"
		var nilBundles []runstore.RunBundle
		var nilRes []runstore.SuiteBatchResult
		for i, sc := range canonicalV2Scenes {
			id := seedV22Run(t, srcNil, v22FixtureOpts{
				Task: sc, Model: "org/nil-energy-local", IsLocal: true, EndpointLocality: "local", WallS: 200,
				StartedAt:     t0.Add(time.Duration(i) * time.Second),
				EndedAt:       t0.Add(time.Duration(i)*time.Second + 200*time.Second),
				Orchestration: &runstore.OrchestrationInfo{SuiteID: sidNil, SuiteConcurrency: 5, SuiteWallSeconds: 210},
				Eval:          passEval,
				Judge:         &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 90},
			})
			b, err := srcNil.Load(id)
			if err != nil {
				t.Fatal(err)
			}
			nilBundles = append(nilBundles, b)
			nilRes = append(nilRes, runstore.SuiteBatchResult{
				Scene: sc, RunID: id, SuiteVersion: "2.0", Passed: true, WallS: 200,
			})
		}
		if err := srcNil.SaveSuiteBatch(runstore.SuiteBatchRecord{
			SuiteID: sidNil, SuiteVersion: "2.0", Harness: "harness-a", Model: "org/nil-energy-local",
			StartedAt: t0, EndedAt: t0.Add(220 * time.Second), CodingWallSeconds: 210, TotalEnergyWh: 100.0,
			Results: nilRes,
		}); err != nil {
			t.Fatal(err)
		}
		for _, b := range nilBundles {
			if _, err := client.Submit(dstTS.URL, "tok", b); err != nil {
				t.Fatalf("HIGH #6a: nil Energy upload failed for %s: %v", b.Meta.Task, err)
			}
		}
		dstLB, _ := fetchV22LB(t, dstTS.URL, "?suite=2.0")
		if len(dstLB.Rows) != 1 {
			t.Fatalf("expected 1 uploaded nil-energy row, got %d", len(dstLB.Rows))
		}
		r := dstLB.Rows[0]
		if r.ScoreEfficiency != 0 || math.Abs(r.TotalAttemptedEnergyWh-100.0) > 0.05 {
			t.Fatalf("HIGH #6a: uploaded nil-energy suite got E=%d attemptedWh=%.2f, want E=0 attemptedWh=100",
				r.ScoreEfficiency, r.TotalAttemptedEnergyWh)
		}
		for _, ss := range r.SceneScores {
			if ss.EnergyWh != 0 {
				t.Fatalf("HIGH #6a: nil-energy upload invented per-scene EnergyWh=%.2f for %s", ss.EnergyWh, ss.ID)
			}
		}

		// Mixed-total regression (5.00, 4.99, 4.98, 4.97, 4.96 Wh against 5.00 Wh suite.json):
		// local server flags the inter-run conflict (E=0); upload MUST reject every differing
		// positive total (4.99..4.96 Wh) before HTTP so the fresh server never awards E=772 / rank 1.
		srcMixed, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		const sidMixed = "r6-mixed-5wh-suite"
		mixedTotals := []float64{5.00, 4.99, 4.98, 4.97, 4.96}
		var mixedBundles []runstore.RunBundle
		var mixedRes []runstore.SuiteBatchResult
		for i, sc := range canonicalV2Scenes {
			id := seedV22Run(t, srcMixed, v22FixtureOpts{
				Task: sc, Model: "org/mixed-5wh-local", IsLocal: true, EndpointLocality: "local", WallS: 200,
				StartedAt:     t0.Add(time.Duration(i) * time.Second),
				EndedAt:       t0.Add(time.Duration(i)*time.Second + 200*time.Second),
				Usage:         &runstore.UsageInfo{CostUSD: 0.00015, CostSource: "electricity", IsLocal: true},
				Energy:        &runstore.EnergyInfo{EnergyWh: 1.0, SuiteEnergyWh: mixedTotals[i], SharedBatch: true, Source: "nvidia-smi"},
				Orchestration: &runstore.OrchestrationInfo{SuiteID: sidMixed, SuiteConcurrency: 5, SuiteWallSeconds: 210},
				Eval:          passEval,
				Judge:         &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 90},
			})
			b, err := srcMixed.Load(id)
			if err != nil {
				t.Fatal(err)
			}
			mixedBundles = append(mixedBundles, b)
			mixedRes = append(mixedRes, runstore.SuiteBatchResult{
				Scene: sc, RunID: id, SuiteVersion: "2.0", Passed: true, WallS: 200, EnergyWh: 1.0,
			})
		}
		if err := srcMixed.SaveSuiteBatch(runstore.SuiteBatchRecord{
			SuiteID: sidMixed, SuiteVersion: "2.0", Harness: "harness-a", Model: "org/mixed-5wh-local",
			StartedAt: t0, EndedAt: t0.Add(220 * time.Second), CodingWallSeconds: 210, TotalEnergyWh: 5.00,
			Results: mixedRes,
		}); err != nil {
			t.Fatal(err)
		}

		localMixedSrv := server.New(server.Options{Store: srcMixed})
		defer localMixedSrv.Close()
		localMixedTS := httptest.NewServer(localMixedSrv.Handler())
		defer localMixedTS.Close()
		localMixedLB, _ := fetchV22LB(t, localMixedTS.URL, "?suite=2.0")
		if len(localMixedLB.Rows) != 1 || localMixedLB.Rows[0].ScoreEfficiency != 0 || localMixedLB.Rows[0].Eligible {
			t.Fatalf("HIGH #6a mixed-total local baseline unexpected (want E=0 ineligible): %+v", localMixedLB.Rows)
		}

		dstMixedStore, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		dstMixedSrv := server.New(server.Options{Store: dstMixedStore, AllowSubmit: true, SubmitToken: "tok"})
		defer dstMixedSrv.Close()
		var mixedHTTPCount atomic.Int32
		dstMixedTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mixedHTTPCount.Add(1)
			dstMixedSrv.Handler().ServeHTTP(w, r)
		}))
		defer dstMixedTS.Close()

		for i, b := range mixedBundles {
			before := mixedHTTPCount.Load()
			_, err := client.Submit(dstMixedTS.URL, "tok", b)
			if i == 0 {
				if err != nil {
					t.Fatalf("HIGH #6a mixed-total exact 5.00 Wh bundle failed upload: %v", err)
				}
				continue
			}
			if err == nil {
				t.Fatalf("HIGH #6a mixed-total differing %.2f Wh bundle (%s) was NOT rejected on upload", mixedTotals[i], b.Meta.Task)
			}
			if got := mixedHTTPCount.Load() - before; got != 0 {
				t.Fatalf("HIGH #6a mixed-total differing %.2f Wh bundle (%s) made %d HTTP requests, want 0", mixedTotals[i], b.Meta.Task, got)
			}
		}
		dstMixedLB, _ := fetchV22LB(t, dstMixedTS.URL, "?suite=2.0")
		if len(dstMixedLB.Rows) != 1 || dstMixedLB.Rows[0].Eligible || dstMixedLB.Rows[0].Rank != 0 {
			t.Fatalf("HIGH #6a mixed-total fresh server must not award eligible rank-1 suite: %+v", dstMixedLB.Rows)
		}
	})

	// 2. HIGH #7 — local raw model "org/model" MUST NOT match manifest "otherorg/model" or "local/model"
	t.Run("high_7_org_namespace_preserved_on_local_batch_manifest", func(t *testing.T) {
		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		const sid = "r5-namespace-suite"
		var batchResults []runstore.SuiteBatchResult
		for i, sc := range canonicalV2Scenes {
			start := t0.Add(time.Duration(i) * time.Second)
			id := seedV22Run(t, st, v22FixtureOpts{
				Task: sc, Model: "org/model", IsLocal: true, EndpointLocality: "local", WallS: 100,
				StartedAt:     start,
				EndedAt:       start.Add(100 * time.Second),
				Usage:         &runstore.UsageInfo{CostUSD: 0.003, CostSource: "electricity", IsLocal: true},
				Energy:        &runstore.EnergyInfo{EnergyWh: 20.0, SuiteEnergyWh: 100.0, SharedBatch: true, Source: "nvidia-smi"},
				Orchestration: &runstore.OrchestrationInfo{SuiteID: sid, SuiteConcurrency: 5, SuiteWallSeconds: 110},
				Eval:          passEval,
				Judge:         &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 90},
			})
			batchResults = append(batchResults, runstore.SuiteBatchResult{
				Scene: sc, RunID: id, SuiteVersion: "2.0", Passed: true, WallS: 100,
			})
		}

		srv := server.New(server.Options{Store: st})
		defer srv.Close()
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		for _, wrongModel := range []string{"otherorg/model", "local/model"} {
			if err := st.SaveSuiteBatch(runstore.SuiteBatchRecord{
				SuiteID: sid, SuiteVersion: "2.0", Harness: "harness-a", Model: wrongModel,
				StartedAt: t0, EndedAt: t0.Add(110 * time.Second), CodingWallSeconds: 110, TotalEnergyWh: 100.0,
				Results: batchResults,
			}); err != nil {
				t.Fatal(err)
			}
			lb, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
			if len(lb.Rows) != 1 || lb.Rows[0].SuiteWallVerified || slices.Contains(lb.Rows[0].Badges, "fastest_suite") {
				t.Fatalf("HIGH #7: manifest %q falsely verified raw local model org/model: %+v", wrongModel, lb.Rows)
			}
		}

		// Positive control: exact raw model "org/model" verifies and earns fastest_suite.
		if err := st.SaveSuiteBatch(runstore.SuiteBatchRecord{
			SuiteID: sid, SuiteVersion: "2.0", Harness: "harness-a", Model: "org/model",
			StartedAt: t0, EndedAt: t0.Add(110 * time.Second), CodingWallSeconds: 110, TotalEnergyWh: 100.0,
			Results: batchResults,
		}); err != nil {
			t.Fatal(err)
		}
		lbOK, _ := fetchV22LB(t, ts.URL, "?suite=2.0")
		if len(lbOK.Rows) != 1 || !lbOK.Rows[0].SuiteWallVerified || !slices.Contains(lbOK.Rows[0].Badges, "fastest_suite") {
			t.Fatalf("HIGH #7 positive control failed for exact raw model org/model: %+v", lbOK.Rows)
		}
	})

	// 3. MEDIUM #6b — exploratory board, exploratory task board, and run detail shared energy parity
	t.Run("medium_6b_exploratory_board_task_detail_shared_energy_parity", func(t *testing.T) {
		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		const sid = "r5-exploratory-5wh"
		// Scene 1: failed 96 Wh first attempt (t0), plus passing 1 Wh retry (t0+5m) in same 5 Wh suite.
		seedV22Run(t, st, v22FixtureOpts{
			Task: "r-rain-window", Model: "org/exp-parity", IsLocal: true, EndpointLocality: "local", WallS: 200,
			StartedAt:     t0,
			EndedAt:       t0.Add(200 * time.Second),
			Usage:         &runstore.UsageInfo{CostUSD: 0.0144, CostSource: "electricity", IsLocal: true},
			Energy:        &runstore.EnergyInfo{EnergyWh: 96.0, SuiteEnergyWh: 5.0, SharedBatch: true, Source: "nvidia-smi"},
			Orchestration: &runstore.OrchestrationInfo{SuiteID: sid},
			Eval:          failEval,
		})
		seedV22Run(t, st, v22FixtureOpts{
			Task: "r-rain-window", Model: "org/exp-parity", IsLocal: true, EndpointLocality: "local", WallS: 200,
			StartedAt:     t0.Add(5 * time.Minute),
			EndedAt:       t0.Add(5*time.Minute + 200*time.Second),
			Usage:         &runstore.UsageInfo{CostUSD: 0.00015, CostSource: "electricity", IsLocal: true},
			Energy:        &runstore.EnergyInfo{EnergyWh: 1.0, SuiteEnergyWh: 5.0, SharedBatch: true, Source: "nvidia-smi"},
			Orchestration: &runstore.OrchestrationInfo{SuiteID: sid},
			Eval:          passEval,
			Judge:         &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 90},
		})
		var glassID string
		for i, sc := range canonicalV2Scenes[1:] {
			id := seedV22Run(t, st, v22FixtureOpts{
				Task: sc, Model: "org/exp-parity", IsLocal: true, EndpointLocality: "local", WallS: 200,
				StartedAt:     t0.Add(time.Duration(i+1) * time.Second),
				EndedAt:       t0.Add(time.Duration(i+1)*time.Second + 200*time.Second),
				Usage:         &runstore.UsageInfo{CostUSD: 0.00015, CostSource: "electricity", IsLocal: true},
				Energy:        &runstore.EnergyInfo{EnergyWh: 1.0, SuiteEnergyWh: 5.0, SharedBatch: true, Source: "nvidia-smi"},
				Orchestration: &runstore.OrchestrationInfo{SuiteID: sid},
				Eval:          passEval,
				Judge:         &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 90},
			})
			if sc == "r-glass-counter" {
				glassID = id
			}
		}
		if err := st.SaveSuiteBatch(runstore.SuiteBatchRecord{
			SuiteID: sid, SuiteVersion: "2.0", Harness: "harness-a", Model: "org/exp-parity",
			StartedAt: t0, EndedAt: t0.Add(10 * time.Minute), CodingWallSeconds: 200, TotalEnergyWh: 5.0,
		}); err != nil {
			t.Fatal(err)
		}

		srv := server.New(server.Options{Store: st})
		defer srv.Close()
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		lbExpFull, _ := fetchV22LB(t, ts.URL, "?suite=2.0&selection=best_of_history")
		lbExpTask, _ := fetchV22LB(t, ts.URL, "?suite=2.0&selection=best_of_history&task=r-glass-counter")
		if len(lbExpFull.Rows) != 1 || len(lbExpTask.Rows) != 1 {
			t.Fatalf("expected 1 row in exploratory full & task boards, got %d / %d", len(lbExpFull.Rows), len(lbExpTask.Rows))
		}
		findScene := func(row server.LeaderboardRow, id string) server.SceneScore {
			for _, ss := range row.SceneScores {
				if ss.ID == id {
					return ss
				}
			}
			t.Fatalf("scene %s not found in row %+v", id, row.SceneScores)
			return server.SceneScore{}
		}
		fullGlass := findScene(lbExpFull.Rows[0], "r-glass-counter")
		taskGlass := findScene(lbExpTask.Rows[0], "r-glass-counter")

		resp, err := http.Get(ts.URL + "/api/v1/runs/" + glassID + "?scoring=v2.2")
		if err != nil {
			t.Fatalf("GET detail: %v", err)
		}
		defer resp.Body.Close()
		var detail struct {
			Score struct {
				Efficiency int    `json:"efficiency"`
				Total      int    `json:"total"`
				CostValid  bool   `json:"cost_valid"`
				CostBasis  string `json:"cost_basis"`
			} `json:"score"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
			t.Fatalf("decode detail: %v", err)
		}

		if fullGlass.ScoreEfficiency != 0 || taskGlass.ScoreEfficiency != 0 || detail.Score.Efficiency != 0 {
			t.Fatalf("MEDIUM #6b: exploratory views disagreed on r-glass-counter efficiency: full=%d task=%d detail=%d (want all 0)",
				fullGlass.ScoreEfficiency, taskGlass.ScoreEfficiency, detail.Score.Efficiency)
		}
		if fullGlass.Score != taskGlass.Score || fullGlass.Score != detail.Score.Total {
			t.Fatalf("MEDIUM #6b: exploratory views disagreed on r-glass-counter total: full=%d task=%d detail=%d",
				fullGlass.Score, taskGlass.Score, detail.Score.Total)
		}

		// Also verify reconciliation occurs BEFORE comparing exploratory candidates:
		// a later standalone passing run with valid electricity cost (50 Wh -> E > 0) MUST beat
		// the unreconciled 1 Wh shared-batch candidate (E = 0) on both full and task exploratory boards!
		validGlassID := seedV22Run(t, st, v22FixtureOpts{
			Task: "r-glass-counter", Model: "org/exp-parity", IsLocal: true, EndpointLocality: "local", WallS: 200,
			StartedAt: t0.Add(15 * time.Minute),
			EndedAt:   t0.Add(15*time.Minute + 200*time.Second),
			Usage:     &runstore.UsageInfo{CostUSD: 0.0075, CostSource: "electricity", IsLocal: true},
			Energy:    &runstore.EnergyInfo{EnergyWh: 50.0, Source: "nvidia-smi"},
			Eval:      passEval,
			Judge:     &runstore.JudgeReport{JudgeModel: "judge/neutral", Overall: 90},
		})
		validGlassBundle, err := st.Load(validGlassID)
		if err != nil {
			t.Fatal(err)
		}
		wantGlassPubID := runstore.PublicRunID(validGlassBundle.Meta)
		lbExpFull2, _ := fetchV22LB(t, ts.URL, "?suite=2.0&selection=best_of_history")
		lbExpTask2, _ := fetchV22LB(t, ts.URL, "?suite=2.0&selection=best_of_history&task=r-glass-counter")
		fullGlass2 := findScene(lbExpFull2.Rows[0], "r-glass-counter")
		taskGlass2 := findScene(lbExpTask2.Rows[0], "r-glass-counter")
		if fullGlass2.RunID != wantGlassPubID || taskGlass2.RunID != wantGlassPubID {
			t.Fatalf("MEDIUM #6b: exploratory candidate selection failed to reconcile before comparing: full=%s task=%s want=%s",
				fullGlass2.RunID, taskGlass2.RunID, wantGlassPubID)
		}
		if fullGlass2.ScoreEfficiency <= 0 || fullGlass2.ScoreEfficiency != taskGlass2.ScoreEfficiency {
			t.Fatalf("MEDIUM #6b: expected positive equal efficiency on selected standalone candidate, got full=%d task=%d",
				fullGlass2.ScoreEfficiency, taskGlass2.ScoreEfficiency)
		}
	})
}
