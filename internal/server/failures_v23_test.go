package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

// failedMeta is a failed attempt of one fixture row, started before all of its passing runs.
func failedMeta(t *testing.T, st *runstore.Store, model, scene, category string) runstore.RunMeta {
	t.Helper()
	b, err := st.Load(v23RunID(model, scene))
	if err != nil {
		t.Fatal(err)
	}
	m := b.Meta
	m.ID = scene + "/20251231-230000_" + m.Harness + "_x"
	m.StartedAt = v23Stamp.Add(-time.Hour)
	m.Failure = &runstore.FailureInfo{Category: category, Reason: "scene is black"}
	return m
}

func postFailure(t *testing.T, st *runstore.Store, meta runstore.RunMeta, extra func(*multipart.Writer)) (int, string) {
	t.Helper()
	code, body := postFailureForm(t, st, meta, extra)
	var out struct {
		RunID string `json:"run_id"`
	}
	_ = json.Unmarshal([]byte(body), &out)
	return code, out.RunID
}

func postFailureForm(t *testing.T, st *runstore.Store, meta runstore.RunMeta, extra func(*multipart.Writer)) (int, string) {
	t.Helper()
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("meta", string(raw))
	if extra != nil {
		extra(mw)
	}
	_ = mw.Close()
	srv := server.New(server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok", ValidRunsOnly: true})
	defer srv.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/submissions", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func mustPostFailure(t *testing.T, st *runstore.Store, meta runstore.RunMeta) string {
	t.Helper()
	code, id := postFailure(t, st, meta, nil)
	if code != http.StatusCreated || id == "" {
		t.Fatalf("failure record refused: %d", code)
	}
	return id
}

type attemptsRow struct {
	Model          string        `json:"model"`
	Effort         string        `json:"effort"`
	Score          int           `json:"score"`
	Provisional    bool          `json:"provisional"`
	Eligible       bool          `json:"eligible"`
	Passed         *int          `json:"attempts_passed"`
	Attempts       *int          `json:"attempts"`
	Infrastructure *int          `json:"infrastructure_failures"`
	Unclassified   *int          `json:"unclassified_failures"`
	SceneScores    []failedScene `json:"scene_scores"`
}

type failedScene struct {
	ID            string `json:"id"`
	Score         int    `json:"score"`
	Passed        bool   `json:"passed"`
	FailureReason string `json:"failure_reason"`
}

func (r attemptsRow) counts() [4]int {
	out := [4]int{-1, -1, -1, -1}
	for i, p := range []*int{r.Passed, r.Attempts, r.Infrastructure, r.Unclassified} {
		if p != nil {
			out[i] = *p
		}
	}
	return out
}

func (r attemptsRow) scene(id string) failedScene {
	for _, s := range r.SceneScores {
		if s.ID == id {
			return s
		}
	}
	return failedScene{}
}

// attemptRow returns the high-effort row of a model, and how many rows the board has.
func attemptRow(t *testing.T, st *runstore.Store, model string) (attemptsRow, int) {
	t.Helper()
	code, body := v23Get(t, st, false, "/api/v1/leaderboard?suite=2.0&scoring=v2.3")
	if code != http.StatusOK {
		t.Fatalf("leaderboard = %d: %s", code, body)
	}
	var board struct {
		Rows []attemptsRow `json:"rows"`
	}
	if err := json.Unmarshal(body, &board); err != nil {
		t.Fatal(err)
	}
	var found *attemptsRow
	for i, r := range board.Rows {
		if r.Model == model && r.Effort == "high" && len(r.SceneScores) > 0 && found == nil {
			found = &board.Rows[i]
		}
	}
	if found == nil {
		t.Fatalf("no row for %s", model)
	}
	return *found, len(board.Rows)
}

func seedPanelStore(t *testing.T) *runstore.Store {
	t.Helper()
	st := seedV23Store(t)
	seedPanelReports(t, st)
	return st
}

func TestFailuresBeforeTheSeasonAreOnlyCounted(t *testing.T) {
	st := seedPanelStore(t)
	before, rows := attemptRow(t, st, v23OpenAI)
	if before.counts() != [4]int{5, 5, 0, 0} || !before.Eligible {
		t.Fatalf("row without failures: %+v counts %v", before, before.counts())
	}
	for scene, category := range map[string]string{"r-wet-lot": "model_failure", "r-rain-window": "leftover_files", "r-glass-counter": "infrastructure", "last-call": "unclassified"} {
		mustPostFailure(t, st, failedMeta(t, st, v23OpenAI, scene, category))
	}
	check := func(name string) {
		t.Helper()
		got, n := attemptRow(t, st, v23OpenAI)
		if got.counts() != [4]int{5, 8, 1, 1} || n != rows {
			t.Errorf("%s: counts %v, %d rows (was %d)", name, got.counts(), n, rows)
		}
		if got.Score != before.Score || !got.Eligible || got.Provisional {
			t.Errorf("%s: score %d (was %d), eligible %v, provisional %v", name, got.Score, before.Score, got.Eligible, got.Provisional)
		}
	}
	check("no opening time")
	server.OpenSeasonAt(t, v23Stamp)
	check("started before the opening")
}

func TestFirstFailurePinsItsSceneOnceTheSeasonIsOpen(t *testing.T) {
	for name, tc := range map[string]struct {
		model, category string
		edit            func(*runstore.RunMeta)
		pins            bool
		provisional     bool
		newRows         int
	}{
		"model failure":           {v23OpenAI, "model_failure", nil, true, true, 0},
		"leftover files":          {v23OpenAI, "leftover_files", nil, true, true, 0},
		"local setup with recipe": {v23Neutral, "model_failure", nil, true, true, 0},
		"infrastructure":          {v23OpenAI, "infrastructure", nil, false, false, 0},
		"unclassified":            {v23OpenAI, "unclassified", nil, false, true, 0},
		"after the passing run":   {v23OpenAI, "model_failure", func(m *runstore.RunMeta) { m.StartedAt = v23Stamp.Add(time.Hour) }, false, false, 0},
		"another effort":          {v23OpenAI, "model_failure", func(m *runstore.RunMeta) { m.Effort = "low" }, false, false, 1},
		"local without recipe":    {v23Neutral, "model_failure", func(m *runstore.RunMeta) { m.Recipe = nil }, false, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			st := seedPanelStore(t)
			before, rows := attemptRow(t, st, tc.model)
			server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
			meta := failedMeta(t, st, tc.model, "r-wet-lot", tc.category)
			if tc.edit != nil {
				tc.edit(&meta)
			}
			mustPostFailure(t, st, meta)
			after, n := attemptRow(t, st, tc.model)
			scene := after.scene("r-wet-lot")
			if pinned := scene.Score == 0 && !scene.Passed; pinned != tc.pins || n != rows+tc.newRows {
				t.Errorf("pinned %v, want %v: %+v; %d rows, was %d", pinned, tc.pins, scene, n, rows)
			}
			if tc.pins && (scene.FailureReason != "scene is black" || after.Score >= before.Score || after.Eligible) {
				t.Errorf("pinned scene %+v, score %d (was %d), eligible %v", scene, after.Score, before.Score, after.Eligible)
			}
			if !tc.pins && after.Score != before.Score {
				t.Errorf("score %d, was %d", after.Score, before.Score)
			}
			if after.Provisional != tc.provisional {
				t.Errorf("provisional %v, want %v", after.Provisional, tc.provisional)
			}
		})
	}
}

