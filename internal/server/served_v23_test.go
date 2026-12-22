package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

func TestMixedModels(t *testing.T) {
	opus := runstore.RunMeta{Model: "claude-opus-5-6-high"}
	neon := runstore.RunMeta{Model: "google/gemini-4-neon"}
	sol := runstore.RunMeta{Model: "gpt-6.2-sol"}
	local := runstore.RunMeta{Model: "local/swarm", ProducingRoute: "local/swarm", ModelAliases: []string{"nightly"},
		Recipe: &runstore.RecipeInfo{Model: "Qwen/Qwen4-35B", WeightsRepo: "example/Qwen4-35B-AWQ@4e5f06d72b5a"}}
	for _, tc := range []struct {
		name   string
		meta   runstore.RunMeta
		served map[string]int64
		want   bool
	}{
		{"not recorded", opus, nil, false},
		{"same name", opus, map[string]int64{"claude-opus-5-6": 9}, false},
		{"long context, date and latest", opus, map[string]int64{"claude-opus-5-6[1m]": 9, "Claude-Opus-5.6-20260101": 9, "anthropic/claude-opus-5-6-2026-01-01": 9, "claude-opus-5-6-latest": 9}, false},
		{"tiered and effort", neon, map[string]int64{"gemini-4-neon-tiered": 9, "gemini-4-neon-medium": 9, "gemini-4-neon-tiered-high": 9, "gemini-4-neon-off": 9, "gemini-4-neon-fast": 9}, false},
		{"small helper", opus, map[string]int64{"claude-opus-5-6": 900, "claude-haiku-5-5": 1}, true},
		{"other version", sol, map[string]int64{"gpt-6.1-sol": 9}, true},
		{"other vendor only", opus, map[string]int64{"gpt-6.2-sol": 9}, true},
		{"part without a name", opus, map[string]int64{"claude-opus-5-6": 9, "unknown": 9}, false},
		{"no names", opus, map[string]int64{"unknown": 9}, false},
		{"no tokens", opus, map[string]int64{"claude-opus-5-6": 9, "claude-haiku-5-5": 0}, false},
		{"recipe, weights, route and alias", local, map[string]int64{"qwen4-35b": 9, "local/qwen4-35b-awq": 9, "swarm": 9, "nightly": 9}, false},
		{"one unrelated local route", local, map[string]int64{"vllm/main": 9}, false},
		{"two unrelated local routes", local, map[string]int64{"main": 9, "side": 9}, true},
		{"own route and another", local, map[string]int64{"swarm": 9, "side": 9}, true},
	} {
		tc.meta.Usage = &runstore.UsageInfo{ModelsServed: tc.served}
		if got := server.MixedModels(tc.meta); got != tc.want {
			t.Errorf("%s: mixed = %v, want %v", tc.name, got, tc.want)
		}
	}
	if server.MixedModels(opus) {
		t.Error("a run without usage is unknown, not mixed")
	}
}

// setServed records which models served a fixture run.
func setServed(t *testing.T, st *runstore.Store, id string, served map[string]int64) {
	t.Helper()
	b, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	b.Meta.Usage.ModelsServed = served
	if err := st.SaveMeta(b.Dir, b.Meta); err != nil {
		t.Fatal(err)
	}
}

