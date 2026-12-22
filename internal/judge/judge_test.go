package judge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/harness"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

func TestValidateBytes(t *testing.T) {
	valid := []byte(`{
		"overall": 86.5,
		"summary": "Clean WebGPU engine with solid storm progression.",
		"strengths": ["Procedural ocean shader src/ocean.wgsl:14"],
		"issues": ["Rain streaks sparse at level 4"],
		"criteria": [
			{"id": "visual_fidelity", "score": 8.5, "weight": 3, "notes": "Rich dusk lighting", "evidence": ["src/sky.wgsl:22"]}
		]
	}`)
	if err := ValidateBytes(valid); err != nil {
		t.Fatalf("expected valid judge.json, got %v", err)
	}

	invalid := []byte(`{"overall": 150, "summary": "", "criteria": []}`)
	if err := ValidateBytes(invalid); err == nil {
		t.Fatalf("expected validation failure for out-of-range overall and empty criteria")
	}
}

func TestApplyDefaults(t *testing.T) {
	cases := []struct {
		name                   string
		in                     Request
		harness, model, effort string
	}{
		{"empty", Request{}, "agy", "gemini-4-neon-medium", "medium"},
		{"agy alone", Request{JudgeHarness: " agy "}, "agy", "gemini-4-neon-medium", "medium"},
		{"agy upper case", Request{JudgeHarness: "AGY"}, "agy", "gemini-4-neon-medium", "medium"},
		{"agy explicit overrides", Request{JudgeHarness: "agy", JudgeModel: "gemini-4-neon-high", Effort: "high"}, "agy", "gemini-4-neon-high", "high"},
		{"agy explicit model only", Request{JudgeHarness: "agy", JudgeModel: " gemini-4-neon-high "}, "agy", "gemini-4-neon-high", "medium"},
		{"claude", Request{JudgeHarness: "claude"}, "claude", "", ""},
		{"codex", Request{JudgeHarness: "codex"}, "codex", "", ""},
		{"omp", Request{JudgeHarness: "omp"}, "omp", "", ""},
		{"dsh", Request{JudgeHarness: "dsh"}, "dsh", "", ""},
		{"manual", Request{JudgeHarness: "manual"}, "manual", "", ""},
		{"claude explicit", Request{JudgeHarness: "claude", JudgeModel: "opus", Effort: "high"}, "claude", "opus", "high"},
		{"custom cmd", Request{CustomCmd: "  my-judge {prompt_file}  "}, "custom", "", ""},
		{"custom cmd with agy harness", Request{JudgeHarness: "agy", CustomCmd: "my-judge"}, "agy", "", ""},
		{"DSH upper case", Request{JudgeHarness: " DSH "}, "dsh", "", ""},
		{"CLAUDE upper case", Request{JudgeHarness: "CLAUDE"}, "claude", "", ""},
		{"custom cmd with CLAUDE harness", Request{JudgeHarness: "CLAUDE", CustomCmd: "my-judge"}, "claude", "", ""},
	}
	for _, tc := range cases {
		got := ApplyDefaults(tc.in)
		if got.JudgeHarness != tc.harness || got.JudgeModel != tc.model || got.Effort != tc.effort {
			t.Errorf("%s: got %q/%q/%q, want %q/%q/%q", tc.name, got.JudgeHarness, got.JudgeModel, got.Effort, tc.harness, tc.model, tc.effort)
		}
	}
	if got := ApplyDefaults(Request{CustomCmd: "  my-judge  "}); got.CustomCmd != "my-judge" {
		t.Errorf("custom cmd not trimmed: %q", got.CustomCmd)
	}
}

func TestBuildJudgePromptIncludesOffrail(t *testing.T) {
	b := runstore.RunBundle{Eval: &runstore.EvalReport{OffRailShots: []string{"offrail/left.png"}}}
	prompt := buildJudgePrompt(b, "rubric", "/tmp/judge.json")
	shots := strings.Index(prompt, "./screenshots/")
	offrail := strings.Index(prompt, "./offrail/")
	if shots < 0 || offrail < shots {
		t.Fatalf("prompt lacks ./offrail/ after ./screenshots/:\n%s", prompt)
	}
	if p := buildJudgePrompt(runstore.RunBundle{}, "rubric", "/tmp/judge.json"); strings.Contains(p, "./offrail/") {
		t.Fatalf("prompt names ./offrail/ for a run without off-rail shots")
	}
}

