package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/client"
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
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, submission(&body, mw))
	return rec.Code, rec.Body.String()
}

func submission(body *bytes.Buffer, mw *multipart.Writer) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/submissions", body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer tok")
	return req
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
	Competitive    bool          `json:"competitive"`
	Rank           int           `json:"rank"`
	Badges         []string      `json:"badges"`
	Reasons        []string      `json:"exclusion_reasons"`
	RunsCount      int           `json:"runs_count"`
	Passed         *int          `json:"attempts_passed"`
	Attempts       *int          `json:"attempts"`
	Infrastructure *int          `json:"infrastructure_failures"`
	Unclassified   *int          `json:"unclassified_failures"`
	Unevaluated    int           `json:"unevaluated_attempts"`
	SceneScores    []failedScene `json:"scene_scores"`
}

type failedScene struct {
	ID            string `json:"id"`
	RunID         string `json:"run_id"`
	Runs          int    `json:"runs"`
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
	return attemptRowOf(t, st, model, false, "&scoring=v2.3")
}

func attemptRowOf(t *testing.T, st *runstore.Store, model string, public bool, query string) (attemptsRow, int) {
	t.Helper()
	code, body := v23Get(t, st, public, "/api/v1/leaderboard?suite=2.0"+query)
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

func sameStart(m *runstore.RunMeta) { m.StartedAt = v23Stamp }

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
		"same start":              {v23OpenAI, "model_failure", sameStart, true, true, 0},
		"unclassified same start": {v23OpenAI, "unclassified", sameStart, false, true, 0},
		"infrastructure at start": {v23OpenAI, "infrastructure", sameStart, false, false, 0},
		"unclassified later":      {v23OpenAI, "unclassified", func(m *runstore.RunMeta) { m.StartedAt = v23Stamp.Add(time.Hour) }, false, false, 0},
		"unclassified, no recipe": {v23Neutral, "unclassified", func(m *runstore.RunMeta) { m.Recipe = nil }, false, false, 0},
		"unclassified, own task":  {v23OpenAI, "unclassified", func(m *runstore.RunMeta) { m.Task = "blackjack" }, false, false, 0},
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
			if review := slices.Contains(after.Reasons, "unclassified_failure"); review != (tc.provisional && !tc.pins) {
				t.Errorf("exclusion reasons %v", after.Reasons)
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
		"/api/v1/runs?failures=1":                                             http.StatusInternalServerError,
		"/api/v1/runs/r-wet-lot/failed_20251231-230000_x_y":                   http.StatusInternalServerError,
		"/api/v1/leaderboard?suite=2.0&scoring=v2.3":                          http.StatusInternalServerError,
		"/api/v1/leaderboard?suite=2.0&scoring=v2.2":                          http.StatusOK,
		"/api/v1/runs/" + v23RunID(v23Neutral, "r-wet-lot") + "?scoring=v2.2": http.StatusOK,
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
		"empty reason":     {func(m *runstore.RunMeta) { m.Failure.Reason = "\x00" }, nil},
		"Suite 1.0":        {func(m *runstore.RunMeta) { m.SuiteVersion = "1.0" }, nil},
		"no suite":         {func(m *runstore.RunMeta) { m.SuiteVersion = "" }, nil},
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

// A run without a verdict is no failure, but it stays visible as an attempt. In the season a first attempt
// holds its scene until it is evaluated, so not evaluating a bad one gains nothing.
func TestUnevaluatedRunIsAnAttemptAndNoFailure(t *testing.T) {
	st := seedPanelStore(t)
	before, _ := attemptRow(t, st, v23OpenAI)
	public, _ := attemptRowOf(t, st, v23OpenAI, true, "&scoring=v2.3")
	m := failedMeta(t, st, v23OpenAI, "r-wet-lot", "")
	m.Failure = nil
	putRun(t, st, m, nil)

	got, _ := attemptRow(t, st, v23OpenAI)
	if got.counts() != [4]int{5, 6, 0, 0} || got.Unevaluated != 1 || got.Score != before.Score || !got.Eligible || got.Rank != before.Rank {
		t.Errorf("before the season: %+v, counts %v", got, got.counts())
	}
	code, page := v23Get(t, st, false, "/api/v1/runs/"+m.ID+"?scoring=v2.3")
	if code != http.StatusOK || strings.Contains(string(page), "failure_category") {
		t.Errorf("run page: %s", page)
	}
	if hidden, _ := attemptRowOf(t, st, v23OpenAI, true, "&scoring=v2.3"); hidden.Unevaluated != 0 || hidden.counts() != public.counts() {
		t.Errorf("the public server counts it: %v", hidden.counts())
	}

	server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
	got, _ = attemptRow(t, st, v23OpenAI)
	if got.counts() != [4]int{5, 6, 0, 0} || got.Unevaluated != 1 || got.Eligible || got.Rank != 0 || got.scene("r-wet-lot").Passed ||
		!slices.Contains(got.Reasons, "pending_eval") || slices.Contains(got.Reasons, "unclassified_failure") {
		t.Errorf("in the season: %+v, counts %v", got, got.counts())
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

// putRun stores a run in the runs folder. A nil evaluation leaves it unevaluated.
func putRun(t *testing.T, st *runstore.Store, m runstore.RunMeta, ev *runstore.EvalReport) {
	t.Helper()
	dir := filepath.Join(st.RunsDir(), filepath.FromSlash(m.ID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(dir, m); err != nil {
		t.Fatal(err)
	}
	if ev != nil {
		if err := st.SaveEval(dir, *ev); err != nil {
			t.Fatal(err)
		}
	}
}

// Nobody has decided whether the first attempt failed, so the row has no place in the ranking yet,
// and it takes no win from another row.
func TestUnclassifiedFailureTakesTheRowOutOfTheRanking(t *testing.T) {
	st := seedPanelStore(t)
	server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
	before, _ := attemptRow(t, st, v23Claude)
	other, _ := attemptRow(t, st, v23Neutral)
	if !before.Competitive || before.Rank != 1 || !slices.Contains(before.Badges, "overall") || other.Rank != 2 {
		t.Fatalf("rows before: %+v, %+v", before, other)
	}
	mustPostFailure(t, st, failedMeta(t, st, v23Claude, "r-wet-lot", "unclassified"))
	got, _ := attemptRow(t, st, v23Claude)
	if got.Eligible || got.Competitive || !got.Provisional || got.Rank != 0 || len(got.Badges) != 0 || fmt.Sprint(got.Reasons) != "[unclassified_failure]" {
		t.Errorf("row %+v", got)
	}
	if other, _ = attemptRow(t, st, v23Neutral); other.Rank != 1 || !slices.Contains(other.Badges, "overall") {
		t.Errorf("the other row has rank %d and badges %v", other.Rank, other.Badges)
	}
	var board struct {
		Reason     string            `json:"provisional_reason"`
		Categories []json.RawMessage `json:"categories"`
		Pareto     json.RawMessage   `json:"pareto_frontier_configs"`
	}
	read := func(query string) {
		t.Helper()
		_, body := v23Get(t, st, false, "/api/v1/leaderboard?suite=2.0&scoring=v2.3"+query)
		if err := json.Unmarshal(body, &board); err != nil {
			t.Fatal(err)
		}
	}
	read("")
	if wins := fmt.Sprintf("%s %s", board.Categories, board.Pareto); len(board.Categories) == 0 || strings.Contains(wins, v23Claude) {
		t.Errorf("the row wins one of %d categories", len(board.Categories))
	}
	// The Google row lacks scenes, which is the other reason that the board names.
	const incomplete, review = "Some configurations have pending", "unclassified failure"
	if !strings.HasPrefix(board.Reason, incomplete) || !strings.Contains(board.Reason, review) {
		t.Errorf("reason %q", board.Reason)
	}
	if read("&model=" + v23Claude); strings.Contains(board.Reason, incomplete) || !strings.Contains(board.Reason, review) {
		t.Errorf("reason %q for this row alone", board.Reason)
	}
}

// withoutCounts returns an answer without the fields that failure records may change before the
// opening: how many attempts there were.
func withoutCounts(t *testing.T, body []byte) string {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("%v: %.200s", err, body)
	}
	rows, _ := v["rows"].([]any)
	for _, r := range rows {
		for _, field := range []string{"attempts_passed", "attempts", "infrastructure_failures", "unclassified_failures"} {
			delete(r.(map[string]any), field)
		}
	}
	out, _ := json.MarshalIndent(v, "", " ")
	return string(out)
}

// While the season has no opening time, failure records change how many attempts a row shows, and
// nothing else on any board or run page.
func TestFailureRecordsChangeNothingBeforeTheOpening(t *testing.T) {
	for _, source := range []string{"power-cmd", "nvidia-smi"} {
		st := seedPanelStore(t)
		seedSuite(t, st, source)
		seedSuite1Run(t, st)
		runs, err := st.List("")
		if err != nil {
			t.Fatal(err)
		}
		const cutoff = "scoring=v2.3&vote_cutoff=2026-02-01T00:00:00Z"
		var paths []string
		for _, q := range []string{"suite=2.0", "suite=1.0", "suite=all", "suite=2.0&task=r-wet-lot", "suite=2.0&tier=anchored", "suite=2.0&selection=best_of_history", "suite=2.0&best_per_model=1", "suite=1.0&task=blackjack"} {
			paths = append(paths, "/api/v1/leaderboard?"+cutoff+"&"+q)
		}
		for _, b := range runs {
			paths = append(paths, "/api/v1/runs/"+b.Meta.ID+"?"+cutoff)
		}
		answers := func() []string {
			var out []string
			for _, path := range paths {
				code, body := v23Get(t, st, false, path)
				if code != http.StatusOK {
					t.Fatalf("%s = %d: %.200s", path, code, body)
				}
				out = append(out, withoutCounts(t, body))
			}
			return out
		}
		before := answers()

		var withdrawn string
		post := func(model, scene, category string, edit func(*runstore.RunMeta)) string {
			m := failedMeta(t, st, model, scene, category)
			if edit != nil {
				edit(&m)
			}
			return mustPostFailure(t, st, m)
		}
		for i, category := range []string{"model_failure", "leftover_files", "infrastructure", "unclassified"} {
			post(v23OpenAI, canonicalV2Scenes[i], category, nil)
			post(v23OpenAI, canonicalV2Scenes[i], category, func(m *runstore.RunMeta) { m.Effort = "low" })
			// These carry the suite of the passing runs, one of them with another total.
			withdrawn = post(v23Neutral, canonicalV2Scenes[i], category, func(m *runstore.RunMeta) {
				m.Energy.SharedBatch, m.Energy.SuiteEnergyWh = true, 5
			})
			post(v23Neutral, canonicalV2Scenes[i], category, func(m *runstore.RunMeta) { m.Recipe = nil })
		}
		// Records of other suites cannot be uploaded, but an operator can have one on disk.
		for i, suite := range []string{"1.0", ""} {
			m := failedMeta(t, st, v23OpenAI, "r-wet-lot", "model_failure")
			m.ID, m.SuiteVersion, m.Failure.ReceivedAt = fmt.Sprintf("r-wet-lot/failed_20251231-23000%d_codex_x", i), suite, v23Stamp
			putRun(t, st.Failures(), m, nil)
		}
		writeCorrections(t, st, `{"run_id":"`+withdrawn+`","date":"2026-01-02","source":"x","reason":"y","energy":"not_measured"}`)

		for i, after := range answers() {
			if after != before[i] {
				a, b := strings.Split(after, "\n"), strings.Split(before[i], "\n")
				n := 0
				for n < len(a) && n < len(b) && a[n] == b[n] {
					n++
				}
				t.Errorf("%s: %s differs at line %d: %d lines, was %d", source, paths[i], n, len(a), len(b))
			}
		}
		if r, _ := attemptRow(t, st, v23OpenAI); r.counts() != [4]int{5, 8, 1, 1} {
			t.Errorf("counts %v", r.counts())
		}
	}
}

// A public server keeps the v2.2 rule for runs it does not show: they pin their scene, and nothing
// tells of them. The opening changes nothing about that.
func TestHiddenRunsKeepTheirPinAndStayHidden(t *testing.T) {
	st := seedPanelStore(t)
	failed := failedMeta(t, st, v23OpenAI, "r-wet-lot", "")
	failed.Failure = nil
	putRun(t, st, failed, &runstore.EvalReport{RunID: failed.ID, Task: failed.Task, FailureReason: "scene is black"})
	pending := failedMeta(t, st, v23OpenAI, "r-glass-counter", "")
	pending.Failure = nil
	putRun(t, st, pending, nil)

	const path = "/api/v1/leaderboard?suite=2.0&vote_cutoff=2026-02-01T00:00:00Z"
	check := func(name string) string {
		t.Helper()
		got, _ := attemptRowOf(t, st, v23OpenAI, true, "")
		old, _ := attemptRowOf(t, st, v23OpenAI, true, "&scoring=v2.2")
		if got.counts() != [4]int{5, 5, 0, 0} || slices.Contains(got.Reasons, "unclassified_failure") {
			t.Errorf("%s: counts %v, reasons %v", name, got.counts(), got.Reasons)
		}
		if got.RunsCount != old.RunsCount || got.Eligible {
			t.Errorf("%s: %d runs, v2.2 has %d; eligible %v", name, got.RunsCount, old.RunsCount, got.Eligible)
		}
		for _, scene := range []string{"r-wet-lot", "r-glass-counter"} {
			s, o := got.scene(scene), old.scene(scene)
			if s.Passed || s.Score != 0 || s != o {
				t.Errorf("%s: scene %+v, v2.2 has %+v", name, s, o)
			}
		}
		_, body := v23Get(t, st, true, path)
		return string(body)
	}
	before := check("no opening time")
	server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
	if check("open") != before {
		t.Error("the opening changed a board without failure records")
	}
}

// The stored text can come from anywhere, so every answer cleans it.
func TestStoredFailureReasonIsCleanedOnEveryAnswer(t *testing.T) {
	st := seedV23Store(t)
	m := failedMeta(t, st, v23OpenAI, "r-wet-lot", "model_failure")
	m.ID = "r-wet-lot/failed_20251231-230000_codex_x"
	m.Failure.Reason, m.Failure.ReceivedAt = "crashed at /srv/example/private/scene.js", v23Stamp
	putRun(t, st.Failures(), m, nil)
	local := failedMeta(t, st, v23OpenAI, "r-rain-window", "model_failure")
	local.Failure.Reason = m.Failure.Reason
	putRun(t, st, local, &runstore.EvalReport{RunID: local.ID, Task: local.Task, FailureReason: "scene is black"})
	for path, public := range map[string]bool{
		"/api/v1/runs?failures=1": true, "/api/v1/runs/" + m.ID: true,
		"/api/v1/runs": false, "/api/v1/runs/" + local.ID: false, "/api/v1/runs/" + local.ID + "?scoring=v2.3": false,
	} {
		code, body := v23Get(t, st, public, path)
		if code != http.StatusOK || strings.Contains(string(body), "/srv/example") || !strings.Contains(string(body), `"category":"model_failure"`) {
			t.Errorf("%s = %d: %s", path, code, body)
		}
	}
}

// Like a run, a record whose ID holds a private model route has a public ID, still of its own kind.
func TestFailureRecordHasAPublicID(t *testing.T) {
	st := seedV23Store(t)
	m := failedMeta(t, st, v23OpenAI, "r-wet-lot", "model_failure")
	m.ID, m.Failure.ReceivedAt = "r-wet-lot/failed_20251231-230000_codex_rack-weights", v23Stamp
	putRun(t, st.Failures(), m, nil)
	pub := runstore.PublicRunID(m)
	if strings.Contains(pub, "rack") || !runstore.IsFailureID(pub) {
		t.Errorf("public ID %s", pub)
	}
	if code, body := v23Get(t, st, true, "/api/v1/runs/"+pub); code != http.StatusOK || strings.Contains(string(body), "rack") {
		t.Errorf("%s = %d: %.300s", pub, code, body)
	}
}

// The run page shows the category in effect next to the stored one.
func TestRunPageShowsTheCategoryInEffect(t *testing.T) {
	st := seedV23Store(t)
	id := mustPostFailure(t, st, failedMeta(t, st, v23OpenAI, "r-wet-lot", "unclassified"))
	category := func(id string) any {
		t.Helper()
		_, body := v23Get(t, st, false, "/api/v1/runs/"+id+"?scoring=v2.3")
		var page struct {
			Score map[string]any `json:"score"`
		}
		if err := json.Unmarshal(body, &page); err != nil || page.Score == nil {
			t.Fatalf("%v: %.200s", err, body)
		}
		return page.Score["failure_category"]
	}
	if got := category(id); got != "unclassified" {
		t.Errorf("category %v before the correction", got)
	}
	writeCorrections(t, st, `{"run_id":"`+id+`","date":"2026-01-02","source":"x","reason":"y","failure":"model_failure"}`)
	if got := category(id); got != "model_failure" {
		t.Errorf("category %v after the correction", got)
	}
	unknown := failedMeta(t, st, v23OpenAI, "r-rain-window", "bad_luck")
	unknown.ID, unknown.Failure.ReceivedAt = "r-rain-window/failed_20251231-230000_codex_x", v23Stamp
	putRun(t, st.Failures(), unknown, nil)
	if got := category(unknown.ID); got != "unclassified" {
		t.Errorf("an unknown stored category reads as %v", got)
	}
	if got := category(v23RunID(v23OpenAI, "r-wet-lot")); got != nil {
		t.Errorf("a passing run has the failure category %v", got)
	}
}

func TestAttemptCountsFollowTheFilters(t *testing.T) {
	st := seedPanelStore(t)
	server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
	mustPostFailure(t, st, failedMeta(t, st, v23OpenAI, "last-call", "unclassified"))
	all, _ := attemptRow(t, st, v23OpenAI)
	sum := 0
	for _, tier := range []string{"anchored", "cinema"} {
		r, _ := attemptRowOf(t, st, v23OpenAI, false, "&scoring=v2.3&tier="+tier)
		sum += *r.Attempts
		has := r.scene("last-call").ID != ""
		if *r.Passed != len(r.SceneScores) || (*r.Unclassified == 1) != has || slices.Contains(r.Reasons, "unclassified_failure") != has {
			t.Errorf("tier %s: counts %v for %d scenes, reasons %v", tier, r.counts(), len(r.SceneScores), r.Reasons)
		}
	}
	if all.counts() != [4]int{5, 6, 0, 1} || sum != 6 {
		t.Errorf("counts %v, %d attempts over the tiers", all.counts(), sum)
	}
	if r, _ := attemptRowOf(t, st, v23OpenAI, false, "&scoring=v2.3&task=r-wet-lot"); r.counts() != [4]int{1, 1, 0, 0} {
		t.Errorf("one scene: counts %v", r.counts())
	}
}

// Uploading an attempt again answers with the record that is there.
func TestRepeatedFailureUploadIsOneRecord(t *testing.T) {
	st := seedV23Store(t)
	m := failedMeta(t, st, v23OpenAI, "r-wet-lot", "model_failure")
	ids := make([]string, 4)
	var wg sync.WaitGroup
	srv := server.New(server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok", ValidRunsOnly: true})
	defer srv.Close()
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw, _ := json.Marshal(m)
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			_ = mw.WriteField("meta", string(raw))
			_ = mw.Close()
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, submission(&body, mw))
			var out struct {
				RunID string `json:"run_id"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			ids[i] = out.RunID
		}()
	}
	wg.Wait()
	if slices.Sort(ids); ids[0] == "" || ids[0] != ids[3] {
		t.Errorf("one attempt has the records %v", ids)
	}
	m.StartedAt = m.StartedAt.Add(time.Second)
	if again := mustPostFailure(t, st, m); again == ids[0] {
		t.Error("another attempt was taken for the same one")
	}
	files, err := os.ReadDir(filepath.Join(st.Failures().RunsDir(), filepath.FromSlash(ids[0])))
	if err != nil || len(files) != 1 || files[0].Name() != "meta.json" {
		t.Errorf("the record holds %v (%v)", files, err)
	}
}

// Without its recipe a local setup is not exact, so its failure cannot pin. Then there is nothing
// to decide either.
func TestUnclassifiedFailureOfAnInexactSetupDecidesNothing(t *testing.T) {
	st := seedPanelStore(t)
	server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
	for _, scene := range canonicalV2Scenes {
		editMeta(t, st, v23RunID(v23Neutral, scene), func(m *runstore.RunMeta) { m.Recipe = nil })
	}
	mustPostFailure(t, st, failedMeta(t, st, v23Neutral, "r-wet-lot", "unclassified"))
	if r, _ := attemptRow(t, st, v23Neutral); r.counts() != [4]int{5, 6, 0, 1} || slices.Contains(r.Reasons, "unclassified_failure") {
		t.Errorf("counts %v, reasons %v", r.counts(), r.Reasons)
	}
}

// A failure that pins has settled the scene, so a later unclassified one leaves nothing to decide.
func TestUnclassifiedFailureAfterAPinnedOneDecidesNothing(t *testing.T) {
	st := seedPanelStore(t)
	server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
	mustPostFailure(t, st, failedMeta(t, st, v23OpenAI, "r-wet-lot", "model_failure"))
	later := failedMeta(t, st, v23OpenAI, "r-wet-lot", "unclassified")
	later.StartedAt = v23Stamp.Add(-time.Minute)
	mustPostFailure(t, st, later)
	if r, _ := attemptRow(t, st, v23OpenAI); r.counts() != [4]int{5, 7, 0, 1} || r.scene("r-wet-lot").Passed || slices.Contains(r.Reasons, "unclassified_failure") {
		t.Errorf("counts %v, reasons %v, scene %+v", r.counts(), r.Reasons, r.scene("r-wet-lot"))
	}
}

// A failure that pins its scene still says nothing about the energy of the suite it names.
func TestPinnedFailureStaysOutOfTheSuiteEnergy(t *testing.T) {
	st := seedPanelStore(t)
	server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
	total := 0.0
	for _, scene := range canonicalV2Scenes {
		editMeta(t, st, v23RunID(v23Neutral, scene), func(m *runstore.RunMeta) {
			m.Orchestration = &runstore.OrchestrationInfo{SuiteID: "suite-x"}
			m.Energy.SharedBatch = true
			total += m.Energy.EnergyWh
		})
	}
	for _, scene := range canonicalV2Scenes {
		editMeta(t, st, v23RunID(v23Neutral, scene), func(m *runstore.RunMeta) { m.Energy.SuiteEnergyWh = total })
	}
	efficiency := func() string {
		t.Helper()
		out := fmt.Sprint(v23DetailOf(t, st, v23RunID(v23Neutral, "last-call")).Score.Efficiency)
		for _, query := range []string{"suite=2.0", "suite=2.0&task=last-call"} {
			for _, row := range evidenceBoardOf(t, st, query).Rows {
				for _, sc := range row.Scenes {
					if row.Model == v23Neutral && sc.ID == "last-call" {
						out += fmt.Sprint(" ", sc.Efficiency)
					}
				}
			}
		}
		return out
	}
	before := efficiency()
	if strings.Contains(before, " 0") || len(strings.Fields(before)) != 3 {
		t.Fatalf("efficiency %s before the failure", before)
	}
	m := failedMeta(t, st, v23Neutral, "r-wet-lot", "model_failure")
	m.Energy.EnergyWh, m.Energy.SuiteEnergyWh = 1, 5
	mustPostFailure(t, st, m)
	if r, _ := attemptRow(t, st, v23Neutral); r.scene("r-wet-lot").Passed {
		t.Fatal("the failure did not pin")
	}
	if after := efficiency(); after != before {
		t.Errorf("efficiency of another scene %s, was %s", after, before)
	}
}

// The two suites share the names of the five scenes, but a Suite 1.0 run is no attempt at the
// Suite 2.0 scene.
func TestSuite1RunsAreNoFirstAttempts(t *testing.T) {
	for _, category := range []string{"model_failure", "unclassified"} {
		st := seedPanelStore(t)
		server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
		old := failedMeta(t, st, v23OpenAI, "r-wet-lot", "")
		old.Failure, old.SuiteVersion, old.StartedAt = nil, "1.0", v23Stamp.Add(-48*time.Hour)
		putRun(t, st, old, &runstore.EvalReport{RunID: old.ID, Task: old.Task, SuiteVersion: "1.0", Passed: true})
		mustPostFailure(t, st, failedMeta(t, st, v23OpenAI, "r-wet-lot", category))
		r, _ := attemptRow(t, st, v23OpenAI)
		pinned, held := !r.scene("r-wet-lot").Passed, slices.Contains(r.Reasons, "unclassified_failure")
		if r.Eligible || pinned != (category == "model_failure") || held == pinned {
			t.Errorf("%s: pinned %v, held back %v, eligible %v", category, pinned, held, r.Eligible)
		}
		if *r.Attempts != 6 {
			t.Errorf("%s: %d attempts", category, *r.Attempts)
		}
	}
}

// An empty recipe says nothing about the setup, so it does not make a local one exact.
func TestEmptyRecipeIsNoRecipe(t *testing.T) {
	st := seedPanelStore(t)
	server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
	for _, scene := range canonicalV2Scenes {
		editMeta(t, st, v23RunID(v23Neutral, scene), func(m *runstore.RunMeta) { m.Recipe = nil })
	}
	for scene, id := range map[string]string{"r-wet-lot": "", "last-call": " "} {
		m := failedMeta(t, st, v23Neutral, scene, "model_failure")
		m.Recipe = &runstore.RecipeInfo{ID: id}
		mustPostFailure(t, st, m)
		if r, _ := attemptRow(t, st, v23Neutral); !r.scene(scene).Passed {
			t.Errorf("a failure with the recipe ID %q pinned its scene", id)
		}
	}
}

// Only the same attempt has the same record: every field that names the setup must be equal.
func TestRepeatedFailureUploadIsTheSameAttempt(t *testing.T) {
	st := seedV23Store(t)
	first := failedMeta(t, st, v23OpenAI, "r-wet-lot", "model_failure")
	first.User, first.Hardware.GPU, first.Recipe = "alice", "gpu-a", &runstore.RecipeInfo{ID: "recipe-a", HardwareGPUs: "gpu-b"}
	id := mustPostFailure(t, st, first)

	again := first
	again.Failure = &runstore.FailureInfo{Category: "infrastructure", Reason: "changed"}
	if got := mustPostFailure(t, st, again); got != id {
		t.Errorf("the same attempt with another category is %s, was %s", got, id)
	}
	if b, err := st.Failures().Load(id); err != nil || b.Meta.Failure.Category != "model_failure" || b.Meta.Failure.Reason != "scene is black" {
		t.Errorf("the record changed: %+v (%v)", b.Meta.Failure, err)
	}

	seen := map[string]string{id: "the first attempt"}
	for name, edit := range map[string]func(*runstore.RunMeta){
		"user":       func(m *runstore.RunMeta) { m.User = "bob" },
		"harness":    func(m *runstore.RunMeta) { m.Harness = "opencode" },
		"model":      func(m *runstore.RunMeta) { m.Model = v23Claude },
		"effort":     func(m *runstore.RunMeta) { m.Effort = "low" },
		"no effort":  func(m *runstore.RunMeta) { m.Effort = "" },
		"recipe":     func(m *runstore.RunMeta) { m.Recipe = &runstore.RecipeInfo{ID: "recipe-b", HardwareGPUs: "gpu-b"} },
		"recipe GPU": func(m *runstore.RunMeta) { m.Recipe = &runstore.RecipeInfo{ID: "recipe-a", HardwareGPUs: "gpu-c"} },
		"hardware":   func(m *runstore.RunMeta) { m.Hardware.GPU = "gpu-c" },
		"scene":      func(m *runstore.RunMeta) { m.Task = "last-call" },
		"start":      func(m *runstore.RunMeta) { m.StartedAt = m.StartedAt.Add(time.Nanosecond) },
		"joined user": func(m *runstore.RunMeta) {
			m.User, m.Harness = "alice / codex", v23OpenAI
			m.Model, m.Effort = "high", ""
		},
		"joined harness": func(m *runstore.RunMeta) { m.Harness, m.Model, m.Effort = "codex / "+v23OpenAI, "high", "" },
	} {
		m := first
		edit(&m)
		got := mustPostFailure(t, st, m)
		if other, taken := seen[got]; taken {
			t.Errorf("another %s got the record of %s", name, other)
		}
		seen[got] = name
	}
}

// The answer to a repeated upload names the record by its public ID.
func TestRepeatedFailureUploadReturnsThePublicID(t *testing.T) {
	st := seedV23Store(t)
	m := failedMeta(t, st, v23OpenAI, "r-wet-lot", "model_failure")
	stored := m
	stored.ID = "r-wet-lot/failed_20251231-230000_codex_x"
	stored.PublicID, stored.Failure = "r-wet-lot/public-name", &runstore.FailureInfo{Category: "model_failure", Reason: "x", ReceivedAt: v23Stamp}
	putRun(t, st.Failures(), stored, nil)
	if got := mustPostFailure(t, st, m); got != stored.PublicID {
		t.Errorf("record %s, want %s", got, stored.PublicID)
	}
}

// The joined names of two setups can read the same. They are still two rows, so the failure of
// one does not reach the other.
func TestSetupsWithTheSameJoinedNameStayApart(t *testing.T) {
	for _, category := range []string{"model_failure", "unclassified"} {
		st := seedPanelStore(t)
		before, rows := attemptRow(t, st, v23OpenAI)
		server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
		m := failedMeta(t, st, v23OpenAI, "r-wet-lot", category)
		m.User, m.Harness, m.Model, m.Effort = m.User+" / "+m.Harness, m.Model, m.Effort, ""
		mustPostFailure(t, st, m)
		after, n := attemptRow(t, st, v23OpenAI)
		if category == "model_failure" {
			rows++ // the failure is the first attempt of its own setup
		}
		if n != rows || after.counts() != before.counts() || after.Score != before.Score || !after.Eligible {
			t.Errorf("%s: %d rows, want %d; counts %v, score %d (was %d), reasons %v", category, n, rows, after.counts(), after.Score, before.Score, after.Reasons)
		}
	}
}

// Every pair reads the same in v2.2 and is two setups. An ordinary setup keeps its v2.2 key.
func TestSetupKeyTellsSetupsApart(t *testing.T) {
	meta := func(user, harness, model, effort, recipe, recipeGPU, gpu string) runstore.RunMeta {
		m := runstore.RunMeta{SuiteVersion: "2.0", User: user, Harness: harness, Model: model, Effort: effort}
		m.Hardware.GPU = gpu
		if recipe+recipeGPU != "" {
			m.Recipe = &runstore.RecipeInfo{ID: recipe, HardwareGPUs: recipeGPU}
		}
		return m
	}
	for name, pair := range map[string][2]runstore.RunMeta{
		"user or harness":    {meta("a / b", "c", "m", "", "", "", ""), meta("a", "b / c", "m", "", "", "", "")},
		"edge of a name":     {meta("a /", "b", "m", "", "", "", ""), meta("a", "/ b", "m", "", "", "", "")},
		"harness or effort":  {meta("a", "b / m", "high", "", "", "", ""), meta("a", "b", "m", "high", "", "", "")},
		"effort or recipe":   {meta("a", "b", "m", "recipe:r", "", "", ""), meta("a", "b", "m", "", "r", "", "")},
		"effort or hardware": {meta("a", "b", "m", "hw:x", "", "", ""), meta("a", "b", "m", "", "", "", "x")},
		"recipe or hardware": {meta("a", "b", "m", "", "r / hw:x", "", ""), meta("a", "b", "m", "", "r", "", "x")},
		"one GPU or two":     {meta("a", "b", "m", "", "r", "x@y", ""), meta("a", "b", "m", "", "r", "x", "y")},
	} {
		if server.V22ConfigKey(pair[0]) != server.V22ConfigKey(pair[1]) {
			t.Errorf("%s: v2.2 tells them apart, so the pair tests nothing", name)
		}
		if server.SetupKey(pair[0]) == server.SetupKey(pair[1]) {
			t.Errorf("%s: both are %s", name, server.SetupKey(pair[0]))
		}
	}
	plain := meta("bench", "codex", "qwen/qwen4-35b", "high", "recipe-a", "2x GPU / 48 GB", "client gpu")
	if server.SetupKey(plain) != server.V22ConfigKey(plain) {
		t.Errorf("an ordinary setup has the key %s", server.SetupKey(plain))
	}
}

// uploadRun publishes a passing run and returns its ID.
func uploadRun(t *testing.T, st *runstore.Store, m runstore.RunMeta) string {
	t.Helper()
	m.Failure = nil
	raw, _ := json.Marshal(m)
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("meta", string(raw))
	_ = mw.WriteField("eval", `{"passed":true}`)
	_ = mw.Close()
	srv := server.New(server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok", ValidRunsOnly: true})
	defer srv.Close()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, submission(&body, mw))
	var out struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.RunID == "" {
		t.Fatalf("upload = %d: %s", rec.Code, rec.Body)
	}
	return out.RunID
}

// A failure record has an ID that no run gets, whatever the upload says about itself.
func TestUploadedRunNeverGetsAFailureID(t *testing.T) {
	st := seedV23Store(t)
	m := failedMeta(t, st, v23OpenAI, "r-wet-lot", "model_failure")
	id := mustPostFailure(t, st, m)
	if !regexp.MustCompile(`^r-wet-lot/failed_\d{8}-\d{6}_codex_gpt-6.3-astra$`).MatchString(id) {
		t.Errorf("failure record ID %s", id)
	}
	for _, harness := range []string{"failed", "failed-codex", "failed_codex", "codex"} {
		run := m
		run.ID, run.PublicID, run.Harness = id, id, harness
		if got := uploadRun(t, st, run); !regexp.MustCompile(`^r-wet-lot/\d{8}-\d{6}_`).MatchString(got) {
			t.Errorf("a run of harness %s has the ID %s", harness, got)
		}
	}
}

// addVotes gives a clip three verified votes as a fooling one, and three won arena matches.
func addVotes(t *testing.T, st *runstore.Store, clip string) {
	t.Helper()
	for i := range 3 {
		n := fmt.Sprintf("%s-%d", clip, i)
		if err := st.AppendRealityVote(runstore.RealityVote{
			ID: "r" + n, SuiteVersion: "2.0", Task: "r-wet-lot", ClipID: clip, Guess: "real", RealismTier: 5,
			WatchMs: 9000, VoterTier: runstore.VoterTierPublicPasskey, Voter: n, CreatedAt: v23Stamp.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.AppendVote(runstore.VoteRecord{
			ID: "a" + n, SuiteVersion: "2.0", Task: "r-wet-lot", RunA: clip, RunB: v23RunID(v23Neutral, "r-wet-lot"), Outcome: "A",
			VoterTier: runstore.VoterTierPublicPasskey, Voter: n, CreatedAt: v23Stamp.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}
}

type votedRow struct {
	Harness   string  `json:"harness"`
	Model     string  `json:"model"`
	Rating    float64 `json:"rating"`
	Votes     int     `json:"votes"`
	Reality   int     `json:"reality_votes"`
	Corrected []struct {
		ID          string            `json:"id"`
		Corrections []json.RawMessage `json:"corrections"`
	} `json:"scene_scores"`
}

func votedRows(t *testing.T, st *runstore.Store) map[string]votedRow {
	t.Helper()
	_, body := v23Get(t, st, false, "/api/v1/leaderboard?suite=2.0&scoring=v2.3")
	var board struct {
		Rows []votedRow `json:"rows"`
	}
	if err := json.Unmarshal(body, &board); err != nil {
		t.Fatal(err)
	}
	out := map[string]votedRow{}
	for _, r := range board.Rows {
		out[r.Harness+" "+r.Model] = r
	}
	return out
}

// A run whose harness is called failed-codex, uploaded in the same second as a failure of codex,
// keeps its votes, and the failure keeps its page.
func TestRunNamedLikeAFailureKeepsItsVotes(t *testing.T) {
	st := seedPanelStore(t)
	server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
	m := failedMeta(t, st, v23OpenAI, "r-wet-lot", "model_failure")
	id := mustPostFailure(t, st, m)
	run := m
	run.Failure, run.Harness = nil, "failed-codex"
	run.ID = "r-wet-lot/" + regexp.MustCompile(`\d{8}-\d{6}`).FindString(id) + "_failed-codex_gpt-6.3-astra"
	putRun(t, st, run, &runstore.EvalReport{RunID: run.ID, Task: run.Task, SuiteVersion: "2.0", Passed: true})
	addVotes(t, st, run.ID)
	writeCorrections(t, st, `{"run_id":"`+id+`","date":"2026-01-02","source":"x","reason":"y","failure":"leftover_files"}`)

	if _, body := v23Get(t, st, true, "/api/v1/runs/"+id); !strings.Contains(string(body), `"category":"model_failure"`) {
		t.Errorf("the page of the failure: %.300s", body)
	}
	rows := votedRows(t, st)
	failed, named := rows["codex "+v23OpenAI], rows["failed-codex "+v23OpenAI]
	if failed.Votes != 0 || failed.Reality != 0 || named.Votes != 3 || named.Reality != 3 || named.Rating <= failed.Rating {
		t.Errorf("the failure's row has %+v, the run's row %+v", failed, named)
	}
	for _, sc := range named.Corrected {
		if len(sc.Corrections) != 0 {
			t.Errorf("the correction of the failure is on the run: %+v", sc)
		}
	}
}

// Nobody can see a failure record's clip, so a vote that names one changes nothing.
func TestVotesForAFailureRecordDoNotCount(t *testing.T) {
	st := seedPanelStore(t)
	server.OpenSeasonAt(t, v23Stamp.Add(-2*time.Hour))
	id := mustPostFailure(t, st, failedMeta(t, st, v23OpenAI, "r-wet-lot", "model_failure"))
	before := votedRows(t, st)
	addVotes(t, st, id)
	if after := votedRows(t, st); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("rows %v, were %v", after, before)
	}
	_, body := v23Get(t, st, false, "/api/v1/runs/"+id+"?scoring=v2.3")
	var page struct {
		Score struct {
			Votes *int `json:"reality_votes"`
		} `json:"score"`
	}
	if err := json.Unmarshal(body, &page); err != nil || page.Score.Votes == nil || *page.Score.Votes != 0 {
		t.Errorf("run page (%v): %.300s", err, body)
	}
}

// Names that hold a path, a private host or credentials are refused on every way in, and the
// answer does not repeat them.
func TestPrivateModelNamesAreRefused(t *testing.T) {
	st := seedV23Store(t)
	base := failedMeta(t, st, v23Neutral, "r-wet-lot", "model_failure")
	runID := v23RunID(v23OpenAI, "r-wet-lot")
	metaFile := filepath.Join(st.RunsDir(), filepath.FromSlash(runID), "meta.json")
	stored, err := os.ReadFile(metaFile)
	if err != nil {
		t.Fatal(err)
	}
	count := func() int {
		n := 0
		_ = filepath.WalkDir(st.Root, func(_ string, d os.DirEntry, _ error) error {
			if d.Name() == "meta.json" {
				n++
			}
			return nil
		})
		return n
	}
	before := count()
	srv := server.New(server.Options{Store: st, AllowSubmit: true, SubmitToken: "tok"})
	defer srv.Close()
	send := func(method, path, contentType string, body []byte) (int, string) {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	requests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		srv.Handler().ServeHTTP(w, r)
	}))
	defer ts.Close()
	private := func(text string) bool {
		return slices.ContainsFunc([]string{"secret", "fd00", "2001:db8", "localhost"}, func(word string) bool { return strings.Contains(text, word) })
	}
	check := func(what, field, kind string, code int, answer string) {
		t.Helper()
		if code != http.StatusBadRequest || !strings.Contains(answer, field+" holds "+kind) || private(answer) {
			t.Errorf("%s, %s: %d %s", what, field, code, answer)
		}
	}
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	for bad, kind := range map[string]string{
		"/srv/alice-secret/qwen4.gguf": "a file path", `C:\Users\alice-secret\qwen4.gguf`: "a Windows path", "alice-secret.local:8000/qwen4": "a host",
		"http://user:alice-secret@box/qwen4": "a login", "https://huggingface.co/x/y?token=alice-secret": "a query",
		"qwen4:fd00::5": "a host", "qwen4:2001:db8::1": "a host", "vllm-fd00::5": "a host", "qwen4:localhost": "a host", "qwen4:alice-secret:8000": "a host", "qwen4:alice-secret:hunter-secret": "a host",
		"qwen4@refs/../../home/alice-secret/qwen4": "a login", "qwen4@refs/alice-secret.local/qwen4": "a login", "qwen4@alice-secret.local_4bit": "a login", "qwen4@4bit_alice-secret.ts.net": "a login",
		"/ data/alice-secret/qwen4": "a file path", "/ alice-secret/qwen4": "a file path", "C:alice-secret": "a Windows path", "local/C:alice-secret": "a Windows path",
	} {
		for field, edit := range map[string]func(*runstore.RunMeta){
			"model":               func(m *runstore.RunMeta) { m.Model = bad },
			"producing_route":     func(m *runstore.RunMeta) { m.ProducingRoute = bad },
			"recipe.model":        func(m *runstore.RunMeta) { m.Recipe = &runstore.RecipeInfo{ID: "x", Model: bad} },
			"recipe.weights_repo": func(m *runstore.RunMeta) { m.Recipe = &runstore.RecipeInfo{ID: "x", WeightsRepo: bad} },
		} {
			for _, failed := range []bool{false, true} {
				m := base
				if !failed {
					m.Failure = nil
				}
				edit(&m)
				raw, _ := json.Marshal(m)
				var body bytes.Buffer
				mw := multipart.NewWriter(&body)
				_ = mw.WriteField("meta", string(raw))
				if !failed {
					_ = mw.WriteField("eval", `{"passed":true}`)
				}
				_ = mw.Close()
				code, answer := send(http.MethodPost, "/api/v1/submissions", mw.FormDataContentType(), body.Bytes())
				check(fmt.Sprintf("submit, failed = %v", failed), field, kind, code, answer)
				bundle := runstore.RunBundle{Dir: "/home/alice-secret/runs/" + m.ID, Meta: m}
				if !failed {
					bundle.Eval = &runstore.EvalReport{Passed: true}
				}
				errs := []error{func() error { _, err := client.Submit(ts.URL, "tok", bundle); return err }()}
				if m.Recipe != nil && strings.HasPrefix(field, "recipe.") {
					errs = append(errs, client.AttachRecipe(ts.URL, "tok", runID, m.Recipe))
				}
				for _, err := range errs {
					if err == nil || !strings.Contains(err.Error(), field+" holds "+kind) || private(err.Error()) {
						t.Errorf("the client on %s %q: %v", field, bad, err)
					}
				}
			}
			if name, ok := strings.CutPrefix(field, "recipe."); ok {
				recipe, _ := json.Marshal(map[string]string{"id": "x", name: bad})
				for _, method := range []string{http.MethodPatch, http.MethodPut, http.MethodPost} {
					code, answer := send(method, "/api/v1/submissions/"+runID+"/recipe", "application/json", recipe)
					check(method+" recipe", field, kind, code, answer)
				}
			}
		}
	}
	if requests != 0 {
		t.Errorf("the client sent %d requests with refused names", requests)
	}
	for _, path := range []string{"/api/v1/runs", "/api/v1/runs/" + runID + "?scoring=v2.3", "/api/v1/leaderboard?suite=2.0&scoring=v2.3"} {
		if code, answer := send(http.MethodGet, path, "", nil); code != http.StatusOK || private(answer) {
			t.Errorf("%s = %d, or it shows a refused name", path, code)
		}
	}
	if private(logged.String()) {
		t.Errorf("the log repeats a refused name: %s", &logged)
	}
	if after, err := os.ReadFile(metaFile); err != nil || !bytes.Equal(after, stored) || count() != before {
		t.Errorf("a refused name changed the store: %d runs, were %d (%v)", count(), before, err)
	}

	// A run that is already stored with such a name still answers, and takes a good recipe.
	editMeta(t, st, runID, func(m *runstore.RunMeta) { m.Model = "/srv/alice-secret/qwen4" })
	if code, answer := send(http.MethodPatch, "/api/v1/submissions/"+runID+"/recipe", "application/json", []byte(`{"id":"x","model":"Qwen/Qwen4-35B","weights_repo":"https://huggingface.co/Qwen/Qwen4-35B"}`)); code != http.StatusOK {
		t.Errorf("a good recipe on an old run: %d %s", code, answer)
	}
}
