package harness

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestBuildCommandPresets(t *testing.T) {
	argv, err := BuildCommand(LaunchOpts{
		Harness: "agy",
		Model:   "neon",
		Effort:  "high",
		Yolo:    true,
		Prompt:  "Build Dusk Regatta",
	})
	if err != nil {
		t.Fatalf("agy BuildCommand: %v", err)
	}
	want := []string{"agy", "--model", "neon", "--effort", "high", "--dangerously-skip-permissions", "-i", "Build Dusk Regatta"}
	if !slices.Equal(argv, want) {
		t.Fatalf("got %v, want %v", argv, want)
	}

	argv, err = BuildCommand(LaunchOpts{
		Harness:    "custom",
		CustomCmd:  "my-cli --file {prompt_file}",
		PromptFile: "/tmp/PROMPT.md",
	})
	if err != nil {
		t.Fatalf("custom BuildCommand: %v", err)
	}
	if len(argv) != 3 || argv[0] != "sh" || argv[2] != "my-cli --file /tmp/PROMPT.md" {
		t.Fatalf("unexpected custom argv: %v", argv)
	}

	argv, err = BuildCommand(LaunchOpts{
		Harness: "omp",
		Profile: "local",
		Model:   "local/example-model",
		Effort:  "high",
		Prompt:  "Build Dusk Regatta",
	})
	if err != nil {
		t.Fatalf("omp BuildCommand: %v", err)
	}
	wantOmp := []string{"omp", "--profile", "local", "--model", "local/example-model", "--thinking", "high", "Build Dusk Regatta"}
	if !slices.Equal(argv, wantOmp) {
		t.Fatalf("omp got %v, want %v", argv, wantOmp)
	}

	argv, err = BuildCommand(LaunchOpts{
		Harness: "dsh",
		Profile: "headless",
		Yolo:    true,
		Prompt:  "Build r-glass-counter",
	})
	if err != nil {
		t.Fatalf("dsh headless BuildCommand: %v", err)
	}
	wantDshH := []string{"dsh", "--profile", "headless", "--approval-policy", "never", "Build r-glass-counter"}
	if !slices.Equal(argv, wantDshH) {
		t.Fatalf("dsh headless got %v, want %v", argv, wantDshH)
	}

	argv, err = BuildCommand(LaunchOpts{
		Harness: "dsh",
		Profile: "dsh-tui",
		Prompt:  "Build r-glass-counter",
	})
	if err != nil {
		t.Fatalf("dsh-tui BuildCommand: %v", err)
	}
	wantDshT := []string{"dsh", "--profile", "dsh-tui", "--", "Build r-glass-counter"}
	if !slices.Equal(argv, wantDshT) {
		t.Fatalf("dsh-tui got %v, want %v", argv, wantDshT)
	}

	argv, err = BuildCommand(LaunchOpts{Harness: "manual"})
	if err != nil || argv != nil {
		t.Fatalf("manual should return nil argv, got %v, err=%v", argv, err)
	}
}

func TestBuildCommandHeadless(t *testing.T) {
	cases := []struct {
		opts LaunchOpts
		want []string
	}{
		{
			opts: LaunchOpts{Harness: "claude", Model: "model-claude", Effort: "high", Yolo: true, Headless: true, Prompt: "go"},
			want: []string{"claude", "--model", "model-claude", "--effort", "high", "--dangerously-skip-permissions", "-p", "go"},
		},
		{
			opts: LaunchOpts{Harness: "codex", Model: "model-codex", Effort: "high", Yolo: true, Headless: true, Prompt: "go"},
			want: []string{"codex", "exec", "--model", "model-codex", "-c", "model_reasoning_effort=high", "--dangerously-bypass-approvals-and-sandbox", "go"},
		},
		{
			opts: LaunchOpts{Harness: "agy", Model: "model-agy", Yolo: true, Headless: true, Prompt: "go"},
			want: []string{"agy", "--model", "model-agy", "--dangerously-skip-permissions", "--print", "go"},
		},
		{
			opts: LaunchOpts{Harness: "omp", Model: "provider/model-omp", Effort: "high", Yolo: true, Headless: true, Prompt: "go"},
			want: []string{"omp", "--model", "provider/model-omp", "--thinking", "high", "--auto-approve", "--approval-mode", "yolo", "-p", "go"},
		},
		{
			opts: LaunchOpts{Harness: "alex", Model: "alex-swarm", Effort: "high", Yolo: true, Headless: true, PromptFile: "/tmp/PROMPT.md", Prompt: "go"},
			want: []string{"alex-harness", "run", "--visual-qc", "--model", "alex-swarm", "--thinking", "high", "--yolo", "--headless", "--prompt-file", "/tmp/PROMPT.md"},
		},
		{
			opts: LaunchOpts{Harness: "alex", Model: "alex-swarm", Effort: "low", Yolo: true, Headless: true, Prompt: "go"},
			want: []string{"alex-harness", "run", "--visual-qc", "--model", "alex-swarm", "--thinking", "low", "--yolo", "--headless", "-p", "go"},
		},
		{
			opts: LaunchOpts{Harness: "dsh", Profile: "dsh-tui", Yolo: true, Headless: true, Prompt: "go"},
			want: []string{"dsh", "--profile", "headless", "--approval-policy", "never", "go"},
		},
	}
	for _, tc := range cases {
		got, err := BuildCommand(tc.opts)
		if err != nil {
			t.Fatalf("%s headless err: %v", tc.opts.Harness, err)
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("%s headless:\n got  %v\n want %v", tc.opts.Harness, got, tc.want)
		}
	}
}

