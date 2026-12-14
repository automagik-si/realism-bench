package server_test

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"automagik.si/lmark/internal/runstore"
	"automagik.si/lmark/internal/server"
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
	ActiveSuite       string                   `json:"active_suite"`
	ScoringVersion    string                   `json:"scoring_version"`
	Provisional       bool                     `json:"provisional"`
	ProvisionalReason string                   `json:"provisional_reason"`
	JudgeModels       []string                 `json:"judge_models"`
	BadgeScope        string                   `json:"badge_scope"`
	Categories        []server.OutlierCategory `json:"categories"`
	Rows              []server.LeaderboardRow  `json:"rows"`
}

func fetchV22LB(t *testing.T, tsURL, query string) (v22LBResp, map[string]any) {
	t.Helper()
	resp, err := http.Get(tsURL + "/api/v1/leaderboard" + query)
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
		}
		return ids
	}

	// 1. Adversarial Junk (J=18, max P=400, max T=400, max S=600, max E=800 -> 4,916)
	// vs Solid J=55 with ZERO bonuses (SoftwareGL P=0, 0 votes T=0, missing wall S=0, missing cost E=0 -> 5,010)
	junkIDs := seedFullSuite("archetype-junk", 18, 120, 0.0001, 800, 5, false, "", 0, false)
	// Give Junk 8/8 verified legacy binary "real" responses per scene so T=400 while Craft remains J=18 (C=1116)!
	// (Note: legacy binary votes affect T without moving Craft q from 0.18!)
	for _, rid := range junkIDs {
		for v := 0; v < 8; v++ {
			if err := st.AppendRealityVote(runstore.RealityVote{
				ID:           fmt.Sprintf("junk-%s-%d", rid, v),
				SuiteVersion: "2.0",
				ClipID:       rid,
				Guess:        "real",
				RealismTier:  0,
				Voter:        fmt.Sprintf("person-%d", v),
				VoterTier:    runstore.VoterTierPublicPasskey,
				CreatedAt:    now.Add(time.Duration(v) * time.Second),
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
	if gz.JudgeCount != 1 || gz.CraftSource != "judge" || gz.ScoreCraft != 0 || gz.ScoreLow != gz.Score || gz.ScoreHigh != gz.Score || !gz.Eligible {
		t.Fatalf("genuine J=0 must count as judged & eligible with tight bounds: %+v", gz)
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
		resp, err := http.Get(ts.URL + "/api/v1/runs/" + tc.id)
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
		for _, sc := range canonicalV2Scenes {
			var orch *runstore.OrchestrationInfo
			if suiteID != "" {
				orch = &runstore.OrchestrationInfo{SuiteID: suiteID, SuiteWallSeconds: suiteWallS}
			}
			seedV22Run(t, st, v22FixtureOpts{
				Task: sc, Model: model, Harness: harness, IsLocal: isLocal, WallS: wallS,
				Usage:         &runstore.UsageInfo{CostUSD: usd, CostSource: "harness", IsLocal: isLocal},
				Orchestration: orch,
				Recipe:        recipe,
				Eval:          &runstore.EvalReport{Passed: true, AvgFPS: 60, Realtime: &rt},
				Judge:         &runstore.JudgeReport{JudgeModel: judgeModel, Overall: j},
			})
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
		&runstore.RecipeInfo{ID: "stack-local", Badge: "Local", Model: "openai/shared-alpha", WeightsRepo: "org/shared-alpha"}, "batch-local", 1200, false)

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
	// A1 and B have identical Score -> equal scores split rank ties (both Rank=1, RankBest=1, RankWorst=2; C gets Rank=3)!
	if len(lbCollapsed.Rows) != 3 {
		t.Fatalf("expected 3 collapsed rows under best_per_model=1, got %d", len(lbCollapsed.Rows))
	}
	if lbCollapsed.Rows[0].Score != lbCollapsed.Rows[1].Score ||
		lbCollapsed.Rows[0].Rank != 1 || lbCollapsed.Rows[1].Rank != 1 ||
		lbCollapsed.Rows[0].RankWorst != 2 || lbCollapsed.Rows[1].RankWorst != 2 ||
		lbCollapsed.Rows[2].Rank != 3 {
		t.Fatalf("equal scores must split rank ties (1, 1, 3): ranks=(%d[%d-%d], %d[%d-%d], %d)",
			lbCollapsed.Rows[0].Rank, lbCollapsed.Rows[0].RankBest, lbCollapsed.Rows[0].RankWorst,
			lbCollapsed.Rows[1].Rank, lbCollapsed.Rows[1].RankBest, lbCollapsed.Rows[1].RankWorst,
			lbCollapsed.Rows[2].Rank)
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
