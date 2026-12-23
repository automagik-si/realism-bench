package cli

import (
	"context"
	"encoding/json"
	"io"
	"maps"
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

const verdictJSON = `{"overall": 72, "summary": "ok", "criteria": [{"id": "light", "score": 7, "notes": "ok"}]}`

// seedScoredRun opens a store at REALISM_BENCH_HOME with one passing Suite 2.0 run.
func seedScoredRun(t *testing.T) (*runstore.Store, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "home")
	t.Setenv("REALISM_BENCH_HOME", root)
	t.Setenv("LMARK_HOME", "")
	st, err := runstore.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	id, dir, err := st.NewRunDir("r-wet-lot", "custom", "qwen/qwen4-35b")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := st.SaveMeta(dir, runstore.RunMeta{ID: id, Task: "r-wet-lot", SuiteVersion: "2.0", User: "bench", Harness: "custom", Model: "qwen/qwen4-35b", StartedAt: start, EndedAt: start.Add(time.Hour), WallSeconds: 3600}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(dir, runstore.EvalReport{RunID: id, Task: "r-wet-lot", SuiteVersion: "2.0", Passed: true, AvgFPS: 60}); err != nil {
		t.Fatal(err)
	}
	return st, id
}

func writeVerdict(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "verdict.json")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func stdoutOf(t *testing.T, fn func() error) string {
	t.Helper()
	return captureOf(t, &os.Stdout, fn)
}

func captureOf(t *testing.T, stream **os.File, fn func() error) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := *stream
	*stream = w
	out := make(chan string, 1)
	go func() { b, _ := io.ReadAll(r); out <- string(b) }()
	ferr := fn()
	*stream = old
	_ = w.Close()
	if ferr != nil {
		t.Fatal(ferr)
	}
	return <-out
}

func TestJudgeReportImportAndSubmit(t *testing.T) {
	st, id := seedScoredRun(t)
	ctx := context.Background()
	report := writeVerdict(t, verdictJSON)
	for name, args := range map[string][]string{
		"no model":       {id, "--report", report},
		"no run":         {"--report", report, "--model", "gemini-4-neon"},
		"bad verdict":    {id, "--report", writeVerdict(t, `{"overall": 720}`), "--model", "gemini-4-neon"},
		"judging itself": {id, "--report", report, "--model", "qwen4-35b"},
		"blind alone":    {id, "--blind", "--headless"},
	} {
		if err := cmdJudge(ctx, args); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	stdoutOf(t, func() error {
		return cmdJudge(ctx, []string{id, "--report", report, "--model", "gemini-4-neon", "--effort", "medium", "--blind"})
	})
	b, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if b.Judge != nil || len(b.Judges) != 1 || !b.Judges[0].Blind || b.Judges[0].Overall != 72 || b.Judges[0].JudgeEffort != "medium" {
		t.Fatalf("stored: judge=%v judges=%+v", b.Judge, b.Judges)
	}

	// A submit also sends the panel reports; an old server that refuses them still gets the run.
	for _, old := range []bool{false, true} {
		cloud, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		h := server.New(server.Options{Store: cloud, AllowSubmit: true, SubmitToken: "tok", ValidRunsOnly: true}).Handler()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if old && strings.HasSuffix(r.URL.Path, "/judges") {
				http.Error(w, "POST required", http.StatusMethodNotAllowed)
				return
			}
			h.ServeHTTP(w, r)
		}))
		stdoutOf(t, func() error { return cmdSubmit([]string{id, "--cloud", ts.URL, "--token", "tok"}) })
		runs, _ := cloud.List("")
		want := 1
		if old {
			want = 0
		}
		if len(runs) != 1 || len(runs[0].Judges) != want {
			t.Fatalf("old=%v: published %+v", old, runs)
		}
		ts.Close()
	}
}

// A run judged only by the panel has no judge.json.
func TestSubmitPatchSendsPanelReports(t *testing.T) {
	st, id := seedScoredRun(t)
	if _, err := server.AddPanelReport(st, id, runstore.JudgeReport{JudgeModel: "gemini-4-neon", Overall: 72, Blind: true}); err != nil {
		t.Fatal(err)
	}
	var paths []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer ts.Close()
	stdoutOf(t, func() error { return cmdSubmit([]string{id, "--patch", "--cloud", ts.URL, "--token", "tok"}) })
	if want := "PATCH /api/v1/submissions/" + id + "/judges"; len(paths) != 1 || paths[0] != want {
		t.Errorf("requests %v, want only %s", paths, want)
	}
}

func TestSubmitWarnsAboutUnreadablePanelReports(t *testing.T) {
	st, id := seedScoredRun(t)
	b, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveJudge(b.Dir, runstore.JudgeReport{RunID: id, JudgeModel: "gemini-4-neon", Overall: 50}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.Dir, "judges.json"), []byte(`[{`), 0o644); err != nil {
		t.Fatal(err)
	}
	cloud, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(server.New(server.Options{Store: cloud, AllowSubmit: true, SubmitToken: "tok"}).Handler())
	defer ts.Close()
	for _, extra := range [][]string{nil, {"--patch", "--judge"}} {
		args := append([]string{id, "--cloud", ts.URL, "--token", "tok"}, extra...)
		if warned := captureOf(t, &os.Stderr, func() error { return cmdSubmit(args) }); !strings.Contains(warned, "judges.json") {
			t.Errorf("submit %v: no warning in %q", extra, warned)
		}
	}
}