func TestMixedRunHasNoRankAndNoAward(t *testing.T) {
	st := seedPanelStore(t)
	id := v23RunID(v23OpenAI, "r-wet-lot")
	const v22 = "/api/v1/leaderboard?suite=2.0&scoring=v2.2&vote_cutoff=2026-02-01T00:00:00Z"
	const v23 = "/api/v1/leaderboard?suite=2.0&scoring=v2.3"
	_, v22Before := v23Get(t, st, false, v22)
	_, before := v23BoardOf(t, st)
	if r := before[v23OpenAI]; r.Rank < 1 || len(r.Badges) == 0 {
		t.Fatalf("the fixture row must have a rank and an award to lose: %+v", r)
	}

	setServed(t, st, id, map[string]int64{"gpt-6.3-astra": 2900})
	if _, rows := v23BoardOf(t, st); rows[v23OpenAI].Rank != before[v23OpenAI].Rank {
		t.Errorf("a run served by its own model lost its rank: %+v", rows[v23OpenAI])
	}

	setServed(t, st, id, map[string]int64{"gpt-6.3-astra": 2900, "gpt-6-luna": 100})
	_, body := v23Get(t, st, false, v23)
	var board struct {
		Rows []struct {
			v23Row
			Mixed  bool `json:"mixed_models"`
			Scenes []struct {
				ID    string `json:"id"`
				Mixed bool   `json:"mixed_models"`
			} `json:"scene_scores"`
		} `json:"rows"`
		Categories []struct {
			ID      string `json:"id"`
			Winners []struct {
				Model string `json:"model"`
			} `json:"winners"`
		} `json:"categories"`
	}
	if err := json.Unmarshal(body, &board); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range board.Rows {
		if want := r.Model == v23OpenAI; r.Mixed != want {
			t.Errorf("%s: mixed_models = %v", r.Model, r.Mixed)
		}
		if r.Model != v23OpenAI {
			continue
		}
		found = true
		if r.Rank != 0 || r.Eligible || !r.Provisional || len(r.Badges) != 0 || !slices.Contains(r.ExclusionReasons, "mixed_models") {
			t.Errorf("mixed row: %+v", r.v23Row)
		}
		if r.Score != before[v23OpenAI].Score {
			t.Errorf("the label changed the score from %d to %d", before[v23OpenAI].Score, r.Score)
		}
		for _, sc := range r.Scenes {
			if sc.Mixed != (sc.ID == "r-wet-lot") {
				t.Errorf("scene %s: mixed_models = %v", sc.ID, sc.Mixed)
			}
		}
	}
	if !found || len(board.Categories) == 0 {
		t.Fatalf("row found = %v, %d categories", found, len(board.Categories))
	}
	for _, c := range board.Categories {
		for _, w := range c.Winners {
			if w.Model == v23OpenAI {
				t.Errorf("a mixed row won %s", c.ID)
			}
		}
	}

	var page struct {
		Score struct {
			Mixed   bool     `json:"mixed_models"`
			Reasons []string `json:"exclusion_reasons"`
		} `json:"score"`
	}
	_, body = v23Get(t, st, false, "/api/v1/runs/"+id+"?scoring=v2.3")
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatal(err)
	}
	if !page.Score.Mixed || !slices.Contains(page.Score.Reasons, "mixed_models") {
		t.Errorf("run page: %+v", page)
	}
	if _, after := v23Get(t, st, false, v22); !bytes.Equal(after, v22Before) {
		t.Error("the served models changed the v2.2 board")
	}
}

// A local server can answer with the path of its weights as the model name.
func TestServedModelNamesAreHostNeutral(t *testing.T) {
	st := seedPanelStore(t)
	id := v23RunID(v23Neutral, "r-wet-lot")
	setServed(t, st, id, map[string]int64{"/srv/private/weights/qwen4-35b": 2000, "/mnt/private/weights/qwen4-35b": 1000})
	for _, path := range []string{"/api/v1/runs/" + id + "?scoring=v2.3", "/api/v1/runs/" + id, "/api/v1/runs"} {
		_, body := v23Get(t, st, false, path)
		if bytes.Contains(body, []byte("private")) || !bytes.Contains(body, []byte(`"models_served":{"local/weights/qwen4-35b":3000}`)) {
			t.Errorf("%s: %s", path, body)
		}
	}
}

func TestServingFamilyDoesNotJudge(t *testing.T) {
	st := seedPanelStore(t)
	setServed(t, st, v23RunID(v23Neutral, "r-wet-lot"), map[string]int64{"qwen4-35b-a3b": 2900, "claude-haiku-5-5": 100})
	_, rows := v23BoardOf(t, st)
	for _, sc := range rows[v23Neutral].SceneScores {
		want := 60.0 // the mean of 90, 60 and 30
		if sc.ID == "r-wet-lot" {
			want = 75 // without Anthropic's 30
		}
		if sc.JudgeScore == nil || *sc.JudgeScore != want {
			t.Errorf("scene %s: judge score %v, want %v", sc.ID, sc.JudgeScore, want)
		}
	}
}