func TestDefaultHeadlessJudgeCommand(t *testing.T) {
	base := []string{"agy", "--model", "gemini-4-neon-medium", "--effort", "medium"}
	for _, tc := range []struct {
		yolo bool
		want []string
	}{
		{false, append(append([]string{}, base...), "--print", "judge it")},
		{true, append(append([]string{}, base...), "--dangerously-skip-permissions", "--print", "judge it")},
	} {
		req := ApplyDefaults(Request{Yolo: tc.yolo, Headless: true})
		argv, err := harness.BuildCommand(launchOpts(req, "judge it", "/tmp/JUDGE_PROMPT.md"))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(argv, tc.want) {
			t.Fatalf("Yolo %v: argv = %q, want %q", tc.yolo, argv, tc.want)
		}
	}
}

func TestValidateRequestRejectsDshHeadlessNamedProfile(t *testing.T) {
	_, err := ValidateRequest(Request{JudgeHarness: "dsh", Headless: true, JudgeModel: "named-profile"})
	want := `dsh headless judge uses the "headless" profile; omit --model or pass --model headless`
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func TestRunRejectsDshHeadlessModelCasingBeforeLaunch(t *testing.T) {
	want := `dsh headless judge uses the "headless" profile; omit --model or pass --model headless`
	for _, model := range []string{"HEADLESS", "Headless", " HEADLESS ", "named-profile"} {
		root := t.TempDir()
		store, err := runstore.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		runID, dir, err := store.NewRunDir("task", "agent", "model")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SaveMeta(dir, runstore.RunMeta{ID: runID, Task: "task"}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Load(runID); err != nil {
			t.Fatalf("%q: bundle must be loadable so only validation can stop Run: %v", model, err)
		}

		// A fake dsh on PATH records any launch; Run must reject before reaching it.
		bin := t.TempDir()
		marker := filepath.Join(bin, "launched")
		script := "#!/bin/sh\ntouch '" + marker + "'\n"
		if err := os.WriteFile(filepath.Join(bin, "dsh"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

		_, err = Run(context.Background(), store, Request{RunID: runID, JudgeHarness: "dsh", Headless: true, JudgeModel: model})
		if err == nil || err.Error() != want {
			t.Fatalf("%q: err = %v, want %q", model, err, want)
		}
		for _, name := range []string{"JUDGE_PROMPT.md", "judge.json"} {
			if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
				t.Fatalf("%q: %s exists after pre-launch rejection (stat err %v)", model, name, err)
			}
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("%q: dsh was launched (stat err %v)", model, err)
		}
	}
}

func TestValidateRequestDshHeadlessStampsHeadless(t *testing.T) {
	for _, model := range []string{"", "headless", " headless "} {
		req, err := ValidateRequest(Request{JudgeHarness: "dsh", Headless: true, JudgeModel: model})
		if err != nil {
			t.Fatalf("%q: %v", model, err)
		}
		if req.JudgeModel != "headless" {
			t.Fatalf("%q: JudgeModel = %q, want headless", model, req.JudgeModel)
		}
	}
}

// TestLaunchedProfileMatchesStampedModel launches nothing: it builds the argv Run would launch and
// stamps a judge.json that omits judge_model, then checks both carry the same identity.
func TestLaunchedProfileMatchesStampedModel(t *testing.T) {
	cases := []struct {
		name           string
		in             Request
		wantArgv       []string
		harness, model string
	}{
		{"dsh headless no model", Request{JudgeHarness: "dsh", Headless: true},
			[]string{"dsh", "--profile", "headless", "judge it"}, "dsh", "headless"},
		{"dsh headless model headless", Request{JudgeHarness: "dsh", Headless: true, JudgeModel: "headless"},
			[]string{"dsh", "--profile", "headless", "judge it"}, "dsh", "headless"},
		{"dsh interactive named profile", Request{JudgeHarness: "dsh", JudgeModel: "named-profile"},
			[]string{"dsh", "--profile", "named-profile", "--", "judge it"}, "dsh", "named-profile"},
		{"AGY upper case", Request{JudgeHarness: "AGY", Headless: true},
			[]string{"agy", "--model", "gemini-4-neon-medium", "--effort", "medium", "--print", "judge it"}, "agy", "gemini-4-neon-medium"},
	}
	for _, tc := range cases {
		req, err := ValidateRequest(tc.in)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		argv, err := harness.BuildCommand(launchOpts(req, "judge it", "/tmp/JUDGE_PROMPT.md"))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !reflect.DeepEqual(argv, tc.wantArgv) {
			t.Fatalf("%s: argv = %q, want %q", tc.name, argv, tc.wantArgv)
		}

		root := t.TempDir()
		store, err := runstore.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, "runs", "run-1")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, "judge.json")
		raw := `{"overall": 80, "summary": "ok", "criteria": [{"id": "c", "score": 8, "notes": "n"}]}`
		if err := os.WriteFile(out, []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		bundle := runstore.RunBundle{Dir: dir, Meta: runstore.RunMeta{ID: "run-1"}}
		if _, err := LoadAndValidate(bundle, out, req.JudgeHarness, req.JudgeModel, store); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var saved runstore.JudgeReport
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &saved); err != nil {
			t.Fatal(err)
		}
		if saved.JudgeHarness != tc.harness || saved.JudgeModel != tc.model || saved.JudgeHarness != argv[0] {
			t.Fatalf("%s: saved %q/%q, want %q/%q (argv %q)", tc.name, saved.JudgeHarness, saved.JudgeModel, tc.harness, tc.model, argv)
		}
		if argv[0] == "dsh" && argv[2] != saved.JudgeModel {
			t.Fatalf("%s: launched profile %q, stamped judge_model %q", tc.name, argv[2], saved.JudgeModel)
		}
	}
}

// spoofedJudgeJSON is a schema-valid judge.json whose judge_harness and judge_model fields are
// whatever the judge chose to write; extra is spliced into the object verbatim.
func spoofedJudgeJSON(extra string) string {
	if extra != "" {
		extra += ", "
	}
	return `{` + extra + `"overall": 80, "summary": "ok", "criteria": [{"id": "c", "score": 8, "notes": "n"}]}`
}

func readSavedJudge(t *testing.T, path string) runstore.JudgeReport {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved runstore.JudgeReport
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	return saved
}

// TestLoadAndValidateStampsLaunchIdentity checks that the identity fixed by the CLI wins over a
// populated, conflicting judge_harness / judge_model, while an unfixed model may be reported.
func TestLoadAndValidateStampsLaunchIdentity(t *testing.T) {
	cases := []struct {
		name                     string
		judgeHarness, judgeModel string
		extra                    string
		harness, model           string
	}{
		{"agy spoofed", "agy", "gemini-4-neon-medium",
			`"judge_harness": "AGY", "judge_model": "spoofed-model"`, "agy", "gemini-4-neon-medium"},
		{"dsh spoofed", "dsh", "headless",
			`"judge_harness": "DSH", "judge_model": "HEADLESS"`, "dsh", "headless"},
		{"padded caller identity", " dsh ", " headless ",
			`"judge_harness": "other", "judge_model": "other"`, "dsh", "headless"},
		{"claude observed model", "claude", "",
			`"judge_harness": "spoofed", "judge_model": "claude-observed-model"`, "claude", "claude-observed-model"},
		{"claude padded observed model", "claude", "",
			`"judge_harness": "spoofed", "judge_model": "  claude-observed-model  "`, "claude", "claude-observed-model"},
		{"claude omitted model", "claude", "",
			`"judge_harness": "spoofed"`, "claude", "default"},
		{"claude blank model", "claude", "",
			`"judge_harness": "spoofed", "judge_model": "   "`, "claude", "default"},
		{"no caller identity", "", "",
			`"judge_harness": " reported ", "judge_model": " observed "`, "reported", "observed"},
	}
	for _, tc := range cases {
		root := t.TempDir()
		store, err := runstore.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, "runs", "run-1")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, "judge.json")
		if err := os.WriteFile(out, []byte(spoofedJudgeJSON(tc.extra)), 0o644); err != nil {
			t.Fatal(err)
		}
		bundle := runstore.RunBundle{Dir: dir, Meta: runstore.RunMeta{ID: "run-1"}}
		rep, err := LoadAndValidate(bundle, out, tc.judgeHarness, tc.judgeModel, store)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if rep.JudgeHarness != tc.harness || rep.JudgeModel != tc.model {
			t.Errorf("%s: returned %q/%q, want %q/%q", tc.name, rep.JudgeHarness, rep.JudgeModel, tc.harness, tc.model)
		}
		saved := readSavedJudge(t, out)
		if saved.JudgeHarness != tc.harness || saved.JudgeModel != tc.model || saved.RunID != "run-1" {
			t.Errorf("%s: saved %q/%q (run %q), want %q/%q", tc.name, saved.JudgeHarness, saved.JudgeModel, saved.RunID, tc.harness, tc.model)
		}
	}
}