func TestDetectModelsNoFabricatedStatic(t *testing.T) {
	ctx := context.Background()
	for _, h := range []string{"agy", "alex", "omp", "qwen", "codex", "claude", "dsh"} {
		ms := DetectModels(ctx, h)
		t.Logf("%s: %d live models", h, len(ms))
		for i, m := range ms {
			if m.ID == "claude-opus-4-6" || m.ID == "claude-sonnet-4-6" {
				t.Fatalf("found fabricated static model %q in %s", m.ID, h)
			}
			if i < 4 {
				t.Logf("  [%d] id=%q profile=%q efforts=%v", i, m.ID, m.Profile, m.Efforts)
			}
		}
	}
}

func TestBuildCommandQwenAndLookupAliases(t *testing.T) {
	t.Setenv("QWEN_AUTH_TYPE", "")

	// 1. Headless + yolo + model + effort (effort must NOT produce --effort or --thinking)
	argv, err := BuildCommand(LaunchOpts{
		Harness:  "qwen",
		Model:    "Qwen/Qwen4-35B-A3B",
		Effort:   "high",
		Yolo:     true,
		Headless: true,
		Prompt:   "Build r-rain-window",
	})
	if err != nil {
		t.Fatalf("qwen headless BuildCommand: %v", err)
	}
	wantHeadless := []string{"qwen", "--auth-type=openai", "--model=Qwen/Qwen4-35B-A3B", "--approval-mode=yolo", "--prompt=Build r-rain-window"}
	if !slices.Equal(argv, wantHeadless) {
		t.Fatalf("qwen headless got %v, want %v", argv, wantHeadless)
	}

	// 2. Interactive + yolo via qwen-code alias
	argv, err = BuildCommand(LaunchOpts{
		Harness:  "qwen-code",
		Model:    "local-qwen",
		Effort:   "xhigh",
		Yolo:     true,
		Headless: false,
		Prompt:   "Build dusk-regatta",
	})
	if err != nil {
		t.Fatalf("qwen-code interactive BuildCommand: %v", err)
	}
	wantInteractive := []string{"qwen", "--auth-type=openai", "--model=local-qwen", "--approval-mode=yolo", "--prompt-interactive=Build dusk-regatta"}
	if !slices.Equal(argv, wantInteractive) {
		t.Fatalf("qwen-code interactive got %v, want %v", argv, wantInteractive)
	}

	// 3. Option-like prompt values stay bound to --prompt= / --prompt-interactive=
	argv, err = BuildCommand(LaunchOpts{
		Harness:  "qwen",
		Headless: true,
		Prompt:   "--version",
	})
	if err != nil {
		t.Fatalf("qwen headless option-like prompt: %v", err)
	}
	if want := []string{"qwen", "--auth-type=openai", "--prompt=--version"}; !slices.Equal(argv, want) {
		t.Fatalf("qwen headless option-like prompt got %v, want %v", argv, want)
	}

	argv, err = BuildCommand(LaunchOpts{
		Harness:  "qwen",
		Headless: false,
		Prompt:   "--version",
	})
	if err != nil {
		t.Fatalf("qwen interactive option-like prompt: %v", err)
	}
	if want := []string{"qwen", "--auth-type=openai", "--prompt-interactive=--version"}; !slices.Equal(argv, want) {
		t.Fatalf("qwen interactive option-like prompt got %v, want %v", argv, want)
	}

	// 4. Empty/whitespace prompt in headless mode returns explicit error
	if _, err := BuildCommand(LaunchOpts{Harness: "qwen", Headless: true, Prompt: "   "}); err == nil {
		t.Fatal("expected error for qwen headless mode with empty prompt")
	}

	// 5. QWEN_AUTH_TYPE override
	t.Setenv("QWEN_AUTH_TYPE", "qwen-oauth")
	argv, err = BuildCommand(LaunchOpts{
		Harness:  "qwen",
		Headless: true,
		Prompt:   "hi",
	})
	if err != nil {
		t.Fatalf("qwen auth override BuildCommand: %v", err)
	}
	wantOverride := []string{"qwen", "--auth-type=qwen-oauth", "--prompt=hi"}
	if !slices.Equal(argv, wantOverride) {
		t.Fatalf("qwen auth override got %v, want %v", argv, wantOverride)
	}

	// 6. Lookup normalizes aliases & DefaultEfforts returns nil for qwen
	if info, ok := Lookup("qwen-code"); !ok || info.ID != "qwen" || info.Binary != "qwen" {
		t.Fatalf("Lookup(qwen-code) = (%+v, %v), want ID=qwen", info, ok)
	}
	if info, ok := Lookup("alex-harness"); !ok || info.ID != "alex" || info.Binary != "alex-harness" {
		t.Fatalf("Lookup(alex-harness) = (%+v, %v), want ID=alex", info, ok)
	}
	if eff := DefaultEfforts("qwen"); eff != nil {
		t.Fatalf("DefaultEfforts(qwen) = %v, want nil", eff)
	}
	if eff := DefaultEfforts("qwen-code"); eff != nil {
		t.Fatalf("DefaultEfforts(qwen-code) = %v, want nil", eff)
	}
}