func TestUsageCorrectionAndServedModels(t *testing.T) {
	id := v23RunID(v23OpenAI, "r-wet-lot")
	for name, tc := range map[string]struct {
		stored map[string]int64
		served string
		want   bool
	}{
		"adds them":           {nil, `,"models_served":{"gpt-6.3-astra":1,"gpt-6-luna":1}`, true},
		"replaces them":       {map[string]int64{"gpt-6-luna": 1}, `,"models_served":{"gpt-6.3-astra":2}`, false},
		"without names keeps": {map[string]int64{"gpt-6-luna": 1}, ``, true},
	} {
		st := seedV23Store(t)
		setServed(t, st, id, tc.stored)
		line := `{"run_id":"` + id + `","date":"2026-01-02","source":"session log","reason":"recount","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2` + tc.served + `}}`
		if err := os.WriteFile(filepath.Join(st.Root, "corrections.jsonl"), []byte(line+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, body := v23Get(t, st, false, "/api/v1/runs/"+id+"?scoring=v2.3")
		if got := bytes.Contains(body, []byte(`"mixed_models":true`)); code != http.StatusOK || got != tc.want {
			t.Errorf("%s: %d, mixed = %v, want %v", name, code, got, tc.want)
		}
	}
}

// Suite 1.0 responses are frozen, also for a run made with a newer client.
func TestSuite1RunPageHasNoNewFields(t *testing.T) {
	st := seedV23Store(t)
	id := v23RunID(v23OpenAI, "r-wet-lot")
	for suite, want := range map[string]bool{"2.0": true, "1.0": false} {
		b, err := st.Load(id)
		if err != nil {
			t.Fatal(err)
		}
		b.Meta.SuiteVersion, b.Meta.Sandbox = suite, "bwrap"
		b.Meta.Usage.ModelsServed = map[string]int64{"gpt-6.3-astra": 3000}
		if err := st.SaveMeta(b.Dir, b.Meta); err != nil {
			t.Fatal(err)
		}
		_, body := v23Get(t, st, false, "/api/v1/runs/"+id)
		for _, field := range []string{`"sandbox":"bwrap"`, `"models_served"`} {
			if bytes.Contains(body, []byte(field)) != want {
				t.Errorf("Suite %s: %s shown = %v, want %v", suite, field, !want, want)
			}
		}
	}
}

// Two setups whose joined names read the same are two blind clips, because v2.3 is the
// default. In v2.2 the earlier run stands for both.
func TestBlindClipsKeepSetupsApartInV23(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i, names := range [][2]string{{"a / b", "c"}, {"a", "b / c"}} {
		m := runstore.RunMeta{ID: fmt.Sprintf("r-wet-lot/20260101-00000%d_x_y", i), Task: "r-wet-lot", SuiteVersion: "2.0",
			User: names[0], Harness: names[1], Model: v23OpenAI, StartedAt: v23Stamp.Add(time.Duration(i) * time.Second)}
		putRun(t, st, m, &runstore.EvalReport{RunID: m.ID, Task: m.Task, SuiteVersion: "2.0", Passed: true, VideoFile: "showcase.mp4"})
		if err := os.WriteFile(filepath.Join(st.RunsDir(), filepath.FromSlash(m.ID), "showcase.mp4"), []byte("video"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	check := func(version string, clips int, pair bool) {
		t.Helper()
		var answer struct {
			Available bool `json:"available"`
			Clips     int  `json:"total_clips"`
		}
		for _, path := range []string{"/api/v1/reality/next", "/api/v1/arena/pair"} {
			_, body := v23Get(t, st, true, path+"?suite=2.0&task=r-wet-lot")
			answer.Available = false
			if err := json.Unmarshal(body, &answer); err != nil {
				t.Fatalf("%s: %v: %.200s", path, err, body)
			}
			if path == "/api/v1/arena/pair" && answer.Available != pair {
				t.Errorf("%s: a pair is offered: %v, want %v: %.300s", version, answer.Available, pair, body)
			}
		}
		if answer.Clips != clips {
			t.Errorf("%s: %d clips, want %d", version, answer.Clips, clips)
		}
	}
	check("v2.3", 2, true)
	server.KeepV22Default(t)
	check("v2.2", 1, false)
}
