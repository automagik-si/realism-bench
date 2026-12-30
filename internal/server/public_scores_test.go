package server_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

// scripts/check-public-scores.py works the scores out on its own. These tests hold it against this
// server: it must agree with every honest answer, say what it could not check, and notice a changed one.

// rate appends verified votes on a run: 1 to 5 is a rating, 0 an older vote for "real", -1 one for "ai".
func rate(t *testing.T, st *runstore.Store, model, scene string, votes ...int) {
	t.Helper()
	for i, vote := range votes {
		guess := "ai"
		if vote == 0 || vote == 5 {
			guess = "real"
		}
		name := fmt.Sprintf("%s-%s-%d", filepath.Base(model), scene, i)
		if err := st.AppendRealityVote(runstore.RealityVote{
			ID: "rate-" + name, SuiteVersion: "2.0", Task: scene, ClipID: v23RunID(model, scene), Guess: guess, RealismTier: max(vote, 0),
			WatchMs: 9000, VoterTier: runstore.VoterTierPublicPasskey, Voter: "rater-" + name, CreatedAt: v23Stamp.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// publicScoresStore covers what the script can work out without a rest: ranked rows, a failed, a
// missing, an unevaluated and a half-judged scene, ratings by people, and a row of another scene only.
func publicScoresStore(t *testing.T) *runstore.Store {
	t.Helper()
	st := seedV23Store(t)
	marks := map[string]float64{"gemini-4-neon-medium": 71.3, "gpt-6.3-astra": 64.2, "claude-opus-5-6": 48.9}
	for mi, model := range []string{v23Neutral, v23OpenAI, v23Google, v23Claude} {
		for si, scene := range canonicalV2Scenes {
			if model == v23Google && scene == "last-call" {
				continue
			}
			for judge, mark := range marks {
				if judge == model || model == v23Claude && scene == "last-call" && judge == "gpt-6.3-astra" {
					continue
				}
				savePanel(t, st, model, scene, panelReport(judge, mark+float64(mi)+float64(si)/10, true))
			}
		}
	}
	rate(t, st, v23Neutral, "dusk-regatta", 1, 2, 3, 4, 5, 5, 2)
	rate(t, st, v23OpenAI, "last-call", 5, 5, 4)
	rate(t, st, v23OpenAI, "r-rain-window", 0, -1) // older votes alone do not touch the picture score
	rate(t, st, v23Claude, "last-call", 1, 3, 5)   // and one judge is missing
	rate(t, st, v23Google, "r-rain-window", 5)     // the scene failed

	run := func(model, scene string, edit func(*runstore.RunMeta)) runstore.RunMeta {
		m := runstore.RunMeta{
			ID: scene + "/20260101-000000_custom_" + filepath.Base(model), Task: scene, SuiteVersion: "2.0", User: "bench", Harness: "custom",
			Model: model, StartedAt: v23Stamp, EndedAt: v23Stamp.Add(10 * time.Minute), WallSeconds: 600,
		}
		if edit != nil {
			edit(&m)
		}
		return m
	}
	passed := func(m runstore.RunMeta) *runstore.EvalReport {
		return &runstore.EvalReport{RunID: m.ID, Task: m.Task, SuiteVersion: "2.0", EvaluatedAt: v23Stamp, Passed: true, AvgFPS: 41, P95FrameMs: 30, P99FrameMs: 40}
	}
	putRun(t, st, run("mistral/not-evaluated", "r-wet-lot", nil), nil)
	other := run("mistral/other-scene-only", "a-scene-of-my-own", nil)
	putRun(t, st, other, passed(other))
	// An empty reading is a reading of no known sensor: it makes a mixed bill incomplete.
	hybrid := run("mistral/empty-reading", "r-wet-lot", func(m *runstore.RunMeta) {
		m.IsLocal, m.Energy = true, &runstore.EnergyInfo{}
		m.Usage = &runstore.UsageInfo{CostUSD: 1.5, CostSource: "hybrid"}
	})
	putRun(t, st, hybrid, passed(hybrid))
	return st
}

// checkPublicScores runs the script on a server whose answers pass through alter, if there is one.
func checkPublicScores(t *testing.T, st *runstore.Store, public bool, alter func(path string, answer map[string]any)) (code int, out string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("python3 is missing, so nothing would hold the script against the server")
		}
		t.Skip("python3 is not installed")
	}
	srv := server.New(server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok", ValidRunsOnly: public})
	defer srv.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
		body := rec.Body.Bytes()
		if alter != nil {
			var answer map[string]any
			if err := json.Unmarshal(body, &answer); err != nil {
				t.Errorf("%s: %v", r.URL.Path, err)
			}
			alter(r.URL.Path, answer)
			body, _ = json.Marshal(answer)
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	}))
	defer ts.Close()
	raw, err := exec.CommandContext(t.Context(), python, "../../scripts/check-public-scores.py", ts.URL).CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	if exit != nil {
		code = exit.ExitCode()
	}
	return code, string(raw)
}

func linesWith(out, word string) (lines []string) {
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, word) {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	return lines
}

func TestPublicScoresScriptAgreesWithTheServer(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(t *testing.T, st *runstore.Store)
		code    int
		skipped []string // what each NOT CHECKED line must name, in any order
	}{
		"everything can be worked out": {},
		"shared energy without a suite": {change: func(t *testing.T, st *runstore.Store) {
			editMeta(t, st, v23RunID(v23Neutral, "r-wet-lot"), func(m *runstore.RunMeta) { m.Energy.SharedBatch = true })
		}},
		"older votes beside ratings": {change: func(t *testing.T, st *runstore.Store) {
			rate(t, st, v23OpenAI, "dusk-regatta", 3, 5, 0, -1)
		}, code: 2, skipped: []string{v23RunID(v23OpenAI, "dusk-regatta") + ": its picture score"}},
		"older votes beside ratings, a judge missing": {change: func(t *testing.T, st *runstore.Store) {
			rate(t, st, v23Claude, "last-call", 1, 3, 5, 0, 0)
		}, code: 2, skipped: []string{v23RunID(v23Claude, "last-call") + ": its picture score"}},
		"suite energy that does not add up": {change: func(t *testing.T, st *runstore.Store) {
			seedSuite(t, st, "power-cmd")
		}, code: 2, skipped: allOf(v23Neutral, ": its energy: the site does not count")},
		"judge reports that cannot be read": {change: func(t *testing.T, st *runstore.Store) {
			b, err := st.Load(v23RunID(v23OpenAI, "r-wet-lot"))
			if err == nil {
				err = os.WriteFile(filepath.Join(b.Dir, "judges.json"), []byte("{"), 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
		}, code: 2, skipped: []string{v23RunID(v23OpenAI, "r-wet-lot") + ": its judging"}},
	} {
		for where, public := range map[string]bool{"public site": true, "local view": false} {
			t.Run(name+"/"+where, func(t *testing.T) {
				t.Parallel()
				st := publicScoresStore(t)
				if tc.change != nil {
					tc.change(t, st)
				}
				code, out := checkPublicScores(t, st, public, nil)
				skipped := linesWith(out, "NOT CHECKED")
				if code != tc.code || len(skipped) != len(tc.skipped) || len(linesWith(out, "DIFFERENT")) > 0 {
					t.Fatalf("exit code %d, want %d with %d lines NOT CHECKED:\n%s", code, tc.code, len(tc.skipped), out)
				}
				if ranked := ", 2 with a rank, "; tc.change == nil && !strings.Contains(out, ranked) {
					t.Errorf("want%s so that ranks are compared:\n%s", ranked, out)
				}
				for _, want := range tc.skipped {
					id, text, _ := strings.Cut(want, ": ")
					if want = "NOT CHECKED " + publicID(t, st, id) + ": " + text; !strings.Contains(out, want) {
						t.Errorf("no line names %q:\n%s", want, out)
					}
				}
			})
		}
	}
}

// publicID is the ID of a stored run on the site, which can differ from the stored one.
func publicID(t *testing.T, st *runstore.Store, id string) string {
	t.Helper()
	b, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	return runstore.PublicRunID(b.Meta)
}

func allOf(model, text string) (lines []string) {
	for _, scene := range canonicalV2Scenes {
		lines = append(lines, v23RunID(model, scene)+text)
	}
	return lines
}

// A scene that cannot be checked in full must not hide a wrong number beside it.
func TestPublicScoresScriptNoticesChangesBesideAnUncheckedScene(t *testing.T) {
	const scene = "r-glass-counter"
	add := func(points float64, names ...string) func(map[string]any) {
		return func(m map[string]any) {
			for _, name := range names {
				old, _ := m[name].(float64)
				m[name] = old + points
			}
		}
	}
	set := func(name string, value any) func(map[string]any) {
		return func(m map[string]any) { m[name] = value }
	}
	for name, tc := range map[string]struct {
		model            string
		row, scene, page func(map[string]any)
		want             string
	}{
		"nothing changed":              {model: v23Neutral},
		"points of another scene":      {model: v23Neutral, scene: add(1000, "score_craft", "score"), page: add(1000, "score_craft", "craft", "total"), want: "craft"},
		"efficiency of refused energy": {model: v23Neutral, scene: add(999, "score_efficiency"), page: add(999, "score_efficiency", "efficiency"), want: "efficiency"},
		"a mark by a tenth":            {model: v23Neutral, scene: add(0.1, "judge_score"), page: add(0.1, "judge_score"), want: "judges' mark"},
		"a rank for an excluded row":   {model: v23Neutral, row: add(1, "rank", "rank_best", "rank_worst"), want: "rank:"},
		"a rank taken away":            {model: v23OpenAI, row: add(-1, "rank", "rank_best", "rank_worst"), want: "rank:"},
		"an excluded row as eligible":  {model: v23Neutral, row: set("eligible", true), want: "eligible"},
		"the judging of the row":       {model: v23OpenAI, row: set("judge_status", "partial"), want: "judging"},
		"the cost basis of the row":    {model: v23OpenAI, row: set("cost_basis", "hybrid"), want: "cost basis"},
		"no reason for no rank":        {model: v23Neutral, row: set("exclusion_reasons", []any{}), want: "reasons for no rank"},
		"the average of the ratings":   {model: v23OpenAI, scene: set("avg_realism_tier", 5.0), want: "avg_realism_tier"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st := publicScoresStore(t)
			seedSuite(t, st, "power-cmd")                       // every scene of the neutral row
			rate(t, st, v23OpenAI, "dusk-regatta", 3, 5, 0, -1) // one scene of the OpenAI row
			changed := publicID(t, st, v23RunID(tc.model, scene))
			code, out := checkPublicScores(t, st, true, func(path string, answer map[string]any) {
				do := func(change func(map[string]any), m any) {
					if change != nil {
						change(m.(map[string]any))
					}
				}
				if strings.HasSuffix(path, "/runs/"+changed) {
					do(tc.page, answer["score"])
				}
				rows, _ := answer["rows"].([]any)
				for _, row := range rows {
					if row := row.(map[string]any); row["model"] == tc.model {
						do(tc.row, row)
						for _, s := range row["scene_scores"].([]any) {
							if s.(map[string]any)["id"] == scene {
								do(tc.scene, s)
							}
						}
					}
				}
			})
			if n := len(linesWith(out, "NOT CHECKED")); n != 6 {
				t.Errorf("%d lines NOT CHECKED, want 6", n)
			}
			different := linesWith(out, "DIFFERENT")
			if tc.page != nil && !strings.Contains(out, "on its own page") {
				t.Errorf("the change on the run page went unnoticed:\n%s", out)
			}
			if tc.want == "" {
				if code != 2 || len(different) > 0 {
					t.Fatalf("exit code %d on an unchanged site, want 2:\n%s", code, out)
				}
				return
			}
			if code != 1 || !strings.Contains(strings.Join(different, "\n"), tc.want) {
				t.Fatalf("exit code %d, want 1 and a difference in %q:\n%s", code, tc.want, out)
			}
		})
	}
}
