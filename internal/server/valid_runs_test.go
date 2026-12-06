package server_test

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"automagik.si/lmark/internal/runstore"
	"automagik.si/lmark/internal/server"
)

func postRawSubmission(t *testing.T, ts *httptest.Server, fields map[string]string) (int, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(ts.URL+"/api/v1/submissions", mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestSubmitRejectsInvalidEvalAndPlaceholderModels(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: st, AllowSubmit: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	validMeta := runstore.RunMeta{
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		User:         "demo",
		Harness:      "omp",
		Model:        "Qwen/Qwen4-35B-A3B",
		StartedAt:    time.Now().UTC(),
		EndedAt:      time.Now().UTC(),
	}
	validMetaJSON, _ := json.Marshal(validMeta)

	// (a) Missing eval, (b) malformed eval, (c) eval.passed == false
	evalCases := []struct {
		name   string
		fields map[string]string
	}{
		{
			name:   "missing eval",
			fields: map[string]string{"meta": string(validMetaJSON)},
		},
		{
			name:   "empty eval",
			fields: map[string]string{"meta": string(validMetaJSON), "eval": ""},
		},
		{
			name:   "whitespace eval",
			fields: map[string]string{"meta": string(validMetaJSON), "eval": "   \n "},
		},
		{
			name:   "malformed eval JSON",
			fields: map[string]string{"meta": string(validMetaJSON), "eval": `{"passed": true`},
		},
		{
			name:   "null eval JSON",
			fields: map[string]string{"meta": string(validMetaJSON), "eval": `null`},
		},
		{
			name:   "empty object eval",
			fields: map[string]string{"meta": string(validMetaJSON), "eval": `{}`},
		},
		{
			name:   "eval.passed false",
			fields: map[string]string{"meta": string(validMetaJSON), "eval": `{"passed":false,"failure_reason":"blank frame"}`},
		},
	}
	for _, tc := range evalCases {
		t.Run("eval/"+tc.name, func(t *testing.T) {
			code, body := postRawSubmission(t, ts, tc.fields)
			if code != http.StatusUnprocessableEntity {
				t.Fatalf("status=%d body=%s, want 422", code, body)
			}
			if !strings.Contains(body, "eval.passed=true") {
				t.Fatalf("unexpected error body: %s", body)
			}
			if n := countRunDirs(t, st); n != 0 {
				t.Fatalf("rejected submission left %d run directories on disk", n)
			}
		})
	}

	// (d) Placeholder / unresolved model names
	badModels := []struct {
		name   string
		model  string
		local  bool
		recipe *runstore.RecipeInfo
	}{
		{"default", "default", false, nil},
		{"DEFAULT", "DEFAULT", false, nil},
		{"local/default", "local/default", true, nil},
		{"openai/default-high", "openai/default-high", false, nil},
		{"unknown", "unknown", false, nil},
		{"local/unknown", "local/unknown", true, nil},
		{"none", "none", false, nil},
		{"null", "null", false, nil},
		{"n/a", "n/a", false, nil},
		{"N/A local", "N/A", true, nil},
		{"local/n/a", "local/n/a", true, nil},
		{"whitespace", "  ", false, nil},
		{"empty", "", false, nil},
		{"slashes only", "///", false, nil},
		{"placeholder recipe model", "local/alex-swarm", true, &runstore.RecipeInfo{ID: "r1", Model: "default"}},
		{"n/a recipe model local", "local/alex-swarm", true, &runstore.RecipeInfo{ID: "r1", Model: "n/a"}},
	}
	for _, tc := range badModels {
		t.Run("model/"+tc.name, func(t *testing.T) {
			m := validMeta
			m.Model = tc.model
			m.IsLocal = tc.local
			m.Recipe = tc.recipe
			mb, _ := json.Marshal(m)
			code, body := postRawSubmission(t, ts, map[string]string{
				"meta": string(mb),
				"eval": `{"passed":true}`,
			})
			if code != http.StatusUnprocessableEntity {
				t.Fatalf("model %q: status=%d body=%s, want 422", tc.model, code, body)
			}
			if !strings.Contains(body, "placeholder") {
				t.Fatalf("model %q: unexpected error body: %s", tc.model, body)
			}
			if n := countRunDirs(t, st); n != 0 {
				t.Fatalf("model %q: rejected submission left %d run directories on disk", tc.model, n)
			}
		})
	}

	// Valid passing run with real model -> 201 Created
	code, body := postRawSubmission(t, ts, map[string]string{
		"meta": string(validMetaJSON),
		"eval": `{"passed":true,"avg_fps":60}`,
	})
	if code != http.StatusCreated {
		t.Fatalf("valid submission: status=%d body=%s, want 201", code, body)
	}
	if n := countRunDirs(t, st); n != 1 {
		t.Fatalf("expected 1 run dir after valid submit, got %d", n)
	}

	// Valid passing run with raw model="default" whose Recipe.Model resolves to a real model -> 201 Created
	recMeta := validMeta
	recMeta.Model = "default"
	recMeta.Recipe = &runstore.RecipeInfo{ID: "qwen4/5090", Model: "Qwen/Qwen4-35B-A3B"}
	recMetaJSON, _ := json.Marshal(recMeta)
	code, body = postRawSubmission(t, ts, map[string]string{
		"meta": string(recMetaJSON),
		"eval": `{"passed":true,"avg_fps":55}`,
	})
	if code != http.StatusCreated {
		t.Fatalf("recipe-resolved submission: status=%d body=%s, want 201", code, body)
	}
	if n := countRunDirs(t, st); n != 2 {
		t.Fatalf("expected 2 run dirs after recipe-resolved submit, got %d", n)
	}
}

func seedValidRunsFixture(t *testing.T, st *runstore.Store) (passID1, passID2, failID, unevalID string) {
	t.Helper()
	rt := true

	writeMedia := func(dir string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "showcase.mp4"), []byte("fake-mp4-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "screenshots"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "screenshots", "cp_0.png"), []byte("fake-png-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Passing run on r-rain-window (model A)
	id1, dir1, err := st.NewRunDir("r-rain-window", "claude", "claude-opus-4-6")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(dir1, runstore.RunMeta{
		ID: id1, Task: "r-rain-window", SuiteVersion: "2.0", User: "demo", Harness: "claude", Model: "claude-opus-4-6",
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(), WallSeconds: 180,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(dir1, runstore.EvalReport{
		RunID: id1, Task: "r-rain-window", SuiteVersion: "2.0", Passed: true, AvgFPS: 60, Realtime: &rt, VideoFile: "showcase.mp4",
	}); err != nil {
		t.Fatal(err)
	}
	writeMedia(dir1)

	// 2. Passing run on r-rain-window (model B)
	id2, dir2, err := st.NewRunDir("r-rain-window", "codex", "gpt-5.4")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(dir2, runstore.RunMeta{
		ID: id2, Task: "r-rain-window", SuiteVersion: "2.0", User: "demo", Harness: "codex", Model: "gpt-5.4",
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(), WallSeconds: 200,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(dir2, runstore.EvalReport{
		RunID: id2, Task: "r-rain-window", SuiteVersion: "2.0", Passed: true, AvgFPS: 58, Realtime: &rt, VideoFile: "showcase.mp4",
	}); err != nil {
		t.Fatal(err)
	}
	writeMedia(dir2)

	// 3. Pre-existing failed run on r-glass-counter (distinct scene & system, with raw path in FailureReason)
	fid, fdir, err := st.NewRunDir("r-glass-counter", "omp", "default")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(fdir, runstore.RunMeta{
		ID: fid, Task: "r-glass-counter", SuiteVersion: "2.0", User: "demo", Harness: "omp", Model: "default",
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(), WallSeconds: 90,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(fdir, runstore.EvalReport{
		RunID: fid, Task: "r-glass-counter", SuiteVersion: "2.0", Passed: false, VideoFile: "showcase.mp4",
		FailureReason: "video capture failed: ffmpeg /Users/secret/private/out.mp4 exited 1",
	}); err != nil {
		t.Fatal(err)
	}
	writeMedia(fdir)

	// 4. Pre-existing unevaluated run (no eval.json) on r-wet-lot (distinct scene & system)
	uid, udir, err := st.NewRunDir("r-wet-lot", "agy", "gemini-4-neon-high")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(udir, runstore.RunMeta{
		ID: uid, Task: "r-wet-lot", SuiteVersion: "2.0", User: "demo", Harness: "agy", Model: "gemini-4-neon-high",
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(), WallSeconds: 120,
	}); err != nil {
		t.Fatal(err)
	}
	writeMedia(udir)

	return id1, id2, fid, uid
}

func TestValidRunsOnlyServerExcludesFailedAndUnevaluatedRuns(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	passID1, passID2, failID, unevalID := seedValidRunsFixture(t, st)

	srv := server.New(server.Options{
		Store:         st,
		AllowSubmit:   true,
		EnableLive:    true, // even if enabled, preview must refuse hidden failed/uneval runs
		ValidRunsOnly: true,
	})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. /api/v1/leaderboard: only the 2 passing runs/systems appear
	code, raw := httpDo(t, http.MethodGet, ts.URL+"/api/v1/leaderboard?suite=2.0", "")
	if code != http.StatusOK {
		t.Fatalf("leaderboard status=%d body=%s", code, raw)
	}
	var lb struct {
		TotalRuns int                     `json:"total_runs"`
		Rows      []server.LeaderboardRow `json:"rows"`
	}
	if err := json.Unmarshal(raw, &lb); err != nil {
		t.Fatal(err)
	}
	if lb.TotalRuns != 2 || len(lb.Rows) != 2 {
		t.Fatalf("leaderboard total_runs=%d rows=%d, want 2/2: %s", lb.TotalRuns, len(lb.Rows), raw)
	}
	for _, row := range lb.Rows {
		if row.Model == "default" || row.Model == "gemini-4-neon-high" {
			t.Fatalf("leaderboard leaked non-passing run: %+v", row)
		}
		for _, sc := range row.SceneScores {
			if sc.RunID == failID || sc.RunID == unevalID {
				t.Fatalf("scene chip leaked non-passing run: %+v", sc)
			}
		}
	}

	// 2. /api/v1/runs: only the 2 passing runs
	code, raw = httpDo(t, http.MethodGet, ts.URL+"/api/v1/runs?suite=2.0", "")
	if code != http.StatusOK {
		t.Fatalf("runs status=%d body=%s", code, raw)
	}
	var runsResp struct {
		Runs []runstore.RunBundle `json:"runs"`
	}
	if err := json.Unmarshal(raw, &runsResp); err != nil {
		t.Fatal(err)
	}
	if len(runsResp.Runs) != 2 {
		t.Fatalf("runs count=%d, want 2: %s", len(runsResp.Runs), raw)
	}
	for _, r := range runsResp.Runs {
		if r.Meta.ID == failID || r.Meta.ID == unevalID {
			t.Fatalf("/api/v1/runs leaked hidden run %s", r.Meta.ID)
		}
	}

	// 3. /api/v1/runs/<id>: 200 for passing, 404 for failed & unevaluated
	if code, body := httpDo(t, http.MethodGet, ts.URL+"/api/v1/runs/"+passID1, ""); code != http.StatusOK {
		t.Fatalf("passing run detail: status=%d body=%s, want 200", code, body)
	}
	if code, body := httpDo(t, http.MethodGet, ts.URL+"/api/v1/runs/"+failID, ""); code != http.StatusNotFound {
		t.Fatalf("failed run detail: status=%d body=%s, want 404", code, body)
	}
	if code, body := httpDo(t, http.MethodGet, ts.URL+"/api/v1/runs/"+unevalID, ""); code != http.StatusNotFound {
		t.Fatalf("unevaluated run detail: status=%d body=%s, want 404", code, body)
	}

	// 4. /media/<id>/...: 200 for passing, 404 for failed & unevaluated
	if code, body := httpDo(t, http.MethodGet, ts.URL+"/media/"+passID1+"/showcase.mp4", ""); code != http.StatusOK {
		t.Fatalf("passing media: status=%d body=%s, want 200", code, body)
	}
	for _, p := range []string{
		"/media/" + failID + "/showcase.mp4",
		"/media/" + failID + "/screenshots/cp_0.png",
		"/media/" + unevalID + "/showcase.mp4",
	} {
		if code, body := httpDo(t, http.MethodGet, ts.URL+p, ""); code != http.StatusNotFound {
			t.Fatalf("GET %s: status=%d body=%s, want 404", p, code, body)
		}
	}

	// 5. /api/v1/preview/<id>: 404 for failed & unevaluated
	if code, body := httpDo(t, http.MethodPost, ts.URL+"/api/v1/preview/"+failID, ""); code != http.StatusNotFound {
		t.Fatalf("POST preview failed run: status=%d body=%s, want 404", code, body)
	}
	if code, body := httpDo(t, http.MethodPost, ts.URL+"/api/v1/preview/"+unevalID, ""); code != http.StatusNotFound {
		t.Fatalf("POST preview uneval run: status=%d body=%s, want 404", code, body)
	}

	// 6. /api/v1/arena/pair: only pairs the 2 passing runs on r-rain-window; failed scene has no pairs
	code, raw = httpDo(t, http.MethodGet, ts.URL+"/api/v1/arena/pair?suite=2.0", "")
	if code != http.StatusOK {
		t.Fatalf("arena pair status=%d body=%s", code, raw)
	}
	var pairResp struct {
		Available  bool   `json:"available"`
		Task       string `json:"task"`
		TotalPairs int    `json:"total_pairs"`
	}
	if err := json.Unmarshal(raw, &pairResp); err != nil {
		t.Fatal(err)
	}
	if !pairResp.Available || pairResp.TotalPairs != 1 || pairResp.Task != "r-rain-window" {
		t.Fatalf("arena pair = %+v, want available=true total_pairs=1 task=r-rain-window", pairResp)
	}
	code, raw = httpDo(t, http.MethodGet, ts.URL+"/api/v1/arena/pair?suite=2.0&task=r-glass-counter", "")
	if code != http.StatusOK {
		t.Fatalf("arena pair failed scene status=%d body=%s", code, raw)
	}
	pairResp = struct {
		Available  bool   `json:"available"`
		Task       string `json:"task"`
		TotalPairs int    `json:"total_pairs"`
	}{}
	_ = json.Unmarshal(raw, &pairResp)
	if pairResp.Available || pairResp.TotalPairs != 0 {
		t.Fatalf("failed scene should have 0 arena pairs, got %+v", pairResp)
	}

	// 7. /api/v1/reality/next: total_clips counts only the 2 passing clips; failed scene unavailable
	code, raw = httpDo(t, http.MethodGet, ts.URL+"/api/v1/reality/next?suite=2.0", "")
	if code != http.StatusOK {
		t.Fatalf("reality next status=%d body=%s", code, raw)
	}
	var realResp struct {
		Available  bool   `json:"available"`
		Task       string `json:"task"`
		TotalClips int    `json:"total_clips"`
	}
	if err := json.Unmarshal(raw, &realResp); err != nil {
		t.Fatal(err)
	}
	if !realResp.Available || realResp.TotalClips != 2 || realResp.Task != "r-rain-window" {
		t.Fatalf("reality next = %+v, want available=true total_clips=2 task=r-rain-window", realResp)
	}
	code, raw = httpDo(t, http.MethodGet, ts.URL+"/api/v1/reality/next?suite=2.0&task=r-glass-counter", "")
	if code != http.StatusOK {
		t.Fatalf("reality next failed scene status=%d body=%s", code, raw)
	}
	realResp = struct {
		Available  bool   `json:"available"`
		Task       string `json:"task"`
		TotalClips int    `json:"total_clips"`
	}{}
	_ = json.Unmarshal(raw, &realResp)
	if realResp.Available || realResp.TotalClips != 0 {
		t.Fatalf("failed scene should have 0 reality clips, got %+v", realResp)
	}

	// 8. /api/v1/arenas: visual-realism counts only passing items (1 task) and passing systems (2 systems)
	code, raw = httpDo(t, http.MethodGet, ts.URL+"/api/v1/arenas", "")
	if code != http.StatusOK {
		t.Fatalf("arenas status=%d body=%s", code, raw)
	}
	var arenasResp struct {
		Arenas []struct {
			ArenaID     string `json:"arena_id"`
			ItemCount   int    `json:"item_count"`
			SystemCount int    `json:"system_count"`
		} `json:"arenas"`
	}
	if err := json.Unmarshal(raw, &arenasResp); err != nil {
		t.Fatal(err)
	}
	if len(arenasResp.Arenas) != 1 || arenasResp.Arenas[0].ArenaID != "visual-realism" ||
		arenasResp.Arenas[0].ItemCount != 1 || arenasResp.Arenas[0].SystemCount != 2 {
		t.Fatalf("visual-realism counts leaked non-passing runs: %+v (passIDs=%s,%s)", arenasResp.Arenas, passID1, passID2)
	}

	// 9. /api/v1/tasks: failed/unevaluated tasks have 0 runs
	code, raw = httpDo(t, http.MethodGet, ts.URL+"/api/v1/tasks?suite=2.0", "")
	if code != http.StatusOK {
		t.Fatalf("tasks status=%d body=%s", code, raw)
	}
	var tasksResp struct {
		Tasks []struct {
			ID   string `json:"id"`
			Runs int    `json:"runs"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(raw, &tasksResp); err != nil {
		t.Fatal(err)
	}
	for _, tk := range tasksResp.Tasks {
		switch tk.ID {
		case "r-rain-window":
			if tk.Runs != 2 {
				t.Fatalf("tasks r-rain-window runs=%d, want 2", tk.Runs)
			}
		case "r-glass-counter", "r-wet-lot":
			if tk.Runs != 0 {
				t.Fatalf("tasks %s leaked non-passing run count=%d, want 0", tk.ID, tk.Runs)
			}
		}
	}
}

func TestLocalViewModeStillServesFailedRunsWithSanitizedFailureReason(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, _, failID, _ := seedValidRunsFixture(t, st)

	// ValidRunsOnly: false mimics local `realism-bench view`
	srv := server.New(server.Options{Store: st, ValidRunsOnly: false})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Leaderboard includes the failed run with sanitized failure_reason (no host path)
	rows := getLeaderboard(t, ts.URL+"/api/v1/leaderboard?suite=2.0")
	foundFailed := false
	for _, row := range rows {
		for _, sc := range row.SceneScores {
			if sc.RunID == failID {
				foundFailed = true
				if sc.Passed {
					t.Fatalf("expected failed chip to have passed=false: %+v", sc)
				}
				if sc.FailureReason != "video capture failed" {
					t.Fatalf("expected sanitized failure_reason 'video capture failed', got %q", sc.FailureReason)
				}
				if strings.Contains(sc.FailureReason, "/Users/secret") {
					t.Fatalf("leaked host path in failure_reason: %q", sc.FailureReason)
				}
			}
		}
	}
	if !foundFailed {
		t.Fatalf("local view mode should include failed run %s on leaderboard", failID)
	}

	// Run detail returns 200 with sanitized failure_reason
	code, raw := httpDo(t, http.MethodGet, ts.URL+"/api/v1/runs/"+failID, "")
	if code != http.StatusOK {
		t.Fatalf("local view run detail status=%d body=%s, want 200", code, raw)
	}
	var detail struct {
		Eval *runstore.EvalReport `json:"eval"`
	}
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Eval == nil || detail.Eval.FailureReason != "video capture failed" {
		t.Fatalf("local view eval failure_reason = %+v, want 'video capture failed'", detail.Eval)
	}

	// Media is served in local view mode
	if code, body := httpDo(t, http.MethodGet, ts.URL+"/media/"+failID+"/showcase.mp4", ""); code != http.StatusOK {
		t.Fatalf("local view media status=%d body=%s, want 200", code, body)
	}
}
