package server_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/server"
)

func writeCorrections(t *testing.T, st *runstore.Store, lines ...string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(st.Root, "corrections.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

const usageCorrection = `{"run_id":"` + "r-rain-window/20260101-000000_codex_gpt-6.3-astra" + `","date":"2026-01-02","source":"session logs","reason":"subagents were not counted","usage":{"input_tokens":5000,"output_tokens":9000,"total_tokens":14000,"cost_usd":45,"cost_source":"pricing_table"}}`

// editMeta rewrites one stored run's metadata.
func editMeta(t *testing.T, st *runstore.Store, id string, edit func(*runstore.RunMeta)) {
	t.Helper()
	b, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	edit(&b.Meta)
	if err := st.SaveMeta(b.Dir, b.Meta); err != nil {
		t.Fatal(err)
	}
}

type v23Detail struct {
	Meta  runstore.RunMeta `json:"meta"`
	Score struct {
		Total        int                 `json:"total"`
		Gate         int                 `json:"gate"`
		Efficiency   int                 `json:"efficiency"`
		CostBasis    string              `json:"cost_basis"`
		CostUSD      *float64            `json:"cost_effective_usd"`
		EnergyStatus string              `json:"energy_status"`
		Usage        *runstore.UsageInfo `json:"usage"`
		Corrections  []struct {
			Date, Source, Reason string
			Fields               []string
		} `json:"corrections"`
	} `json:"score"`
	Unmatched []string `json:"corrections_unmatched"`
}

func v23DetailOf(t *testing.T, st *runstore.Store, id string) v23Detail {
	t.Helper()
	code, body := v23Get(t, st, false, "/api/v1/runs/"+id+"?scoring=v2.3")
	if code != http.StatusOK {
		t.Fatalf("%s = %d: %s", id, code, body)
	}
	var d v23Detail
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestV23EnergyRuleBySource(t *testing.T) {
	st := seedV23Store(t)
	id := v23RunID(v23Neutral, "r-wet-lot")
	for _, tc := range []struct {
		source   string
		hardware bool
		status   string
	}{
		{"power-cmd", false, "measured"}, {"manual", true, "estimated"},
		{"nvidia-smi", true, "measured"}, {"nvidia-smi", false, "not_measured"},
		{"hwmon", true, "not_measured"}, {"rapl", true, "not_measured"}, {"", true, "not_measured"}, {"something-new", true, "not_measured"},
	} {
		editMeta(t, st, id, func(m *runstore.RunMeta) {
			m.Energy = &runstore.EnergyInfo{EnergyWh: 100, Source: tc.source, KWhRateUSD: 0.2, ElectricityUSD: 0.02}
			m.Usage.CostUSD, m.Usage.CostSource = 0.02, "electricity"
			m.Recipe.HardwareGPUs = ""
			if tc.hardware {
				m.Recipe.HardwareGPUs = "1x-example-gpu"
			}
		})
		d := v23DetailOf(t, st, id)
		measured, basis := tc.status == "measured", "missing"
		if measured {
			basis = "electricity"
		}
		if d.Score.EnergyStatus != tc.status || d.Score.CostBasis != basis || (d.Score.Efficiency > 0) != measured || (d.Score.CostUSD != nil) != measured {
			t.Errorf("%q hardware=%v: %+v, want %s", tc.source, tc.hardware, d.Score, tc.status)
		}
		if d.Meta.Energy == nil || d.Meta.Energy.EnergyWh != 100 || d.Score.Gate == 0 {
			t.Errorf("%q: the original reading and the other axes must stay: %+v", tc.source, d.Meta.Energy)
		}
	}
	editMeta(t, st, id, func(m *runstore.RunMeta) { m.Energy = nil })
	if d := v23DetailOf(t, st, id); d.Score.EnergyStatus != "none" {
		t.Errorf("no reading: %+v", d.Score)
	}
}

func TestV23RejectedReadingTouchesOnlyElectricity(t *testing.T) {
	st := seedV23Store(t)
	id := v23RunID(v23Neutral, "r-wet-lot")
	for source, want := range map[string]string{"pricing_table": "billed", "hybrid": "partial", "electricity": "missing"} {
		editMeta(t, st, id, func(m *runstore.RunMeta) {
			m.Energy = &runstore.EnergyInfo{EnergyWh: 100, Source: "hwmon"}
			m.Usage.CostUSD, m.Usage.CostSource = 0.5, source
		})
		if d := v23DetailOf(t, st, id); d.Score.CostBasis != want || (d.Score.Efficiency > 0) != (want == "billed") {
			t.Errorf("%s cost: %+v, want basis %s", source, d.Score, want)
		}
	}
}

// A hybrid cost rests partly on energy, also when the reading itself was never stored.
func TestV23WithdrawnEnergyWithoutReadingDowngradesHybrid(t *testing.T) {
	st := seedV23Store(t)
	id := v23RunID(v23Neutral, "r-wet-lot")
	editMeta(t, st, id, func(m *runstore.RunMeta) {
		m.Energy = nil
		m.Usage.CostUSD, m.Usage.CostSource = 1.5, "hybrid"
	})
	if d := v23DetailOf(t, st, id); d.Score.CostBasis != "hybrid" || d.Score.Efficiency == 0 {
		t.Fatalf("before the correction: %+v", d.Score)
	}
	writeCorrections(t, st, `{"run_id":"`+id+`","date":"2026-01-03","source":"s","reason":"r","energy":"not_measured"}`)
	if d := v23DetailOf(t, st, id); d.Score.CostBasis != "partial" || d.Score.Efficiency != 0 || d.Score.EnergyStatus != "none" {
		t.Errorf("withdrawn: %+v", d.Score)
	}
}

// Correcting the tokens of a local run must not cost it its measured electricity.
func TestV23UsageCorrectionKeepsLocalRunLocal(t *testing.T) {
	st := seedV23Store(t)
	id := v23RunID(v23Neutral, "r-wet-lot")
	editMeta(t, st, id, func(m *runstore.RunMeta) { m.IsLocal, m.EndpointLocality, m.Usage.IsLocal = false, "", true })
	want := v23DetailOf(t, st, id).Score.Efficiency
	writeCorrections(t, st, `{"run_id":"`+id+`","date":"2026-01-02","source":"s","reason":"r","usage":{"total_tokens":9}}`)
	if d := v23DetailOf(t, st, id); want == 0 || d.Score.Efficiency != want || d.Score.Usage.TotalTokens != 9 {
		t.Fatalf("efficiency %d, want %d (%+v)", d.Score.Efficiency, want, d.Score)
	}
}

// seedSuite puts the runs of one setup in a suite whose own meter disagrees with them.
func seedSuite(t *testing.T, st *runstore.Store, source string) {
	t.Helper()
	for _, scene := range canonicalV2Scenes {
		editMeta(t, st, v23RunID(v23Neutral, scene), func(m *runstore.RunMeta) {
			m.Orchestration = &runstore.OrchestrationInfo{SuiteID: "suite-x"}
		})
	}
	dir := filepath.Join(st.SuitesDir(), "suite-x")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(runstore.SuiteBatchRecord{SuiteID: "suite-x", SuiteVersion: "2.0", TotalEnergyWh: 9999, EnergySource: source})
	if err := os.WriteFile(filepath.Join(dir, "suite.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

type evidenceBoard struct {
	Rows []struct {
		Model           string  `json:"model"`
		AttemptedEnergy float64 `json:"total_attempted_energy_wh"`
		Scenes          []struct {
			ID          string `json:"id"`
			Passed      bool   `json:"passed"`
			Efficiency  int    `json:"score_efficiency"`
			Corrections []struct {
				Source, Reason string
				Fields         []string
			} `json:"corrections"`
		} `json:"scene_scores"`
	} `json:"rows"`
	Unmatched []string `json:"corrections_unmatched"`
}

func evidenceBoardOf(t *testing.T, st *runstore.Store, query string) evidenceBoard {
	t.Helper()
	code, body := v23Get(t, st, false, "/api/v1/leaderboard?scoring=v2.3&"+query)
	var board evidenceBoard
	if err := json.Unmarshal(body, &board); err != nil || code != http.StatusOK {
		t.Fatalf("board %s = %d: %v %.200s", query, code, err, body)
	}
	return board
}

// checkSuiteTotal checks on the board, the board of one scene and the run page whether the suite
// total counts. When it does, it contradicts the runs' own readings and takes their points.
func checkSuiteTotal(t *testing.T, st *runstore.Store, what string, counts bool) {
	t.Helper()
	got := map[string]int{"run page": v23DetailOf(t, st, v23RunID(v23Neutral, "r-wet-lot")).Score.Efficiency}
	for _, query := range []string{"suite=2.0", "suite=2.0&task=r-wet-lot"} {
		for _, row := range evidenceBoardOf(t, st, query).Rows {
			for _, sc := range row.Scenes {
				if row.Model == v23Neutral && sc.ID == "r-wet-lot" && sc.Passed {
					got[query] = sc.Efficiency
				}
			}
		}
	}
	if len(got) != 3 {
		t.Fatalf("%s: scene missing: %v", what, got)
	}
	for where, efficiency := range got {
		if (efficiency == 0) != counts {
			t.Errorf("%s: efficiency %d on %s, want the suite total to count: %v", what, efficiency, where, counts)
		}
	}
}

// A suite total from the wrong sensor must not reject, or stand in for, a good run reading.
func TestV23SuiteTotalFollowsTheSensorRule(t *testing.T) {
	for source, counts := range map[string]bool{"hwmon": false, "manual": false, "power-cmd": true, "nvidia-smi": true} {
		st := seedV23Store(t)
		seedSuite(t, st, source)
		checkSuiteTotal(t, st, source, counts)
	}
}

// One run without named hardware is enough to reject an nvidia-smi suite total, whichever it is.
func TestV23SuiteTotalNeedsEveryRun(t *testing.T) {
	for _, scene := range canonicalV2Scenes {
		st := seedV23Store(t)
		seedSuite(t, st, "nvidia-smi")
		editMeta(t, st, v23RunID(v23Neutral, scene), func(m *runstore.RunMeta) { m.Recipe.HardwareGPUs = "" })
		checkSuiteTotal(t, st, scene+" without hardware", false)
	}
}

// A withdrawn reading takes the total of its suite with it.
func TestV23WithdrawnSuiteEnergyIsGone(t *testing.T) {
	st := seedV23Store(t)
	seedSuite(t, st, "power-cmd")
	withdraw := func(scene string) string {
		return `{"run_id":"` + v23RunID(v23Neutral, scene) + `","date":"2026-01-03","source":"s","reason":"r","energy":"not_measured"}`
	}
	writeCorrections(t, st, withdraw("last-call"))
	checkSuiteTotal(t, st, "another run withdrawn", false)
	var lines []string
	for _, scene := range canonicalV2Scenes {
		lines = append(lines, withdraw(scene))
	}
	writeCorrections(t, st, lines...)
	for _, row := range evidenceBoardOf(t, st, "suite=2.0").Rows {
		if row.Model == v23Neutral && row.AttemptedEnergy != 0 {
			t.Errorf("withdrawn energy is still counted: %v Wh", row.AttemptedEnergy)
		}
	}
}

func TestV23Corrections(t *testing.T) {
	st := seedV23Store(t)
	id, other := v23RunID(v23OpenAI, "r-rain-window"), v23RunID(v23Neutral, "r-wet-lot")
	editMeta(t, st, other, func(m *runstore.RunMeta) { m.PublicID = "r-wet-lot/public-name" })
	before := v23DetailOf(t, st, id)
	writeCorrections(t, st, usageCorrection, "",
		`{"run_id":"r-wet-lot/public-name","date":"2026-01-04","source":"meter check","reason":"the meter covered two machines","energy":"not_measured"}`,
		`{"run_id":"`+other+`","date":"2026-01-03","source":"session logs","reason":"recount","usage":{"total_tokens":9}}`)
	d := v23DetailOf(t, st, id)
	if d.Score.CostUSD == nil || math.Abs(*d.Score.CostUSD-45) > 1e-9 || d.Score.Efficiency >= before.Score.Efficiency || d.Score.Usage == nil || d.Score.Usage.TotalTokens != 14000 {
		t.Fatalf("corrected score: %+v", d.Score)
	}
	if got := fmt.Sprint(d.Score.Corrections); got != "[{2026-01-02 session logs subagents were not counted [usage]}]" {
		t.Fatalf("applied records: %s", got)
	}
	if d.Meta.Usage.TotalTokens != 3000 || d.Meta.Usage.CostUSD != 1.5 {
		t.Fatalf("original usage was replaced: %+v", d.Meta.Usage)
	}
	d = v23DetailOf(t, st, other)
	if d.Score.EnergyStatus != "not_measured" || d.Score.Efficiency != 0 || d.Score.Usage.TotalTokens != 9 || len(d.Unmatched) != 0 {
		t.Fatalf("withdrawn reading: %+v %v", d.Score, d.Unmatched)
	}
	if got := fmt.Sprint(d.Score.Corrections); got != "[{2026-01-04 meter check the meter covered two machines [energy]} {2026-01-03 session logs recount [usage]}]" {
		t.Fatalf("applied records, in file order: %s", got)
	}
	marked := map[string]string{}
	for _, row := range evidenceBoardOf(t, st, "suite=2.0").Rows {
		for _, sc := range row.Scenes {
			if len(sc.Corrections) > 0 {
				marked[row.Model+" "+sc.ID] = fmt.Sprint(sc.Corrections)
			}
		}
	}
	if len(marked) != 2 || marked[v23OpenAI+" r-rain-window"] != "[{session logs subagents were not counted [usage]}]" {
		t.Fatalf("corrected scenes on the board: %v", marked)
	}
	_, rows := v23BoardOf(t, st)
	for _, sc := range rows[v23OpenAI].SceneScores {
		if want := v23DetailOf(t, st, id).Score.Total; sc.ID == "r-rain-window" && sc.Score != want {
			t.Fatalf("board %d, detail %d", sc.Score, want)
		}
	}
}

// v2.3 reads the whole store for every board, but a board of one scene still shows only its runs.
func TestV23TaskFilterKeepsOtherScenesOut(t *testing.T) {
	st := seedV23Store(t)
	total := func(query string) int {
		_, body := v23Get(t, st, false, "/api/v1/leaderboard?suite=2.0&"+query)
		var board struct {
			Runs int `json:"total_runs"`
		}
		if err := json.Unmarshal(body, &board); err != nil {
			t.Fatal(err)
		}
		return board.Runs
	}
	all, one, want := total("scoring=v2.3"), total("scoring=v2.3&task=last-call"), total("scoring=v2.2&task=last-call")
	if one != want || one == 0 || one >= all {
		t.Errorf("%d runs of last-call and %d in all, want %d as in v2.2", one, all, want)
	}
}

// A run whose stored ID names a private host is known to the public under a hashed one.
func TestV23CorrectionByHashedPublicID(t *testing.T) {
	st := seedV23Store(t)
	b, err := st.Load(v23RunID(v23Neutral, "r-wet-lot"))
	if err != nil {
		t.Fatal(err)
	}
	b.Meta.ID = "r-wet-lot/20260101-000000_custom_private-host-qwen4"
	public := runstore.PublicRunID(b.Meta)
	if public == b.Meta.ID || b.Meta.PublicID != "" {
		t.Fatalf("%s has no hashed public ID", b.Meta.ID)
	}
	dir := filepath.Join(st.RunsDir(), filepath.FromSlash(b.Meta.ID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	b.Eval.RunID = b.Meta.ID
	if err := errors.Join(st.SaveMeta(dir, b.Meta), st.SaveEval(dir, *b.Eval)); err != nil {
		t.Fatal(err)
	}
	both := func(id string) string {
		return `{"run_id":"` + id + `","date":"2026-01-03","source":"s","reason":"r","usage":{"total_tokens":9},"energy":"not_measured"}`
	}
	writeCorrections(t, st, both(public))
	d := v23DetailOf(t, st, public)
	if len(d.Score.Corrections) != 1 || fmt.Sprint(d.Score.Corrections[0].Fields) != "[usage energy]" || len(d.Unmatched) != 0 ||
		d.Score.Usage.TotalTokens != 9 || d.Score.EnergyStatus != "not_measured" {
		t.Errorf("one record for both fields: %+v, unmatched %v", d.Score, d.Unmatched)
	}
	writeCorrections(t, st, both(public), both(b.Meta.ID))
	code, body := v23Get(t, st, false, "/api/v1/runs/"+public+"?scoring=v2.3")
	if code != http.StatusInternalServerError || !strings.Contains(string(body), "line 2: line 1 already") || strings.Contains(string(body), "private-host") {
		t.Errorf("two records for one run = %d: %s", code, body)
	}
}

// seedSuite1Run adds a run of the frozen suite, which v2.3 never corrects.
func seedSuite1Run(t *testing.T, st *runstore.Store) string {
	t.Helper()
	id := "blackjack/20260101-000000_codex_gpt-6.3-astra"
	dir := filepath.Join(st.RunsDir(), filepath.FromSlash(id))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(dir, runstore.RunMeta{ID: id, PublicID: "blackjack/public-name", Task: "blackjack", SuiteVersion: "1.0", Harness: "codex", Model: v23OpenAI, StartedAt: v23Stamp}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(dir, runstore.EvalReport{RunID: id, Task: "blackjack", SuiteVersion: "1.0", Passed: true}); err != nil {
		t.Fatal(err)
	}
	return id
}

// A record that corrects nothing is reported on every v2.3 answer of Suite 2.0, and on no other.
func TestV23UnmatchedCorrectionsAreAlwaysReported(t *testing.T) {
	st := seedV23Store(t)
	suite1 := seedSuite1Run(t, st)
	writeCorrections(t, st, usageCorrection,
		`{"run_id":"r-wet-lot/gone","date":"2026-01-03","source":"x","reason":"y","energy":"not_measured"}`,
		`{"run_id":"r-wet-lot/gone","date":"2026-01-03","source":"x","reason":"y","usage":{"total_tokens":9}}`,
		`{"run_id":"`+suite1+`","date":"2026-01-03","source":"x","reason":"y","usage":{"total_tokens":9}}`)
	for _, path := range []string{
		"/api/v1/leaderboard?suite=2.0", "/api/v1/leaderboard?suite=2.0&task=last-call", "/api/v1/leaderboard?suite=all",
		"/api/v1/runs/" + v23RunID(v23Neutral, "last-call") + "?",
	} {
		for version, want := range map[string]string{"v2.3": "[r-wet-lot/gone blackjack/public-name]", "v2.2": "[]"} {
			code, body := v23Get(t, st, false, path+"&scoring="+version)
			var got struct {
				Unmatched []string `json:"corrections_unmatched"`
			}
			if err := json.Unmarshal(body, &got); err != nil || code != http.StatusOK || fmt.Sprint(got.Unmatched) != want {
				t.Errorf("%s of %s = %d %v, want %s (%v)", version, path, code, got.Unmatched, want, err)
			}
		}
	}
}

// Suite 1.0 answers as before v2.3, whatever state the files are in that only v2.3 reads. A
// combined answer has Suite 2.0 scores, so a file that cannot be used fails all of it.
func TestSuite1NeverReadsTheV23Files(t *testing.T) {
	logged := captureLog(t)
	for name, tc := range map[string]struct {
		change func(st *runstore.Store) error
		code   int // of an answer with Suite 2.0 scores
	}{
		"unmatched correction": {func(st *runstore.Store) error {
			writeCorrections(t, st, `{"run_id":"r-wet-lot/gone","date":"2026-01-03","source":"x","reason":"y","energy":"not_measured"}`)
			return nil
		}, http.StatusOK},
		"broken corrections": {func(st *runstore.Store) error {
			writeCorrections(t, st, "{")
			return nil
		}, http.StatusInternalServerError},
		"unreadable corrections": {func(st *runstore.Store) error {
			return os.Mkdir(filepath.Join(st.Root, "corrections.jsonl"), 0o755)
		}, http.StatusInternalServerError},
		"unreadable failures": {func(st *runstore.Store) error {
			runs := st.Failures().RunsDir()
			if err := os.MkdirAll(filepath.Dir(runs), 0o755); err != nil {
				return err
			}
			return os.WriteFile(runs, nil, 0o644)
		}, http.StatusInternalServerError},
	} {
		st := seedV23Store(t)
		const cutoff = "?vote_cutoff=2026-02-01T00:00:00Z"
		suite1 := []string{"/api/v1/leaderboard" + cutoff + "&suite=1.0", "/api/v1/runs/" + seedSuite1Run(t, st) + cutoff}
		before := map[string]string{}
		for _, path := range suite1 {
			_, body := v23Get(t, st, true, path+"&scoring=v2.2")
			before[path] = string(body)
		}
		if err := tc.change(st); err != nil {
			t.Fatal(err)
		}
		for _, path := range suite1 {
			for _, version := range []string{"", "&scoring=v2.2", "&scoring=v2.3"} {
				if code, body := v23Get(t, st, true, path+version); code != http.StatusOK || string(body) != before[path] {
					t.Errorf("%s: %s = %d %.300s, want %.300s", name, path+version, code, body, before[path])
				}
			}
			if code, _ := v23Get(t, st, true, path+"&scoring=v9"); code != http.StatusBadRequest {
				t.Errorf("%s: %s of an unknown version = %d", name, path, code)
			}
		}
		if lines := logged.take(); lines != nil {
			t.Errorf("%s: Suite 1.0 logged %q", name, lines)
		}
		for _, path := range []string{"/api/v1/leaderboard" + cutoff, "/api/v1/leaderboard" + cutoff + "&suite=all", "/api/v1/leaderboard" + cutoff + "&suite=2.0", "/api/v1/runs/" + v23RunID(v23Neutral, "r-wet-lot") + cutoff} {
			code, body := v23Get(t, st, true, path)
			if code != tc.code || strings.Contains(string(body), "corrections_unmatched") != (code == http.StatusOK) || strings.Contains(string(body), `"rows"`) && code != http.StatusOK {
				t.Errorf("%s: %s = %d %.300s, want %d", name, path, code, body, tc.code)
			}
		}
		logged.take()
	}
}

// The line at the start of the public server says whether v2.3 has its records, without a path.
func TestServeLogsItsScoringRecords(t *testing.T) {
	logged := captureLog(t)
	st := seedPanelStore(t)
	srv := server.New(server.Options{Store: st, ValidRunsOnly: true})
	defer srv.Close()
	expect := func(want string) {
		t.Helper()
		srv.LogStoreRecords()
		if lines := logged.take(); len(lines) != 1 || !strings.HasSuffix(lines[0], want) || strings.Contains(lines[0], st.Root) {
			t.Errorf("logged %q, want one line that ends with %q", lines, want)
		}
	}
	expect("scoring records: corrections.jsonl is missing, so v2.3 corrects nothing; failure records: 0")
	id := mustPostFailure(t, st, failedMeta(t, st, v23OpenAI, "r-wet-lot", "unclassified"))
	logged.take()
	writeCorrections(t, st, usageCorrection, "",
		`{"run_id":"`+id+`","date":"2026-01-02","source":"x","reason":"y","failure":"model_failure"}`,
		`{"run_id":"r-wet-lot/gone","date":"2026-01-03","source":"x","reason":"y","energy":"not_measured"}`)
	expect("scoring records: correction records: 3 (targets not found: 1); failure records: 1")
	writeCorrections(t, st, "{")
	expect(`scoring records: "corrections.jsonl line 1: unexpected EOF"; failure records: 1`)
	file := filepath.Join(st.Root, "corrections.jsonl")
	if err := errors.Join(os.Remove(file), os.Mkdir(file, 0o755), os.RemoveAll(st.Failures().RunsDir()), os.WriteFile(st.Failures().RunsDir(), nil, 0o644)); err != nil {
		t.Fatal(err)
	}
	expect(`scoring records: "could not read corrections.jsonl"; could not read the failure records`)
	if err := errors.Join(os.RemoveAll(st.RunsDir()), os.WriteFile(st.RunsDir(), nil, 0o644)); err != nil {
		t.Fatal(err)
	}
	expect("scoring records: could not read the run store")
}

func TestV23InvalidCorrectionIsAnError(t *testing.T) {
	st := seedV23Store(t)
	record := func(rest string) string {
		return `{"run_id":"a/b","date":"2026-01-02","source":"s","reason":"r",` + rest + `}`
	}
	usage := func(rest string) string { return record(`"usage":{"total_tokens":5,` + rest + `}`) }
	again := strings.Replace(usageCorrection, `"cost_usd":45`, `"cost_usd":1`, 1)
	public := strings.Replace(again, v23RunID(v23OpenAI, "r-rain-window"), "r-rain-window/public-name", 1)
	editMeta(t, st, v23RunID(v23OpenAI, "r-rain-window"), func(m *runstore.RunMeta) { m.PublicID = "r-rain-window/public-name" })
	for name, tc := range map[string]struct{ line, want string }{
		"not JSON":                {`{"run_id":`, "unexpected EOF"},
		"no source":               {`{"run_id":"a/b","date":"2026-01-02","reason":"r","energy":"not_measured"}`, "required"},
		"blank source":            {strings.Replace(record(`"energy":"not_measured"`), `"s"`, `"  "`, 1), "required"},
		"blank reason":            {strings.Replace(record(`"energy":"not_measured"`), `"r"`, `"\t"`, 1), "required"},
		"blank run":               {strings.Replace(record(`"energy":"not_measured"`), `"a/b"`, `" "`, 1), "required"},
		"bad date":                {strings.Replace(record(`"energy":"not_measured"`), "2026-01-02", "yesterday", 1), "date"},
		"no correction":           {`{"run_id":"a/b","date":"2026-01-02","source":"s","reason":"r"}`, "nothing to correct"},
		"unknown field":           {record(`"usage":{"total_tokens":5},"enrgy":"not_measured"`), "enrgy"},
		"unknown usage field":     {usage(`"cost":5`), "cost"},
		"unknown energy":          {record(`"energy":"5"`), "energy"},
		"negative cost":           {usage(`"cost_usd":-1,"cost_source":"manual"`), "negative"},
		"empty usage":             {record(`"usage":{}`), "total_tokens"},
		"unknown cost source":     {usage(`"cost_usd":1,"cost_source":"prcing_table"`), "prcing_table"},
		"unknown cost coverage":   {usage(`"cost_usd":1,"cost_source":"manual","cost_coverage":"full"`), "full"},
		"cost without source":     {usage(`"cost_usd":1`), "cost_source"},
		"source without cost":     {usage(`"cost_source":"pricing_table"`), "cost_source"},
		"coverage without cost":   {usage(`"cost_coverage":"partial"`), "cost_coverage"},
		"repeated key":            {record(`"energy":"not_measured","reason":"other"`), `"reason"`},
		"repeated usage key":      {usage(`"cost_usd":1,"cost_usd":9.9,"cost_source":"manual"`), `"cost_usd"`},
		"key in other case":       {usage(`"cost_usd":1,"Cost_USD":9.9,"cost_source":"manual"`), `"Cost_USD"`},
		"repeated model":          {usage(`"models_served":{"gpt-6.3-astra":2,"gpt-6.3-astra":3}`), `"gpt-6.3-astra"`},
		"negative model tokens":   {usage(`"models_served":{"gpt-6.3-astra":-5}`), "models_served"},
		"two records on one line": {record(`"energy":"not_measured"`) + record(`"energy":"not_measured"`), "one JSON object"},
		"second correction":       {again, "line 1"},
		"second one by public ID": {public, "line 1"},
		"second one, two fields":  {strings.Replace(again, `"usage"`, `"energy":"not_measured","usage"`, 1), "line 1"},
	} {
		writeCorrections(t, st, usageCorrection, "", tc.line) // the empty line counts
		for _, path := range []string{
			"/api/v1/leaderboard?scoring=v2.3", "/api/v1/leaderboard?task=last-call&scoring=v2.3",
			"/api/v1/runs/" + v23RunID(v23Neutral, "r-wet-lot") + "?scoring=v2.3",
		} {
			code, raw := v23Get(t, st, false, path)
			var body struct{ Error string }
			_ = json.Unmarshal(raw, &body)
			if code != http.StatusInternalServerError || !strings.Contains(body.Error, "line 3") || !strings.Contains(body.Error, tc.want) {
				t.Errorf("%s: %s = %d %q, want line 3 and %q", name, path, code, body.Error, tc.want)
			}
		}
		if code, _ := v23Get(t, st, false, "/api/v1/leaderboard?scoring=v2.2"); code != http.StatusOK {
			t.Errorf("%s: v2.2 read the corrections file", name)
		}
	}
}

// A corrections file that cannot be used is a server error on every v2.3 answer of Suite 2.0, without a path.
func TestUnusableCorrectionsAreAServerError(t *testing.T) {
	logged := captureLog(t)
	for name, tc := range map[string]struct {
		cause     string
		breakFile func(file string) error
	}{
		"unreadable": {"is a directory", func(file string) error { return os.Mkdir(file, 0o755) }},
		"invalid":    {"line 1", func(file string) error { return os.WriteFile(file, []byte("{}\n"), 0o644) }},
	} {
		st := seedV23Store(t)
		if err := tc.breakFile(filepath.Join(st.Root, "corrections.jsonl")); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/api/v1/leaderboard?suite=2.0&scoring=", "/api/v1/runs/" + v23RunID(v23Neutral, "r-wet-lot") + "?scoring="} {
			code, body := v23Get(t, st, false, path+"v2.3")
			if code != http.StatusInternalServerError || !strings.Contains(string(body), "corrections.jsonl") || strings.Contains(string(body), st.Root) {
				t.Errorf("%s: %s = %d: %.200s", name, path, code, body)
			}
			endpoint, _, _ := strings.Cut(path, "?")
			if lines := logged.take(); len(lines) != 1 || !strings.Contains(lines[0], endpoint) || !strings.Contains(lines[0], tc.cause) {
				t.Errorf("%s: %s logged %q, want one line with %q", name, path, lines, tc.cause)
			}
			if code, _ := v23Get(t, st, false, path+"v2.2"); code != http.StatusOK {
				t.Errorf("%s: v2.2 %s = %d", name, path, code)
			}
		}
	}
}