func TestLoadAndValidateReturnsSaveError(t *testing.T) {
	root := t.TempDir()
	store, err := runstore.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(root, "judge.json")
	if err := os.WriteFile(out, []byte(spoofedJudgeJSON("")), 0o644); err != nil {
		t.Fatal(err)
	}
	bundle := runstore.RunBundle{Dir: filepath.Join(root, "missing"), Meta: runstore.RunMeta{ID: "run-1"}}
	_, err = LoadAndValidate(bundle, out, "agy", "gemini-4-neon-medium", store)
	if err == nil || !strings.HasPrefix(err.Error(), "save judge.json: ") {
		t.Fatalf("err = %v, want a save judge.json error", err)
	}
}

// TestRunStampsLaunchIdentityOverSpoofedReport launches a recording stub as the judge harness.
// The stub writes a schema-valid judge.json with conflicting identity fields; Run must persist
// and return the identity it launched.
func TestRunStampsLaunchIdentityOverSpoofedReport(t *testing.T) {
	cases := []struct {
		name           string
		req            Request
		bin            string
		wantArgs       []string // leading argv after the binary name
		extra          string
		harness, model string
	}{
		{"headless AGY", Request{JudgeHarness: "AGY", Headless: true}, "agy",
			[]string{"--model", "gemini-4-neon-medium", "--effort", "medium", "--print"},
			`"judge_harness": "AGY", "judge_model": "spoofed-model"`, "agy", "gemini-4-neon-medium"},
		{"headless dsh", Request{JudgeHarness: "dsh", Headless: true}, "dsh",
			[]string{"--profile", "headless"},
			`"judge_harness": "DSH", "judge_model": "HEADLESS"`, "dsh", "headless"},
		{"headless DSH", Request{JudgeHarness: "DSH", Headless: true}, "dsh",
			[]string{"--profile", "headless"},
			`"judge_harness": "DSH", "judge_model": "HEADLESS"`, "dsh", "headless"},
		{"claude observed model", Request{JudgeHarness: "claude", Headless: true}, "claude",
			[]string{"-p"},
			`"judge_harness": "spoofed", "judge_model": "claude-observed-model"`, "claude", "claude-observed-model"},
		{"claude omitted model", Request{JudgeHarness: "claude", Headless: true}, "claude",
			[]string{"-p"},
			`"judge_harness": "spoofed"`, "claude", "default"},
		{"claude padded blank model", Request{JudgeHarness: "claude", Headless: true}, "claude",
			[]string{"-p"},
			`"judge_harness": "spoofed", "judge_model": "  "`, "claude", "default"},
	}
	for _, tc := range cases {
		root := t.TempDir()
		store, err := runstore.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		runID, dir, err := store.NewRunDir("task", "agent", "model")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SaveMeta(dir, runstore.RunMeta{ID: runID, Task: "task"}); err != nil {
			t.Fatal(err)
		}

		bin := t.TempDir()
		report := filepath.Join(bin, "report.json")
		if err := os.WriteFile(report, []byte(spoofedJudgeJSON(tc.extra)), 0o644); err != nil {
			t.Fatal(err)
		}
		record := filepath.Join(bin, "argv")
		script := "#!/bin/sh\nprintf '%s\\0' \"$@\" > '" + record + "'\ncat '" + report + "' > \"$LMARK_JUDGE_OUTPUT\"\n"
		if err := os.WriteFile(filepath.Join(bin, tc.bin), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

		req := tc.req
		req.RunID = runID
		rep, err := Run(context.Background(), store, req)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		recorded, err := os.ReadFile(record)
		if err != nil {
			t.Fatalf("%s: stub %s was not launched: %v", tc.name, tc.bin, err)
		}
		args := strings.Split(strings.TrimSuffix(string(recorded), "\x00"), "\x00")
		if len(args) < len(tc.wantArgs) || !slices.Equal(args[:len(tc.wantArgs)], tc.wantArgs) {
			t.Fatalf("%s: launched %s %q, want leading %q", tc.name, tc.bin, args, tc.wantArgs)
		}
		if rep.JudgeHarness != tc.harness || rep.JudgeModel != tc.model {
			t.Errorf("%s: returned %q/%q, want %q/%q", tc.name, rep.JudgeHarness, rep.JudgeModel, tc.harness, tc.model)
		}
		saved := readSavedJudge(t, filepath.Join(dir, "judge.json"))
		if saved.JudgeHarness != tc.harness || saved.JudgeModel != tc.model || saved.RunID != runID {
			t.Errorf("%s: saved %q/%q (run %q), want %q/%q", tc.name, saved.JudgeHarness, saved.JudgeModel, saved.RunID, tc.harness, tc.model)
		}
		if saved.JudgeHarness != tc.bin {
			t.Errorf("%s: saved judge_harness %q, launched %q", tc.name, saved.JudgeHarness, tc.bin)
		}
	}
}

// claudeVerdictJSON is an earlier, valid judge.json from a different judge than the default.
const claudeVerdictJSON = `{
  "run_id": "%s",
  "judge_harness": "claude",
  "judge_model": "claude-opus-5-5",
  "judged_at": "2026-12-01T10:00:00Z",
  "overall": 87,
  "summary": "Earlier Claude verdict.",
  "criteria": [{"id": "c", "score": 8.7, "notes": "n"}]
}
`

// stagingDirs lists the .judge-run-* staging directories left in a run directory.
func stagingDirs(t *testing.T, dir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, ".judge-run-*"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

// seedJudgedRun creates a run that already holds an earlier Claude verdict (score 87) and
// returns the store, run ID, run directory and the exact judge.json bytes.
func seedJudgedRun(t *testing.T) (*runstore.Store, string, string, []byte) {
	t.Helper()
	root := t.TempDir()
	store, err := runstore.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID, dir, err := store.NewRunDir("task", "agent", "model")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMeta(dir, runstore.RunMeta{ID: runID, Task: "task"}); err != nil {
		t.Fatal(err)
	}
	original := []byte(strings.Replace(claudeVerdictJSON, "%s", runID, 1))
	if err := os.WriteFile(filepath.Join(dir, "judge.json"), original, 0o644); err != nil {
		t.Fatal(err)
	}
	return store, runID, dir, original
}

// assertJudgeUnchanged fails unless the run's judge.json still holds exactly want.
func assertJudgeUnchanged(t *testing.T, name, dir string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, "judge.json"))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if string(got) != string(want) {
		t.Fatalf("%s: judge.json changed:\n%s\nwant:\n%s", name, got, want)
	}
}