// received_at is the server's own fact: a record it already had at the opening is from before it,
// whatever start time the submitter claims.
func TestFailureReceivedBeforeTheOpeningNeverPins(t *testing.T) {
	st := seedPanelStore(t)
	id := mustPostFailure(t, st, failedMeta(t, st, v23OpenAI, "r-wet-lot", "model_failure"))
	server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
	if r, _ := attemptRow(t, st, v23OpenAI); r.scene("r-wet-lot").Passed {
		t.Fatal("a failure received after the opening did not pin")
	}
	editMeta(t, &runstore.Store{Root: filepath.Join(st.Root, "failures")}, id, func(m *runstore.RunMeta) {
		m.Failure.ReceivedAt = v23Stamp.Add(-3 * time.Hour)
	})
	if r, _ := attemptRow(t, st, v23OpenAI); !r.scene("r-wet-lot").Passed {
		t.Error("a failure received before the opening pinned its scene")
	}
}

func TestFailureRecordIsOnlyOnItsOwnPages(t *testing.T) {
	st := seedV23Store(t)
	meta := failedMeta(t, st, v23OpenAI, "r-wet-lot", "model_failure")
	meta.Failure.Reason = "open /srv/example/run/scene.js: no such file"
	meta.Failure.ReceivedAt = v23Stamp.Add(-900 * time.Hour)
	id := mustPostFailure(t, st, meta)

	if _, body := v23Get(t, st, true, "/api/v1/runs"); strings.Contains(string(body), id) {
		t.Error("the run list shows a failure record")
	}
	var list struct {
		Runs []runstore.RunBundle `json:"runs"`
	}
	_, body := v23Get(t, st, true, "/api/v1/runs?failures=1")
	if err := json.Unmarshal(body, &list); err != nil || len(list.Runs) != 1 || list.Runs[0].Meta.ID != id {
		t.Fatalf("failures=1 lists %s (%v)", body, err)
	}
	f := list.Runs[0].Meta.Failure
	if f == nil || f.Category != "model_failure" || time.Since(f.ReceivedAt) > time.Minute {
		t.Errorf("failure %+v, want its category and the server's own receive time", f)
	}
	code, page := v23Get(t, st, true, "/api/v1/runs/"+id)
	if code != http.StatusOK || !strings.Contains(string(page), `"category":"model_failure"`) || !strings.Contains(string(page), `"passed":false`) {
		t.Errorf("run page = %d: %s", code, page)
	}
	if strings.Contains(string(body)+string(page), "/srv/example") {
		t.Error("a local path was published")
	}
	if code, _ := v23Get(t, st, true, "/api/v1/runs/r-wet-lot/20251231-230000_none"); code != http.StatusNotFound {
		t.Errorf("unknown run = %d", code)
	}
	if code, body := patchJudges(t, server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok"}, "PATCH", "tok", id, `{"judge_model":"claude-opus-5-6","overall":50}`); code != http.StatusNotFound {
		t.Errorf("a judge report on a failure record = %d: %s", code, body)
	}
}

