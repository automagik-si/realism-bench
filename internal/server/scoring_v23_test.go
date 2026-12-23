package server_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/client"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

const v22GoldenFile = "testdata/v22_golden.json"

// v23Stamp is the start time of every fixture run, and part of its ID.
var v23Stamp = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// Models of the fixture store, one row each.
const (
	v23Neutral = "qwen/qwen4-35b-a3b"
	v23OpenAI  = "gpt-6.3-astra"
	v23Google  = "google/gemma-4-31b-it"
	v23Claude  = "claude-opus-5-5"
)

var v23Harness = map[string]string{v23Neutral: "custom", v23OpenAI: "codex", v23Google: "alex", v23Claude: "claude"}

func v23RunID(model, scene string) string {
	return scene + "/20260101-000000_" + v23Harness[model] + "_" + filepath.Base(model)
}

// seedV23Store writes a store with fixed run IDs and times that covers what v2.2 scores: four
// rows, metered and wrong-sensor energy, API cost, a failed, an unjudged and a missing scene,
// and human votes.
func seedV23Store(t *testing.T) *runstore.Store {
	t.Helper()
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for mi, model := range []string{v23Neutral, v23OpenAI, v23Google, v23Claude} {
		for si, scene := range canonicalV2Scenes {
			if model == v23Google && scene == "last-call" {
				continue
			}
			id := v23RunID(model, scene)
			dir := filepath.Join(st.RunsDir(), filepath.FromSlash(id))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			wall := float64(600 + 100*mi + 10*si)
			meta := runstore.RunMeta{
				ID: id, Task: scene, SuiteVersion: "2.0", User: "bench",
				Harness: v23Harness[model], Model: model, Effort: "high",
				StartedAt: v23Stamp, EndedAt: v23Stamp.Add(time.Duration(wall) * time.Second), WallSeconds: wall,
				Usage: &runstore.UsageInfo{InputTokens: 1000, OutputTokens: 2000, TotalTokens: 3000},
			}
			judge := "gemini-4-neon-medium"
			switch model {
			case v23Neutral, v23Google:
				source := "power-cmd"
				if model == v23Google {
					source, judge = "hwmon", "gpt-6.3-astra"
				}
				meta.IsLocal, meta.EndpointLocality = true, "local"
				meta.Recipe = &runstore.RecipeInfo{ID: "recipe-" + filepath.Base(model), Model: model, HardwareGPUs: "1x-example-gpu-96gb"}
				meta.Energy = &runstore.EnergyInfo{EnergyWh: 100 + float64(si), AvgWatts: 300, Source: source, KWhRateUSD: 0.2, ElectricityUSD: 0.02}
			default:
				meta.Usage.CostUSD, meta.Usage.CostSource = 1.5+float64(si)/10, "pricing_table"
			}
			if err := st.SaveMeta(dir, meta); err != nil {
				t.Fatal(err)
			}
			passed := !(model == v23Google && scene == "r-rain-window")
			ev := runstore.EvalReport{RunID: id, Task: scene, SuiteVersion: "2.0", EvaluatedAt: v23Stamp, Passed: passed, AvgFPS: 50, P95FrameMs: 20, P99FrameMs: 25, Realtime: boolPtr(true)}
			if !passed {
				ev.FailureReason = "scene appears static across timestamps"
			}
			if err := st.SaveEval(dir, ev); err != nil {
				t.Fatal(err)
			}
			if model == v23Claude && scene == "last-call" {
				continue
			}
			if err := st.SaveJudge(dir, runstore.JudgeReport{RunID: id, JudgeHarness: "agy", JudgeModel: judge, JudgedAt: v23Stamp, Overall: float64(60 + 5*mi + si), Summary: "fixture"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i, model := range []string{v23Neutral, v23OpenAI, v23Neutral} {
		if err := st.AppendRealityVote(runstore.RealityVote{
			ID: "vote-" + string(rune('a'+i)), SuiteVersion: "2.0", Task: "r-wet-lot", ClipID: v23RunID(model, "r-wet-lot"),
			Guess: "ai", RealismTier: 3 + i%2, WatchMs: 9000, VoterTier: runstore.VoterTierPublicPasskey, Voter: "voter-" + string(rune('a'+i)), CreatedAt: v23Stamp.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

func v23Get(t *testing.T, st *runstore.Store, public bool, path string) (int, []byte) {
	t.Helper()
	srv := server.New(server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok", ValidRunsOnly: public})
	defer srv.Close()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	body, _ := io.ReadAll(rec.Body)
	return rec.Code, body
}

// v22GoldenResponses returns the v2.2 answers that v2.3 must never change, by request.
func v22GoldenResponses(t *testing.T, st *runstore.Store) map[string]json.RawMessage {
	t.Helper()
	const cutoff = "vote_cutoff=2026-02-01T00:00:00Z"
	out := map[string]json.RawMessage{}
	get := func(public bool, path string) {
		mode := "view "
		if public {
			mode = "serve "
		}
		// The recorded requests are from before v2.3, when v2.2 was what they got without asking.
		code, body := v23Get(t, st, public, path+"&scoring=v2.2")
		if code != http.StatusOK && code != http.StatusNotFound {
			t.Fatalf("GET %s = %d: %s", path, code, body)
		}
		out[mode+path] = bytes.TrimSpace(body)
	}
	for _, public := range []bool{false, true} {
		get(public, "/api/v1/leaderboard?suite=2.0&"+cutoff)
		get(public, "/api/v1/runs?suite=2.0")
		for _, model := range []string{v23Neutral, v23OpenAI, v23Google, v23Claude} {
			get(public, "/api/v1/runs/"+v23RunID(model, "r-rain-window")+"?"+cutoff)
		}
	}
	return out
}

// TestV22ResponsesUnchanged compares full v2.2 responses with the ones recorded before v2.3
// existed. The file was written by this test on code without v2.3; record it again only for a
// deliberate change of v2.2.
func TestV22ResponsesUnchanged(t *testing.T) {
	if os.Getenv("REALISM_BENCH_RECORD_V22") == "1" {
		raw, err := json.MarshalIndent(v22GoldenResponses(t, seedV23Store(t)), "", " ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(v22GoldenFile, append(raw, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(v22GoldenFile)
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]json.RawMessage
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	check := func(name string, st *runstore.Store) {
		got := v22GoldenResponses(t, st)
		if len(got) != len(want) {
			t.Fatalf("%s: %d responses, recorded %d", name, len(got), len(want))
		}
		for path, body := range got {
			var g, w bytes.Buffer
			if err := json.Compact(&g, body); err != nil {
				t.Fatal(err)
			}
			if err := json.Compact(&w, want[path]); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(g.Bytes(), w.Bytes()) {
				t.Errorf("%s: %s changed\n got %s\nwant %s", name, path, g.Bytes(), w.Bytes())
			}
		}
	}
	check("v2.2 store", seedV23Store(t))
	withEvidence := seedV23Store(t)
	seedPanelReports(t, withEvidence)
	writeCorrections(t, withEvidence, usageCorrection)
	server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
	for _, category := range []string{"model_failure", "leftover_files", "infrastructure", "unclassified"} {
		mustPostFailure(t, withEvidence, failedMeta(t, withEvidence, v23OpenAI, "r-wet-lot", category))
	}
	check("store with panel reports, corrections and failure records", withEvidence)
	writeCorrections(t, withEvidence, "{")
	check("store with an invalid corrections file", withEvidence)
	file := filepath.Join(withEvidence.Root, "corrections.jsonl")
	if err := errors.Join(os.Remove(file), os.Mkdir(file, 0o755)); err != nil {
		t.Fatal(err)
	}
	check("store with an unreadable corrections file", withEvidence)
}

func panelReport(judge string, score float64, blind bool) runstore.JudgeReport {
	return runstore.JudgeReport{JudgeHarness: "panel", JudgeModel: judge, JudgeEffort: "medium", JudgedAt: v23Stamp, Overall: score, Summary: "panel fixture", Blind: blind}
}

func savePanel(t *testing.T, st *runstore.Store, model, scene string, reports ...runstore.JudgeReport) {
	t.Helper()
	b, err := st.Load(v23RunID(model, scene))
	if err != nil {
		t.Fatal(err)
	}
	for _, jr := range reports {
		if _, err := server.AddPanelReport(st, b.Meta.ID, jr); err != nil {
			t.Fatal(err)
		}
	}
}

// seedPanelReports gives every run a blind report from all three seats, own family included.
func seedPanelReports(t *testing.T, st *runstore.Store) {
	t.Helper()
	server.DropJudgeCorrections(t)
	for _, model := range []string{v23Neutral, v23OpenAI, v23Google, v23Claude} {
		for _, scene := range canonicalV2Scenes {
			if model == v23Google && scene == "last-call" {
				continue
			}
			for judge, score := range map[string]float64{"gemini-4-neon-medium": 90, "gpt-6.3-astra": 60, "claude-opus-5-6": 30} {
				if b, _ := st.Load(v23RunID(model, scene)); b.Meta.Model == judge {
					continue // the judge that made the run is refused on arrival
				}
				savePanel(t, st, model, scene, panelReport(judge, score, true))
			}
		}
	}
}

type v23Scene struct {
	ID            string   `json:"id"`
	Score         int      `json:"score"`
	ScoreCraft    int      `json:"score_craft"`
	ScoreHigh     int      `json:"score_high"`
	JudgeValid    bool     `json:"judge_valid"`
	JudgeScore    *float64 `json:"judge_score"`
	JudgeStatus   string   `json:"judge_status"`
	JudgePanel    string   `json:"judge_panel"`
	ScoringSchema string   `json:"scoring_version"`
}

type v23Row struct {
	Model            string     `json:"model"`
	ScoringVersion   string     `json:"scoring_version"`
	Score            int        `json:"score"`
	Rank             int        `json:"rank"`
	Eligible         bool       `json:"eligible"`
	Provisional      bool       `json:"provisional"`
	JudgeStatus      string     `json:"judge_status"`
	JudgeModels      []string   `json:"judge_models"`
	ExclusionReasons []string   `json:"exclusion_reasons"`
	Badges           []string   `json:"badges"`
	SceneScores      []v23Scene `json:"scene_scores"`
}

type v23Board struct {
	ScoringVersion string   `json:"scoring_version"`
	JudgePanel     string   `json:"judge_panel"`
	Season         string   `json:"season"`
	Rows           []v23Row `json:"rows"`
}

func v23BoardOf(t *testing.T, st *runstore.Store) (v23Board, map[string]v23Row) {
	t.Helper()
	code, body := v23Get(t, st, false, "/api/v1/leaderboard?suite=2.0&scoring=v2.3")
	if code != http.StatusOK {
		t.Fatalf("v2.3 leaderboard = %d: %s", code, body)
	}
	var board v23Board
	if err := json.Unmarshal(body, &board); err != nil {
		t.Fatal(err)
	}
	rows := map[string]v23Row{}
	for _, r := range board.Rows {
		rows[r.Model] = r
	}
	return board, rows
}

func TestV23PanelScoresEachRunWithTheOtherFamilies(t *testing.T) {
	st := seedV23Store(t)
	seedPanelReports(t, st)
	board, rows := v23BoardOf(t, st)
	if board.ScoringVersion != "v2.3" || board.JudgePanel == "" || board.Season == "" {
		t.Fatalf("board does not name its version, season and panel: %+v", board)
	}
	// Seats score 90 (Google), 60 (OpenAI) and 30 (Anthropic) everywhere.
	for model, want := range map[string]float64{v23Neutral: 60, v23OpenAI: 60, v23Google: 45, v23Claude: 75} {
		row := rows[model]
		if row.ScoringVersion != "v2.3" || len(row.SceneScores) != 5 {
			t.Fatalf("%s: version %q, %d scenes", model, row.ScoringVersion, len(row.SceneScores))
		}
		sc := row.SceneScores[1]
		if sc.JudgeScore == nil || *sc.JudgeScore != want || !sc.JudgeValid || sc.JudgeStatus != "complete" || sc.JudgePanel != board.JudgePanel || sc.ScoringSchema != "v2.3" {
			t.Errorf("%s: scene %+v, want judge score %v", model, sc, want)
		}
	}
	// Different judges per row are the panel working, not a reason to hold back ranks.
	for _, model := range []string{v23Neutral, v23OpenAI, v23Claude} {
		if r := rows[model]; !r.Eligible || r.Provisional || r.Rank < 1 || r.JudgeStatus != "complete" {
			t.Errorf("%s: eligible=%v provisional=%v rank=%d status=%s reasons=%v", model, r.Eligible, r.Provisional, r.Rank, r.JudgeStatus, r.ExclusionReasons)
		}
	}
	if got := rows[v23Claude].JudgeModels; len(got) != 2 {
		t.Errorf("claude row judges = %v, want the two other seats", got)
	}
}

func TestV23MissingSeatIsNeverAveragedAway(t *testing.T) {
	st := seedV23Store(t)
	seedPanelReports(t, st)
	b, err := st.Load(v23RunID(v23Neutral, "r-wet-lot"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(b.Dir, "judges.json")); err != nil {
		t.Fatal(err)
	}
	savePanel(t, st, v23Neutral, "r-wet-lot", panelReport("gemini-4-neon", 90, true), panelReport("gpt-6.3-astra", 60, true))
	_, rows := v23BoardOf(t, st)
	row := rows[v23Neutral]
	if row.Eligible || !row.Provisional || row.Rank > 0 || row.JudgeStatus != "partial" {
		t.Fatalf("row with a missing seat: %+v", row)
	}
	for _, sc := range row.SceneScores {
		if sc.ID == "r-wet-lot" && (sc.JudgeValid || sc.JudgeScore != nil || sc.JudgeStatus != "partial" || sc.ScoreHigh <= sc.Score) {
			t.Fatalf("scene with a missing seat was scored: %+v", sc)
		}
	}
}

func TestV23WithoutPanelReportsIsPending(t *testing.T) {
	_, rows := v23BoardOf(t, seedV23Store(t))
	if r := rows[v23Neutral]; r.JudgeStatus != "pending" || r.Eligible || r.Rank > 0 {
		t.Fatalf("judge.json alone must not judge a v2.3 row: %+v", r)
	}
}

// A run whose reports cannot be read was perhaps judged, so neither page may call it pending.
func TestV23UnreadablePanelReportsAreAnErrorState(t *testing.T) {
	id := v23RunID(v23Neutral, "r-wet-lot")
	v22Page := "/api/v1/runs/" + id + "?scoring=v2.2&vote_cutoff=2026-02-01T00:00:00Z"
	for name, breakFile := range map[string]func(file string) error{
		"corrupt":    func(file string) error { return os.WriteFile(file, []byte("[{"), 0o644) },
		"unreadable": func(file string) error { return errors.Join(os.Remove(file), os.Mkdir(file, 0o755)) },
	} {
		t.Run(name, func(t *testing.T) {
			st := seedV23Store(t)
			seedPanelReports(t, st)
			_, before := v23BoardOf(t, st)
			_, v22Before := v23Get(t, st, false, v22Page)
			b, err := st.Load(id)
			if err != nil {
				t.Fatal(err)
			}
			if err := breakFile(filepath.Join(b.Dir, "judges.json")); err != nil {
				t.Fatal(err)
			}

			_, rows := v23BoardOf(t, st)
			row := rows[v23Neutral]
			if row.JudgeStatus != "error" || row.Eligible || !row.Provisional || row.Rank > 0 {
				t.Errorf("row: %+v", row)
			}
			for _, sc := range row.SceneScores {
				want := "complete"
				if sc.ID == "r-wet-lot" {
					want = "error"
				}
				if sc.JudgeStatus != want {
					t.Errorf("scene %s has judge status %q, want %q", sc.ID, sc.JudgeStatus, want)
				}
			}
			for _, model := range []string{v23OpenAI, v23Google, v23Claude} {
				if got, want := rows[model], before[model]; got.Score != want.Score || got.JudgeStatus != want.JudgeStatus || got.Eligible != want.Eligible {
					t.Errorf("%s changed: %+v, was %+v", model, got, want)
				}
			}

			code, body := v23Get(t, st, false, "/api/v1/runs/"+id+"?scoring=v2.3")
			var page struct {
				Score struct {
					JudgeStatus string `json:"judge_status"`
					JudgeValid  bool   `json:"judge_valid"`
				} `json:"score"`
			}
			if err := json.Unmarshal(body, &page); err != nil {
				t.Fatal(err)
			}
			if code != http.StatusOK || page.Score.JudgeStatus != "error" || page.Score.JudgeValid || strings.Contains(string(body), st.Root) {
				t.Errorf("run page = %d: %+v", code, page)
			}
			if _, body := v23Get(t, st, false, v22Page); !bytes.Equal(body, v22Before) {
				t.Errorf("v2.2 run page changed: %s", body)
			}
		})
	}
}

func TestV23RunDetailMatchesBoardAndExplainsReports(t *testing.T) {
	st := seedV23Store(t)
	seedPanelReports(t, st)
	savePanel(t, st, v23Google, "r-wet-lot", panelReport("some/other-judge", 10, true))
	_, rows := v23BoardOf(t, st)
	for model, row := range rows {
		for _, sc := range row.SceneScores {
			code, body := v23Get(t, st, false, "/api/v1/runs/"+v23RunID(model, sc.ID)+"?scoring=v2.3")
			if code == http.StatusNotFound && model == v23Google {
				continue
			}
			var d struct {
				Score struct {
					Version string `json:"scoring_version"`
					Total   int    `json:"total"`
					Panel   string `json:"judge_panel"`
				} `json:"score"`
				Judges []struct {
					Judge   string  `json:"judge_model"`
					Overall float64 `json:"overall"`
					Blind   bool    `json:"blind"`
					Counted bool    `json:"counted"`
					Reason  string  `json:"reason"`
				} `json:"judges"`
			}
			if err := json.Unmarshal(body, &d); err != nil || code != http.StatusOK {
				t.Fatalf("%s %s: %d %v", model, sc.ID, code, err)
			}
			if d.Score.Version != "v2.3" || d.Score.Total != sc.Score || d.Score.Panel == "" {
				t.Errorf("%s %s: detail %+v, board %d", model, sc.ID, d.Score, sc.Score)
			}
			if model != v23Google || sc.ID != "r-wet-lot" {
				continue
			}
			reasons := map[string]string{}
			for _, j := range d.Judges {
				if j.Counted != (j.Reason == "") || !j.Blind {
					t.Errorf("report %+v", j)
				}
				reasons[j.Judge] = j.Reason
			}
			want := map[string]string{"gemini-4-neon-medium": "own_family", "gpt-6.3-astra": "", "claude-opus-5-6": "", "some/other-judge": "not_on_panel"}
			for judge, reason := range want {
				if got, ok := reasons[judge]; !ok || got != reason {
					t.Errorf("%s: reason %q (present %v), want %q", judge, got, ok, reason)
				}
			}
		}
	}
}

// TestV23RunDetailShowsJudgeNotes checks that the run page gets the judges' notes in the shape of
// the v2.2 judge block, and that the board and the run list stay without them.
func TestV23RunDetailShowsJudgeNotes(t *testing.T) {
	st := seedV23Store(t)
	id := v23RunID(v23Neutral, "r-wet-lot")
	full := panelReport("gemini-4-neon", 90, true)
	full.Strengths = []string{"note: puddles mirror the lamps"}
	full.Issues = []string{"note: the car floats"}
	full.Criteria = []runstore.CriterionScore{{ID: "lighting", Score: 8.5, Weight: 0.25, Notes: "note: soft shadows", Evidence: []string{"note: frame at 5s"}}}
	savePanel(t, st, v23Neutral, "r-wet-lot", full, panelReport("gpt-6.3-astra", 60, true))
	b, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	// The same two reports as v2.2 judge blocks: one with notes, one without.
	type notes struct{ Strengths, Issues, Criteria json.RawMessage }
	var v22 []notes
	for _, jr := range b.Judges {
		if err := st.SaveJudge(b.Dir, jr); err != nil {
			t.Fatal(err)
		}
		_, body := v23Get(t, st, false, "/api/v1/runs/"+id)
		var d struct{ Judge *notes }
		if err := json.Unmarshal(body, &d); err != nil || d.Judge == nil {
			t.Fatalf("v2.2 detail: %v %s", err, body)
		}
		v22 = append(v22, *d.Judge)
	}
	if err := os.Remove(filepath.Join(b.Dir, "judge.json")); err != nil {
		t.Fatal(err)
	}
	_, body := v23Get(t, st, false, "/api/v1/runs/"+id+"?scoring=v2.3")
	var v23 struct{ Judges []notes }
	if err := json.Unmarshal(body, &v23); err != nil {
		t.Fatal(err)
	}
	if len(v22[0].Strengths) == 0 || len(v22[0].Issues) == 0 || !bytes.Contains(v22[0].Criteria, []byte(`"evidence"`)) || !reflect.DeepEqual(v23.Judges, v22) {
		t.Errorf("notes in v2.3: %s\nwant the v2.2 ones: %s", v23.Judges, v22)
	}
	for _, path := range []string{"/api/v1/leaderboard?suite=2.0&scoring=v2.3", "/api/v1/runs?suite=2.0&scoring=v2.3"} {
		code, body := v23Get(t, st, false, path)
		if code != http.StatusOK || !bytes.Contains(body, []byte(`"`+v23Neutral+`"`)) {
			t.Errorf("GET %s = %d, without the run's model", path, code)
		}
		if at := bytes.Index(body, []byte("note: ")); at >= 0 {
			t.Errorf("GET %s has judge notes: %s", path, body[at:min(at+80, len(body))])
		}
	}
}

func TestAddPanelReportReplacesButNeverDowngrades(t *testing.T) {
	st := seedV23Store(t)
	id := v23RunID(v23Neutral, "r-wet-lot")
	savePanel(t, st, v23Neutral, "r-wet-lot", panelReport("gemini-4-neon-medium", 50, false), panelReport("gemini-4-neon", 70, true))
	b, _ := st.Load(id)
	if len(b.Judges) != 1 || b.Judges[0].Overall != 70 || b.Judges[0].RunID != id || !b.Judges[0].Blind {
		t.Fatalf("reports after replacement: %+v", b.Judges)
	}
	if _, err := server.AddPanelReport(st, id, panelReport("gemini-4-neon", 10, false)); err == nil {
		t.Fatal("a report that is not blind replaced a blind one")
	}
	if _, err := server.AddPanelReport(st, id, panelReport(v23Neutral, 99, true)); err == nil {
		t.Fatal("a self-judging report was accepted")
	}
	noScore := panelReport("claude-opus-5-6", 0, true)
	noScore.OverallMissing = true
	if _, err := server.AddPanelReport(st, id, noScore); err == nil {
		t.Fatal("a report without an overall score was accepted")
	}
	if b.Judge == nil || b.Judge.Overall == 70 {
		t.Fatal("judge.json was touched")
	}
}

func TestPanelReportEndpoint(t *testing.T) {
	st := seedV23Store(t)
	srv := httptest.NewServer(server.New(server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok", ValidRunsOnly: true}).Handler())
	defer srv.Close()
	id := v23RunID(v23Neutral, "r-wet-lot")
	jr := panelReport("claude-opus-5-6", 42, true)
	if err := client.AttachPanelReport(srv.URL, "wrong", id, &jr); err == nil {
		t.Fatal("accepted without the token")
	}
	if err := client.AttachPanelReport(srv.URL, "tok", id, &jr); err != nil {
		t.Fatal(err)
	}
	if b, _ := st.Load(id); len(b.Judges) != 1 || b.Judges[0].Overall != 42 || !b.Judges[0].Blind || b.Judges[0].JudgeEffort != "medium" {
		t.Fatalf("stored reports: %+v", b.Judges)
	}
}

func patchJudges(t *testing.T, opts server.Options, method, token, id, body string) (int, string) {
	t.Helper()
	return sendSubmission(t, opts, method, token, id+"/judges", body)
}

func sendSubmission(t *testing.T, opts server.Options, method, token, path, body string) (int, string) {
	t.Helper()
	srv := server.New(opts)
	defer srv.Close()
	req := httptest.NewRequest(method, "/api/v1/submissions/"+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestPanelReportEndpointRefusals(t *testing.T) {
	st := seedV23Store(t)
	id := v23RunID(v23Neutral, "r-wet-lot")
	open := server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok"}
	closed := server.Options{Store: st, SubmitToken: "tok"}
	const good = `{"judge_model":"claude-opus-5-6","overall":0,"blind":true}`
	for name, tc := range map[string]struct {
		opts                    server.Options
		method, token, id, body string
		want                    int
	}{
		"no token":         {open, "PATCH", "", id, good, 401},
		"wrong token":      {open, "PATCH", "nope", id, good, 401},
		"submissions off":  {closed, "PATCH", "tok", id, good, 403},
		"POST":             {open, "POST", "tok", id, good, 405},
		"PUT":              {open, "PUT", "tok", id, good, 405},
		"unknown run":      {open, "PATCH", "tok", "r-wet-lot/none", good, 404},
		"missing overall":  {open, "PATCH", "tok", id, `{"judge_model":"claude-opus-5-6"}`, 400},
		"null overall":     {open, "PATCH", "tok", id, `{"judge_model":"claude-opus-5-6","overall":null}`, 400},
		"negative overall": {open, "PATCH", "tok", id, `{"judge_model":"claude-opus-5-6","overall":-1}`, 400},
		"judges itself":    {open, "PATCH", "tok", id, `{"judge_model":"` + v23Neutral + `","overall":9}`, 400},
	} {
		if code, body := patchJudges(t, tc.opts, tc.method, tc.token, tc.id, tc.body); code != tc.want {
			t.Errorf("%s = %d, want %d: %s", name, code, tc.want, body)
		}
	}
	if b, _ := st.Load(id); len(b.Judges) != 0 {
		t.Fatalf("a refused report was stored: %+v", b.Judges)
	}
	if code, body := patchJudges(t, open, "PATCH", "tok", id, good); code != 200 {
		t.Fatalf("an overall of 0 = %d: %s", code, body)
	}
}

func TestPanelReportStoreFailures(t *testing.T) {
	const good = `{"judge_model":"claude-opus-5-6","overall":50,"blind":true}`
	id := v23RunID(v23Neutral, "r-wet-lot")
	for name, breakStore := range map[string]func(file string) error{
		"corrupt file": func(file string) error { return os.WriteFile(file, []byte(`[{"judge_model":"gemini`), 0o644) },
		"cannot save":  func(file string) error { return os.MkdirAll(filepath.Join(file, "in-the-way"), 0o755) },
	} {
		st := seedV23Store(t)
		file := filepath.Join(st.RunsDir(), filepath.FromSlash(id), "judges.json")
		if err := breakStore(file); err != nil {
			t.Fatal(err)
		}
		code, body := patchJudges(t, server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok"}, "PATCH", "tok", id, good)
		if code != http.StatusInternalServerError || strings.Contains(body, st.Root) || strings.Contains(body, "judges.json") {
			t.Errorf("%s = %d: %s", name, code, body)
		}
		if name == "corrupt file" {
			if raw, _ := os.ReadFile(file); string(raw) != `[{"judge_model":"gemini` {
				t.Errorf("the corrupt file was overwritten: %s", raw)
			}
		}
		if _, err := server.AddPanelReport(st, id, panelReport("claude-opus-5-6", 50, true)); err == nil {
			t.Errorf("%s: the CLI path reported success", name)
		}
	}
}

// logBuffer collects the server log of a test.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// take returns the lines logged since the last call.
func (l *logBuffer) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	text := strings.TrimSpace(l.buf.String())
	l.buf.Reset()
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func captureLog(t *testing.T) *logBuffer {
	t.Helper()
	l, old := &logBuffer{}, log.Writer()
	log.SetOutput(l)
	t.Cleanup(func() { log.SetOutput(old) })
	return l
}

// checkCauseLogged wants one log line for an answer of 500, with the endpoint and the cause that
// the answer leaves out, and none for another answer.
func checkCauseLogged(t *testing.T, l *logBuffer, what string, code int, path, cause, body string) {
	t.Helper()
	lines := l.take()
	switch {
	case code != http.StatusInternalServerError && len(lines) != 0:
		t.Errorf("%s = %d logged %q", what, code, lines)
	case code == http.StatusInternalServerError && (len(lines) != 1 || !strings.Contains(lines[0], path) || !strings.Contains(lines[0], cause)):
		t.Errorf("%s logged %q, want one line with %q and %q", what, lines, path, cause)
	case strings.Contains(body, cause):
		t.Errorf("%s publishes the cause: %s", what, body)
	}
}

// An endpoint that reads runs says 404 for a missing run and 500 for a broken store, and never
// where the store is.
func TestStoreErrorsNameNoPath(t *testing.T) {
	const report = `{"judge_model":"claude-opus-5-6","overall":50,"blind":true}`
	const recipe = `{"id":"some-recipe"}`
	const orchestration = `{"subagents_spawned":2}`
	id := v23RunID(v23Neutral, "r-wet-lot")
	replace := func(file, content string) error {
		if err := os.RemoveAll(file); err != nil {
			return err
		}
		return os.WriteFile(file, []byte(content), 0o644)
	}
	for name, tc := range map[string]struct {
		breakStore func(st *runstore.Store, meta string) error
		run, board int
		upload     int // a file upload needs the run's folder, not its meta.json
		cause      string
	}{
		"missing run":       {func(st *runstore.Store, meta string) error { return os.RemoveAll(filepath.Dir(meta)) }, 404, 200, 404, "no such file"},
		"missing meta.json": {func(st *runstore.Store, meta string) error { return os.Remove(meta) }, 404, 200, 200, "no such file"},
		"corrupt meta.json": {func(st *runstore.Store, meta string) error { return replace(meta, `{"id":`) }, 500, 200, 200, "unexpected end of JSON input"},
		"unreadable meta.json": {func(st *runstore.Store, meta string) error {
			return errors.Join(os.Remove(meta), os.Mkdir(meta, 0o755))
		}, 500, 200, 200, "is a directory"},
		"unreadable runs": {func(st *runstore.Store, meta string) error { return replace(st.RunsDir(), "x") }, 500, 500, 500, "not a directory"},
	} {
		logged := captureLog(t)
		st := seedV23Store(t)
		if err := tc.breakStore(st, filepath.Join(st.RunsDir(), filepath.FromSlash(id), "meta.json")); err != nil {
			t.Fatal(err)
		}
		check := func(what string, code, want int, body, path string) {
			t.Helper()
			checkCauseLogged(t, logged, name+", "+what, code, path, tc.cause, body)
			if code != want || strings.Contains(body, st.Root) || (code != 200 && strings.Contains(body, "meta.json")) {
				t.Errorf("%s, %s = %d, want %d: %.300s", name, what, code, want, body)
			}
		}
		opts := server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok"}
		for path, payload := range map[string]string{"/judges": report, "/judge": report, "/recipe": recipe, "/orchestration": orchestration} {
			code, body := sendSubmission(t, opts, "PATCH", "tok", id+path, payload)
			check("PATCH "+path, code, tc.run, body, id+path)
		}
		for _, path := range []string{"/api/v1/runs", "/api/v1/reality/next", "/api/v1/arena/pair"} {
			code, body := v23Get(t, st, false, path)
			check(path, code, tc.board, string(body), path)
		}
		for _, scoring := range []string{"v2.2", "v2.3"} {
			code, page := v23Get(t, st, false, "/api/v1/runs/"+id+"?scoring="+scoring)
			check("run page "+scoring, code, tc.run, string(page), "/api/v1/runs/"+id)
			code, board := v23Get(t, st, false, "/api/v1/leaderboard?suite=2.0&scoring="+scoring)
			check("leaderboard "+scoring, code, tc.board, string(board), "/api/v1/leaderboard")
		}
		code, body := sendSubmission(t, opts, "POST", "tok", id+"/file?kind=video", "x")
		check("upload", code, tc.upload, body, id+"/file")
	}
}

func TestStoreWriteErrorsNameNoPath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write read-only files")
	}
	readOnly := func(path string, mode os.FileMode) {
		t.Helper()
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
	}
	logged := captureLog(t)
	check := func(what string, code int, body, root string) {
		t.Helper()
		path, _, _ := strings.Cut(what, "?")
		checkCauseLogged(t, logged, what, code, path, "permission denied", body)
		if code != http.StatusInternalServerError || strings.Contains(body, root) || !strings.Contains(body, "could not store") {
			t.Errorf("%s = %d: %s", what, code, body)
		}
	}
	st := seedV23Store(t)
	id := v23RunID(v23Neutral, "r-wet-lot")
	runDir := filepath.Join(st.RunsDir(), filepath.FromSlash(id))
	if err := errors.Join(os.WriteFile(filepath.Join(runDir, "showcase.mp4"), []byte("x"), 0o444), os.Mkdir(filepath.Join(runDir, "segments"), 0o555)); err != nil {
		t.Fatal(err)
	}
	readOnly(runDir, 0o555)
	for _, tc := range [][3]string{
		{"PATCH", "/judge", `{"judge_model":"claude-opus-5-6","overall":50}`},
		{"PATCH", "/judges", `{"judge_model":"claude-opus-5-6","overall":50}`},
		{"PATCH", "/recipe", `{"id":"some-recipe"}`},
		{"PATCH", "/orchestration", `{"subagents_spawned":2}`},
		{"POST", "/file?kind=segments&name=a.mp4&copy_from=showcase.mp4", ""},
		{"POST", "/file?kind=video", "x"},
		{"POST", "/file?kind=screenshots&name=a.png", "x"},
	} {
		code, body := sendSubmission(t, server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok"}, tc[0], "tok", id+tc[1], tc[2])
		check(id+tc[1], code, body, st.Root)
	}

	votes, ts := votingServer(t, server.Options{})
	_, _, body := call(t, "GET", ts.URL+"/api/v1/arena/pair?task=dusk-regatta", nil)
	pair := map[string]any{"pair_id": decode[pairResp](t, body).PairID, "outcome": "A"}
	_, _, body = call(t, "GET", ts.URL+"/api/v1/reality/next?task=solo-clip", nil)
	challenge := map[string]any{"challenge_id": decode[challengeResp](t, body).ChallengeID, "guess": "ai"}
	for _, file := range []string{votes.VotesPath(), votes.RealityVotesPath()} {
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		readOnly(file, 0o444)
	}
	for path, vote := range map[string]any{"/api/v1/arena/vote": pair, "/api/v1/reality/vote": challenge} {
		code, _, body := call(t, "POST", ts.URL+path, vote)
		check(path, code, string(body), votes.Root)
	}
}

// Whatever a visitor puts into a request, a failure is one short line in the log.
func TestStoreLogCannotBeForgedOrFlooded(t *testing.T) {
	logged := captureLog(t)
	st := seedV23Store(t)
	id := v23RunID(v23Neutral, "r-wet-lot")
	long := strings.Repeat("Z", 1<<16)
	opts := server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok"}
	for name, want := range map[string]int{
		"x\n2026-12-22 15:00:00 FORGED": 400, "x\ry": 400, "x\x00": 400, "x\x1b[2J": 400, "x\u0085y": 400, "/": 400, " /// ": 400,
		long: 400, strings.Repeat("Z", 256): 400, strings.Repeat("Z", 255): 200,
	} {
		for _, query := range []string{"/file?kind=screenshots&name=", "/file?kind=segments&copy_from=showcase.mp4&name="} {
			code, body := sendSubmission(t, opts, "POST", "tok", id+query+url.QueryEscape(name), "x")
			if strings.Contains(query, "copy_from") && want == 200 {
				want = 404 // a good name gets as far as the missing video
			}
			if lines := logged.take(); code != want || len(lines) != 0 {
				t.Errorf("name %.40q = %d, want %d: %.200s, logged %.300q", name, code, want, body, lines)
			}
		}
	}

	if err := errors.Join(os.RemoveAll(st.RunsDir()), os.WriteFile(st.RunsDir(), nil, 0o644)); err != nil {
		t.Fatal(err)
	}
	code, _ := v23Get(t, st, false, "/api/v1/runs/"+long)
	if lines := logged.take(); code != 500 || len(lines) != 1 || len(lines[0]) > 700 || !strings.Contains(lines[0], "/api/v1/runs/") || !strings.Contains(lines[0], "not a directory") {
		t.Errorf("long run id = %d, logged %d lines: %.300q", code, len(lines), lines)
	}
}

func TestV23RunWithoutReportsHasAnEmptyList(t *testing.T) {
	_, body := v23Get(t, seedV23Store(t), false, "/api/v1/runs/"+v23RunID(v23Neutral, "r-wet-lot")+"?scoring=v2.3")
	if !bytes.Contains(body, []byte(`"judges":[]`)) {
		t.Errorf("no empty judges list in %s", body)
	}
}

func TestScoringVersionSelection(t *testing.T) {
	st := seedV23Store(t)
	run := "/api/v1/runs/" + v23RunID(v23Neutral, "r-wet-lot")
	type request struct {
		public bool
		path   string
		want   int
	}
	check := func(requests ...request) {
		t.Helper()
		for _, tc := range requests {
			if code, body := v23Get(t, st, tc.public, tc.path); code != tc.want {
				t.Errorf("public=%v %s = %d, want %d: %.200s", tc.public, tc.path, code, tc.want, body)
			}
		}
	}
	check(
		request{false, "/api/v1/leaderboard?scoring=v9", 400},
		request{false, run + "?scoring=v9", 400},
		request{true, "/api/v1/leaderboard?scoring=v2.2", 200},
		request{true, run + "?scoring=v2.2", 200},
		request{true, "/api/v1/leaderboard?scoring=v2.3", 200},
		request{true, run + "?scoring=v2.3", 200},
	)
	server.KeepV22Default(t)
	check( // a public server refuses a version newer than its default
		request{false, "/api/v1/leaderboard?scoring=v2.3", 200},
		request{true, "/api/v1/leaderboard?scoring=v2.2", 200},
		request{true, "/api/v1/leaderboard?scoring=v2.3", 400},
		request{true, run + "?scoring=v2.3", 400},
	)
}

// Without ?scoring= every endpoint answers with v2.3, also in a store without a corrections file.
func TestV23IsTheDefault(t *testing.T) {
	st := seedV23Store(t)
	seedPanelReports(t, st)
	if _, err := os.Stat(filepath.Join(st.Root, "corrections.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("the store has a corrections file: %v", err)
	}
	const cutoff = "vote_cutoff=2026-02-01T00:00:00Z"
	check := func(want string, paths ...string) {
		t.Helper()
		for _, public := range []bool{false, true} {
			for _, path := range paths {
				code, got := v23Get(t, st, public, path)
				_, explicit := v23Get(t, st, public, path+"&scoring=v2.3")
				if code != http.StatusOK || !bytes.Equal(got, explicit) || !bytes.Contains(got, []byte(want)) || bytes.Contains(got, []byte(`"scoring_version":"v2.2"`)) {
					t.Errorf("public=%v %s = %d, want %s: %.300s", public, path, code, want, got)
				}
			}
		}
	}
	all, one := "/api/v1/leaderboard?suite=all&"+cutoff, "/api/v1/leaderboard?suite=2.0&"+cutoff
	check(`"scoring_version":"v2.3"`, all, one, "/api/v1/leaderboard?"+cutoff, "/api/v1/runs/"+v23RunID(v23Neutral, "r-wet-lot")+"?"+cutoff)

	// The reference row of the real camera has the version of the board.
	if err := st.AppendRealityVote(runstore.RealityVote{ID: "real", SuiteVersion: "2.0", Task: "r-wet-lot", ClipID: "real-take", IsReal: true, Guess: "real", VoterTier: runstore.VoterTierPublicPasskey, Voter: "voter-r", CreatedAt: v23Stamp.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{all, one} {
		_, body := v23Get(t, st, true, path)
		var board struct {
			Rows []struct {
				IsReality bool   `json:"is_reality"`
				Version   string `json:"scoring_version"`
			} `json:"rows"`
		}
		if err := json.Unmarshal(body, &board); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, row := range board.Rows {
			found = found || row.IsReality && row.Version == "v2.3"
		}
		if !found {
			t.Errorf("%s has no reference row of v2.3: %.300s", path, body)
		}
	}

	// Suite 1.0 has no scoring version, also in a store with both suites.
	id := seedSuite1Run(t, st)
	check(`"scoring_version":"v2.3"`, all)
	for _, path := range []string{"/api/v1/leaderboard?suite=1.0&" + cutoff, "/api/v1/runs/" + id + "?" + cutoff} {
		check(id[:9], path)
		if _, body := v23Get(t, st, true, path); bytes.Contains(body, []byte("v2.3")) {
			t.Errorf("%s names v2.3: %.300s", path, body)
		}
	}
	if _, body := v23Get(t, st, true, "/llms.txt"); !bytes.Contains(body, []byte("scoring v2.3 (")) || bytes.Contains(body, []byte("scoring v2.2 (")) {
		t.Errorf("/llms.txt does not describe v2.3: %.600s", body)
	}
}