func TestListCompareReadsBothVersions(t *testing.T) {
	st, id := seedScoredRun(t)
	b, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveJudge(b.Dir, runstore.JudgeReport{RunID: id, JudgeModel: "gemini-4-neon-medium", Overall: 80}); err != nil {
		t.Fatal(err)
	}
	table := stdoutOf(t, func() error { return cmdList([]string{"--compare"}) })
	if !strings.Contains(table, "qwen/qwen4-35b") || !strings.Contains(table, "v2.3") || !strings.Contains(table, "pending") {
		t.Fatalf("table:\n%s", table)
	}
	if !strings.Contains(table, "1 of 1 ") || strings.Contains(table, "not evaluated") {
		t.Fatalf("attempts:\n%s", table)
	}
	twin := b.Meta
	twin.ID += "-twin"
	twin.StartedAt = twin.StartedAt.Add(time.Hour)
	twinDir := filepath.Join(st.RunsDir(), filepath.FromSlash(twin.ID))
	if err := os.MkdirAll(twinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(twinDir, twin); err != nil {
		t.Fatal(err)
	}
	if table := stdoutOf(t, func() error { return cmdList([]string{"--compare"}) }); !strings.Contains(table, "1 of 2, 1 not evaluated yet") {
		t.Fatalf("attempts with one that is not evaluated:\n%s", table)
	}
	if err := os.RemoveAll(twinDir); err != nil {
		t.Fatal(err)
	}
	var both map[string]struct {
		ScoringVersion string `json:"scoring_version"`
		Rows           []struct {
			Score int `json:"score"`
		} `json:"rows"`
	}
	if err := json.Unmarshal([]byte(stdoutOf(t, func() error { return cmdList([]string{"--compare", "--json"}) })), &both); err != nil {
		t.Fatal(err)
	}
	v22, v23 := both["v2.2"], both["v2.3"]
	if v22.ScoringVersion != "v2.2" || v23.ScoringVersion != "v2.3" || len(v22.Rows) != 1 || len(v23.Rows) != 1 || v22.Rows[0].Score <= v23.Rows[0].Score {
		t.Fatalf("boards: %+v", both)
	}
	record := `{"run_id":"r-wet-lot/gone","date":"2026-01-02","source":"s","reason":"r","energy":"not_measured"}`
	if err := os.WriteFile(filepath.Join(st.Root, "corrections.jsonl"), []byte(record), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--compare"}, {"--compare", "--json"}, {"--compare", "--task", "last-call"}} {
		var out string
		warned := captureOf(t, &os.Stderr, func() error {
			out = stdoutOf(t, func() error { return cmdList(args) })
			return nil
		})
		if !strings.Contains(warned, "warning") || !strings.Contains(warned, "r-wet-lot/gone") || strings.Contains(out, "warning") {
			t.Errorf("%v: stderr %q, stdout %q", args, warned, out)
		}
	}
}

func TestSubmitFailureSendsNoEvidence(t *testing.T) {
	st, id := seedScoredRun(t)
	b, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmdSubmit([]string{id, "--failure", "model_failure", "--failure-reason", "x", "--cloud", "http://127.0.0.1:1"}); err == nil || !strings.Contains(err.Error(), "passed") {
		t.Errorf("a passing run as a failure: %v", err)
	}
	if err := st.SaveEval(b.Dir, runstore.EvalReport{RunID: id, Task: "r-wet-lot", FailureReason: "scene is black", VideoFile: "showcase.mp4", Screenshots: []string{"screenshots/a.png"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveJudge(b.Dir, runstore.JudgeReport{RunID: id, JudgeModel: "gemini-4-neon-medium", Overall: 50}); err != nil {
		t.Fatal(err)
	}
	cloud, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Store: cloud, AllowSubmit: true, SubmitToken: "tok", ValidRunsOnly: true})
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	args := func(extra ...string) []string {
		return append([]string{id, "--cloud", ts.URL, "--token", "tok"}, extra...)
	}
	if err := cmdSubmit(args()); err == nil {
		t.Error("a failed run was submitted without --failure")
	}
	recipe := filepath.Join(t.TempDir(), "recipe.json")
	if err := os.WriteFile(recipe, []byte(`{"id":"example","hardware_gpus":"1x-example-gpu"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	before := filesOf(t, b.Dir)
	if err := cmdSubmit([]string{id, "--failure", "model_failure", "--recipe", recipe, "--cloud", "http://127.0.0.1:1"}); err == nil {
		t.Error("an upload to a closed port worked")
	}
	if !maps.Equal(filesOf(t, b.Dir), before) {
		t.Error("a failed upload changed the local run")
	}
	stdoutOf(t, func() error { return cmdSubmit(args("--failure", "model_failure")) })
	if !maps.Equal(filesOf(t, b.Dir), before) {
		t.Error("the upload changed the local run")
	}
	records, err := (&runstore.Store{Root: filepath.Join(cloud.Root, "failures")}).List("")
	if err != nil || len(records) != 1 {
		t.Fatalf("%d failure records (%v)", len(records), err)
	}
	if f := records[0].Meta.Failure; f == nil || f.Category != "model_failure" || f.Reason != "scene is black" || records[0].Eval != nil || records[0].Judge != nil {
		t.Errorf("stored record %+v", records[0])
	}
	if runs, _ := cloud.List(""); len(runs) != 0 {
		t.Error("the failure is in the normal run list")
	}
}

// A blank evaluator reason is no reason. The operator hears of it before anything is sent.
func TestSubmitFailureNeedsAReason(t *testing.T) {
	st, id := seedScoredRun(t)
	b, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(b.Dir, runstore.EvalReport{RunID: id, Task: "r-wet-lot", FailureReason: " \n"}); err != nil {
		t.Fatal(err)
	}
	if err := cmdSubmit([]string{id, "--failure", "model_failure", "--cloud", "http://127.0.0.1:1"}); err == nil || !strings.Contains(err.Error(), "--failure-reason") {
		t.Errorf("a blank reason: %v", err)
	}
}

// filesOf returns the content of every file below dir.
func filesOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		out[path] = string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
