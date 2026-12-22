package server_test

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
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

type multipartField struct {
	name  string
	value string
}

func postMultipartWithQuery(t *testing.T, ts *httptest.Server, rawQuery string, fields []multipartField) (int, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, f := range fields {
		if err := mw.WriteField(f.name, f.value); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	endpoint := ts.URL + "/api/v1/submissions"
	if rawQuery != "" {
		endpoint += "?" + rawQuery
	}
	resp, err := http.Post(endpoint, mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestSubmitRejectsDuplicateAndQueryStringEvalAndMeta(t *testing.T) {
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
	passEvalQuery := "eval=" + url.QueryEscape(`{"passed":true}`)
	metaQuery := "meta=" + url.QueryEscape(string(validMetaJSON))

	cases := []struct {
		name     string
		query    string
		fields   []multipartField
		wantCode int
	}{
		{
			name: "duplicate multipart eval failing then passing",
			fields: []multipartField{
				{"meta", string(validMetaJSON)},
				{"eval", `{"passed":false}`},
				{"eval", `{"passed":true}`},
			},
			wantCode: http.StatusUnprocessableEntity,
		},
		{
			name: "duplicate multipart eval passing then failing",
			fields: []multipartField{
				{"meta", string(validMetaJSON)},
				{"eval", `{"passed":true}`},
				{"eval", `{"passed":false}`},
			},
			wantCode: http.StatusUnprocessableEntity,
		},
		{
			name:  "query eval with missing multipart eval",
			query: passEvalQuery,
			fields: []multipartField{
				{"meta", string(validMetaJSON)},
			},
			wantCode: http.StatusUnprocessableEntity,
		},
		{
			name:  "query eval with failing multipart eval",
			query: passEvalQuery,
			fields: []multipartField{
				{"meta", string(validMetaJSON)},
				{"eval", `{"passed":false}`},
			},
			wantCode: http.StatusUnprocessableEntity,
		},
		{
			name:  "query eval alongside valid multipart eval",
			query: passEvalQuery,
			fields: []multipartField{
				{"meta", string(validMetaJSON)},
				{"eval", `{"passed":true}`},
			},
			wantCode: http.StatusUnprocessableEntity,
		},
		{
			name: "trailing JSON in eval field",
			fields: []multipartField{
				{"meta", string(validMetaJSON)},
				{"eval", `{"passed":true}{"passed":false}`},
			},
			wantCode: http.StatusUnprocessableEntity,
		},
		{
			name:  "query meta with valid multipart meta",
			query: metaQuery,
			fields: []multipartField{
				{"meta", string(validMetaJSON)},
				{"eval", `{"passed":true}`},
			},
			wantCode: http.StatusBadRequest,
		},
		{
			name: "duplicate multipart meta",
			fields: []multipartField{
				{"meta", string(validMetaJSON)},
				{"meta", string(validMetaJSON)},
				{"eval", `{"passed":true}`},
			},
			wantCode: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body := postMultipartWithQuery(t, ts, tc.query, tc.fields)
			if code != tc.wantCode {
				t.Fatalf("status=%d body=%s, want %d", code, body, tc.wantCode)
			}
			if n := countRunDirs(t, st); n != 0 {
				t.Fatalf("rejected submission left %d run directories on disk", n)
			}
		})
	}
}

func TestPatchRecipeRejectsPlaceholderModelsWithoutMutatingMeta(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	passID, _, _, _ := seedValidRunsFixture(t, st)
	srv := server.New(server.Options{Store: st, AllowSubmit: true, ValidRunsOnly: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	runDir, err := st.RunDir(passID)
	if err != nil {
		t.Fatal(err)
	}
	metaBefore, err := os.ReadFile(filepath.Join(runDir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}

	badPayloads := []string{
		`{"id":"r/bad","model":"default"}`,
		`{"id":"r/bad","model":"local/n/a-high"}`,
		`{"id":"r/bad","model":"n/a-fast"}`,
		`{"id":"r/bad","model":"///"}`,
	}
	for _, payload := range badPayloads {
		code, body := httpDo(t, http.MethodPatch, ts.URL+"/api/v1/submissions/"+passID+"/recipe", payload)
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("PATCH %s: status=%d body=%s, want 422", payload, code, body)
		}
		if !strings.Contains(string(body), "placeholder") {
			t.Fatalf("PATCH %s: unexpected body=%s", payload, body)
		}
		metaAfter, err := os.ReadFile(filepath.Join(runDir, "meta.json"))
		if err != nil {
			t.Fatal(err)
		}
		if string(metaAfter) != string(metaBefore) {
			t.Fatalf("PATCH %s mutated meta.json on disk", payload)
		}
	}

	// Concrete model recipe still succeeds.
	code, body := httpDo(t, http.MethodPatch, ts.URL+"/api/v1/submissions/"+passID+"/recipe", `{"id":"r/ok","model":"Qwen/Qwen4-35B-A3B"}`)
	if code != http.StatusOK {
		t.Fatalf("valid recipe PATCH: status=%d body=%s, want 200", code, body)
	}
}

func TestBlindArenaAndRealityVideoConfinement(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true

	// Seed a hidden failed run whose video must never be leaked via traversal or symlink.
	secretID, secretDir, err := st.NewRunDir("r-rain-window", "claude", "claude-opus-4-6")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(secretDir, runstore.RunMeta{
		ID: secretID, Task: "r-rain-window", SuiteVersion: "2.0", User: "demo", Harness: "claude", Model: "claude-opus-4-6",
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(secretDir, runstore.EvalReport{
		RunID: secretID, Task: "r-rain-window", SuiteVersion: "2.0", Passed: false, VideoFile: "showcase.mp4",
	}); err != nil {
		t.Fatal(err)
	}
	secretVideo := filepath.Join(secretDir, "showcase.mp4")
	if err := os.WriteFile(secretVideo, []byte("SECRET-HIDDEN-VIDEO"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Seed passing run 1 with a traversal VideoFile pointing into secretDir.
	travID, travDir, err := st.NewRunDir("r-rain-window", "omp", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(travDir, runstore.RunMeta{
		ID: travID, Task: "r-rain-window", SuiteVersion: "2.0", User: "demo", Harness: "omp", Model: "Qwen/Qwen4-35B-A3B",
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	travRel := "../" + filepath.Base(secretDir) + "/showcase.mp4"
	if err := st.SaveEval(travDir, runstore.EvalReport{
		RunID: travID, Task: "r-rain-window", SuiteVersion: "2.0", Passed: true, AvgFPS: 60, Realtime: &rt,
		VideoFile: travRel,
	}); err != nil {
		t.Fatal(err)
	}

	// Seed passing run 2 with showcase.mp4 as a symlink to secretVideo.
	symID, symDir, err := st.NewRunDir("r-rain-window", "codex", "gpt-5.4")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(symDir, runstore.RunMeta{
		ID: symID, Task: "r-rain-window", SuiteVersion: "2.0", User: "demo", Harness: "codex", Model: "gpt-5.4",
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(symDir, runstore.EvalReport{
		RunID: symID, Task: "r-rain-window", SuiteVersion: "2.0", Passed: true, AvgFPS: 60, Realtime: &rt,
		VideoFile: "showcase.mp4",
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretVideo, filepath.Join(symDir, "showcase.mp4")); err != nil {
		t.Fatal(err)
	}

	// Seed a real take with a traversal VideoFile pointing outside real_takes.
	badRTDir := filepath.Join(st.RealTakesDir(), "bad-take")
	if err := os.MkdirAll(badRTDir, 0o755); err != nil {
		t.Fatal(err)
	}
	badRTJSON, _ := json.Marshal(runstore.RealTake{
		ID: "bad-take", SuiteVersion: "2.0", Task: "r-rain-window",
		VideoFile: "../../runs/" + secretID + "/showcase.mp4",
		AddedAt:   time.Now().UTC(),
	})
	if err := os.WriteFile(filepath.Join(badRTDir, "take.json"), badRTJSON, 0o644); err != nil {
		t.Fatal(err)
	}

	srv := server.New(server.Options{Store: st, ValidRunsOnly: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Neither /api/v1/arena/pair nor /api/v1/reality/next should admit traversal or symlink clips.
	code, raw := httpDo(t, http.MethodGet, ts.URL+"/api/v1/arena/pair?suite=2.0", "")
	if code != http.StatusOK {
		t.Fatalf("arena pair status=%d body=%s", code, raw)
	}
	var pairResp struct {
		Available  bool   `json:"available"`
		TotalPairs int    `json:"total_pairs"`
		PairID     string `json:"pair_id"`
		SideA      struct {
			VideoURL string `json:"video_url"`
		} `json:"side_a"`
		SideB struct {
			VideoURL string `json:"video_url"`
		} `json:"side_b"`
	}
	if err := json.Unmarshal(raw, &pairResp); err != nil {
		t.Fatal(err)
	}
	if pairResp.Available || pairResp.TotalPairs != 0 {
		t.Fatalf("traversal/symlink runs admitted into arena: %+v", pairResp)
	}

	code, raw = httpDo(t, http.MethodGet, ts.URL+"/api/v1/reality/next?suite=2.0", "")
	if code != http.StatusOK {
		t.Fatalf("reality next status=%d body=%s", code, raw)
	}
	var realResp struct {
		Available   bool   `json:"available"`
		TotalClips  int    `json:"total_clips"`
		ChallengeID string `json:"challenge_id"`
		VideoURL    string `json:"video_url"`
	}
	if err := json.Unmarshal(raw, &realResp); err != nil {
		t.Fatal(err)
	}
	if realResp.Available || realResp.TotalClips != 0 {
		t.Fatalf("traversal/symlink runs admitted into reality: %+v", realResp)
	}

	// Now seed two valid passing runs and test post-issue symlink swap on arena and reality video endpoints.
	goodID1, goodDir1, err := st.NewRunDir("r-rain-window", "agy", "gemini-4-neon-high")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(goodDir1, runstore.RunMeta{
		ID: goodID1, Task: "r-rain-window", SuiteVersion: "2.0", User: "demo", Harness: "agy", Model: "gemini-4-neon-high",
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(goodDir1, runstore.EvalReport{
		RunID: goodID1, Task: "r-rain-window", SuiteVersion: "2.0", Passed: true, AvgFPS: 60, Realtime: &rt,
		VideoFile: "showcase.mp4",
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goodDir1, "showcase.mp4"), []byte("GOOD-VIDEO-1"), 0o644); err != nil {
		t.Fatal(err)
	}

	goodID2, goodDir2, err := st.NewRunDir("r-rain-window", "dsh", "deepseek/deepseek-r2")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(goodDir2, runstore.RunMeta{
		ID: goodID2, Task: "r-rain-window", SuiteVersion: "2.0", User: "demo", Harness: "dsh", Model: "deepseek/deepseek-r2",
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(goodDir2, runstore.EvalReport{
		RunID: goodID2, Task: "r-rain-window", SuiteVersion: "2.0", Passed: true, AvgFPS: 59, Realtime: &rt,
		VideoFile: "showcase.mp4",
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goodDir2, "showcase.mp4"), []byte("GOOD-VIDEO-2"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Issue a blind pair and a reality challenge while both files are regular files.
	code, raw = httpDo(t, http.MethodGet, ts.URL+"/api/v1/arena/pair?suite=2.0", "")
	if code != http.StatusOK {
		t.Fatalf("valid arena pair status=%d body=%s", code, raw)
	}
	pairResp = struct {
		Available  bool   `json:"available"`
		TotalPairs int    `json:"total_pairs"`
		PairID     string `json:"pair_id"`
		SideA      struct {
			VideoURL string `json:"video_url"`
		} `json:"side_a"`
		SideB struct {
			VideoURL string `json:"video_url"`
		} `json:"side_b"`
	}{}
	if err := json.Unmarshal(raw, &pairResp); err != nil || !pairResp.Available || pairResp.TotalPairs != 1 {
		t.Fatalf("expected 1 valid arena pair, got %+v err=%v", pairResp, err)
	}

	// Verify response headers on valid blind video stream.
	resp, err := http.Get(ts.URL + pairResp.SideA.VideoURL)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid arena video status=%d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("arena video Cache-Control=%q, want no-store", got)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("arena video X-Content-Type-Options=%q, want nosniff", got)
	}
	if got := resp.Header.Get("Last-Modified"); got != "" {
		t.Fatalf("arena video leaked Last-Modified=%q", got)
	}

	code, raw = httpDo(t, http.MethodGet, ts.URL+"/api/v1/reality/next?suite=2.0", "")
	if code != http.StatusOK {
		t.Fatalf("valid reality next status=%d body=%s", code, raw)
	}
	realResp = struct {
		Available   bool   `json:"available"`
		TotalClips  int    `json:"total_clips"`
		ChallengeID string `json:"challenge_id"`
		VideoURL    string `json:"video_url"`
	}{}
	if err := json.Unmarshal(raw, &realResp); err != nil || !realResp.Available || realResp.TotalClips != 2 {
		t.Fatalf("expected 2 valid reality clips, got %+v err=%v", realResp, err)
	}

	// Swap BOTH good runs' showcase.mp4 to symlinks pointing to secretVideo AFTER issuance.
	for _, dir := range []string{goodDir1, goodDir2} {
		vp := filepath.Join(dir, "showcase.mp4")
		if err := os.Remove(vp); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(secretVideo, vp); err != nil {
			t.Fatal(err)
		}
	}

	for _, u := range []string{pairResp.SideA.VideoURL, pairResp.SideB.VideoURL, realResp.VideoURL} {
		code, body := httpDo(t, http.MethodGet, ts.URL+u, "")
		if code != http.StatusNotFound {
			t.Fatalf("post-swap GET %s: status=%d body=%q, want 404", u, code, string(body))
		}
		if strings.Contains(string(body), "SECRET-HIDDEN-VIDEO") {
			t.Fatalf("post-swap GET %s leaked secret video bytes", u)
		}
	}
}

func TestPreviewReturns404ForHiddenRawAndPublicIDsWhenValidRunsOnly(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	passID, _, _, _ := seedValidRunsFixture(t, st)

	// Seed a hidden failed run with a host-bearing raw ID so rawID != PublicRunID(meta).
	rawID := "r-glass-counter/20261205-223208_manual_test-rack-weights"
	hiddenDir := filepath.Join(st.RunsDir(), "r-glass-counter", "20261205-223208_manual_test-rack-weights")
	if err := os.MkdirAll(hiddenDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hiddenMeta := runstore.RunMeta{
		ID:           rawID,
		Task:         "r-glass-counter",
		SuiteVersion: "2.0",
		User:         "demo",
		Harness:      "manual",
		Model:        "test-rack/Weights",
		IsLocal:      true,
		StartedAt:    time.Now().UTC(),
		EndedAt:      time.Now().UTC(),
	}
	if err := st.SaveMeta(hiddenDir, hiddenMeta); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(hiddenDir, runstore.EvalReport{
		RunID: rawID, Task: "r-glass-counter", SuiteVersion: "2.0", Passed: false, FailureReason: "blank",
	}); err != nil {
		t.Fatal(err)
	}
	pubID := runstore.PublicRunID(hiddenMeta)
	if pubID == rawID {
		t.Fatalf("expected masked public ID to differ from raw ID %q", rawID)
	}

	srv := server.New(server.Options{
		Store:         st,
		EnableLive:    false,
		ValidRunsOnly: true,
	})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	for _, id := range []string{rawID, pubID, "r-glass-counter/nonexistent-run"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			code, body := httpDo(t, method, ts.URL+"/api/v1/preview/"+id, "")
			if code != http.StatusNotFound {
				t.Fatalf("%s /api/v1/preview/%s: status=%d body=%s, want 404", method, id, code, body)
			}
		}
	}

	// Visible passing run still hits EnableLive=false -> 403 on POST (and 405 on GET).
	if code, body := httpDo(t, http.MethodPost, ts.URL+"/api/v1/preview/"+passID, ""); code != http.StatusForbidden {
		t.Fatalf("POST /api/v1/preview/%s: status=%d body=%s, want 403", passID, code, body)
	}
	if code, body := httpDo(t, http.MethodGet, ts.URL+"/api/v1/preview/"+passID, ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/v1/preview/%s: status=%d body=%s, want 405", passID, code, body)
	}
}

type multipartPart struct {
	name     string
	filename string // non-empty sends a file part instead of a text field
	content  string
}

func postMultipartParts(t *testing.T, ts *httptest.Server, parts []multipartPart) (int, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, p := range parts {
		if p.filename != "" {
			fw, err := mw.CreateFormFile(p.name, p.filename)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fw.Write([]byte(p.content)); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := mw.WriteField(p.name, p.content); err != nil {
				t.Fatal(err)
			}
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

func TestSubmitRejectsFilePartsForEvalMetaAndJudge(t *testing.T) {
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
	passEval := `{"passed":true}`
	validJudge := `{"judge_harness":"claude","judge_model":"claude-opus-4-6","overall":82}`

	cases := []struct {
		name     string
		parts    []multipartPart
		wantCode int
	}{
		{
			name: "eval text-first plus file part",
			parts: []multipartPart{
				{name: "meta", content: string(validMetaJSON)},
				{name: "eval", content: passEval},
				{name: "eval", filename: "eval.json", content: `{"passed":false}`},
			},
			wantCode: http.StatusUnprocessableEntity,
		},
		{
			name: "eval file-first plus text part",
			parts: []multipartPart{
				{name: "meta", content: string(validMetaJSON)},
				{name: "eval", filename: "eval.json", content: `{"passed":false}`},
				{name: "eval", content: passEval},
			},
			wantCode: http.StatusUnprocessableEntity,
		},
		{
			name: "eval file part only",
			parts: []multipartPart{
				{name: "meta", content: string(validMetaJSON)},
				{name: "eval", filename: "eval.json", content: passEval},
			},
			wantCode: http.StatusUnprocessableEntity,
		},
		{
			name: "meta text-first plus file part",
			parts: []multipartPart{
				{name: "meta", content: string(validMetaJSON)},
				{name: "meta", filename: "meta.json", content: string(validMetaJSON)},
				{name: "eval", content: passEval},
			},
			wantCode: http.StatusBadRequest,
		},
		{
			name: "meta file-first plus text part",
			parts: []multipartPart{
				{name: "meta", filename: "meta.json", content: string(validMetaJSON)},
				{name: "meta", content: string(validMetaJSON)},
				{name: "eval", content: passEval},
			},
			wantCode: http.StatusBadRequest,
		},
		{
			name: "meta file part only",
			parts: []multipartPart{
				{name: "meta", filename: "meta.json", content: string(validMetaJSON)},
				{name: "eval", content: passEval},
			},
			wantCode: http.StatusBadRequest,
		},
		{
			name: "judge text-first plus file part",
			parts: []multipartPart{
				{name: "meta", content: string(validMetaJSON)},
				{name: "eval", content: passEval},
				{name: "judge", content: validJudge},
				{name: "judge", filename: "judge.json", content: validJudge},
			},
			wantCode: http.StatusBadRequest,
		},
		{
			name: "judge file-first plus text part",
			parts: []multipartPart{
				{name: "meta", content: string(validMetaJSON)},
				{name: "eval", content: passEval},
				{name: "judge", filename: "judge.json", content: validJudge},
				{name: "judge", content: validJudge},
			},
			wantCode: http.StatusBadRequest,
		},
		{
			name: "judge file part only",
			parts: []multipartPart{
				{name: "meta", content: string(validMetaJSON)},
				{name: "eval", content: passEval},
				{name: "judge", filename: "judge.json", content: validJudge},
			},
			wantCode: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body := postMultipartParts(t, ts, tc.parts)
			if code != tc.wantCode {
				t.Fatalf("status=%d body=%s, want %d", code, body, tc.wantCode)
			}
			if n := countRunDirs(t, st); n != 0 {
				t.Fatalf("rejected submission left %d run directories on disk", n)
			}
		})
	}
}

func TestPreviewRequiresExactIDNoSubstringFallback(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt := true
	suffixedID := "r-rain-window/20261206-120000_omp_qwen-1"
	absentSiblingID := "r-rain-window/20261206-120000_omp_qwen"
	suffixedDir := filepath.Join(st.RunsDir(), "r-rain-window", "20261206-120000_omp_qwen-1")
	if err := os.MkdirAll(suffixedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(suffixedDir, runstore.RunMeta{
		ID:           suffixedID,
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		User:         "demo",
		Harness:      "omp",
		Model:        "Qwen/Qwen4-35B-A3B",
		StartedAt:    time.Now().UTC(),
		EndedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(suffixedDir, runstore.EvalReport{
		RunID:        suffixedID,
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		Passed:       true,
		AvgFPS:       60,
		Realtime:     &rt,
	}); err != nil {
		t.Fatal(err)
	}

	srv := server.New(server.Options{
		Store:         st,
		EnableLive:    false,
		ValidRunsOnly: true,
	})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Absent unsuffixed sibling and abbreviated IDs must return 404 on BOTH GET and POST.
	for _, id := range []string{absentSiblingID, "20261206-120000_omp_qwen-1", "20261206-120000_omp_qwen"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			code, body := httpDo(t, method, ts.URL+"/api/v1/preview/"+id, "")
			if code != http.StatusNotFound {
				t.Fatalf("%s /api/v1/preview/%s: status=%d body=%s, want 404", method, id, code, body)
			}
		}
	}

	// Exact suffixed ID still reaches the normal method/live checks (405 on GET, 403 on POST).
	if code, body := httpDo(t, http.MethodGet, ts.URL+"/api/v1/preview/"+suffixedID, ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/v1/preview/%s: status=%d body=%s, want 405", suffixedID, code, body)
	}
	if code, body := httpDo(t, http.MethodPost, ts.URL+"/api/v1/preview/"+suffixedID, ""); code != http.StatusForbidden {
		t.Fatalf("POST /api/v1/preview/%s: status=%d body=%s, want 403", suffixedID, code, body)
	}
}

func TestSubmitRejectsTraversalTaskNamesWithoutCreatingDirs(t *testing.T) {
	base := t.TempDir()
	storeRoot := filepath.Join(base, "nested", "store")
	st, err := runstore.Open(storeRoot)
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: st, AllowSubmit: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	snapshotTree := func() map[string]struct{} {
		t.Helper()
		seen := map[string]struct{}{}
		err := filepath.Walk(base, func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(base, p)
			if err != nil {
				return err
			}
			seen[rel] = struct{}{}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return seen
	}

	before := snapshotTree()
	badTasks := []string{
		"../escaped",
		"../../outside",
		"a/b",
		`a\b`,
		".",
		"..",
		".hidden",
		"a..b",
	}
	for _, task := range badTasks {
		t.Run(task, func(t *testing.T) {
			m := runstore.RunMeta{
				Task:         task,
				SuiteVersion: "2.0",
				User:         "demo",
				Harness:      "omp",
				Model:        "Qwen/Qwen4-35B-A3B",
				StartedAt:    time.Now().UTC(),
				EndedAt:      time.Now().UTC(),
			}
			mb, _ := json.Marshal(m)
			code, body := postRawSubmission(t, ts, map[string]string{
				"meta": string(mb),
				"eval": `{"passed":true}`,
			})
			if code != http.StatusBadRequest {
				t.Fatalf("task %q: status=%d body=%s, want 400", task, code, body)
			}
			if !strings.Contains(body, "invalid task name") {
				t.Fatalf("task %q: unexpected error body=%s", task, body)
			}
			after := snapshotTree()
			if len(after) != len(before) {
				t.Fatalf("task %q created filesystem entries:\nbefore=%v\nafter=%v", task, before, after)
			}
			for k := range after {
				if _, ok := before[k]; !ok {
					t.Fatalf("task %q created unexpected path %q", task, k)
				}
			}
		})
	}
}

func TestSubmitStoreFailureDoesNotLeakPathsInHTTP500(t *testing.T) {
	const task = "r-rain-window"
	validMeta := runstore.RunMeta{
		Task:         task,
		SuiteVersion: "2.0",
		User:         "demo",
		Harness:      "omp",
		Model:        "Qwen/Qwen4-35B-A3B",
		StartedAt:    time.Now().UTC(),
		EndedAt:      time.Now().UTC(),
	}
	validMetaJSON, err := json.Marshal(validMeta)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		setup func(t *testing.T, st *runstore.Store)
	}{
		{
			name: "runs task is symlink",
			setup: func(t *testing.T, st *runstore.Store) {
				external := t.TempDir()
				if err := os.Symlink(external, filepath.Join(st.RunsDir(), task)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "runs task is regular file",
			setup: func(t *testing.T, st *runstore.Store) {
				if err := os.WriteFile(filepath.Join(st.RunsDir(), task), []byte("not-a-dir"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	logged := captureLog(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			tc.setup(t, st)
			srv := server.New(server.Options{Store: st, AllowSubmit: true})
			defer srv.Close()
			ts := httptest.NewServer(srv.Handler())
			defer ts.Close()

			code, body := postRawSubmission(t, ts, map[string]string{
				"meta": string(validMetaJSON),
				"eval": `{"passed":true,"avg_fps":60}`,
			})
			if code != http.StatusInternalServerError {
				t.Fatalf("status=%d body=%s, want 500", code, body)
			}
			if !strings.Contains(body, "failed to store submission") {
				t.Fatalf("expected generic error message in body=%s", body)
			}
			if strings.Contains(body, st.Root) || strings.Contains(body, st.RunsDir()) || strings.Contains(body, "/") {
				t.Fatalf("HTTP 500 body leaked filesystem path: %s", body)
			}
			if lines := logged.take(); len(lines) != 1 || !strings.Contains(lines[0], "/api/v1/submissions") || !strings.Contains(lines[0], task) {
				t.Fatalf("logged %q, want one line with the endpoint and the cause", lines)
			}
		})
	}
}

func TestBlindChallengesAndPairsRevalidateRunsOnVideoAndVote(t *testing.T) {
	rt := true
	seedPassingRun := func(t *testing.T, st *runstore.Store, harness, model, videoBytes string, avgFPS float64) (string, string) {
		t.Helper()
		id, dir, err := st.NewRunDir("r-rain-window", harness, model)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SaveMeta(dir, runstore.RunMeta{
			ID: id, Task: "r-rain-window", SuiteVersion: "2.0", User: "demo", Harness: harness, Model: model,
			StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(), WallSeconds: 180,
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveEval(dir, runstore.EvalReport{
			RunID: id, Task: "r-rain-window", SuiteVersion: "2.0", Passed: true, AvgFPS: avgFPS, Realtime: &rt, VideoFile: "showcase.mp4",
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "showcase.mp4"), []byte(videoBytes), 0o644); err != nil {
			t.Fatal(err)
		}
		return id, dir
	}

	getVideo := func(t *testing.T, endpoint string) (int, http.Header, []byte) {
		t.Helper()
		resp, err := http.Get(endpoint)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, resp.Header, body
	}

	t.Run("reality challenge fails closed after eval overwritten to passed=false", func(t *testing.T) {
		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		const videoPayload = "REALITY-VIDEO-PAYLOAD-1"
		runID, runDir := seedPassingRun(t, st, "claude", "claude-opus-4-6", videoPayload, 60)

		srv := server.New(server.Options{Store: st, ValidRunsOnly: true})
		defer srv.Close()
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		code, raw := httpDo(t, http.MethodGet, ts.URL+"/api/v1/reality/next?suite=2.0", "")
		if code != http.StatusOK {
			t.Fatalf("reality next status=%d body=%s", code, raw)
		}
		var ch struct {
			Available   bool   `json:"available"`
			ChallengeID string `json:"challenge_id"`
			VideoURL    string `json:"video_url"`
		}
		if err := json.Unmarshal(raw, &ch); err != nil || !ch.Available || ch.ChallengeID == "" || ch.VideoURL == "" {
			t.Fatalf("unexpected reality challenge response: %+v err=%v raw=%s", ch, err, raw)
		}

		// Re-evaluate the run as failing after challenge issuance.
		if err := st.SaveEval(runDir, runstore.EvalReport{
			RunID: runID, Task: "r-rain-window", SuiteVersion: "2.0", Passed: false, FailureReason: "failed re-eval", VideoFile: "showcase.mp4",
		}); err != nil {
			t.Fatal(err)
		}

		vCode, vHdr, vBody := getVideo(t, ts.URL+ch.VideoURL)
		if vCode != http.StatusNotFound {
			t.Fatalf("reality video after passed=false: status=%d body=%q, want 404", vCode, string(vBody))
		}
		if got := vHdr.Get("Cache-Control"); got != "no-store" {
			t.Fatalf("reality video Cache-Control=%q, want no-store", got)
		}
		if strings.Contains(string(vBody), videoPayload) {
			t.Fatalf("reality video leaked video bytes after passed=false")
		}

		voteBody, _ := json.Marshal(map[string]any{
			"challenge_id": ch.ChallengeID,
			"guess":        "ai",
			"voter":        "judge-1",
		})
		code, raw = httpDo(t, http.MethodPost, ts.URL+"/api/v1/reality/vote", string(voteBody))
		if code != http.StatusNotFound {
			t.Fatalf("reality vote after passed=false: status=%d body=%s, want 404", code, raw)
		}
		if strings.Contains(string(raw), "claude-opus-4-6") || strings.Contains(string(raw), runID) || strings.Contains(string(raw), `"recorded":true`) {
			t.Fatalf("reality vote leaked run/model or recorded vote: %s", raw)
		}
		votes, err := st.ListRealityVotes("")
		if err != nil {
			t.Fatal(err)
		}
		if len(votes) != 0 {
			t.Fatalf("expected 0 reality votes on disk, got %d: %+v", len(votes), votes)
		}
		// Ensure ch.Voted was not flipped to true (a retry still returns 404, not 409).
		code, raw = httpDo(t, http.MethodPost, ts.URL+"/api/v1/reality/vote", string(voteBody))
		if code != http.StatusNotFound {
			t.Fatalf("second reality vote after passed=false: status=%d body=%s, want 404 (not 409)", code, raw)
		}
	})

	t.Run("reality challenge fails closed after eval.json removed", func(t *testing.T) {
		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		const videoPayload = "REALITY-VIDEO-PAYLOAD-2"
		runID, runDir := seedPassingRun(t, st, "claude", "claude-opus-4-6", videoPayload, 60)

		srv := server.New(server.Options{Store: st, ValidRunsOnly: true})
		defer srv.Close()
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		code, raw := httpDo(t, http.MethodGet, ts.URL+"/api/v1/reality/next?suite=2.0", "")
		if code != http.StatusOK {
			t.Fatalf("reality next status=%d body=%s", code, raw)
		}
		var ch struct {
			Available   bool   `json:"available"`
			ChallengeID string `json:"challenge_id"`
			VideoURL    string `json:"video_url"`
		}
		if err := json.Unmarshal(raw, &ch); err != nil || !ch.Available || ch.ChallengeID == "" {
			t.Fatalf("unexpected reality challenge response: %+v err=%v", ch, err)
		}

		// Remove eval.json after challenge issuance.
		if err := os.Remove(filepath.Join(runDir, "eval.json")); err != nil {
			t.Fatal(err)
		}

		vCode, vHdr, vBody := getVideo(t, ts.URL+ch.VideoURL)
		if vCode != http.StatusNotFound {
			t.Fatalf("reality video after eval.json removed: status=%d body=%q, want 404", vCode, string(vBody))
		}
		if got := vHdr.Get("Cache-Control"); got != "no-store" {
			t.Fatalf("reality video Cache-Control=%q, want no-store", got)
		}
		if strings.Contains(string(vBody), videoPayload) {
			t.Fatalf("reality video leaked video bytes after eval.json removed")
		}

		voteBody, _ := json.Marshal(map[string]any{
			"challenge_id": ch.ChallengeID,
			"guess":        "ai",
			"voter":        "judge-2",
		})
		code, raw = httpDo(t, http.MethodPost, ts.URL+"/api/v1/reality/vote", string(voteBody))
		if code != http.StatusNotFound {
			t.Fatalf("reality vote after eval.json removed: status=%d body=%s, want 404", code, raw)
		}
		if strings.Contains(string(raw), "claude-opus-4-6") || strings.Contains(string(raw), runID) || strings.Contains(string(raw), `"recorded":true`) {
			t.Fatalf("reality vote leaked run/model after eval.json removed: %s", raw)
		}
		votes, err := st.ListRealityVotes("")
		if err != nil {
			t.Fatal(err)
		}
		if len(votes) != 0 {
			t.Fatalf("expected 0 reality votes on disk, got %d: %+v", len(votes), votes)
		}
	})

	t.Run("arena pair fails closed on both sides when one run fails re-eval", func(t *testing.T) {
		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		const videoA = "ARENA-VIDEO-PAYLOAD-A"
		const videoB = "ARENA-VIDEO-PAYLOAD-B"
		id1, dir1 := seedPassingRun(t, st, "claude", "claude-opus-4-6", videoA, 60)
		id2, _ := seedPassingRun(t, st, "codex", "gpt-5.4", videoB, 58)

		srv := server.New(server.Options{Store: st, ValidRunsOnly: true})
		defer srv.Close()
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		code, raw := httpDo(t, http.MethodGet, ts.URL+"/api/v1/arena/pair?suite=2.0", "")
		if code != http.StatusOK {
			t.Fatalf("arena pair status=%d body=%s", code, raw)
		}
		var pair struct {
			Available bool   `json:"available"`
			PairID    string `json:"pair_id"`
			SideA     struct {
				VideoURL string `json:"video_url"`
			} `json:"side_a"`
			SideB struct {
				VideoURL string `json:"video_url"`
			} `json:"side_b"`
		}
		if err := json.Unmarshal(raw, &pair); err != nil || !pair.Available || pair.PairID == "" {
			t.Fatalf("unexpected arena pair response: %+v err=%v raw=%s", pair, err, raw)
		}

		// Invalidate only one side of the issued pair.
		if err := st.SaveEval(dir1, runstore.EvalReport{
			RunID: id1, Task: "r-rain-window", SuiteVersion: "2.0", Passed: false, FailureReason: "failed re-eval", VideoFile: "showcase.mp4",
		}); err != nil {
			t.Fatal(err)
		}

		// BOTH /a and /b must return 404 with Cache-Control: no-store and zero video bytes.
		for _, u := range []string{pair.SideA.VideoURL, pair.SideB.VideoURL} {
			vCode, vHdr, vBody := getVideo(t, ts.URL+u)
			if vCode != http.StatusNotFound {
				t.Fatalf("GET %s after one side failed re-eval: status=%d body=%q, want 404", u, vCode, string(vBody))
			}
			if got := vHdr.Get("Cache-Control"); got != "no-store" {
				t.Fatalf("GET %s Cache-Control=%q, want no-store", u, got)
			}
			if strings.Contains(string(vBody), videoA) || strings.Contains(string(vBody), videoB) {
				t.Fatalf("GET %s leaked video bytes after invalidation", u)
			}
		}

		voteBody, _ := json.Marshal(map[string]any{
			"pair_id": pair.PairID,
			"outcome": "A",
			"voter":   "judge-1",
		})
		code, raw = httpDo(t, http.MethodPost, ts.URL+"/api/v1/arena/vote", string(voteBody))
		if code != http.StatusNotFound {
			t.Fatalf("arena vote after one side failed re-eval: status=%d body=%s, want 404", code, raw)
		}
		for _, forbidden := range []string{"claude-opus-4-6", "gpt-5.4", id1, id2, "reveal_a", "reveal_b", `"recorded":true`} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("arena vote leaked %q after invalidation: %s", forbidden, raw)
			}
		}
		votes, err := st.ListVotes("")
		if err != nil {
			t.Fatal(err)
		}
		if len(votes) != 0 {
			t.Fatalf("expected 0 arena votes on disk, got %d: %+v", len(votes), votes)
		}
		// Ensure p.Voted was not flipped to true (a retry still returns 404, not 409).
		code, raw = httpDo(t, http.MethodPost, ts.URL+"/api/v1/arena/vote", string(voteBody))
		if code != http.StatusNotFound {
			t.Fatalf("second arena vote after invalidation: status=%d body=%s, want 404 (not 409)", code, raw)
		}
	})

	t.Run("positive control returns fresh EvalReport on re-evaluated passing runs", func(t *testing.T) {
		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		const videoA = "FRESH-VIDEO-A"
		const videoB = "FRESH-VIDEO-B"
		id1, dir1 := seedPassingRun(t, st, "claude", "claude-opus-4-6", videoA, 60)
		id2, dir2 := seedPassingRun(t, st, "codex", "gpt-5.4", videoB, 58)

		srv := server.New(server.Options{Store: st, ValidRunsOnly: true})
		defer srv.Close()
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		// Issue both a reality challenge and an arena pair while AvgFPS is 60 / 58.
		code, raw := httpDo(t, http.MethodGet, ts.URL+"/api/v1/reality/next?suite=2.0", "")
		if code != http.StatusOK {
			t.Fatalf("reality next status=%d body=%s", code, raw)
		}
		var ch struct {
			Available   bool   `json:"available"`
			ChallengeID string `json:"challenge_id"`
			VideoURL    string `json:"video_url"`
		}
		if err := json.Unmarshal(raw, &ch); err != nil || !ch.Available {
			t.Fatalf("unexpected reality challenge: %+v err=%v", ch, err)
		}

		code, raw = httpDo(t, http.MethodGet, ts.URL+"/api/v1/arena/pair?suite=2.0", "")
		if code != http.StatusOK {
			t.Fatalf("arena pair status=%d body=%s", code, raw)
		}
		var pair struct {
			Available bool   `json:"available"`
			PairID    string `json:"pair_id"`
			SideA     struct {
				VideoURL string `json:"video_url"`
			} `json:"side_a"`
			SideB struct {
				VideoURL string `json:"video_url"`
			} `json:"side_b"`
		}
		if err := json.Unmarshal(raw, &pair); err != nil || !pair.Available {
			t.Fatalf("unexpected arena pair: %+v err=%v", pair, err)
		}

		// Re-evaluate BOTH runs as still passing with updated AvgFPS values.
		if err := st.SaveEval(dir1, runstore.EvalReport{
			RunID: id1, Task: "r-rain-window", SuiteVersion: "2.0", Passed: true, AvgFPS: 81.5, Realtime: &rt, VideoFile: "showcase.mp4",
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveEval(dir2, runstore.EvalReport{
			RunID: id2, Task: "r-rain-window", SuiteVersion: "2.0", Passed: true, AvgFPS: 92.5, Realtime: &rt, VideoFile: "showcase.mp4",
		}); err != nil {
			t.Fatal(err)
		}

		// Reality video succeeds (200) and reality vote reveals the fresh AvgFPS (not 60/58).
		vCode, vHdr, vBody := getVideo(t, ts.URL+ch.VideoURL)
		if vCode != http.StatusOK || vHdr.Get("Cache-Control") != "no-store" || (string(vBody) != videoA && string(vBody) != videoB) {
			t.Fatalf("reality video positive control: status=%d cc=%q body=%q", vCode, vHdr.Get("Cache-Control"), string(vBody))
		}
		rvReq, _ := json.Marshal(map[string]any{"challenge_id": ch.ChallengeID, "guess": "ai", "voter": "judge-ok"})
		code, raw = httpDo(t, http.MethodPost, ts.URL+"/api/v1/reality/vote", string(rvReq))
		if code != http.StatusOK {
			t.Fatalf("reality vote positive control: status=%d body=%s, want 200", code, raw)
		}
		var rvResp struct {
			Recorded bool                `json:"recorded"`
			Run      *runstore.RunBundle `json:"run"`
		}
		if err := json.Unmarshal(raw, &rvResp); err != nil || !rvResp.Recorded || rvResp.Run == nil || rvResp.Run.Eval == nil {
			t.Fatalf("reality vote reveal missing run/eval: %+v err=%v raw=%s", rvResp, err, raw)
		}
		if rvResp.Run.Eval.AvgFPS != 81.5 && rvResp.Run.Eval.AvgFPS != 92.5 {
			t.Fatalf("reality vote returned stale AvgFPS=%v, want fresh 81.5 or 92.5", rvResp.Run.Eval.AvgFPS)
		}

		// Arena videos succeed (200) and arena vote reveals both fresh AvgFPS values (81.5 & 92.5).
		for _, u := range []string{pair.SideA.VideoURL, pair.SideB.VideoURL} {
			vCode, vHdr, vBody := getVideo(t, ts.URL+u)
			if vCode != http.StatusOK || vHdr.Get("Cache-Control") != "no-store" || (string(vBody) != videoA && string(vBody) != videoB) {
				t.Fatalf("arena video %s positive control: status=%d cc=%q body=%q", u, vCode, vHdr.Get("Cache-Control"), string(vBody))
			}
		}
		avReq, _ := json.Marshal(map[string]any{"pair_id": pair.PairID, "outcome": "A", "voter": "judge-ok"})
		code, raw = httpDo(t, http.MethodPost, ts.URL+"/api/v1/arena/vote", string(avReq))
		if code != http.StatusOK {
			t.Fatalf("arena vote positive control: status=%d body=%s, want 200", code, raw)
		}
		var avResp struct {
			Recorded bool                `json:"recorded"`
			RevealA  *runstore.RunBundle `json:"reveal_a"`
			RevealB  *runstore.RunBundle `json:"reveal_b"`
		}
		if err := json.Unmarshal(raw, &avResp); err != nil || !avResp.Recorded || avResp.RevealA == nil || avResp.RevealA.Eval == nil || avResp.RevealB == nil || avResp.RevealB.Eval == nil {
			t.Fatalf("arena vote reveal missing runs/evals: %+v err=%v raw=%s", avResp, err, raw)
		}
		fpsA, fpsB := avResp.RevealA.Eval.AvgFPS, avResp.RevealB.Eval.AvgFPS
		if !((fpsA == 81.5 && fpsB == 92.5) || (fpsA == 92.5 && fpsB == 81.5)) {
			t.Fatalf("arena vote returned stale AvgFPS=(%v, %v), want fresh {81.5, 92.5}", fpsA, fpsB)
		}
	})
}

func TestStarterUnmodifiedRejectedOnSubmitAndHiddenInValidRunsOnly(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Seed one legitimate passing run and one crafted run with passed=true & starter_unmodified=true.
	goodID, goodDir, err := st.NewRunDir("r-rain-window", "qwen", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(goodDir, runstore.RunMeta{
		ID: goodID, Task: "r-rain-window", SuiteVersion: "2.0", User: "demo", Harness: "qwen", Model: "Qwen/Qwen4-35B-A3B",
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(), WallSeconds: 60,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(goodDir, runstore.EvalReport{
		RunID: goodID, Task: "r-rain-window", SuiteVersion: "2.0", Passed: true,
	}); err != nil {
		t.Fatal(err)
	}

	badID, badDir, err := st.NewRunDir("r-rain-window", "qwen", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(badDir, runstore.RunMeta{
		ID: badID, Task: "r-rain-window", SuiteVersion: "2.0", User: "demo", Harness: "qwen", Model: "Qwen/Qwen4-35B-A3B",
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(), WallSeconds: 10,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(badDir, runstore.EvalReport{
		RunID: badID, Task: "r-rain-window", SuiteVersion: "2.0", Passed: true, StarterUnmodified: true,
	}); err != nil {
		t.Fatal(err)
	}

	srv := server.New(server.Options{Store: st, AllowSubmit: true, ValidRunsOnly: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. POST /api/v1/submissions with crafted {"passed": true, "starter_unmodified": true} returns 422.
	metaJSON := `{"task":"r-rain-window","suite_version":"2.0","user":"demo","harness":"qwen","model":"Qwen/Qwen4-35B-A3B"}`
	evalJSON := `{"passed":true,"starter_unmodified":true}`
	code, body := postMultipartWithQuery(t, ts, "", []multipartField{
		{name: "meta", value: metaJSON},
		{name: "eval", value: evalJSON},
	})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("POST starter_unmodified=true: status=%d body=%s, want 422", code, body)
	}
	if !strings.Contains(body, "starter_unmodified") {
		t.Fatalf("unexpected 422 body: %s", body)
	}

	// 2. Public ValidRunsOnly read endpoints hide the starter_unmodified=true run.
	code, raw := httpDo(t, http.MethodGet, ts.URL+"/api/v1/runs?suite=2.0", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/runs status=%d body=%s", code, raw)
	}
	var runsResp struct {
		Runs []runstore.RunBundle `json:"runs"`
	}
	if err := json.Unmarshal(raw, &runsResp); err != nil {
		t.Fatal(err)
	}
	if len(runsResp.Runs) != 1 || runsResp.Runs[0].Meta.ID != goodID {
		t.Fatalf("expected only good run %s, got %+v", goodID, runsResp.Runs)
	}

	if code, body := httpDo(t, http.MethodGet, ts.URL+"/api/v1/runs/"+badID, ""); code != http.StatusNotFound {
		t.Fatalf("GET hidden starter_unmodified run: status=%d body=%s, want 404", code, body)
	}
	if code, body := httpDo(t, http.MethodGet, ts.URL+"/api/v1/runs/"+goodID, ""); code != http.StatusOK {
		t.Fatalf("GET good run: status=%d body=%s, want 200", code, body)
	}

	code, raw = httpDo(t, http.MethodGet, ts.URL+"/api/v1/leaderboard?suite=2.0", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/leaderboard status=%d body=%s", code, raw)
	}
	var lb struct {
		TotalRuns int `json:"total_runs"`
	}
	if err := json.Unmarshal(raw, &lb); err != nil {
		t.Fatal(err)
	}
	if lb.TotalRuns != 1 {
		t.Fatalf("leaderboard total_runs=%d, want 1", lb.TotalRuns)
	}
}

func TestLeaderboardRespectsEndpointLocalityRemoteOverModelPrefix(t *testing.T) {
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	runID, runDir, err := st.NewRunDir("r-rain-window", "qwen", "vllm/shared")
	if err != nil {
		t.Fatal(err)
	}
	sanitizedMeta := runstore.SanitizeMetaForPublic(runstore.RunMeta{
		ID:               runID,
		Task:             "r-rain-window",
		SuiteVersion:     "2.0",
		User:             "demo",
		Harness:          "qwen",
		Model:            "vllm/shared",
		IsLocal:          false,
		EndpointLocality: "remote",
		StartedAt:        time.Now().UTC(),
		EndedAt:          time.Now().UTC(),
		WallSeconds:      12,
	})
	if sanitizedMeta.IsLocal || sanitizedMeta.EndpointLocality != "remote" {
		t.Fatalf("expected sanitized meta remote, got %+v", sanitizedMeta)
	}
	if err := st.SaveMeta(runDir, sanitizedMeta); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(runDir, runstore.EvalReport{
		RunID:        runID,
		Task:         "r-rain-window",
		SuiteVersion: "2.0",
		Passed:       true,
		AvgFPS:       60,
	}); err != nil {
		t.Fatal(err)
	}

	srv := server.New(server.Options{Store: st, ValidRunsOnly: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. deployment=cloud returns 1 row with is_local=false.
	code, raw := httpDo(t, http.MethodGet, ts.URL+"/api/v1/leaderboard?suite=2.0&deployment=cloud", "")
	if code != http.StatusOK {
		t.Fatalf("GET leaderboard deployment=cloud status=%d body=%s", code, raw)
	}
	var cloudLB struct {
		Rows []struct {
			Model   string `json:"model"`
			IsLocal bool   `json:"is_local"`
		} `json:"rows"`
	}
	if err := json.Unmarshal(raw, &cloudLB); err != nil {
		t.Fatal(err)
	}
	if len(cloudLB.Rows) != 1 {
		t.Fatalf("deployment=cloud rows=%d, want 1 (body=%s)", len(cloudLB.Rows), raw)
	}
	if cloudLB.Rows[0].IsLocal || cloudLB.Rows[0].Model != "vllm/shared" {
		t.Fatalf("deployment=cloud row=%+v, want model=vllm/shared is_local=false", cloudLB.Rows[0])
	}

	// 2. deployment=local returns 0 rows.
	code, raw = httpDo(t, http.MethodGet, ts.URL+"/api/v1/leaderboard?suite=2.0&deployment=local", "")
	if code != http.StatusOK {
		t.Fatalf("GET leaderboard deployment=local status=%d body=%s", code, raw)
	}
	var localLB struct {
		Rows []struct {
			Model   string `json:"model"`
			IsLocal bool   `json:"is_local"`
		} `json:"rows"`
	}
	if err := json.Unmarshal(raw, &localLB); err != nil {
		t.Fatal(err)
	}
	if len(localLB.Rows) != 0 {
		t.Fatalf("deployment=local rows=%d, want 0 (body=%s)", len(localLB.Rows), raw)
	}
}
