package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

func panelRun(model string, reports ...runstore.JudgeReport) *runstore.RunBundle {
	b := &runstore.RunBundle{Meta: runstore.RunMeta{ID: "r-wet-lot/run", Task: "r-wet-lot", Model: model}, Judges: reports}
	for i := range b.Judges {
		b.Judges[i].RunID = b.Meta.ID
	}
	return b
}

func blindReport(judge string, score float64) runstore.JudgeReport {
	return runstore.JudgeReport{JudgeModel: judge, Overall: score, Blind: true}
}

func mustSeason(t *testing.T, raw string) season {
	t.Helper()
	sn, err := parseSeason([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return sn
}

// A two-seat panel, another judge or a correction is a change of data only.
func TestPanelIsData(t *testing.T) {
	sn := mustSeason(t, `{"id":"s","gate":2,"panel":{"id":"two","seats":[
		{"judge":"gemini-4-neon","family":"google","correction":2},
		{"judge":"gpt-6.3-astra","family":"openai","correction":-4}]}}`)
	reports := []runstore.JudgeReport{blindReport("gemini-4-neon-medium", 80), blindReport("gpt-6.3-astra", 60)}
	v := sn.Panel.judge(panelRun("qwen/qwen4", reports...))
	if !v.valid || v.score != 69 || v.status != "complete" {
		t.Fatalf("two seats: %+v", v)
	}
	if v.reports[0].Overall != 80 || v.reports[0].Correction != 2 {
		t.Fatalf("the raw score must stay readable: %+v", v.reports[0])
	}
	if v := sn.Panel.judge(panelRun("google/gemma-4-31b-it", reports...)); !v.valid || v.score != 56 {
		t.Fatalf("own family must be skipped: %+v", v)
	}
	if v := sn.Panel.judge(panelRun("qwen/qwen4", blindReport("gemini-4-neon", 100), blindReport("gpt-6.3-astra", 104-1))); v.valid {
		t.Fatalf("a score over 100 must not count: %+v", v)
	}
	sn.Panel.Seats[1].Correction = 50
	if v := sn.Panel.judge(panelRun("qwen/qwen4", blindReport("gemini-4-neon", 99), blindReport("gpt-6.3-astra", 99))); v.score != 100 {
		t.Fatalf("score not clamped: %+v", v)
	}
	sn.Panel.Seats[0].Correction, sn.Panel.Seats[1].Correction = -50, -50
	if v := sn.Panel.judge(panelRun("qwen/qwen4", blindReport("gemini-4-neon", 10), blindReport("gpt-6.3-astra", 10))); !v.valid || v.score != 0 {
		t.Fatalf("score not clamped at 0: %+v", v)
	}
}

func TestPanelCountsOnlyBlindValidReports(t *testing.T) {
	p := mustSeason(t, string(seasonJSON)).Panel
	seen := blindReport("gemini-4-neon", 70)
	seen.Blind = false
	wrongRun := panelRun("qwen/qwen4", seen, blindReport("gpt-6.3-astra", 70), blindReport("claude-opus-5-6", 70))
	wrongRun.Judges[1].RunID = "r-wet-lot/another"
	v := p.judge(wrongRun)
	if v.valid || v.status != "partial" {
		t.Fatalf("verdict %+v", v)
	}
	for i, want := range []string{"not_blind", "invalid", ""} {
		if v.reports[i].Reason != want || v.reports[i].Counted != (want == "") {
			t.Errorf("report %d: %+v, want reason %q", i, v.reports[i], want)
		}
	}
	if v := p.judge(panelRun("qwen/qwen4")); v.valid || v.status != "pending" {
		t.Fatalf("no reports: %+v", v)
	}
}

// Reports as judges.json may hold them, whoever wrote the file.
func TestPanelChecksStoredReports(t *testing.T) {
	p := mustSeason(t, string(seasonJSON)).Panel
	for i := range p.Seats {
		p.Seats[i].Correction = 0
	}
	judge := func(first string) judgeVerdict {
		var reports []runstore.JudgeReport
		raw := `[` + first + `,{"judge_model":"gpt-6.3-astra","overall":60,"blind":true},{"judge_model":"claude-opus-5-6","overall":30,"blind":true}]`
		if err := json.Unmarshal([]byte(raw), &reports); err != nil {
			t.Fatal(err)
		}
		return p.judge(panelRun("qwen/qwen4", reports...))
	}
	for name, overall := range map[string]string{"missing": ``, "null": `"overall":null,`, "negative": `"overall":-1,`} {
		if v := judge(`{"judge_model":"gemini-4-neon",` + overall + `"blind":true}`); v.valid || v.status != "partial" || v.reports[0].Reason != "invalid" {
			t.Errorf("%s overall: %+v", name, v)
		}
	}
	if v := judge(`{"judge_model":"gemini-4-neon","overall":0,"blind":true}`); !v.valid || v.score != 30 {
		t.Errorf("an overall of 0 is a score: %+v", v)
	}
	// A second report of one seat neither counts nor fills the missing seat.
	if v := judge(`{"judge_model":"gpt-6.3-astra-high","overall":90,"blind":true}`); v.valid || v.status != "partial" || v.reports[1].Reason != "duplicate" || v.reports[1].Counted {
		t.Errorf("duplicate: %+v", v)
	}
}

func TestScoringVersionOrder(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{{"v2.3", "v2.2", true}, {"v2.2", "v2.3", false}, {"v2.2", "v2.2", false}, {"v2.10", "v2.9", true}, {"v2.9", "v2.10", false}, {"v3.0", "v2.10", true}} {
		if got := newerScoring(tc.a, tc.b); got != tc.want {
			t.Errorf("newerScoring(%s, %s) = %v", tc.a, tc.b, got)
		}
	}
}

func TestRunFamilies(t *testing.T) {
	recipe := func(model, weights string) runstore.RunMeta {
		return runstore.RunMeta{Model: "local-route", Recipe: &runstore.RecipeInfo{Model: model, WeightsRepo: weights}}
	}
	for name, tc := range map[string]struct {
		meta runstore.RunMeta
		want string
	}{
		"gemma is google":        {runstore.RunMeta{Model: "google/gemma-4-31b-it"}, "google"},
		"gemini":                 {runstore.RunMeta{Model: "gemini-4-hydrogen-high"}, "google"},
		"codex":                  {runstore.RunMeta{Model: "gpt-6.3-codex"}, "openai"},
		"o series":               {runstore.RunMeta{Model: "o4-mini"}, "openai"},
		"dotted o series":        {runstore.RunMeta{Model: "openai/o3.5"}, "openai"},
		"dotted o series mini":   {runstore.RunMeta{Model: "o4.1-mini"}, "openai"},
		"two-digit o series":     {runstore.RunMeta{Model: "o10"}, "openai"},
		"version number":         {runstore.RunMeta{Model: "qwen-omni-v2.0"}, ""},
		"claude":                 {runstore.RunMeta{Model: "claude-opus-5-5[1m]"}, "anthropic"},
		"recipe model":           {recipe("google/gemma-4-26b", ""), "google"},
		"weights repository":     {recipe("local/tune", "org/gemma-4-tune"), "google"},
		"alias":                  {runstore.RunMeta{Model: "x", ModelAliases: []string{"claude-x"}}, "anthropic"},
		"worker model":           {runstore.RunMeta{Model: "qwen4", Orchestration: &runstore.OrchestrationInfo{WorkerModel: "gpt-6.3-mini"}}, "openai"},
		"harness does not count": {runstore.RunMeta{Model: "qwen/qwen4-35b", Harness: "claude"}, ""},
		"no family":              {runstore.RunMeta{Model: "mistralai/devstral-small-2"}, ""},
	} {
		got := runFamilies(tc.meta)
		if (tc.want == "" && len(got) != 0) || (tc.want != "" && (len(got) != 1 || !got[tc.want])) {
			t.Errorf("%s: families %v, want %q", name, got, tc.want)
		}
	}
}

func TestParseSeasonRejectsBadData(t *testing.T) {
	for name, raw := range map[string]string{
		"no season id":     `{"gate":2,"panel":{"id":"p","seats":[{"judge":"gemini-4-neon","family":"google"}]}}`,
		"no panel id":      `{"id":"s","gate":2,"panel":{"seats":[{"judge":"gemini-4-neon","family":"google"}]}}`,
		"no seats":         `{"id":"s","gate":2,"panel":{"id":"p","seats":[]}}`,
		"wrong family":     `{"id":"s","gate":2,"panel":{"id":"p","seats":[{"judge":"gemini-4-neon","family":"openai"}]}}`,
		"two per provider": `{"id":"s","gate":2,"panel":{"id":"p","seats":[{"judge":"gemini-4-neon","family":"google"},{"judge":"gemini-3-pro","family":"google"}]}}`,
		"no judge name":    `{"id":"s","gate":2,"panel":{"id":"p","seats":[{"judge":"gemini/default","family":"google"}]}}`,
		"placeholder name": `{"id":"s","gate":2,"panel":{"id":"p","seats":[{"judge":"gemini/unknown","family":"google"}]}}`,
		"no gate":          `{"id":"s","panel":{"id":"p","seats":[{"judge":"gemini-4-neon","family":"google"}]}}`,
		"gate of old runs": `{"id":"s","gate":1,"panel":{"id":"p","seats":[{"judge":"gemini-4-neon","family":"google"}]}}`,
		"unknown gate":     `{"id":"s","gate":3,"panel":{"id":"p","seats":[{"judge":"gemini-4-neon","family":"google"}]}}`,
		"zero opening":     `{"id":"s","gate":2,"opens_at":"0001-01-01T00:00:00Z","panel":{"id":"p","seats":[{"judge":"gemini-4-neon","family":"google"}]}}`,
		"unknown field":    `{"id":"s","gate":2,"panel":{"id":"p","seats":[{"judge":"gemini-4-neon","family":"google","corection":3}]}}`,
	} {
		if _, err := parseSeason([]byte(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	sn := mustSeason(t, string(seasonJSON))
	if len(sn.Panel.Seats) != 3 || sn.OpensAt != nil {
		t.Errorf("shipped season: %+v", sn)
	}
	sum := 0.0
	for _, seat := range sn.Panel.Seats {
		// The strictest judge gets points and the most generous one loses the most. A judge that
		// leaves the panel, or a new calibration, needs a new panel id and new numbers here.
		if want := map[string]float64{"claude-opus-5-6": 3.4, "gemini-4-neon": -0.9, "gpt-6.3-astra": -2.5}[seat.Judge]; seat.Correction != want {
			t.Errorf("%s: correction %v, want %v", seat.Judge, seat.Correction, want)
		}
		sum += seat.Correction
		if seat.Effort != "medium" {
			t.Errorf("shipped seat: %+v", seat)
		}
	}
	// Each correction is the mean of all judges minus the judge's own, so only rounding is left.
	if math.Abs(sum) > 0.2 {
		t.Errorf("the shipped corrections add up to %v", sum)
	}
}

func TestStoreLogIsOneShortLine(t *testing.T) {
	var out bytes.Buffer
	old := log.Writer()
	log.SetOutput(&out)
	defer log.SetOutput(old)
	for _, text := range []string{"x\n2026/12/22 15:00:00 FORGED", "x\r\x00\x1b[2Jy", strings.Repeat("Z", 1<<16), strings.Repeat("\n\x00\u2028", 1<<16)} {
		r := httptest.NewRequest(http.MethodGet, "/start", nil)
		r.URL.Path += text
		out.Reset()
		logStoreError(r, errors.New("open "+text+": permission denied"))
		line, isLine := strings.CutSuffix(out.String(), "\n")
		if !isLine || len(line) > 700 || strings.ContainsFunc(line, func(c rune) bool { return c < ' ' || c > '~' }) {
			t.Errorf("%.40q logged %.200q", text, out.String())
		}
		for _, want := range []string{"GET /start", "open ", ": permission denied"} {
			if !strings.Contains(line, want) {
				t.Errorf("%.40q: no %q in %q", text, want, line)
			}
		}
	}
}