func TestDetectQwenModels(t *testing.T) {
	tmp := t.TempDir()
	settingsPath := filepath.Join(tmp, "settings.json")
	settingsJSON := "\xef\xbb\xbf" + `{
  // JSONC single-line comment with "quotes"
  "modelProviders": {
    /* block comment before openai providers */
    "openai": [
      {"id": "Qwen/Qwen4-35B-A3B", "name": "Qwen4 35B \"Local\" \\", "baseUrl": "http://127.0.0.1:8000/v1",},
      {"id": "Qwen/Qwen4-Coder", "name": "Qwen4 Coder", "baseUrl": "http://localhost:8001/v1"},
      {"id": "Qwen/Qwen4-35B-A3B", "name": "Duplicate Entry"}, // trailing comma in array
    ],
  },
  "model": {
    "name": "Qwen/Qwen4-Default",
  },
}`
	if err := os.WriteFile(settingsPath, []byte(settingsJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QWEN_AUTH_TYPE", "")
	t.Setenv("QWEN_SETTINGS_PATH", settingsPath)
	t.Setenv("OPENAI_MODEL", "Qwen/Qwen4-EnvOverride")

	got := DetectModels(context.Background(), "qwen-code")
	wantIDs := []string{
		"Qwen/Qwen4-35B-A3B",
		"Qwen/Qwen4-Coder",
		"Qwen/Qwen4-Default",
		"Qwen/Qwen4-EnvOverride",
	}
	if len(got) != len(wantIDs) {
		t.Fatalf("DetectModels(qwen-code) returned %d models (%+v), want %d", len(got), got, len(wantIDs))
	}
	for i, id := range wantIDs {
		if got[i].ID != id {
			t.Fatalf("model[%d].ID = %q, want %q", i, got[i].ID, id)
		}
	}

	// Clean fallback when settings file does not exist and OPENAI_MODEL is unset.
	t.Setenv("QWEN_SETTINGS_PATH", filepath.Join(tmp, "missing.json"))
	t.Setenv("OPENAI_MODEL", "")
	if empty := DetectModels(context.Background(), "qwen"); len(empty) != 0 {
		t.Fatalf("expected empty model list for missing settings, got %+v", empty)
	}
}
