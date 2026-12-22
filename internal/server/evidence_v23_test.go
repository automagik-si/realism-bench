package server_test

import (
	"encoding/json"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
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
		} `json:"corrections"`
	} `json:"score"`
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
		measured bool
	}{
		{"power-cmd", false, true}, {"manual", false, true},
		{"nvidia-smi", true, true}, {"nvidia-smi", false, false},
		{"hwmon", true, false}, {"rapl", true, false}, {"", true, false}, {"something-new", true, false},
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
		status, basis := "not_measured", "missing"
		if tc.measured {
			status, basis = "measured", "electricity"
		}
		if d.Score.EnergyStatus != status || d.Score.CostBasis != basis || (d.Score.Efficiency > 0) != tc.measured || (d.Score.CostUSD != nil) != tc.measured {
			t.Errorf("%q hardware=%v: %+v, want %s", tc.source, tc.hardware, d.Score, status)
		}
		if d.Meta.Energy == nil || d.Meta.Energy.EnergyWh != 100 || d.Score.Gate == 0 {
			t.Errorf("%q: the original reading and the other axes must stay: %+v", tc.source, d.Meta.Energy)
		}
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

// A suite total from the wrong sensor must not reject, or stand in for, a good run reading.
func TestV23SuiteTotalFollowsTheSensorRule(t *testing.T) {
	for source, efficient := range map[string]bool{"hwmon": true, "power-cmd": false} {
		st := seedV23Store(t)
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
		d := v23DetailOf(t, st, v23RunID(v23Neutral, "r-wet-lot"))
		if (d.Score.Efficiency > 0) != efficient {
			t.Errorf("%s suite total: %+v", source, d.Score)
		}
		_, rows := v23BoardOf(t, st)
		for _, sc := range rows[v23Neutral].SceneScores {
			if sc.ID == "r-wet-lot" && sc.Score != d.Score.Total {
				t.Errorf("%s suite total: board %d, detail %d", source, sc.Score, d.Score.Total)
			}
		}
	}
}

func TestV23Corrections(t *testing.T) {
	st := seedV23Store(t)
	id, other := v23RunID(v23OpenAI, "r-rain-window"), v23RunID(v23Neutral, "r-wet-lot")
	before := v23DetailOf(t, st, id)
	writeCorrections(t, st,
		strings.Replace(usageCorrection, `"cost_usd":45`, `"cost_usd":1`, 1),
		usageCorrection, // the later line wins
		`{"run_id":"`+other+`","date":"2026-01-03","source":"meter check","reason":"the meter covered two machines","energy":"not_measured"}`,
		`{"run_id":"r-wet-lot/gone","date":"2026-01-03","source":"x","reason":"y","energy":"not_measured"}`)
	d := v23DetailOf(t, st, id)
	if d.Score.CostUSD == nil || math.Abs(*d.Score.CostUSD-45) > 1e-9 || d.Score.Efficiency >= before.Score.Efficiency || d.Score.Usage == nil || d.Score.Usage.TotalTokens != 14000 {
		t.Fatalf("corrected score: %+v", d.Score)
	}
	if len(d.Score.Corrections) != 1 || d.Score.Corrections[0].Source != "session logs" || d.Score.Corrections[0].Date != "2026-01-02" {
		t.Fatalf("applied records: %+v", d.Score.Corrections)
	}
	if d.Meta.Usage.TotalTokens != 3000 || d.Meta.Usage.CostUSD != 1.5 {
		t.Fatalf("original usage was replaced: %+v", d.Meta.Usage)
	}
	if d := v23DetailOf(t, st, other); d.Score.EnergyStatus != "not_measured" || d.Score.Efficiency != 0 {
		t.Fatalf("withdrawn reading: %+v", d.Score)
	}
	_, body := v23Get(t, st, false, "/api/v1/leaderboard?suite=2.0&scoring=v2.3")
	var board struct {
		Unmatched []string `json:"corrections_unmatched"`
	}
	if err := json.Unmarshal(body, &board); err != nil || len(board.Unmatched) != 1 || board.Unmatched[0] != "r-wet-lot/gone" {
		t.Fatalf("unmatched records: %v %v", board.Unmatched, err)
	}
	_, rows := v23BoardOf(t, st)
	for _, sc := range rows[v23OpenAI].SceneScores {
		if sc.ID == "r-rain-window" && sc.Score != d.Score.Total {
			t.Fatalf("board %d, detail %d", sc.Score, d.Score.Total)
		}
	}
}

func TestV23InvalidCorrectionIsAnError(t *testing.T) {
	st := seedV23Store(t)
	for name, line := range map[string]string{
		"not JSON":       `{"run_id":`,
		"no source":      `{"run_id":"a/b","date":"2026-01-02","reason":"r","energy":"not_measured"}`,
		"bad date":       `{"run_id":"a/b","date":"yesterday","source":"s","reason":"r","energy":"not_measured"}`,
		"no correction":  `{"run_id":"a/b","date":"2026-01-02","source":"s","reason":"r"}`,
		"unknown field":  `{"run_id":"a/b","date":"2026-01-02","source":"s","reason":"r","usage":{"total_tokens":5},"enrgy":"not_measured"}`,
		"unknown energy": `{"run_id":"a/b","date":"2026-01-02","source":"s","reason":"r","energy":"5"}`,
		"negative cost":  `{"run_id":"a/b","date":"2026-01-02","source":"s","reason":"r","usage":{"total_tokens":5,"cost_usd":-1}}`,
		"empty usage":    `{"run_id":"a/b","date":"2026-01-02","source":"s","reason":"r","usage":{}}`,
	} {
		writeCorrections(t, st, usageCorrection, line)
		for _, path := range []string{"/api/v1/leaderboard?scoring=v2.3", "/api/v1/runs/" + v23RunID(v23Neutral, "r-wet-lot") + "?scoring=v2.3"} {
			if code, body := v23Get(t, st, false, path); code != http.StatusInternalServerError || !strings.Contains(string(body), "line 2") {
				t.Errorf("%s: %s = %d %.120s", name, path, code, body)
			}
		}
		if code, _ := v23Get(t, st, false, "/api/v1/leaderboard"); code != http.StatusOK {
			t.Errorf("%s: v2.2 read the corrections file", name)
		}
	}
}

// A corrections file that cannot be used is a server error on every v2.3 answer, without a path.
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
