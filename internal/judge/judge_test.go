package judge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"automagik.si/lmark/internal/harness"
	"automagik.si/lmark/internal/runstore"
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
	_, err := validateRequest(ApplyDefaults(Request{JudgeHarness: "dsh", Headless: true, JudgeModel: "named-profile"}))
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
		req, err := validateRequest(ApplyDefaults(Request{JudgeHarness: "dsh", Headless: true, JudgeModel: model}))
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
		req, err := validateRequest(ApplyDefaults(tc.in))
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
