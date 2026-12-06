package judge

import (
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
		{"agy upper case", Request{JudgeHarness: "AGY"}, "AGY", "gemini-4-neon-medium", "medium"},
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
	req := ApplyDefaults(Request{Yolo: true, Headless: true})
	argv, err := harness.BuildCommand(launchOpts(req, "judge it", "/tmp/JUDGE_PROMPT.md"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"agy", "--model", "gemini-4-neon-medium", "--effort", "medium", "--dangerously-skip-permissions", "--print", "judge it"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv = %q, want %q", argv, want)
	}
}