// assertStagedPair checks that a launched judge's prompt file and output path are absolute
// siblings inside one .judge-run-* staging dir directly under the run directory.
func assertStagedPair(t *testing.T, name, dir, promptFile, outPath string) {
	t.Helper()
	stage := filepath.Dir(outPath)
	if !filepath.IsAbs(outPath) || filepath.Base(outPath) != "judge.json" ||
		!strings.HasPrefix(filepath.Base(stage), ".judge-run-") || filepath.Dir(stage) != dir {
		t.Fatalf("%s: LMARK_JUDGE_OUTPUT = %q, want an absolute %s/.judge-run-*/judge.json", name, outPath, dir)
	}
	if promptFile != filepath.Join(stage, "JUDGE_PROMPT.md") {
		t.Fatalf("%s: LMARK_PROMPT_FILE = %q, want %s", name, promptFile, filepath.Join(stage, "JUDGE_PROMPT.md"))
	}
}

// writeStub installs an executable shell script named name in bin.
func writeStub(t *testing.T, bin, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestRunRejudgePreservesPreviousVerdict re-judges a run that already holds a Claude verdict with
// the default headless agy judge. A rerun that writes nothing, writes invalid JSON or exits
// non-zero must fail and leave the earlier judge.json byte-for-byte; a rerun that writes a valid
// verdict replaces it with the launched identity. The prompt file lives beside the output in the
// staging dir, none is written at the run root, and no staging dir survives.
func TestRunRejudgePreservesPreviousVerdict(t *testing.T) {
	cases := []struct {
		name    string
		body    string // stub shell body after the recording lines
		wantErr string // substring; empty means success
	}{
		{"zero write", "exit 0\n", "judge did not produce "},
		{"invalid json", "printf '{not json' > \"$LMARK_JUDGE_OUTPUT\"\nexit 0\n", "invalid judge.json: "},
		{"schema invalid", "printf '{\"overall\": 92}' > \"$LMARK_JUDGE_OUTPUT\"\nexit 0\n", "invalid judge.json: "},
		{"non-zero exit no write", "exit 3\n", `judge harness "agy" exited with status 3`},
		{"valid rejudge", "cat > \"$LMARK_JUDGE_OUTPUT\" <<'JSON'\n" +
			`{"judge_harness": "claude", "judge_model": "claude-opus-5-5", "overall": 92, "summary": "New verdict.", "criteria": [{"id": "c", "score": 9.2, "notes": "n"}]}` +
			"\nJSON\nexit 0\n", ""},
	}
	for _, tc := range cases {
		store, runID, dir, original := seedJudgedRun(t)

		bin := t.TempDir()
		seenOut := filepath.Join(bin, "output-path")
		seenPrompt := filepath.Join(bin, "prompt-path")
		promptCopy := filepath.Join(bin, "prompt-copy")
		writeStub(t, bin, "agy", "printf '%s' \"$LMARK_JUDGE_OUTPUT\" > '"+seenOut+"'\n"+
			"printf '%s' \"$LMARK_PROMPT_FILE\" > '"+seenPrompt+"'\n"+
			"cat \"$LMARK_PROMPT_FILE\" > '"+promptCopy+"'\n"+tc.body)
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

		rep, err := Run(context.Background(), store, Request{RunID: runID, Headless: true})

		out, rerr := os.ReadFile(seenOut)
		if rerr != nil {
			t.Fatalf("%s: stub agy was not launched: %v", tc.name, rerr)
		}
		pf, perr := os.ReadFile(seenPrompt)
		if perr != nil {
			t.Fatalf("%s: %v", tc.name, perr)
		}
		outPath := string(out)
		assertStagedPair(t, tc.name, dir, string(pf), outPath)
		prompt, cerr := os.ReadFile(promptCopy)
		if cerr != nil || !strings.Contains(string(prompt), outPath) {
			t.Fatalf("%s: $LMARK_PROMPT_FILE does not name the staging output %q (err %v)", tc.name, outPath, cerr)
		}
		if _, serr := os.Stat(filepath.Join(dir, "JUDGE_PROMPT.md")); !os.IsNotExist(serr) {
			t.Fatalf("%s: launched judge wrote %s (stat err %v)", tc.name, filepath.Join(dir, "JUDGE_PROMPT.md"), serr)
		}
		if left := stagingDirs(t, dir); len(left) != 0 {
			t.Fatalf("%s: staging dirs left behind: %q", tc.name, left)
		}

		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("%s: err = %v, want containing %q", tc.name, err, tc.wantErr)
			}
			assertJudgeUnchanged(t, tc.name, dir, original)
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		saved := readSavedJudge(t, filepath.Join(dir, "judge.json"))
		for _, r := range []runstore.JudgeReport{rep, saved} {
			if r.Overall != 92 || r.JudgeHarness != "agy" || r.JudgeModel != "gemini-4-neon-medium" || r.RunID != runID {
				t.Fatalf("%s: report %+v, want 92 by agy / gemini-4-neon-medium", tc.name, r)
			}
		}
	}
}