// A broken failures folder is a server error on the pages that read it. Runs do not need it.
func TestUnreadableFailuresFolder(t *testing.T) {
	st := seedV23Store(t)
	if err := os.MkdirAll(st.Failures().Root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.Failures().RunsDir(), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	logged := captureLog(t)
	for path, want := range map[string]int{
		"/api/v1/runs?failures=1":                           http.StatusInternalServerError,
		"/api/v1/runs/r-wet-lot/20251231-230000_failed-x":   http.StatusInternalServerError,
		"/api/v1/leaderboard?suite=2.0&scoring=v2.3":        http.StatusInternalServerError,
		"/api/v1/leaderboard?suite=2.0&scoring=v2.2":        http.StatusOK,
		"/api/v1/runs/" + v23RunID(v23Neutral, "r-wet-lot"): http.StatusOK,
	} {
		code, body := v23Get(t, st, false, path)
		if code != want || strings.Contains(string(body), st.Root) {
			t.Errorf("%s = %d: %.200s, want %d", path, code, body, want)
		}
		endpoint, _, _ := strings.Cut(path, "?")
		checkCauseLogged(t, logged, path, code, endpoint, "not a directory", string(body))
	}
}

func TestFailureSubmissionRefusals(t *testing.T) {
	st := seedV23Store(t)
	field := func(name, value string) func(*multipart.Writer) {
		return func(mw *multipart.Writer) { _ = mw.WriteField(name, value) }
	}
	for name, tc := range map[string]struct {
		edit  func(*runstore.RunMeta)
		extra func(*multipart.Writer)
	}{
		"passing evaluation": {nil, field("eval", `{"passed":true}`)},
		"judge report":       {nil, field("judge", `{"judge_model":"x","overall":50}`)},
		"media": {nil, func(mw *multipart.Writer) {
			w, _ := mw.CreateFormFile("video", "showcase.mp4")
			_, _ = w.Write([]byte("x"))
		}},
		"unknown category": {func(m *runstore.RunMeta) { m.Failure.Category = "bad_luck" }, nil},
		"no reason":        {func(m *runstore.RunMeta) { m.Failure.Reason = " " }, nil},
		"no start time":    {func(m *runstore.RunMeta) { m.StartedAt = time.Time{} }, nil},
	} {
		meta := failedMeta(t, st, v23OpenAI, "r-wet-lot", "model_failure")
		if tc.edit != nil {
			tc.edit(&meta)
		}
		if code, _ := postFailure(t, st, meta, tc.extra); code != http.StatusUnprocessableEntity {
			t.Errorf("%s = %d, want 422", name, code)
		}
	}
	if _, body := v23Get(t, st, true, "/api/v1/runs?failures=1"); strings.Contains(string(body), "meta") {
		t.Errorf("a refused record was stored: %s", body)
	}
}

// A failed run in the operator's own store follows the same rules, and a correction classifies it.
func TestLocalFailedRunIsClassifiedByCorrection(t *testing.T) {
	st := seedPanelStore(t)
	before, _ := attemptRow(t, st, v23OpenAI)
	m := failedMeta(t, st, v23OpenAI, "r-wet-lot", "")
	m.Failure = nil
	dir := filepath.Join(st.RunsDir(), filepath.FromSlash(m.ID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(dir, m); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(dir, runstore.EvalReport{RunID: m.ID, Task: m.Task, FailureReason: "scene is black"}); err != nil {
		t.Fatal(err)
	}
	expect := func(name string, counts [4]int, pinned, provisional bool) {
		t.Helper()
		r, _ := attemptRow(t, st, v23OpenAI)
		if r.counts() != counts || r.scene("r-wet-lot").Passed == pinned || r.Provisional != provisional || (!pinned && r.Score != before.Score) {
			t.Errorf("%s: counts %v, scene %+v, provisional %v, score %d (was %d)", name, r.counts(), r.scene("r-wet-lot"), r.Provisional, r.Score, before.Score)
		}
	}
	classify := func(id, category string) {
		writeCorrections(t, st, `{"run_id":"`+id+`","date":"2026-01-02","source":"session logs","reason":"checked by hand","failure":"`+category+`"}`)
	}
	expect("before the season", [4]int{5, 6, 0, 1}, false, false)
	// A local scene that has only failed stays visible on the board, with its reason.
	if r, _ := attemptRow(t, st, v23Google); r.scene("r-rain-window").FailureReason == "" || r.scene("r-rain-window").Passed {
		t.Errorf("a scene that has only failed: %+v", r.scene("r-rain-window"))
	}
	server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
	expect("unclassified", [4]int{5, 6, 0, 1}, false, true)
	classify(m.ID, "infrastructure")
	expect("infrastructure", [4]int{5, 5, 1, 0}, false, false)
	classify(m.ID, "model_failure")
	expect("model failure", [4]int{5, 6, 0, 0}, true, true)

	classify(m.ID, "bad_luck")
	if code, _ := v23Get(t, st, false, "/api/v1/leaderboard?suite=2.0&scoring=v2.3"); code == http.StatusOK {
		t.Error("an unknown category was accepted")
	}
	passing := v23RunID(v23OpenAI, "r-wet-lot")
	classify(passing, "model_failure")
	if _, body := v23Get(t, st, false, "/api/v1/leaderboard?suite=2.0&scoring=v2.3"); !strings.Contains(string(body), `"corrections_unmatched":["`+passing) {
		t.Error("a failure correction of a passing run was not reported")
	}
}

// A category for a run that passed is reported and has no effect. The rest of its record has.
func TestFailureCorrectionOfPassingRunIsReported(t *testing.T) {
	st := seedV23Store(t)
	id := v23RunID(v23OpenAI, "r-rain-window")
	writeCorrections(t, st, strings.Replace(usageCorrection, `"usage"`, `"failure":"model_failure","usage"`, 1))
	d := v23DetailOf(t, st, id)
	if fmt.Sprint(d.Unmatched) != "["+id+"]" || len(d.Score.Corrections) != 1 || fmt.Sprint(d.Score.Corrections[0].Fields) != "[usage]" || d.Score.Usage.TotalTokens != 14000 {
		t.Errorf("unmatched %v, score %+v", d.Unmatched, d.Score)
	}
}

// A correction on the server classifies a published record too.
func TestPublishedFailureIsClassifiedByCorrection(t *testing.T) {
	st := seedPanelStore(t)
	server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
	id := mustPostFailure(t, st, failedMeta(t, st, v23OpenAI, "r-wet-lot", "unclassified"))
	writeCorrections(t, st, `{"run_id":"`+id+`","date":"2026-01-02","source":"session logs","reason":"checked by hand","failure":"model_failure"}`)
	if r, _ := attemptRow(t, st, v23OpenAI); r.counts() != [4]int{5, 6, 0, 0} || r.scene("r-wet-lot").Passed {
		t.Errorf("counts %v, scene %+v", r.counts(), r.scene("r-wet-lot"))
	}
}

// A submission that the server cannot buffer is the server's fault, and the answer does not name
// the temporary folder.
func TestUnbufferedSubmissionNamesNoPath(t *testing.T) {
	st := seedV23Store(t)
	meta := failedMeta(t, st, v23OpenAI, "r-wet-lot", "model_failure")
	server.SetSubmitMemory(t, 1)
	tmp := filepath.Join(t.TempDir(), "missing")
	t.Setenv("TMPDIR", tmp)
	logged := captureLog(t)
	code, body := postFailureForm(t, st, meta, func(mw *multipart.Writer) {
		f, err := mw.CreateFormFile("video", "a.mp4")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write(bytes.Repeat([]byte("x"), 11<<20)) // the parser adds 10 MiB to the limit
	})
	if code != http.StatusInternalServerError || !strings.Contains(body, "failed to store submission") || strings.Contains(body, tmp) {
		t.Errorf("submission = %d: %s", code, body)
	}
	checkCauseLogged(t, logged, "submission", code, "/api/v1/submissions", "no such file", body)
}