// TestRunRejectsNonZeroExitAfterValidVerdict launches a default agy judge that writes a valid
// verdict (92) and then exits 7. hud.Run reports that exit in its result rather than as an
// error, so Run must check it: the earlier verdict (87) stays byte-for-byte and no staging dir
// survives.
func TestRunRejectsNonZeroExitAfterValidVerdict(t *testing.T) {
	store, runID, dir, original := seedJudgedRun(t)
	bin := t.TempDir()
	writeStub(t, bin, "agy", "cat > \"$LMARK_JUDGE_OUTPUT\" <<'JSON'\n"+
		`{"overall": 92, "summary": "Valid verdict, failed judge.", "criteria": [{"id": "c", "score": 9.2, "notes": "n"}]}`+
		"\nJSON\nexit 7\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	rep, err := Run(context.Background(), store, Request{RunID: runID, Headless: true})
	if err == nil || !strings.Contains(err.Error(), "exited with status 7") {
		t.Fatalf("err = %v (report %+v), want an exit status 7 error", err, rep)
	}
	if left := stagingDirs(t, dir); len(left) != 0 {
		t.Fatalf("staging dirs left behind: %q", left)
	}
	assertJudgeUnchanged(t, "exit 7", dir, original)
}

// waitForFile waits up to 10s for path to exist.
func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// shWaitFor is a shell function a stub uses to wait up to 10s for a file to exist.
const shWaitFor = `wait_for() { i=0; while [ ! -e "$1" ]; do i=$((i+1)); [ "$i" -gt 1000 ] && exit 9; sleep 0.01; done; }
`

// TestRunOverlappingJudgesKeepOwnPrompts overlaps two judges on one run. A custom --cmd judge
// starts first, waits until the default agy judge has started and written its prompt, then
// reads its own {prompt_file} and writes a verdict (64) to the path that prompt names. The agy
// judge writes nothing and exits 0. Each judge must get its own prompt file in its own staging
// dir, so the custom judge's verdict never lands in agy's staging output: agy fails without
// publishing 64 as agy / gemini-4-neon-medium and the earlier judge.json stays byte-for-byte.
// Once released, the custom judge publishes its own verdict under its own identity.
func TestRunOverlappingJudgesKeepOwnPrompts(t *testing.T) {
	store, runID, dir, original := seedJudgedRun(t)
	bin := t.TempDir()
	sig := func(name string) string { return filepath.Join(bin, name) }

	writeStub(t, bin, "custom-judge", shWaitFor+
		"printf '%s' \"$1\" > '"+sig("custom-prompt")+"'\n"+
		"printf '%s' \"$LMARK_JUDGE_OUTPUT\" > '"+sig("custom-out")+"'\n"+
		": > '"+sig("custom-started")+"'\n"+
		"wait_for '"+sig("agy-started")+"'\n"+
		"out=$(sed -n 's/^## Required Output (.\\(.*\\).)$/\\1/p' \"$1\")\n"+
		"[ -n \"$out\" ] || exit 8\n"+
		"printf '%s' \"$out\" > '"+sig("custom-followed")+"'\n"+
		"cat > \"$out\" <<'JSON'\n"+
		`{"overall": 64, "summary": "Custom verdict.", "criteria": [{"id": "c", "score": 6.4, "notes": "n"}]}`+
		"\nJSON\n"+
		": > '"+sig("custom-wrote")+"'\n"+
		"wait_for '"+sig("release")+"'\n"+
		"exit 0\n")
	writeStub(t, bin, "agy", shWaitFor+
		"printf '%s' \"$LMARK_PROMPT_FILE\" > '"+sig("agy-prompt")+"'\n"+
		"printf '%s' \"$LMARK_JUDGE_OUTPUT\" > '"+sig("agy-out")+"'\n"+
		": > '"+sig("agy-started")+"'\n"+
		"wait_for '"+sig("custom-wrote")+"'\n"+
		"exit 0\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	type result struct {
		rep runstore.JudgeReport
		err error
	}
	customDone := make(chan result, 1)
	released := false
	release := func() {
		if !released {
			released = true
			_ = os.WriteFile(sig("release"), nil, 0o644)
		}
	}
	defer func() { release(); <-customDone }()
	go func() {
		rep, err := Run(context.Background(), store, Request{
			RunID:     runID,
			CustomCmd: "sh '" + sig("custom-judge") + "' '{prompt_file}'",
			Headless:  true,
		})
		customDone <- result{rep, err}
	}()
	waitForFile(t, sig("custom-started"))

	_, agyErr := Run(context.Background(), store, Request{RunID: runID, Headless: true})
	if agyErr == nil || !strings.Contains(agyErr.Error(), "judge did not produce ") {
		t.Fatalf("agy err = %v, want a missing-verdict error", agyErr)
	}
	assertJudgeUnchanged(t, "after agy", dir, original)
	if saved := readSavedJudge(t, filepath.Join(dir, "judge.json")); saved.Overall == 64 || saved.JudgeHarness == "agy" {
		t.Fatalf("agy published %+v", saved)
	}

	read := func(name string) string {
		b, err := os.ReadFile(sig(name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	customPrompt, customOut := read("custom-prompt"), read("custom-out")
	agyPrompt, agyOut := read("agy-prompt"), read("agy-out")
	assertStagedPair(t, "custom", dir, customPrompt, customOut)
	assertStagedPair(t, "agy", dir, agyPrompt, agyOut)
	if filepath.Dir(customPrompt) == filepath.Dir(agyPrompt) {
		t.Fatalf("judges shared staging dir %s", filepath.Dir(agyPrompt))
	}
	if followed := read("custom-followed"); followed != customOut {
		t.Fatalf("custom judge followed %q from its prompt, want its own output %q", followed, customOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "JUDGE_PROMPT.md")); !os.IsNotExist(err) {
		t.Fatalf("launched judges wrote a shared JUDGE_PROMPT.md (stat err %v)", err)
	}

	release()
	res := <-customDone
	customDone <- res // let the deferred receive return
	if res.err != nil {
		t.Fatalf("custom judge: %v", res.err)
	}
	saved := readSavedJudge(t, filepath.Join(dir, "judge.json"))
	if saved.Overall != 64 || saved.JudgeHarness != "custom" || saved.JudgeModel != "default" {
		t.Fatalf("custom verdict saved as %+v, want 64 by custom / default", saved)
	}
	if left := stagingDirs(t, dir); len(left) != 0 {
		t.Fatalf("staging dirs left behind: %q", left)
	}
}

// TestRunManualKeepsRunJudgePath checks the manual judge still names the run's own judge.json
// and creates no staging dir.
func TestRunManualKeepsRunJudgePath(t *testing.T) {
	root := t.TempDir()
	store, err := runstore.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	runID, dir, err := store.NewRunDir("task", "agent", "model")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMeta(dir, runstore.RunMeta{ID: runID, Task: "task"}); err != nil {
		t.Fatal(err)
	}
	_, err = Run(context.Background(), store, Request{RunID: runID, JudgeHarness: "manual"})
	want := filepath.Join(dir, "judge.json")
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want it to name %s", err, want)
	}
	if left := stagingDirs(t, dir); len(left) != 0 {
		t.Fatalf("staging dirs created for manual judge: %q", left)
	}
}
