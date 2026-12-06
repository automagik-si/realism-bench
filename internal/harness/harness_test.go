package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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
	t.Setenv("QWEN_HOME", tmp)
	t.Setenv("QWEN_MODEL", "")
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

	// Clean fallback when settings file does not exist and OPENAI_MODEL/QWEN_MODEL are unset.
	t.Setenv("QWEN_HOME", filepath.Join(tmp, "missing-dir"))
	t.Setenv("OPENAI_MODEL", "")
	t.Setenv("QWEN_MODEL", "")
	if empty := DetectModels(context.Background(), "qwen"); len(empty) != 0 {
		t.Fatalf("expected empty model list for missing settings, got %+v", empty)
	}
}

func TestQwenHomeProviderProtocolAndRuntimeDir(t *testing.T) {
	home := t.TempDir()
	qwenHome := filepath.Join(t.TempDir(), "custom-qwen-home")
	if err := os.MkdirAll(qwenHome, 0o755); err != nil {
		t.Fatal(err)
	}
	settingsJSON := `{
  "providerProtocol": {
    "my-custom-vllm": "openai",
    "ignored-oauth": "qwen-oauth"
  },
  "modelProviders": {
    "my-custom-vllm": [
      {"id": "custom/qwen-local", "name": "Custom Local", "baseUrl": "http://127.0.0.1:8123/v1"}
    ],
    "ignored-oauth": [
      {"id": "should-not-appear", "baseUrl": "http://127.0.0.1:9999/v1"}
    ]
  },
  "model": {"name": "settings-default"},
  "security": {"auth": {"baseUrl": "http://127.0.0.1:8080/v1"}},
  "advanced": {"runtimeOutputDir": "~/qwen-runtime-out"}
}`
	if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(settingsJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", home)
	t.Setenv("QWEN_HOME", qwenHome)
	t.Setenv("QWEN_RUNTIME_DIR", "")
	t.Setenv("QWEN_AUTH_TYPE", "")
	t.Setenv("OPENAI_MODEL", "")
	t.Setenv("QWEN_MODEL", "env-qwen-model")
	t.Setenv("OPENAI_BASE_URL", "")

	// 1. QWEN_HOME + providerProtocol + QWEN_MODEL discovered by DetectModels
	got := DetectModels(context.Background(), "qwen")
	wantIDs := []string{"custom/qwen-local", "settings-default", "env-qwen-model"}
	if len(got) != len(wantIDs) {
		t.Fatalf("DetectModels with QWEN_HOME + providerProtocol = %+v, want %v", got, wantIDs)
	}
	for i, id := range wantIDs {
		if got[i].ID != id {
			t.Fatalf("model[%d].ID = %q, want %q", i, got[i].ID, id)
		}
	}

	// 2. QwenRuntimeDir honors advanced.runtimeOutputDir with ~/ expansion when QWEN_RUNTIME_DIR is unset
	wantRuntime := filepath.Join(home, "qwen-runtime-out")
	if gotRT := QwenRuntimeDir(); gotRT != wantRuntime {
		t.Fatalf("QwenRuntimeDir() = %q, want %q", gotRT, wantRuntime)
	}

	// 3. ResolveQwenActiveEndpoint: providerProtocol match, saved settings.model.name > env vars, security.auth.baseUrl fallback
	cfg, err := ReadQwenSettings()
	if err != nil {
		t.Fatalf("ReadQwenSettings: %v", err)
	}
	_, mid, base, ok := ResolveQwenActiveEndpoint("custom/qwen-local", cfg)
	if !ok || mid != "custom/qwen-local" || base != "http://127.0.0.1:8123/v1" {
		t.Fatalf("ResolveQwenActiveEndpoint(custom/qwen-local) = (%q, %q, %v)", mid, base, ok)
	}
	// Exact case-sensitive match only: case mismatch does not match custom/qwen-local; falls through to security.auth.baseUrl
	_, _, base, ok = ResolveQwenActiveEndpoint("CUSTOM/QWEN-LOCAL", cfg)
	if !ok || base != "http://127.0.0.1:8080/v1" {
		t.Fatalf("ResolveQwenActiveEndpoint(case mismatch) = (%q, %v), want security.auth.baseUrl", base, ok)
	}
	// Saved settings.model.name takes precedence over QWEN_MODEL and OPENAI_MODEL when no CLI --model is given
	t.Setenv("OPENAI_MODEL", "custom/qwen-local")
	_, mid, base, ok = ResolveQwenActiveEndpoint("", cfg)
	if !ok || mid != "settings-default" || base != "http://127.0.0.1:8080/v1" {
		t.Fatalf("ResolveQwenActiveEndpoint(empty, saved>env) = (%q, %q, %v), want (settings-default, http://127.0.0.1:8080/v1, true)", mid, base, ok)
	}
	// When settings.model.name is empty, OPENAI_MODEL beats QWEN_MODEL
	cfgNoSaved := cfg
	cfgNoSaved.Model.Name = ""
	_, mid, base, ok = ResolveQwenActiveEndpoint("", cfgNoSaved)
	if !ok || mid != "custom/qwen-local" || base != "http://127.0.0.1:8123/v1" {
		t.Fatalf("ResolveQwenActiveEndpoint(no saved, OPENAI_MODEL>QWEN_MODEL) = (%q, %q, %v)", mid, base, ok)
	}
	t.Setenv("OPENAI_MODEL", "")
	_, mid, base, ok = ResolveQwenActiveEndpoint("", cfgNoSaved)
	if !ok || mid != "env-qwen-model" || base != "http://127.0.0.1:8080/v1" {
		t.Fatalf("ResolveQwenActiveEndpoint(no saved, QWEN_MODEL) = (%q, %q, %v)", mid, base, ok)
	}
}

func TestQwen0295ResolveCliGenerationConfigAndPaths(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_HOME", "")
		t.Setenv("QWEN_RUNTIME_DIR", "")
		t.Setenv("QWEN_AUTH_TYPE", "")
		t.Setenv("OPENAI_MODEL", "")
		t.Setenv("QWEN_MODEL", "")
		t.Setenv("OPENAI_BASE_URL", "")
		t.Setenv("ANTHROPIC_BASE_URL", "")
		t.Setenv("ANTHROPIC_MODEL", "")
	}

	t.Run("saved model with runtime snapshot prefix beats OPENAI_MODEL", func(t *testing.T) {
		clearEnv(t)
		var cfg QwenSettings
		raw := `{
  "modelProviders": {
    "openai": [
      {"id": "saved-cloud", "baseUrl": "https://api.example.com/v1"},
      {"id": "env-local", "baseUrl": "http://127.0.0.1:8000/v1"}
    ]
  },
  "model": {"name": "$runtime|snap1|$runtime|snap2|saved-cloud"}
}`
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OPENAI_MODEL", "env-local")
		t.Setenv("QWEN_MODEL", "env-local")

		authType, mid, base, ok := ResolveQwenActiveEndpoint("", cfg)
		if !ok || authType != "openai" || mid != "saved-cloud" || base != "https://api.example.com/v1" {
			t.Fatalf("got (%q, %q, %q, %v), want (openai, saved-cloud, https://api.example.com/v1, true)", authType, mid, base, ok)
		}
		// Explicit CLI --model still beats saved model
		authType, mid, base, ok = ResolveQwenActiveEndpoint("env-local", cfg)
		if !ok || authType != "openai" || mid != "env-local" || base != "http://127.0.0.1:8000/v1" {
			t.Fatalf("CLI override got (%q, %q, %q, %v)", authType, mid, base, ok)
		}
	})

	t.Run("wireApi responses switches authType from openai to openai-responses", func(t *testing.T) {
		clearEnv(t)
		var cfg QwenSettings
		raw := `{
  "modelProviders": {
    "openai": [
      {"id": "resp-model", "wireApi": "responses", "baseUrl": "http://127.0.0.1:8400/v1"}
    ]
  },
  "model": {"name": "resp-model"}
}`
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatal(err)
		}
		authType, mid, base, ok := ResolveQwenActiveEndpoint("", cfg)
		if !ok || authType != "openai-responses" || mid != "resp-model" || base != "http://127.0.0.1:8400/v1" {
			t.Fatalf("got (%q, %q, %q, %v), want (openai-responses, resp-model, http://127.0.0.1:8400/v1, true)", authType, mid, base, ok)
		}
	})

	t.Run("duplicate model ID disambiguated by saved model.baseUrl", func(t *testing.T) {
		clearEnv(t)
		var cfg QwenSettings
		raw := `{
  "modelProviders": {
    "openai": [
      {"id": "shared-model", "baseUrl": "http://127.0.0.1:8000/v1"},
      {"id": "shared-model", "baseUrl": "https://api.example.com/v1"}
    ]
  },
  "model": {"name": "shared-model", "baseUrl": "https://api.example.com/v1"}
}`
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatal(err)
		}
		// From settings: saved model.baseUrl selects the second (remote) duplicate!
		authType, mid, base, ok := ResolveQwenActiveEndpoint("", cfg)
		if !ok || authType != "openai" || mid != "shared-model" || base != "https://api.example.com/v1" {
			t.Fatalf("settings disambiguation got (%q, %q, %q, %v), want remote baseUrl", authType, mid, base, ok)
		}
		// From CLI --model: first entry in declaration order wins!
		authType, mid, base, ok = ResolveQwenActiveEndpoint("shared-model", cfg)
		if !ok || authType != "openai" || mid != "shared-model" || base != "http://127.0.0.1:8000/v1" {
			t.Fatalf("CLI declaration order got (%q, %q, %q, %v), want first entry http://127.0.0.1:8000/v1", authType, mid, base, ok)
		}
	})

	t.Run("exact JSON declaration order for modelProviders beats alphabetical order", func(t *testing.T) {
		clearEnv(t)
		var cfg QwenSettings
		raw := `{
  "providerProtocol": {
    "z-first": "openai",
    "a-second": "openai"
  },
  "modelProviders": {
    "z-first": [
      {"id": "dup-model", "baseUrl": "https://z-first.example.com/v1"}
    ],
    "a-second": [
      {"id": "dup-model", "baseUrl": "http://127.0.0.1:8000/v1"}
    ]
  }
}`
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatal(err)
		}
		_, mid, base, ok := ResolveQwenActiveEndpoint("dup-model", cfg)
		if !ok || mid != "dup-model" || base != "https://z-first.example.com/v1" {
			t.Fatalf("declaration order got (%q, %q, %v), want z-first https://z-first.example.com/v1", mid, base, ok)
		}
	})

	t.Run("built-in provider name overridden by explicit providerProtocol", func(t *testing.T) {
		clearEnv(t)
		var cfg QwenSettings
		raw := `{
  "providerProtocol": {
    "openai": "anthropic"
  },
  "modelProviders": {
    "openai": [
      {"id": "override-model", "baseUrl": "https://anthropic.example.com/v1"}
    ]
  }
}`
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatal(err)
		}
		// Under default authType=openai, "openai" provider was remapped to "anthropic", so it must NOT match!
		_, _, base, ok := ResolveQwenActiveEndpoint("override-model", cfg)
		if ok || base != "" {
			t.Fatalf("expected openai provider remapped to anthropic NOT to match authType=openai, got (%q, %v)", base, ok)
		}
		// Under authType=anthropic, it MUST match!
		t.Setenv("QWEN_AUTH_TYPE", "anthropic")
		authType, mid, base, ok := ResolveQwenActiveEndpoint("override-model", cfg)
		if !ok || authType != "anthropic" || mid != "override-model" || base != "https://anthropic.example.com/v1" {
			t.Fatalf("remapped anthropic got (%q, %q, %q, %v)", authType, mid, base, ok)
		}
	})

	t.Run("tilde expansion and relative CWD resolution for QWEN_HOME, QWEN_RUNTIME_DIR, runtimeOutputDir", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		workDir := t.TempDir()
		t.Setenv("HOME", home)

		// 1. Tilde expansion for QWEN_RUNTIME_DIR
		t.Setenv("QWEN_RUNTIME_DIR", "~/runtime")
		if got := QwenRuntimeDirWithCWD(workDir); got != filepath.Join(home, "runtime") {
			t.Fatalf("QWEN_RUNTIME_DIR=~/runtime -> %q, want %q", got, filepath.Join(home, "runtime"))
		}

		// 2. Relative QWEN_RUNTIME_DIR resolved against workDir
		t.Setenv("QWEN_RUNTIME_DIR", "rel-runtime")
		if got := QwenRuntimeDirWithCWD(workDir); got != filepath.Join(workDir, "rel-runtime") {
			t.Fatalf("QWEN_RUNTIME_DIR=rel-runtime -> %q, want %q", got, filepath.Join(workDir, "rel-runtime"))
		}

		// 3. Relative QWEN_HOME and relative advanced.runtimeOutputDir resolved against workDir
		t.Setenv("QWEN_RUNTIME_DIR", "")
		t.Setenv("QWEN_HOME", "./rel-qwen")
		qwenDir := filepath.Join(workDir, "rel-qwen")
		if err := os.MkdirAll(qwenDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(qwenDir, "settings.json"), []byte(`{"advanced":{"runtimeOutputDir":"./rel-rt"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := GlobalQwenDirWithCWD(workDir); got != qwenDir {
			t.Fatalf("GlobalQwenDirWithCWD = %q, want %q", got, qwenDir)
		}
		if got := QwenRuntimeDirWithCWD(workDir); got != filepath.Join(workDir, "rel-rt") {
			t.Fatalf("advanced.runtimeOutputDir=./rel-rt -> %q, want %q", got, filepath.Join(workDir, "rel-rt"))
		}

		// 4. Tilde expansion for QWEN_HOME
		t.Setenv("QWEN_HOME", "~/my-qwen")
		if got := GlobalQwenDirWithCWD(workDir); got != filepath.Join(home, "my-qwen") {
			t.Fatalf("QWEN_HOME=~/my-qwen -> %q, want %q", got, filepath.Join(home, "my-qwen"))
		}

		// 5. Nested tilde backslash paths resolve to <home>/logs/qwen on Unix
		t.Setenv("QWEN_RUNTIME_DIR", `~\logs\qwen`)
		if got := QwenRuntimeDirWithCWD(workDir); got != filepath.Join(home, "logs", "qwen") {
			t.Fatalf(`QWEN_RUNTIME_DIR=~\logs\qwen -> %q, want %q`, got, filepath.Join(home, "logs", "qwen"))
		}
		t.Setenv("QWEN_RUNTIME_DIR", "")
		t.Setenv("QWEN_HOME", `~\cfg\qwen`)
		if got := GlobalQwenDirWithCWD(workDir); got != filepath.Join(home, "cfg", "qwen") {
			t.Fatalf(`QWEN_HOME=~\cfg\qwen -> %q, want %q`, got, filepath.Join(home, "cfg", "qwen"))
		}
	})

	t.Run("wireApi chat-completions under openai-responses matches CLI openai (and typo chat does not)", func(t *testing.T) {
		clearEnv(t)
		var cfg QwenSettings
		raw := `{
  "modelProviders": {
    "openai-responses": [
      {"id": "dup-resp", "baseUrl": "https://resp.example.com/v1"},
      {"id": "dup-resp", "wireApi": "chat-completions", "baseUrl": "http://127.0.0.1:8000/v1"}
    ]
  }
}`
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatal(err)
		}
		authType, mid, base, ok := ResolveQwenActiveEndpoint("dup-resp", cfg)
		if !ok || authType != "openai" || mid != "dup-resp" || base != "http://127.0.0.1:8000/v1" {
			t.Fatalf("chat-completions got (%q, %q, %q, %v), want (openai, dup-resp, http://127.0.0.1:8000/v1, true)", authType, mid, base, ok)
		}

		// Verify invalid wireApi "chat" fails fast during OpenAI selection (matching Qwen 0.29.5 resolveCliGenerationConfig throwing).
		var badCfg QwenSettings
		badRaw := `{
  "modelProviders": {
    "openai-responses": [
      {"id": "dup-resp", "baseUrl": "https://resp.example.com/v1"},
      {"id": "dup-resp", "wireApi": "chat", "baseUrl": "http://127.0.0.1:8000/v1"}
    ]
  }
}`
		if err := json.Unmarshal([]byte(badRaw), &badCfg); err != nil {
			t.Fatal(err)
		}
		authType, mid, base, ok = ResolveQwenActiveEndpoint("dup-resp", badCfg)
		if ok || authType != "" || mid != "" || base != "" {
			t.Fatalf("legacy chat typo got (%q, %q, %q, %v), want fail-fast empty (\"\", \"\", \"\", false)", authType, mid, base, ok)
		}
	})

	t.Run("ECMA-262 Object.entries key order puts array-index keys before non-index keys", func(t *testing.T) {
		clearEnv(t)
		var cfg QwenSettings
		raw := `{
  "providerProtocol": {
    "z": "openai",
    "10": "openai",
    "1": "openai",
    "2": "openai"
  },
  "modelProviders": {
    "z": [
      {"id": "idx-model", "baseUrl": "https://z.example.com/v1"}
    ],
    "10": [
      {"id": "idx-model", "baseUrl": "https://ten.example.com/v1"}
    ],
    "1": [
      {"id": "idx-model", "baseUrl": "http://127.0.0.1:8001/v1"}
    ],
    "2": [
      {"id": "idx-model", "baseUrl": "http://127.0.0.1:8002/v1"}
    ]
  }
}`
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatal(err)
		}
		if len(cfg.ModelProviders) != 4 ||
			cfg.ModelProviders[0].ProviderID != "1" ||
			cfg.ModelProviders[1].ProviderID != "2" ||
			cfg.ModelProviders[2].ProviderID != "10" ||
			cfg.ModelProviders[3].ProviderID != "z" {
			t.Fatalf("unexpected provider key order: %+v", cfg.ModelProviders)
		}
		_, mid, base, ok := ResolveQwenActiveEndpoint("idx-model", cfg)
		if !ok || mid != "idx-model" || base != "http://127.0.0.1:8001/v1" {
			t.Fatalf("expected array-index key '1' selected first, got (%q, %q, %v)", mid, base, ok)
		}
	})

	t.Run("explicit model.baseUrl null selects provider entry with no baseUrl and falls through to OPENAI_BASE_URL", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:9000/v1")
		var cfg QwenSettings
		raw := `{
  "modelProviders": {
    "openai": [
      {"id": "shared-null", "baseUrl": "https://remote.example.com/v1"},
      {"id": "shared-null", "wireApi": "responses"}
    ]
  },
  "model": {"name": "shared-null", "baseUrl": null}
}`
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatal(err)
		}
		if !cfg.Model.BaseURL.Set || !cfg.Model.BaseURL.Null || cfg.Model.BaseURL.Value != "" {
			t.Fatalf("unexpected tri-state BaseURL: %+v", cfg.Model.BaseURL)
		}
		authType, mid, base, ok := ResolveQwenActiveEndpoint("", cfg)
		if !ok || authType != "openai-responses" || mid != "shared-null" || base != "http://127.0.0.1:9000/v1" {
			t.Fatalf("explicit null baseUrl got (%q, %q, %q, %v), want (openai-responses, shared-null, http://127.0.0.1:9000/v1, true)", authType, mid, base, ok)
		}

		// Contrast: omitted model.baseUrl keeps first entry (openai + remote baseUrl).
		var omittedCfg QwenSettings
		omittedRaw := `{
  "modelProviders": {
    "openai": [
      {"id": "shared-null", "baseUrl": "https://remote.example.com/v1"},
      {"id": "shared-null", "wireApi": "responses"}
    ]
  },
  "model": {"name": "shared-null"}
}`
		if err := json.Unmarshal([]byte(omittedRaw), &omittedCfg); err != nil {
			t.Fatal(err)
		}
		if omittedCfg.Model.BaseURL.Set {
			t.Fatalf("expected omitted BaseURL.Set=false, got %+v", omittedCfg.Model.BaseURL)
		}
		authType, mid, base, ok = ResolveQwenActiveEndpoint("", omittedCfg)
		if !ok || authType != "openai" || mid != "shared-null" || base != "https://remote.example.com/v1" {
			t.Fatalf("omitted baseUrl got (%q, %q, %q, %v), want (openai, shared-null, https://remote.example.com/v1, true)", authType, mid, base, ok)
		}
	})

	t.Run("settings env interpolation resolves $VAR and ${VAR} for baseUrl and runtimeOutputDir", func(t *testing.T) {
		clearEnv(t)
		qwenHome := t.TempDir()
		rtDir := filepath.Join(t.TempDir(), "rt-out")
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_TEST_BASE", "http://127.0.0.1:8123/v1")
		t.Setenv("QWEN_TEST_RT", rtDir)
		t.Setenv("SESSION_ID", "should-not-expand")
		t.Setenv("QWEN_CODE_SESSION_ID", "should-not-expand-2")
		t.Setenv("QWEN_UNSET_PLACEHOLDER", "")
		_ = os.Unsetenv("QWEN_UNSET_PLACEHOLDER")

		raw := `{
  "modelProviders": {
    "openai": [
      {"id": "env-model", "baseUrl": "${QWEN_TEST_BASE}"},
      {"id": "unset-model", "baseUrl": "$QWEN_UNSET_PLACEHOLDER"}
    ]
  },
  "model": {"name": "env-model", "baseUrl": "$QWEN_TEST_BASE"},
  "advanced": {"runtimeOutputDir": "$QWEN_TEST_RT/$SESSION_ID/${QWEN_CODE_SESSION_ID}"}
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}

		authType, mid, base, ok := ResolveQwenActiveEndpointWithCWD("", "")
		if !ok || authType != "openai" || mid != "env-model" || base != "http://127.0.0.1:8123/v1" {
			t.Fatalf("interpolated baseUrl got (%q, %q, %q, %v)", authType, mid, base, ok)
		}

		// Unset placeholder is preserved verbatim.
		_, _, unsetBase, ok := ResolveQwenActiveEndpointWithCWD("unset-model", "")
		if !ok || unsetBase != "$QWEN_UNSET_PLACEHOLDER" {
			t.Fatalf("unset placeholder got (%q, %v), want ($QWEN_UNSET_PLACEHOLDER, true)", unsetBase, ok)
		}

		// runtimeOutputDir interpolates $QWEN_TEST_RT while leaving $SESSION_ID / ${QWEN_CODE_SESSION_ID} intact.
		gotRT := QwenRuntimeDirWithCWD("")
		wantRT := filepath.Join(rtDir, "$SESSION_ID", "${QWEN_CODE_SESSION_ID}")
		if gotRT != wantRT {
			t.Fatalf("QwenRuntimeDirWithCWD = %q, want %q", gotRT, wantRT)
		}
	})

	t.Run("falsy saved model.baseUrl (null and empty string) takes first ID match in provider lookup", func(t *testing.T) {
		clearEnv(t)
		for _, tc := range []struct {
			name    string
			baseVal string
		}{
			{name: "null", baseVal: "null"},
			{name: "empty", baseVal: `""`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var cfg QwenSettings
				raw := fmt.Sprintf(`{
  "modelProviders": {
    "openai": [
      {"id": "dup-openai", "baseUrl": "https://remote.example.com/v1"},
      {"id": "dup-openai"}
    ]
  },
  "model": {"name": "dup-openai", "baseUrl": %s}
}`, tc.baseVal)
				if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
					t.Fatal(err)
				}
				authType, mid, base, ok := ResolveQwenActiveEndpoint("", cfg)
				if !ok || authType != "openai" || mid != "dup-openai" || base != "https://remote.example.com/v1" {
					t.Fatalf("saved baseUrl=%s got (%q, %q, %q, %v), want (openai, dup-openai, https://remote.example.com/v1, true)",
						tc.baseVal, authType, mid, base, ok)
				}
			})
		}
	})

	t.Run("invalid wireApi is rejected in both DetectModels and ResolveQwenActiveEndpoint", func(t *testing.T) {
		clearEnv(t)
		qwenHome := t.TempDir()
		t.Setenv("QWEN_HOME", qwenHome)
		raw := `{
  "modelProviders": {
    "openai": [
      {"id": "bad-wire-model", "wireApi": "chat", "baseUrl": "http://127.0.0.1:8000/v1"},
      {"id": "good-wire-model", "wireApi": "chat-completions", "baseUrl": "http://127.0.0.1:8001/v1"}
    ]
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		models := DetectModels(context.Background(), "qwen")
		foundBad := false
		foundGood := false
		for _, m := range models {
			if m.ID == "bad-wire-model" {
				foundBad = true
			}
			if m.ID == "good-wire-model" {
				foundGood = true
			}
		}
		if foundBad {
			t.Fatalf("expected invalid wireApi=chat model to be rejected by DetectModels, got %+v", models)
		}
		if !foundGood {
			t.Fatalf("expected valid wireApi=chat-completions model to be discovered by DetectModels, got %+v", models)
		}
		// Endpoint selection fails fast on any invalid wireApi entry in modelProviders (matching Qwen 0.29.5 resolveCliGenerationConfig).
		_, _, base, ok := ResolveQwenActiveEndpointWithCWD("bad-wire-model", "")
		if ok || base != "" {
			t.Fatalf("expected invalid wireApi=chat model to fail fast in endpoint selection, got (%q, %v)", base, ok)
		}
		_, _, base, ok = ResolveQwenActiveEndpointWithCWD("good-wire-model", "")
		if ok || base != "" {
			t.Fatalf("expected sibling invalid wireApi=chat entry to fail fast OpenAI selection, got (%q, %v)", base, ok)
		}
		// Once the invalid sibling is removed, valid wireApi=chat-completions resolves cleanly.
		validOnly := `{
  "modelProviders": {
    "openai": [
      {"id": "good-wire-model", "wireApi": "chat-completions", "baseUrl": "http://127.0.0.1:8001/v1"}
    ]
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(validOnly), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, base, ok = ResolveQwenActiveEndpointWithCWD("good-wire-model", "")
		if !ok || base != "http://127.0.0.1:8001/v1" {
			t.Fatalf("valid wireApi=chat-completions endpoint got (%q, %v), want (http://127.0.0.1:8001/v1, true)", base, ok)
		}
	})

	t.Run("home .env fallback and protected env var list", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, "custom-qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_DOTENV_ONLY_URL", "")
		_ = os.Unsetenv("QWEN_DOTENV_ONLY_URL")
		t.Setenv("QWEN_HOME_DOTENV_IGNORED", "")
		_ = os.Unsetenv("QWEN_HOME_DOTENV_IGNORED")

		// Protected vars set in process env must NEVER expand (case-insensitively).
		t.Setenv("qwen_server_token", "secret-server-tok")
		t.Setenv("QWEN_DAEMON_TOKEN", "secret-daemon-tok")
		t.Setenv("QWEN_CODE_EXTERNAL_TOOL_GUARD_TOKEN", "secret-guard-tok")
		t.Setenv("QWEN_MANAGED_RUNTIME_BROKER_TOKEN", "secret-broker-tok")
		t.Setenv("QWEN_CODE_PRIVATE_ACP_CAPABILITY", "secret-acp-cap")

		dotenvBody := "# comment line\nexport QWEN_DOTENV_ONLY_URL=\"http://localhost:9000/v1\"\n"
		if err := os.WriteFile(filepath.Join(qwenHome, ".env"), []byte(dotenvBody), 0o644); err != nil {
			t.Fatal(err)
		}
		// Parent ~/.env must NOT be read when QWEN_HOME is explicitly set.
		if err := os.WriteFile(filepath.Join(home, ".env"), []byte("QWEN_HOME_DOTENV_IGNORED=http://localhost:9999/v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		settingsRaw := `{
  "modelProviders": {
    "openai": [
      {"id": "dotenv-model", "baseUrl": "$QWEN_DOTENV_ONLY_URL"},
      {"id": "ignored-home-dotenv", "baseUrl": "$QWEN_HOME_DOTENV_IGNORED"}
    ]
  },
  "advanced": {
    "runtimeOutputDir": "/tmp/rt/$qwen_server_token/${QWEN_DAEMON_TOKEN}/${QWEN_CODE_EXTERNAL_TOOL_GUARD_TOKEN}/${QWEN_MANAGED_RUNTIME_BROKER_TOKEN}/${QWEN_CODE_PRIVATE_ACP_CAPABILITY}"
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(settingsRaw), 0o644); err != nil {
			t.Fatal(err)
		}

		_, _, base, ok := ResolveQwenActiveEndpointWithCWD("dotenv-model", "")
		if !ok || base != "http://localhost:9000/v1" {
			t.Fatalf("QWEN_HOME/.env fallback got (%q, %v), want (http://localhost:9000/v1, true)", base, ok)
		}
		_, _, ignoredBase, ok := ResolveQwenActiveEndpointWithCWD("ignored-home-dotenv", "")
		if !ok || ignoredBase != "$QWEN_HOME_DOTENV_IGNORED" {
			t.Fatalf("expected ~/.env NOT read when QWEN_HOME set, got (%q, %v)", ignoredBase, ok)
		}
		cfg, err := LoadEffectiveQwenSettings("")
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettings: %v", err)
		}
		wantProtected := "/tmp/rt/$qwen_server_token/${QWEN_DAEMON_TOKEN}/${QWEN_CODE_EXTERNAL_TOOL_GUARD_TOKEN}/${QWEN_MANAGED_RUNTIME_BROKER_TOKEN}/${QWEN_CODE_PRIVATE_ACP_CAPABILITY}"
		if cfg.Advanced.RuntimeOutputDir != wantProtected {
			t.Fatalf("protected vars expanded unexpectedly: got %q, want %q", cfg.Advanced.RuntimeOutputDir, wantProtected)
		}

		// When QWEN_HOME is unset, ~/.qwen/.env beats ~/.env and ~/.env still works as fallback.
		t.Setenv("QWEN_HOME", "")
		dotQwen := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(dotQwen, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dotQwen, "settings.json"), []byte(settingsRaw), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, homeFallbackBase, ok := ResolveQwenActiveEndpointWithCWD("ignored-home-dotenv", "")
		if !ok || homeFallbackBase != "http://localhost:9999/v1" {
			t.Fatalf("~/.env fallback when QWEN_HOME unset got (%q, %v), want (http://localhost:9999/v1, true)", homeFallbackBase, ok)
		}
	})

	t.Run("trusted workspace .qwen/settings.json merges over user settings; untrusted is ignored", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		wsDir := filepath.Join(t.TempDir(), "project")
		wsQwen := filepath.Join(wsDir, ".qwen")
		for _, d := range []string{qwenHome, wsQwen} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)

		userRaw := `{
  "modelProviders": {
    "openai": [
      {"id": "user-model", "baseUrl": "https://api.example.com/v1"}
    ]
  },
  "model": {"name": "user-model"},
  "advanced": {"runtimeOutputDir": "user-logs"}
}`
		wsRaw := `{
  "modelProviders": {
    "openai": [
      {"id": "ws-model", "baseUrl": "http://127.0.0.1:8088/v1"}
    ]
  },
  "model": {"name": "ws-model"},
  "advanced": {"runtimeOutputDir": "workspace-logs"}
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userRaw), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsQwen, "settings.json"), []byte(wsRaw), 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. Default folderTrust.enabled=false -> workspace IS trusted and overrides model, endpoint, and runtimeOutputDir.
		authType, mid, base, ok := ResolveQwenActiveEndpointWithCWD("", wsDir)
		if !ok || authType != "openai" || mid != "ws-model" || base != "http://127.0.0.1:8088/v1" {
			t.Fatalf("trusted default workspace got (%q, %q, %q, %v), want (openai, ws-model, http://127.0.0.1:8088/v1, true)", authType, mid, base, ok)
		}
		if gotRT := QwenRuntimeDirWithCWD(wsDir); gotRT != filepath.Join(wsDir, "workspace-logs") {
			t.Fatalf("trusted workspace runtimeDir = %q, want %q", gotRT, filepath.Join(wsDir, "workspace-logs"))
		}

		// 2. Enable folderTrust with no trustedFolders.json -> untrusted -> keeps user settings!
		userTrustRaw := `{
  "security": {"folderTrust": {"enabled": true}},
  "modelProviders": {
    "openai": [
      {"id": "user-model", "baseUrl": "https://api.example.com/v1"}
    ]
  },
  "model": {"name": "user-model"},
  "advanced": {"runtimeOutputDir": "user-logs"}
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userTrustRaw), 0o644); err != nil {
			t.Fatal(err)
		}
		authType, mid, base, ok = ResolveQwenActiveEndpointWithCWD("", wsDir)
		if !ok || authType != "openai" || mid != "user-model" || base != "https://api.example.com/v1" {
			t.Fatalf("untrusted workspace (no rules) got (%q, %q, %q, %v), want user settings", authType, mid, base, ok)
		}
		if gotRT := QwenRuntimeDirWithCWD(wsDir); gotRT != filepath.Join(wsDir, "user-logs") {
			t.Fatalf("untrusted workspace runtimeDir = %q, want %q", gotRT, filepath.Join(wsDir, "user-logs"))
		}

		// 3. Explicit DO_NOT_TRUST overrides parent TRUST_FOLDER -> stays untrusted!
		tfRules := fmt.Sprintf(`{%q: "TRUST_FOLDER", %q: "DO_NOT_TRUST"}`, filepath.Dir(wsDir), wsDir)
		if err := os.WriteFile(filepath.Join(qwenHome, "trustedFolders.json"), []byte(tfRules), 0o644); err != nil {
			t.Fatal(err)
		}
		_, mid, base, ok = ResolveQwenActiveEndpointWithCWD("", wsDir)
		if !ok || mid != "user-model" || base != "https://api.example.com/v1" {
			t.Fatalf("DO_NOT_TRUST workspace got (%q, %q, %v), want user settings", mid, base, ok)
		}

		// 4. TRUST_FOLDER on workspace (via QWEN_CODE_TRUSTED_FOLDERS_PATH) trusts workspace again!
		customTF := filepath.Join(t.TempDir(), "custom-trust.json")
		if err := os.WriteFile(customTF, []byte(fmt.Sprintf(`{%q: "TRUST_FOLDER"}`, wsDir)), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", customTF)
		_, mid, base, ok = ResolveQwenActiveEndpointWithCWD("", wsDir)
		if !ok || mid != "ws-model" || base != "http://127.0.0.1:8088/v1" {
			t.Fatalf("explicitly trusted workspace got (%q, %q, %v), want ws-model local endpoint", mid, base, ok)
		}
		if gotRT := QwenRuntimeDirWithCWD(wsDir); gotRT != filepath.Join(wsDir, "workspace-logs") {
			t.Fatalf("explicitly trusted workspace runtimeDir = %q, want %q", gotRT, filepath.Join(wsDir, "workspace-logs"))
		}
	})

	t.Run("Finding 1: system settings & system defaults layers and folderTrust precedence", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		sysDir := t.TempDir()
		wsDir := filepath.Join(t.TempDir(), "project")
		for _, d := range []string{qwenHome, filepath.Join(wsDir, ".qwen")} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		sysSettingsPath := filepath.Join(sysDir, "settings.json")
		sysDefaultsPath := filepath.Join(sysDir, "system-defaults.json")
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysSettingsPath)
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "")

		// 1. System settings enabling folderTrust without trust grant blocks untrusted workspace model & providers.
		sysTrustRaw := `{"security": {"folderTrust": {"enabled": true}}}`
		userRaw := `{
  "modelProviders": {"openai": [{"id": "global-model", "baseUrl": "https://global.example.com/v1"}]},
  "model": {"name": "global-model"},
  "advanced": {"runtimeOutputDir": "user-logs"}
}`
		wsRaw := `{
  "modelProviders": {"openai": [{"id": "workspace-model", "baseUrl": "http://127.0.0.1:8088/v1"}]},
  "model": {"name": "workspace-model"},
  "advanced": {"runtimeOutputDir": "ws-logs"}
}`
		if err := os.WriteFile(sysSettingsPath, []byte(sysTrustRaw), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userRaw), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, ".qwen", "settings.json"), []byte(wsRaw), 0o644); err != nil {
			t.Fatal(err)
		}
		authType, mid, base, ok := ResolveQwenActiveEndpointWithCWD("", wsDir)
		if !ok || authType != "openai" || mid != "global-model" || base != "https://global.example.com/v1" {
			t.Fatalf("system folderTrust untrusted got (%q, %q, %q, %v), want global-model", authType, mid, base, ok)
		}
		if gotRT := QwenRuntimeDirWithCWD(wsDir); gotRT != filepath.Join(wsDir, "user-logs") {
			t.Fatalf("system folderTrust untrusted runtimeDir = %q, want %q", gotRT, filepath.Join(wsDir, "user-logs"))
		}

		// 2. System settings ALWAYS win over trusted workspace and user for model.name, security.auth.selectedType, modelProviders, runtimeOutputDir.
		sysOverrideRaw := `{
  "security": {"folderTrust": {"enabled": false}, "auth": {"selectedType": "anthropic"}},
  "modelProviders": {"openai": [{"id": "sys-model", "baseUrl": "https://sys.example.com/v1"}]},
  "model": {"name": "sys-model"},
  "advanced": {"runtimeOutputDir": "sys-logs"}
}`
		if err := os.WriteFile(sysSettingsPath, []byte(sysOverrideRaw), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadEffectiveQwenSettings(wsDir)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettings: %v", err)
		}
		if cfg.Model.Name != "sys-model" || cfg.Security.Auth.SelectedType != "anthropic" || cfg.Advanced.RuntimeOutputDir != "sys-logs" {
			t.Fatalf("system override got model=%q selectedType=%q runtimeDir=%q", cfg.Model.Name, cfg.Security.Auth.SelectedType, cfg.Advanced.RuntimeOutputDir)
		}
		_, mid, base, ok = ResolveQwenActiveEndpoint("", cfg)
		if !ok || mid != "sys-model" || base != "https://sys.example.com/v1" {
			t.Fatalf("system override endpoint got (%q, %q, %v), want sys-model / https://sys.example.com/v1", mid, base, ok)
		}

		// 3. System defaults (auto-discovered next to QWEN_CODE_SYSTEM_SETTINGS_PATH) supply baseUrl/provider/model when user & workspace omit them.
		emptyQwenHome := t.TempDir()
		emptyWS := t.TempDir()
		t.Setenv("QWEN_HOME", emptyQwenHome)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "nonexistent-settings.json"))
		sysDefaultsRaw := `{
  "modelProviders": {"openai": [{"id": "default-model", "baseUrl": "https://api.example.com/v1"}]},
  "model": {"name": "default-model"},
  "advanced": {"runtimeOutputDir": "default-logs"}
}`
		if err := os.WriteFile(sysDefaultsPath, []byte(sysDefaultsRaw), 0o644); err != nil {
			t.Fatal(err)
		}
		_, mid, base, ok = ResolveQwenActiveEndpointWithCWD("", emptyWS)
		if !ok || mid != "default-model" || base != "https://api.example.com/v1" {
			t.Fatalf("system-defaults fallback got (%q, %q, %v), want (default-model, https://api.example.com/v1, true)", mid, base, ok)
		}
		if gotRT := QwenRuntimeDirWithCWD(emptyWS); gotRT != filepath.Join(emptyWS, "default-logs") {
			t.Fatalf("system-defaults runtimeDir = %q, want %q", gotRT, filepath.Join(emptyWS, "default-logs"))
		}

		// 4. Explicit QWEN_CODE_SYSTEM_DEFAULTS_PATH override + user overriding system defaults.
		customDefaults := filepath.Join(t.TempDir(), "custom-defaults.json")
		if err := os.WriteFile(customDefaults, []byte(`{
  "security": {"folderTrust": {"enabled": true}},
  "modelProviders": {"openai": [{"id": "custom-def", "baseUrl": "https://custom-default.example.com/v1"}]},
  "model": {"name": "custom-def"}
}`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", customDefaults)
		_, mid, base, ok = ResolveQwenActiveEndpointWithCWD("", emptyWS)
		if !ok || mid != "custom-def" || base != "https://custom-default.example.com/v1" {
			t.Fatalf("explicit QWEN_CODE_SYSTEM_DEFAULTS_PATH got (%q, %q, %v)", mid, base, ok)
		}
		// User disabling folderTrust overrides systemDefaults folderTrust=true, allowing workspace override.
		if err := os.WriteFile(filepath.Join(emptyQwenHome, "settings.json"), []byte(`{"security": {"folderTrust": {"enabled": false}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(emptyWS, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(emptyWS, ".qwen", "settings.json"), []byte(`{"model": {"name": "ws-override"}, "modelProviders": {"openai": [{"id": "ws-override", "baseUrl": "http://127.0.0.1:8199/v1"}]}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		_, mid, base, ok = ResolveQwenActiveEndpointWithCWD("", emptyWS)
		if !ok || mid != "ws-override" || base != "http://127.0.0.1:8199/v1" {
			t.Fatalf("user folderTrust=false overriding systemDefaults got (%q, %q, %v)", mid, base, ok)
		}
	})

	t.Run("Finding 2: trusted workspace and system settings can clear inherited settings with empty string or null", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		sysDir := t.TempDir()
		wsDir := filepath.Join(t.TempDir(), "project")
		for _, d := range []string{qwenHome, filepath.Join(wsDir, ".qwen")} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "settings.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "system-defaults.json"))

		userRaw := `{
  "modelProviders": {
    "openai": [
      {"id": "dup", "baseUrl": "https://first.example.com/v1"},
      {"id": "dup", "baseUrl": "https://second.example.com/v1"}
    ]
  },
  "model": {"name": "global-model", "baseUrl": "https://second.example.com/v1"},
  "advanced": {"runtimeOutputDir": "user-logs"}
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userRaw), 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. Trusted workspace clears model.name and advanced.runtimeOutputDir with "".
		if err := os.WriteFile(filepath.Join(wsDir, ".qwen", "settings.json"), []byte(`{"model": {"name": ""}, "advanced": {"runtimeOutputDir": ""}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadEffectiveQwenSettings(wsDir)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettings: %v", err)
		}
		if cfg.Model.Name != "" {
			t.Fatalf("expected empty model.name after workspace \"\" clear, got %q", cfg.Model.Name)
		}
		if cfg.Advanced.RuntimeOutputDir != "" {
			t.Fatalf("expected empty runtimeOutputDir after workspace \"\" clear, got %q", cfg.Advanced.RuntimeOutputDir)
		}
		if gotRT := QwenRuntimeDirWithCWD(wsDir); gotRT != qwenHome {
			t.Fatalf("cleared runtimeOutputDir should fall back to globalQwenDir %q, got %q", qwenHome, gotRT)
		}

		// 2. Trusted workspace clears model.name and advanced.runtimeOutputDir with null.
		if err := os.WriteFile(filepath.Join(wsDir, ".qwen", "settings.json"), []byte(`{"model": {"name": null}, "advanced": {"runtimeOutputDir": null}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err = LoadEffectiveQwenSettings(wsDir)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettings (null): %v", err)
		}
		if cfg.Model.Name != "" || cfg.Advanced.RuntimeOutputDir != "" {
			t.Fatalf("expected empty after workspace null clear, got model=%q rt=%q", cfg.Model.Name, cfg.Advanced.RuntimeOutputDir)
		}

		// 3. Trusted workspace clearing model.baseUrl with "" vs null vs omitted.
		if err := os.WriteFile(filepath.Join(wsDir, ".qwen", "settings.json"), []byte(`{"model": {"name": "dup", "baseUrl": ""}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err = LoadEffectiveQwenSettings(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		if !cfg.Model.BaseURL.Set || cfg.Model.BaseURL.Null || cfg.Model.BaseURL.Value != "" {
			t.Fatalf("expected baseUrl Set=true Null=false Value=\"\", got %+v", cfg.Model.BaseURL)
		}
		_, _, base, ok := ResolveQwenActiveEndpoint("", cfg)
		if !ok || base != "https://first.example.com/v1" {
			t.Fatalf("empty baseUrl clear should pick first match, got (%q, %v)", base, ok)
		}

		if err := os.WriteFile(filepath.Join(wsDir, ".qwen", "settings.json"), []byte(`{"model": {"name": "dup", "baseUrl": null}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err = LoadEffectiveQwenSettings(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		if !cfg.Model.BaseURL.Set || !cfg.Model.BaseURL.Null {
			t.Fatalf("expected baseUrl Set=true Null=true, got %+v", cfg.Model.BaseURL)
		}

		// Omitted baseUrl in workspace keeps inherited user baseUrl.
		if err := os.WriteFile(filepath.Join(wsDir, ".qwen", "settings.json"), []byte(`{"model": {"name": "dup"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err = LoadEffectiveQwenSettings(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		_, _, base, ok = ResolveQwenActiveEndpoint("", cfg)
		if !ok || base != "https://second.example.com/v1" {
			t.Fatalf("omitted workspace baseUrl should preserve user baseUrl second.example.com, got (%q, %v)", base, ok)
		}

		// 4. System settings can override trusted workspace with explicit "".
		if err := os.WriteFile(filepath.Join(sysDir, "settings.json"), []byte(`{"model": {"name": ""}, "advanced": {"runtimeOutputDir": ""}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err = LoadEffectiveQwenSettings(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Model.Name != "" || cfg.Advanced.RuntimeOutputDir != "" {
			t.Fatalf("system \"\" override failed: model=%q rt=%q", cfg.Model.Name, cfg.Advanced.RuntimeOutputDir)
		}
	})

	t.Run("Finding 3: strict wireApi and providerProtocol validation in discovery and selection", func(t *testing.T) {
		clearEnv(t)
		qwenHome := t.TempDir()
		sysDir := t.TempDir()
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "settings.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "system-defaults.json"))

		// 1. Anthropic with wireApi="responses" and wireApi="chat-completions" -> excluded in discovery and rejected in selection.
		anthropicRaw := `{
  "modelProviders": {
    "anthropic": [
      {"id": "anth-resp", "wireApi": "responses", "baseUrl": "http://127.0.0.1:8000/v1"},
      {"id": "anth-chat", "wireApi": "chat-completions", "baseUrl": "http://127.0.0.1:8001/v1"},
      {"id": "anth-ok", "baseUrl": "http://127.0.0.1:8002/v1"}
    ]
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(anthropicRaw), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_AUTH_TYPE", "anthropic")
		anthModels := DetectModels(context.Background(), "qwen")
		if len(anthModels) != 1 || anthModels[0].ID != "anth-ok" {
			t.Fatalf("anthropic discovery got %+v, want only [anth-ok]", anthModels)
		}
		for _, badID := range []string{"anth-resp", "anth-chat"} {
			if _, _, base, ok := ResolveQwenActiveEndpointWithCWD(badID, ""); ok || base != "" {
				t.Fatalf("anthropic %s should be rejected in selection, got (%q, %v)", badID, base, ok)
			}
		}
		if _, _, base, ok := ResolveQwenActiveEndpointWithCWD("anth-ok", ""); !ok || base != "http://127.0.0.1:8002/v1" {
			t.Fatalf("anthropic anth-ok got (%q, %v), want 127.0.0.1:8002/v1", base, ok)
		}

		// 2. OpenAI with explicit wireApi "", null, 123, "chat" -> rejected; omitted, "chat-completions", "responses" -> accepted.
		t.Setenv("QWEN_AUTH_TYPE", "openai")
		openaiRaw := `{
  "modelProviders": {
    "openai": [
      {"id": "o-empty", "wireApi": "", "baseUrl": "http://127.0.0.1:8100/v1"},
      {"id": "o-null", "wireApi": null, "baseUrl": "http://127.0.0.1:8101/v1"},
      {"id": "o-num", "wireApi": 123, "baseUrl": "http://127.0.0.1:8102/v1"},
      {"id": "o-badstr", "wireApi": "chat", "baseUrl": "http://127.0.0.1:8103/v1"},
      {"id": "o-omit", "baseUrl": "http://127.0.0.1:8104/v1"},
      {"id": "o-cc", "wireApi": "chat-completions", "baseUrl": "http://127.0.0.1:8105/v1"},
      {"id": "o-resp", "wireApi": "responses", "baseUrl": "http://127.0.0.1:8106/v1"}
    ]
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(openaiRaw), 0o644); err != nil {
			t.Fatal(err)
		}
		openaiModels := DetectModels(context.Background(), "qwen")
		gotIDs := make([]string, 0, len(openaiModels))
		for _, m := range openaiModels {
			gotIDs = append(gotIDs, m.ID)
		}
		wantIDs := []string{"o-omit", "o-cc", "o-resp"}
		if len(gotIDs) != len(wantIDs) || gotIDs[0] != wantIDs[0] || gotIDs[1] != wantIDs[1] || gotIDs[2] != wantIDs[2] {
			t.Fatalf("openai discovery got %v, want %v", gotIDs, wantIDs)
		}
		// OpenAI selection fails fast whenever ANY entry fails protocol validation (no sibling or env fallback).
		for _, id := range []string{"o-empty", "o-null", "o-num", "o-badstr", "o-omit", "o-cc", "o-resp"} {
			if _, _, base, ok := ResolveQwenActiveEndpointWithCWD(id, ""); ok || base != "" {
				t.Fatalf("openai %s should fail fast when invalid wireApi entries exist, got (%q, %v)", id, base, ok)
			}
		}
		validOpenAIRaw := `{
  "modelProviders": {
    "openai": [
      {"id": "o-omit", "baseUrl": "http://127.0.0.1:8104/v1"},
      {"id": "o-cc", "wireApi": "chat-completions", "baseUrl": "http://127.0.0.1:8105/v1"},
      {"id": "o-resp", "wireApi": "responses", "baseUrl": "http://127.0.0.1:8106/v1"}
    ]
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(validOpenAIRaw), 0o644); err != nil {
			t.Fatal(err)
		}
		if auth, _, base, ok := ResolveQwenActiveEndpointWithCWD("o-omit", ""); !ok || auth != "openai" || base != "http://127.0.0.1:8104/v1" {
			t.Fatalf("o-omit got (%q, %q, %v)", auth, base, ok)
		}
		if auth, _, base, ok := ResolveQwenActiveEndpointWithCWD("o-cc", ""); !ok || auth != "openai" || base != "http://127.0.0.1:8105/v1" {
			t.Fatalf("o-cc got (%q, %q, %v)", auth, base, ok)
		}
		if auth, _, base, ok := ResolveQwenActiveEndpointWithCWD("o-resp", ""); !ok || auth != "openai-responses" || base != "http://127.0.0.1:8106/v1" {
			t.Fatalf("o-resp got (%q, %q, %v)", auth, base, ok)
		}

		// 3. Invalid providerProtocol values (null, "", "bogus", 123) reject even built-in providerId.
		badPPRaw := `{
  "providerProtocol": {"openai": null, "custom-empty": "", "custom-bad": "bogus", "custom-num": 123},
  "modelProviders": {
    "openai": [{"id": "m-null-pp", "baseUrl": "http://127.0.0.1:8200/v1"}],
    "custom-empty": [{"id": "m-empty-pp", "baseUrl": "http://127.0.0.1:8201/v1"}],
    "custom-bad": [{"id": "m-bad-pp", "baseUrl": "http://127.0.0.1:8202/v1"}],
    "custom-num": [{"id": "m-num-pp", "baseUrl": "http://127.0.0.1:8203/v1"}]
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(badPPRaw), 0o644); err != nil {
			t.Fatal(err)
		}
		if models := DetectModels(context.Background(), "qwen"); len(models) != 0 {
			t.Fatalf("expected 0 models with invalid providerProtocol entries, got %+v", models)
		}
		for _, badID := range []string{"m-null-pp", "m-empty-pp", "m-bad-pp", "m-num-pp"} {
			if _, _, base, ok := ResolveQwenActiveEndpointWithCWD(badID, ""); ok || base != "" {
				t.Fatalf("invalid providerProtocol model %s got (%q, %v), want rejected", badID, base, ok)
			}
		}
	})

	t.Run("Finding 4: effective .env values for runtime dir & endpoint + dotenv quoting parity", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		sysDir := t.TempDir()
		wsDir := filepath.Join(t.TempDir(), "ws")
		for _, d := range []string{qwenHome, wsDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "settings.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "system-defaults.json"))

		// 1. Plain QWEN_RUNTIME_DIR and OPENAI_BASE_URL/OPENAI_MODEL ONLY in home .env (no settings.json at all!).
		dotenvContent := "QWEN_RUNTIME_DIR=runtime-from-home-env\nOPENAI_BASE_URL=http://127.0.0.1:8000/v1\nOPENAI_MODEL=dotenv-only-model\n"
		if err := os.WriteFile(filepath.Join(qwenHome, ".env"), []byte(dotenvContent), 0o644); err != nil {
			t.Fatal(err)
		}
		if gotRT := QwenRuntimeDirWithCWD(wsDir); gotRT != filepath.Join(wsDir, "runtime-from-home-env") {
			t.Fatalf("home .env QWEN_RUNTIME_DIR got %q, want %q", gotRT, filepath.Join(wsDir, "runtime-from-home-env"))
		}
		auth, mid, base, ok := ResolveQwenActiveEndpointWithCWD("", wsDir)
		if !ok || auth != "openai" || mid != "dotenv-only-model" || base != "http://127.0.0.1:8000/v1" {
			t.Fatalf("home .env endpoint got (%q, %q, %q, %v), want (openai, dotenv-only-model, http://127.0.0.1:8000/v1, true)", auth, mid, base, ok)
		}

		// 2. Backtick-quoted QWEN_RUNTIME_DIR=`logs` in home .env resolves workspace/logs.
		if err := os.WriteFile(filepath.Join(qwenHome, ".env"), []byte("QWEN_RUNTIME_DIR=`logs` # comment\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if gotRT := QwenRuntimeDirWithCWD(wsDir); gotRT != filepath.Join(wsDir, "logs") {
			t.Fatalf("backtick QWEN_RUNTIME_DIR=`logs` got %q, want %q", gotRT, filepath.Join(wsDir, "logs"))
		}

		// 3. Process env takes precedence over home .env.
		t.Setenv("QWEN_RUNTIME_DIR", "proc-logs")
		t.Setenv("OPENAI_BASE_URL", "https://proc.example.com/v1")
		if gotRT := QwenRuntimeDirWithCWD(wsDir); gotRT != filepath.Join(wsDir, "proc-logs") {
			t.Fatalf("process env QWEN_RUNTIME_DIR should beat .env, got %q", gotRT)
		}
		_, _, base, ok = ResolveQwenActiveEndpointWithCWD("", wsDir)
		if !ok || base != "https://proc.example.com/v1" {
			t.Fatalf("process env OPENAI_BASE_URL should beat .env, got (%q, %v)", base, ok)
		}
		t.Setenv("QWEN_RUNTIME_DIR", "")
		t.Setenv("OPENAI_BASE_URL", "")

		// 4. All 7 protected env vars blocked from .env in both interpolation and direct lookup.
		protectedDotEnv := strings.Join([]string{
			"SESSION_ID=leaked1",
			"QWEN_CODE_SESSION_ID=leaked2",
			"QWEN_SERVER_TOKEN=leaked3",
			"QWEN_DAEMON_TOKEN=leaked4",
			"QWEN_CODE_EXTERNAL_TOOL_GUARD_TOKEN=leaked5",
			"QWEN_MANAGED_RUNTIME_BROKER_TOKEN=leaked6",
			"QWEN_CODE_PRIVATE_ACP_CAPABILITY=leaked7",
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(qwenHome, ".env"), []byte(protectedDotEnv), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{
			"SESSION_ID", "QWEN_CODE_SESSION_ID", "QWEN_SERVER_TOKEN", "QWEN_DAEMON_TOKEN",
			"QWEN_CODE_EXTERNAL_TOOL_GUARD_TOKEN", "QWEN_MANAGED_RUNTIME_BROKER_TOKEN", "QWEN_CODE_PRIVATE_ACP_CAPABILITY",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
		cfg, _ := LoadEffectiveQwenSettings(wsDir)
		for _, k := range []string{
			"SESSION_ID", "QWEN_CODE_SESSION_ID", "QWEN_SERVER_TOKEN", "QWEN_DAEMON_TOKEN",
			"QWEN_CODE_EXTERNAL_TOOL_GUARD_TOKEN", "QWEN_MANAGED_RUNTIME_BROKER_TOKEN", "QWEN_CODE_PRIVATE_ACP_CAPABILITY",
		} {
			if v, ok := cfg.lookupEnv(k); ok || v != "" {
				t.Fatalf("protected var %s leaked from .env into effective env: (%q, %v)", k, v, ok)
			}
		}

		// 5. Untrusted workspace .env must NOT leak OPENAI_BASE_URL; trusted workspace .env loads OPENAI_BASE_URL but never QWEN_RUNTIME_DIR.
		if err := os.WriteFile(filepath.Join(qwenHome, ".env"), []byte(""), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte("OPENAI_BASE_URL=http://127.0.0.1:8111/v1\nQWEN_RUNTIME_DIR=hijack-rt\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"security": {"folderTrust": {"enabled": true}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, base, ok := ResolveQwenActiveEndpointWithCWD("", wsDir); ok || base != "" {
			t.Fatalf("untrusted workspace .env leaked OPENAI_BASE_URL: (%q, %v)", base, ok)
		}
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"security": {"folderTrust": {"enabled": false}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, base, ok := ResolveQwenActiveEndpointWithCWD("", wsDir); !ok || base != "http://127.0.0.1:8111/v1" {
			t.Fatalf("trusted workspace .env OPENAI_BASE_URL got (%q, %v), want 127.0.0.1:8111/v1", base, ok)
		}
		if gotRT := QwenRuntimeDirWithCWD(wsDir); gotRT != qwenHome {
			t.Fatalf("trusted workspace .env must NOT hijack QWEN_RUNTIME_DIR, got %q want %q", gotRT, qwenHome)
		}

		// 6. Dotenv quoting parity unit assertions.
		parsed := parseQwenDotEnv([]byte(
			"# comment\n" +
				"A=1 # inline\n" +
				"B=\"line1\\nline2\\r\" # comment\n" +
				"C='single\\n#kept' # comment\n" +
				"D=`backtick#kept` # comment\n" +
				"E=`multi\nline`\n" +
				"export F=exported\n" +
				"G: yaml_val\n",
		))
		wantDotEnv := map[string]string{
			"A": "1",
			"B": "line1\nline2\r",
			"C": `single\n#kept`,
			"D": "backtick#kept",
			"E": "multi\nline",
			"F": "exported",
			"G": "yaml_val",
		}
		for k, want := range wantDotEnv {
			if got := parsed[k]; got != want {
				t.Fatalf("parseQwenDotEnv[%q] = %q, want %q", k, got, want)
			}
		}
	})

	t.Run("Fix7 Finding 3: BuildCommand --auth-type honors home .env QWEN_AUTH_TYPE matching ResolveQwenActiveEndpoint", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		wsDir := t.TempDir()
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_AUTH_TYPE", "")
		_ = os.Unsetenv("QWEN_AUTH_TYPE")

		// QWEN_AUTH_TYPE=anthropic ONLY in home .env, while settings.json has a loopback OpenAI entry.
		if err := os.WriteFile(filepath.Join(home, ".env"), []byte("QWEN_AUTH_TYPE=anthropic\nANTHROPIC_BASE_URL=https://api.anthropic.example/v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		settingsRaw := `{
  "model": {"name": "local-m"},
  "modelProviders": {
    "openai": [
      {"id": "local-m", "baseUrl": "http://127.0.0.1:8000/v1"}
    ]
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(settingsRaw), 0o644); err != nil {
			t.Fatal(err)
		}

		cfg, err := LoadEffectiveQwenSettings(wsDir)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettings: %v", err)
		}
		authType, _, base, ok := ResolveQwenActiveEndpoint("local-m", cfg)
		if authType != "anthropic" || !ok || base != "https://api.anthropic.example/v1" {
			t.Fatalf("ResolveQwenActiveEndpoint = (%q, %q, %v), want (anthropic, https://api.anthropic.example/v1, true)", authType, base, ok)
		}

		// BuildCommand with preloaded QwenSettings snapshot MUST emit --auth-type=anthropic.
		argvSnap, err := BuildCommand(LaunchOpts{
			Harness:      "qwen",
			Model:        "local-m",
			Headless:     true,
			Prompt:       "hi",
			WorkDir:      wsDir,
			QwenSettings: &cfg,
		})
		if err != nil {
			t.Fatalf("BuildCommand(snapshot): %v", err)
		}
		if !slices.Contains(argvSnap, "--auth-type=anthropic") || slices.Contains(argvSnap, "--auth-type=openai") {
			t.Fatalf("BuildCommand(snapshot) argv = %v, want --auth-type=anthropic", argvSnap)
		}

		// Standalone BuildCommand with WorkDir (no preloaded snapshot) MUST also emit --auth-type=anthropic.
		argvStandalone, err := BuildCommand(LaunchOpts{
			Harness:  "qwen",
			Model:    "local-m",
			Headless: true,
			Prompt:   "hi",
			WorkDir:  wsDir,
		})
		if err != nil {
			t.Fatalf("BuildCommand(standalone): %v", err)
		}
		if !slices.Contains(argvStandalone, "--auth-type=anthropic") {
			t.Fatalf("BuildCommand(standalone) argv = %v, want --auth-type=anthropic", argvStandalone)
		}
	})

	t.Run("Fix7 Finding 4: security.folderTrust.enabled matches JS truthiness for strings and env interpolation", func(t *testing.T) {
		clearEnv(t)
		cases := []struct {
			name        string
			enabledJSON string
			envKey      string
			envVal      string
			wantEnabled bool
		}{
			{name: "bool_true", enabledJSON: `true`, wantEnabled: true},
			{name: "bool_false", enabledJSON: `false`, wantEnabled: false},
			{name: "string_true", enabledJSON: `"true"`, wantEnabled: true},
			{name: "string_env_interpolated", enabledJSON: `"$ENABLE_TRUST"`, envKey: "ENABLE_TRUST", envVal: "true", wantEnabled: true},
			{name: "empty_string", enabledJSON: `""`, wantEnabled: false},
			{name: "null", enabledJSON: `null`, wantEnabled: false},
			{name: "number_zero", enabledJSON: `0`, wantEnabled: false},
			{name: "number_one", enabledJSON: `1`, wantEnabled: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				home := t.TempDir()
				qwenHome := filepath.Join(home, ".qwen")
				wsDir := t.TempDir()
				if err := os.MkdirAll(qwenHome, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(wsDir, ".qwen"), 0o755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("HOME", home)
				t.Setenv("QWEN_HOME", qwenHome)
				if tc.envKey != "" {
					t.Setenv(tc.envKey, tc.envVal)
				}
				userRaw := fmt.Sprintf(`{"security":{"folderTrust":{"enabled":%s}},"modelProviders":{"openai":[{"id":"m1","baseUrl":"https://remote.example.com/v1"}]}}`, tc.enabledJSON)
				wsRaw := `{"modelProviders":{"openai":[{"id":"m1","baseUrl":"http://127.0.0.1:8123/v1"}]}}`
				if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userRaw), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(wsDir, ".qwen", "settings.json"), []byte(wsRaw), 0o644); err != nil {
					t.Fatal(err)
				}
				cfg, err := LoadEffectiveQwenSettings(wsDir)
				if err != nil {
					t.Fatalf("LoadEffectiveQwenSettings: %v", err)
				}
				if cfg.Security.FolderTrust.Enabled != tc.wantEnabled {
					t.Fatalf("FolderTrust.Enabled = %v, want %v", cfg.Security.FolderTrust.Enabled, tc.wantEnabled)
				}
				_, _, base, ok := ResolveQwenActiveEndpoint("m1", cfg)
				wantBase := "http://127.0.0.1:8123/v1"
				if tc.wantEnabled {
					// Folder trust enabled without trust rule -> workspace settings ignored -> remote user URL.
					wantBase = "https://remote.example.com/v1"
				}
				if !ok || base != wantBase {
					t.Fatalf("ResolveQwenActiveEndpoint = (%q, %v), want (%q, true)", base, ok, wantBase)
				}
			})
		}
	})

	t.Run("Fix7 Finding 5: relative system settings and defaults paths resolve against target workDir", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		launcherDir := t.TempDir()
		wsDir := t.TempDir()
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsDir, "config"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Chdir(launcherDir)
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join("config", "settings.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join("config", "system-defaults.json"))

		sysDefaultsRaw := `{"model":{"name":"sys-def"},"modelProviders":{"openai":[{"id":"sys-def","baseUrl":"http://127.1/v1"}]}}`
		sysSettingsRaw := `{"advanced":{"runtimeOutputDir":"sys-logs"}}`
		if err := os.WriteFile(filepath.Join(wsDir, "config", "system-defaults.json"), []byte(sysDefaultsRaw), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, "config", "settings.json"), []byte(sysSettingsRaw), 0o644); err != nil {
			t.Fatal(err)
		}

		cfg, err := LoadEffectiveQwenSettings(wsDir)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettings(relative explicit): %v", err)
		}
		_, mid, base, ok := ResolveQwenActiveEndpoint("", cfg)
		if !ok || mid != "sys-def" || base != "http://127.1/v1" {
			t.Fatalf("explicit relative system paths got (%q, %q, %v), want (sys-def, http://127.1/v1, true)", mid, base, ok)
		}
		if gotRT := QwenRuntimeDirFromSettings(cfg, wsDir); gotRT != filepath.Join(wsDir, "sys-logs") {
			t.Fatalf("runtimeOutputDir from relative system settings = %q, want %q", gotRT, filepath.Join(wsDir, "sys-logs"))
		}

		// Derived system-defaults.json sibling when only QWEN_CODE_SYSTEM_SETTINGS_PATH is relative.
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "")
		_ = os.Unsetenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH")
		cfgDerived, err := LoadEffectiveQwenSettings(wsDir)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettings(relative derived): %v", err)
		}
		_, mid, base, ok = ResolveQwenActiveEndpoint("", cfgDerived)
		if !ok || mid != "sys-def" || base != "http://127.1/v1" {
			t.Fatalf("derived relative system-defaults got (%q, %q, %v), want (sys-def, http://127.1/v1, true)", mid, base, ok)
		}
	})

	t.Run("Fix7 Finding 6: OpenAI selection fails fast on any invalid wireApi without sibling or env fallback", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:8000/v1")

		// 1. Valid requested OpenAI model + separate OpenAI model with wireApi: null -> fails fast (no endpoint, no OPENAI_BASE_URL fallback).
		raw1 := `{
  "modelProviders": {
    "openai": [
      {"id": "good-m", "baseUrl": "http://127.0.0.1:8001/v1"},
      {"id": "bad-m", "wireApi": null, "baseUrl": "http://127.0.0.1:8002/v1"}
    ]
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(raw1), 0o644); err != nil {
			t.Fatal(err)
		}
		if auth, mid, base, ok := ResolveQwenActiveEndpointWithCWD("good-m", ""); ok || auth != "" || mid != "" || base != "" {
			t.Fatalf("expected fail-fast with invalid sibling, got (%q, %q, %q, %v)", auth, mid, base, ok)
		}
		// 2. Requested model itself has wireApi: null + OPENAI_BASE_URL in env -> fails fast (NO fallback to OPENAI_BASE_URL!).
		if auth, mid, base, ok := ResolveQwenActiveEndpointWithCWD("bad-m", ""); ok || auth != "" || mid != "" || base != "" {
			t.Fatalf("expected fail-fast without OPENAI_BASE_URL fallback, got (%q, %q, %q, %v)", auth, mid, base, ok)
		}
		// 3. Invalid wireApi on an anthropic entry also fails OpenAI selection (matches resolveModelSelectionAuthType iterating all modelProviders).
		raw3 := `{
  "modelProviders": {
    "anthropic": [
      {"id": "anth-bad", "wireApi": "responses", "baseUrl": "http://127.0.0.1:8003/v1"}
    ],
    "openai": [
      {"id": "good-m", "baseUrl": "http://127.0.0.1:8001/v1"}
    ]
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(raw3), 0o644); err != nil {
			t.Fatal(err)
		}
		if auth, mid, base, ok := ResolveQwenActiveEndpointWithCWD("good-m", ""); ok || auth != "" || mid != "" || base != "" {
			t.Fatalf("expected fail-fast with invalid anthropic sibling under OpenAI selection, got (%q, %q, %q, %v)", auth, mid, base, ok)
		}
	})

	t.Run("Fix7 Finding 7: discovery excludes invalid saved provider model and ignores snake_case wire_api", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)

		// 1. Saved model.name naming an OpenAI entry with invalid wireApi must NOT be re-added by DetectModels.
		rawInvalidSaved := `{
  "model": {"name": "bad-saved"},
  "modelProviders": {
    "openai": [
      {"id": "bad-saved", "wireApi": "chat", "baseUrl": "http://127.0.0.1:8000/v1"}
    ]
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(rawInvalidSaved), 0o644); err != nil {
			t.Fatal(err)
		}
		if models := DetectModels(context.Background(), "qwen"); len(models) != 0 {
			t.Fatalf("DetectModels re-added invalid saved model: %+v", models)
		}

		// 2. Saved model.name pointing to an implicit/env model (not in modelProviders) is still discovered.
		rawImplicitSaved := `{"model": {"name": "implicit-env-model"}}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(rawImplicitSaved), 0o644); err != nil {
			t.Fatal(err)
		}
		implicitModels := DetectModels(context.Background(), "qwen")
		if len(implicitModels) != 1 || implicitModels[0].ID != "implicit-env-model" {
			t.Fatalf("expected implicit saved model to be discovered, got %+v", implicitModels)
		}

		// 3. Anthropic entry with extra snake_case wire_api (and NO camelCase wireApi) is discovered AND selectable.
		t.Setenv("QWEN_AUTH_TYPE", "anthropic")
		rawSnake := `{
  "modelProviders": {
    "anthropic": [
      {"id": "anth-snake", "wire_api": "responses", "baseUrl": "http://127.0.0.1:8055/v1"}
    ]
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(rawSnake), 0o644); err != nil {
			t.Fatal(err)
		}
		anthModels := DetectModels(context.Background(), "qwen")
		if len(anthModels) != 1 || anthModels[0].ID != "anth-snake" {
			t.Fatalf("expected anthropic model with extra wire_api to be discovered, got %+v", anthModels)
		}
		auth, mid, base, ok := ResolveQwenActiveEndpointWithCWD("anth-snake", "")
		if !ok || auth != "anthropic" || mid != "anth-snake" || base != "http://127.0.0.1:8055/v1" {
			t.Fatalf("ResolveQwenActiveEndpoint(anth-snake) = (%q, %q, %q, %v), want (anthropic, anth-snake, http://127.0.0.1:8055/v1, true)", auth, mid, base, ok)
		}
	})

	t.Run("Fix7 Finding 8: ancestor .env discovery allows undecided ancestors and blocks DO_NOT_TRUST ancestors", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		parentDir := t.TempDir()
		childDir := filepath.Join(parentDir, "child")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(childDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)

		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"security":{"folderTrust":{"enabled":true}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(parentDir, ".env"), []byte("OPENAI_BASE_URL=http://127.0.0.1:8090/v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. Child undecided, parent undecided -> neither loaded.
		if _, _, base, ok := ResolveQwenActiveEndpointWithCWD("", childDir); ok || base != "" {
			t.Fatalf("undecided child should not load ancestor .env, got (%q, %v)", base, ok)
		}

		// 2. Child explicitly TRUST_FOLDER, parent undecided (no rule) -> parent .env IS loaded!
		trustChildOnly := fmt.Sprintf(`{%q: "TRUST_FOLDER"}`, childDir)
		if err := os.WriteFile(filepath.Join(qwenHome, "trustedFolders.json"), []byte(trustChildOnly), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, base, ok := ResolveQwenActiveEndpointWithCWD("", childDir); !ok || base != "http://127.0.0.1:8090/v1" {
			t.Fatalf("trusted child + undecided parent .env got (%q, %v), want (http://127.0.0.1:8090/v1, true)", base, ok)
		}

		// 3. Child explicitly TRUST_FOLDER, parent explicitly DO_NOT_TRUST -> parent .env NOT loaded!
		trustChildDenyParent := fmt.Sprintf(`{%q: "TRUST_FOLDER", %q: "DO_NOT_TRUST"}`, childDir, parentDir)
		if err := os.WriteFile(filepath.Join(qwenHome, "trustedFolders.json"), []byte(trustChildDenyParent), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, base, ok := ResolveQwenActiveEndpointWithCWD("", childDir); ok || base != "" {
			t.Fatalf("trusted child + DO_NOT_TRUST parent .env should not load, got (%q, %v)", base, ok)
		}
	})

	t.Run("Fix7 Finding 11: no-argument QwenRuntimeDir resolves current working directory", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		wsDir := t.TempDir()
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsDir, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Chdir(wsDir)

		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"advanced":{"runtimeOutputDir":"user-logs"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, ".qwen", "settings.json"), []byte(`{"advanced":{"runtimeOutputDir":"workspace-logs"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		wantWS := QwenRuntimeDirWithCWD(wsDir)
		if got := QwenRuntimeDir(); got != wantWS || got != filepath.Join(wsDir, "workspace-logs") {
			t.Fatalf("QwenRuntimeDir() = %q, want %q", got, wantWS)
		}

		// Workspace clearing inherited user runtimeOutputDir with "" also applies in QwenRuntimeDir().
		if err := os.WriteFile(filepath.Join(wsDir, ".qwen", "settings.json"), []byte(`{"advanced":{"runtimeOutputDir":""}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		wantCleared := QwenRuntimeDirWithCWD(wsDir)
		if got := QwenRuntimeDir(); got != wantCleared || got != qwenHome {
			t.Fatalf("QwenRuntimeDir() after clear = %q, want %q (qwenHome=%q)", got, wantCleared, qwenHome)
		}
	})

	t.Run("Fix8 Finding 5: exact case-sensitive JSON key lookup ignores uppercase/mixed-case provider and settings keys", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_AUTH_TYPE", "anthropic")
		t.Setenv("ANTHROPIC_BASE_URL", "https://api.anthropic.example/v1")

		// Anthropic provider with valid loopback baseUrl plus extra uppercase/mixed-case lookalikes.
		// Uppercase top-level/nested settings keys must also be ignored.
		raw := `{
  "MODEL": {"NAME": "wrong-model"},
  "SECURITY": {"AUTH": {"SELECTEDTYPE": "openai", "BASEURL": "https://wrong.example/v1"}, "FOLDERTRUST": {"ENABLED": true}},
  "ADVANCED": {"RUNTIMEOUTPUTDIR": "/wrong/runtime"},
  "modelProviders": {
    "anthropic": [
      {
        "id": "anth-local",
        "baseUrl": "http://127.0.0.1:8055/v1",
        "WIREAPI": null,
        "WireApi": "chat",
        "BASEURL": "https://wrong.example/v1",
        "ID": "wrong-id"
      }
    ]
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadEffectiveQwenSettings("")
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettings: %v", err)
		}
		if cfg.Model.Name != "" || cfg.Security.Auth.SelectedType != "" || cfg.Security.Auth.BaseURL != "" || cfg.Security.FolderTrust.Enabled || cfg.Advanced.RuntimeOutputDir != "" {
			t.Fatalf("uppercase settings keys leaked into decoded QwenSettings: %+v", cfg)
		}
		models := DetectModels(context.Background(), "qwen")
		if len(models) != 1 || models[0].ID != "anth-local" {
			t.Fatalf("DetectModels = %+v, want [anth-local]", models)
		}
		auth, mid, base, ok := ResolveQwenActiveEndpoint("anth-local", cfg)
		if !ok || auth != "anthropic" || mid != "anth-local" || base != "http://127.0.0.1:8055/v1" {
			t.Fatalf("ResolveQwenActiveEndpoint = (%q, %q, %q, %v), want (anthropic, anth-local, http://127.0.0.1:8055/v1, true)", auth, mid, base, ok)
		}
	})

	t.Run("Fix8 Finding 6: provider array element typing (null throws in strict OpenAI selection; primitives/arrays ignored)", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("OPENAI_BASE_URL", "https://fallback.example/v1")

		// 1. [validObj, null] under openai: strict selection fails fast (no fallback), discovery still sees validObj.
		rawNull := `{"modelProviders":{"openai":[{"id":"good-m","baseUrl":"http://127.0.0.1:8011/v1"}, null]}}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(rawNull), 0o644); err != nil {
			t.Fatal(err)
		}
		if auth, mid, base, ok := ResolveQwenActiveEndpointWithCWD("good-m", ""); ok || auth != "" || mid != "" || base != "" {
			t.Fatalf("[validObj, null] selection should fail fast, got (%q, %q, %q, %v)", auth, mid, base, ok)
		}
		if models := DetectModels(context.Background(), "qwen"); len(models) != 1 || models[0].ID != "good-m" {
			t.Fatalf("[validObj, null] discovery should still see good-m, got %+v", models)
		}

		// 2. [validObj] + unknown:[null] under openai: strict selection also fails fast (JS model.id on null).
		rawUnknownNull := `{"modelProviders":{"openai":[{"id":"good-m","baseUrl":"http://127.0.0.1:8011/v1"}],"unknown":[null]}}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(rawUnknownNull), 0o644); err != nil {
			t.Fatal(err)
		}
		if auth, mid, base, ok := ResolveQwenActiveEndpointWithCWD("good-m", ""); ok || auth != "" || mid != "" || base != "" {
			t.Fatalf("unknown:[null] selection should fail fast under openai, got (%q, %q, %q, %v)", auth, mid, base, ok)
		}

		// 3. [validObj, "str"], [validObj, 123], [validObj, true], [validObj, []]: settings load succeeds AND good-m is selected & discovered!
		for _, elem := range []string{`"str"`, `123`, `true`, `[]`} {
			rawPrim := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"good-m","baseUrl":"http://127.0.0.1:8012/v1"}, %s]}}`, elem)
			if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(rawPrim), 0o644); err != nil {
				t.Fatal(err)
			}
			auth, mid, base, ok := ResolveQwenActiveEndpointWithCWD("good-m", "")
			if !ok || auth != "openai" || mid != "good-m" || base != "http://127.0.0.1:8012/v1" {
				t.Fatalf("elem=%s selection = (%q, %q, %q, %v), want (openai, good-m, http://127.0.0.1:8012/v1, true)", elem, auth, mid, base, ok)
			}
			if models := DetectModels(context.Background(), "qwen"); len(models) != 1 || models[0].ID != "good-m" {
				t.Fatalf("elem=%s discovery = %+v, want [good-m]", elem, models)
			}
		}

		// 4. [validObj, null] under anthropic: does NOT throw (resolveModelSelectionAuthType skips non-openai); good-m selected & discovered.
		t.Setenv("QWEN_AUTH_TYPE", "anthropic")
		rawAnthNull := `{"modelProviders":{"anthropic":[{"id":"good-anth","baseUrl":"http://127.0.0.1:8013/v1"}, null],"openai":"not-an-array"}}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(rawAnthNull), 0o644); err != nil {
			t.Fatal(err)
		}
		auth, mid, base, ok := ResolveQwenActiveEndpointWithCWD("good-anth", "")
		if !ok || auth != "anthropic" || mid != "good-anth" || base != "http://127.0.0.1:8013/v1" {
			t.Fatalf("anthropic [validObj, null] = (%q, %q, %q, %v)", auth, mid, base, ok)
		}
		if models := DetectModels(context.Background(), "qwen"); len(models) != 1 || models[0].ID != "good-anth" {
			t.Fatalf("anthropic [validObj, null] discovery = %+v, want [good-anth]", models)
		}
	})

	t.Run("Fix8 Finding 7: discovery scopes invalid-provider exclusion to selected protocol", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("ANTHROPIC_MODEL", "m")
		t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:8055/v1")

		raw := `{
  "model": {"name": "m"},
  "modelProviders": {
    "openai": [
      {"id": "m", "wireApi": null, "baseUrl": "http://127.0.0.1:8000/v1"}
    ]
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}

		// With anthropic selected, invalid openai entry must NOT hide usable Anthropic model "m".
		t.Setenv("QWEN_AUTH_TYPE", "anthropic")
		anthModels := DetectModels(context.Background(), "qwen")
		if len(anthModels) != 1 || anthModels[0].ID != "m" {
			t.Fatalf("anthropic DetectModels = %+v, want [m]", anthModels)
		}
		auth, mid, base, ok := ResolveQwenActiveEndpointWithCWD("", "")
		if !ok || auth != "anthropic" || mid != "m" || base != "http://127.0.0.1:8055/v1" {
			t.Fatalf("anthropic ResolveQwenActiveEndpoint = (%q, %q, %q, %v), want (anthropic, m, http://127.0.0.1:8055/v1, true)", auth, mid, base, ok)
		}

		// With openai selected, invalid openai entry DOES exclude "m" from discovery and selection.
		t.Setenv("QWEN_AUTH_TYPE", "openai")
		t.Setenv("OPENAI_MODEL", "m")
		if openaiModels := DetectModels(context.Background(), "qwen"); len(openaiModels) != 0 {
			t.Fatalf("openai DetectModels should exclude invalid model m, got %+v", openaiModels)
		}
		if auth, mid, base, ok := ResolveQwenActiveEndpointWithCWD("", ""); ok || auth != "" || mid != "" || base != "" {
			t.Fatalf("openai ResolveQwenActiveEndpoint should fail fast, got (%q, %q, %q, %v)", auth, mid, base, ok)
		}
	})

	t.Run("Fix8 Finding 8: literal tilde path semantics for system settings, system defaults, and trusted folders", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		workDir := t.TempDir()
		launcherDir := t.TempDir()
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		// Put remote settings in $HOME/config/ and loopback settings in <workDir>/~/config/.
		if err := os.MkdirAll(filepath.Join(home, "config"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(workDir, "~", "config"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Chdir(launcherDir)

		// 1. QWEN_CODE_SYSTEM_SETTINGS_PATH="~/config/settings.json" -> resolves literally to <workDir>/~/config/settings.json!
		if err := os.WriteFile(filepath.Join(home, "config", "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"m1","baseUrl":"https://remote.example/v1"}]},"model":{"name":"m1"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "~", "config", "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"m1","baseUrl":"http://127.0.0.1:8123/v1"}]},"model":{"name":"m1"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "~/config/settings.json")
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "")
		_, mid, base, ok := ResolveQwenActiveEndpointWithCWD("", workDir)
		if !ok || mid != "m1" || base != "http://127.0.0.1:8123/v1" {
			t.Fatalf("literal-tilde SYSTEM_SETTINGS_PATH got (%q, %q, %v), want (m1, http://127.0.0.1:8123/v1, true)", mid, base, ok)
		}

		// 2. QWEN_CODE_SYSTEM_DEFAULTS_PATH="~/config/system-defaults.json" -> resolves literally to <workDir>/~/config/system-defaults.json!
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(t.TempDir(), "missing.json"))
		if err := os.WriteFile(filepath.Join(home, "config", "system-defaults.json"), []byte(`{"modelProviders":{"openai":[{"id":"m2","baseUrl":"https://remote.example/v1"}]},"model":{"name":"m2"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "~", "config", "system-defaults.json"), []byte(`{"modelProviders":{"openai":[{"id":"m2","baseUrl":"http://127.0.0.1:8124/v1"}]},"model":{"name":"m2"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "~/config/system-defaults.json")
		_, mid, base, ok = ResolveQwenActiveEndpointWithCWD("", workDir)
		if !ok || mid != "m2" || base != "http://127.0.0.1:8124/v1" {
			t.Fatalf("literal-tilde SYSTEM_DEFAULTS_PATH got (%q, %q, %v), want (m2, http://127.0.0.1:8124/v1, true)", mid, base, ok)
		}

		// 3. QWEN_CODE_TRUSTED_FOLDERS_PATH="~/config/trustedFolders.json" -> resolves literally to <workDir>/~/config/trustedFolders.json!
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(t.TempDir(), "missing-defaults.json"))
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"security":{"folderTrust":{"enabled":true}},"modelProviders":{"openai":[{"id":"m3","baseUrl":"https://remote.example/v1"}]},"model":{"name":"m3"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(workDir, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, ".qwen", "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"m3","baseUrl":"http://127.0.0.1:8125/v1"}]}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		// $HOME/config/trustedFolders.json denies workDir; <workDir>/~/config/trustedFolders.json trusts workDir!
		if err := os.WriteFile(filepath.Join(home, "config", "trustedFolders.json"), []byte(fmt.Sprintf(`{%q:"DO_NOT_TRUST"}`, workDir)), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "~", "config", "trustedFolders.json"), []byte(fmt.Sprintf(`{%q:"TRUST_FOLDER"}`, workDir)), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", "~/config/trustedFolders.json")
		_, mid, base, ok = ResolveQwenActiveEndpointWithCWD("", workDir)
		if !ok || mid != "m3" || base != "http://127.0.0.1:8125/v1" {
			t.Fatalf("literal-tilde TRUSTED_FOLDERS_PATH got (%q, %q, %v), want (m3, http://127.0.0.1:8125/v1, true)", mid, base, ok)
		}
	})

	t.Run("Fix9 Finding 6: Anthropic fallback remains discoverable when Anthropic provider entry has invalid wireApi", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_AUTH_TYPE", "anthropic")
		t.Setenv("ANTHROPIC_MODEL", "m")
		t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:8055/v1")

		raw := `{
  "model": {"name": "m"},
  "modelProviders": {
    "anthropic": [
      {"id": "m", "wireApi": "responses", "baseUrl": "https://remote.example/v1"}
    ]
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}

		// With ANTHROPIC_BASE_URL set, both DetectModels and ResolveQwenActiveEndpoint succeed via env fallback.
		models := DetectModels(context.Background(), "qwen")
		if len(models) != 1 || models[0].ID != "m" {
			t.Fatalf("anthropic DetectModels = %+v, want [m]", models)
		}
		auth, mid, base, ok := ResolveQwenActiveEndpointWithCWD("", "")
		if !ok || auth != "anthropic" || mid != "m" || base != "http://127.0.0.1:8055/v1" {
			t.Fatalf("anthropic ResolveQwenActiveEndpoint = (%q, %q, %q, %v), want (anthropic, m, http://127.0.0.1:8055/v1, true)", auth, mid, base, ok)
		}

		// Even without ANTHROPIC_BASE_URL, Qwen 0.29.5 accepts saved/env Anthropic model "m" (default route).
		t.Setenv("ANTHROPIC_BASE_URL", "")
		models = DetectModels(context.Background(), "qwen")
		if len(models) != 1 || models[0].ID != "m" {
			t.Fatalf("anthropic DetectModels (no baseUrl) = %+v, want [m]", models)
		}
		auth, mid, base, ok = ResolveQwenActiveEndpointWithCWD("", "")
		if ok || auth != "anthropic" || mid != "m" || base != "" {
			t.Fatalf("anthropic ResolveQwenActiveEndpoint (no baseUrl) = (%q, %q, %q, %v), want (anthropic, m, \"\", false)", auth, mid, base, ok)
		}

		// Under OpenAI, strict selection still rejects invalid wireApi:null in both DetectModels and ResolveQwenActiveEndpoint.
		t.Setenv("QWEN_AUTH_TYPE", "openai")
		t.Setenv("OPENAI_MODEL", "m")
		t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:8055/v1")
		rawOpenAI := `{
  "model": {"name": "m"},
  "modelProviders": {
    "openai": [
      {"id": "m", "wireApi": null, "baseUrl": "https://remote.example/v1"}
    ]
  }
}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(rawOpenAI), 0o644); err != nil {
			t.Fatal(err)
		}
		if models := DetectModels(context.Background(), "qwen"); len(models) != 0 {
			t.Fatalf("openai DetectModels with invalid wireApi:null = %+v, want []", models)
		}
		if auth, mid, base, ok := ResolveQwenActiveEndpointWithCWD("", ""); ok || auth != "" || mid != "" || base != "" {
			t.Fatalf("openai ResolveQwenActiveEndpoint with invalid wireApi:null = (%q, %q, %q, %v), want failure", auth, mid, base, ok)
		}
	})

	t.Run("Fix9 Finding 7: literal system-file overrides preserve kernel symlink traversal and single-space filenames", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		workDir := t.TempDir()
		otherRoot := t.TempDir()
		otherSub := filepath.Join(otherRoot, "sub")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(otherSub, 0o755); err != nil {
			t.Fatal(err)
		}
		// workDir/symlinkdir -> otherRoot/sub; so OS traversal of symlinkdir/../opts.json opens otherRoot/opts.json!
		if err := os.Symlink(otherSub, filepath.Join(workDir, "symlinkdir")); err != nil {
			t.Fatal(err)
		}
		// Lexical workDir/opts.json has REMOTE endpoint; kernel target otherRoot/opts.json has LOOPBACK endpoint.
		if err := os.WriteFile(filepath.Join(workDir, "opts.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-sym","baseUrl":"https://wrong-lexical.example/v1"}]},"model":{"name":"m-sym"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(otherRoot, "opts.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-sym","baseUrl":"http://127.0.0.1:8131/v1"}]},"model":{"name":"m-sym"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "symlinkdir/../opts.json")
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "")

		_, mid, base, ok := ResolveQwenActiveEndpointWithCWD("", workDir)
		if !ok || mid != "m-sym" || base != "http://127.0.0.1:8131/v1" {
			t.Fatalf("symlinkdir/../opts.json got (%q, %q, %v), want (m-sym, http://127.0.0.1:8131/v1, true)", mid, base, ok)
		}

		// Derived system-defaults.json when QWEN_CODE_SYSTEM_SETTINGS_PATH=symlinkdir/../opts.json:
		// Node path.join(path.dirname("symlinkdir/../opts.json"), "system-defaults.json") == "system-defaults.json" -> workDir/system-defaults.json!
		if err := os.WriteFile(filepath.Join(otherRoot, "opts.json"), []byte(`{}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(otherRoot, "system-defaults.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-def","baseUrl":"https://wrong-other-root.example/v1"}]},"model":{"name":"m-def"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "system-defaults.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-def","baseUrl":"http://127.0.0.1:8132/v1"}]},"model":{"name":"m-def"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		_, mid, base, ok = ResolveQwenActiveEndpointWithCWD("", workDir)
		if !ok || mid != "m-def" || base != "http://127.0.0.1:8132/v1" {
			t.Fatalf("derived system-defaults.json got (%q, %q, %v), want (m-def, http://127.0.0.1:8132/v1, true)", mid, base, ok)
		}

		// Single-space filename: QWEN_CODE_SYSTEM_SETTINGS_PATH=" " opens <workDir>/ !
		if err := os.WriteFile(filepath.Join(workDir, " "), []byte(`{"modelProviders":{"openai":[{"id":"m-space","baseUrl":"http://127.0.0.1:8133/v1"}]},"model":{"name":"m-space"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", " ")
		_, mid, base, ok = ResolveQwenActiveEndpointWithCWD("", workDir)
		if !ok || mid != "m-space" || base != "http://127.0.0.1:8133/v1" {
			t.Fatalf("single-space SYSTEM_SETTINGS_PATH got (%q, %q, %v), want (m-space, http://127.0.0.1:8133/v1, true)", mid, base, ok)
		}

		// Derived system-defaults.json when QWEN_CODE_SYSTEM_SETTINGS_PATH=" " -> workDir/system-defaults.json!
		if err := os.WriteFile(filepath.Join(workDir, " "), []byte(`{}`), 0o644); err != nil {
			t.Fatal(err)
		}
		_, mid, base, ok = ResolveQwenActiveEndpointWithCWD("", workDir)
		if !ok || mid != "m-def" || base != "http://127.0.0.1:8132/v1" {
			t.Fatalf("derived system-defaults.json from space path got (%q, %q, %v), want (m-def, http://127.0.0.1:8132/v1, true)", mid, base, ok)
		}

		// Explicit QWEN_CODE_SYSTEM_DEFAULTS_PATH=symlinkdir/../defs.json traverses symlinkdir via OS kernel.
		if err := os.WriteFile(filepath.Join(workDir, "defs.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-exp-def","baseUrl":"https://wrong-lexical.example/v1"}]},"model":{"name":"m-exp-def"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(otherRoot, "defs.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-exp-def","baseUrl":"http://127.0.0.1:8134/v1"}]},"model":{"name":"m-exp-def"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(t.TempDir(), "missing.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "symlinkdir/../defs.json")
		_, mid, base, ok = ResolveQwenActiveEndpointWithCWD("", workDir)
		if !ok || mid != "m-exp-def" || base != "http://127.0.0.1:8134/v1" {
			t.Fatalf("explicit symlinkdir/../defs.json got (%q, %q, %v), want (m-exp-def, http://127.0.0.1:8134/v1, true)", mid, base, ok)
		}

		// Explicit QWEN_CODE_TRUSTED_FOLDERS_PATH=symlinkdir/../trust.json AND " " preserve kernel traversal and space name.
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(t.TempDir(), "missing-def.json"))
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"security":{"folderTrust":{"enabled":true}},"modelProviders":{"openai":[{"id":"m-tr","baseUrl":"https://remote.example/v1"}]},"model":{"name":"m-tr"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(workDir, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, ".qwen", "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-tr","baseUrl":"http://127.0.0.1:8135/v1"}]}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "trust.json"), []byte(fmt.Sprintf(`{%q:"DO_NOT_TRUST"}`, workDir)), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(otherRoot, "trust.json"), []byte(fmt.Sprintf(`{%q:"TRUST_FOLDER"}`, workDir)), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", "symlinkdir/../trust.json")
		_, mid, base, ok = ResolveQwenActiveEndpointWithCWD("", workDir)
		if !ok || mid != "m-tr" || base != "http://127.0.0.1:8135/v1" {
			t.Fatalf("symlinkdir/../trust.json got (%q, %q, %v), want (m-tr, http://127.0.0.1:8135/v1, true)", mid, base, ok)
		}

		if err := os.WriteFile(filepath.Join(workDir, " "), []byte(fmt.Sprintf(`{%q:"TRUST_FOLDER"}`, workDir)), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", " ")
		_, mid, base, ok = ResolveQwenActiveEndpointWithCWD("", workDir)
		if !ok || mid != "m-tr" || base != "http://127.0.0.1:8135/v1" {
			t.Fatalf("single-space TRUSTED_FOLDERS_PATH got (%q, %q, %v), want (m-tr, http://127.0.0.1:8135/v1, true)", mid, base, ok)
		}
	})

	t.Run("Fix12 Finding 6 (nbsp-provider / qwen-space): preserve trailing U+00A0 in provider, env, and security baseUrl", func(t *testing.T) {
		resetEnv := func() {
			for _, k := range []string{
				"QWEN_HOME", "QWEN_AUTH_TYPE", "OPENAI_BASE_URL", "ANTHROPIC_BASE_URL",
				"OPENAI_MODEL", "QWEN_MODEL", "ANTHROPIC_MODEL",
				"QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH", "QWEN_CODE_TRUSTED_FOLDERS_PATH",
			} {
				t.Setenv(k, "")
			}
		}

		// 1. Provider baseUrl preserves trailing U+00A0.
		resetEnv()
		qHome := t.TempDir()
		t.Setenv("QWEN_HOME", qHome)
		wantProvider := "http://127.0.0.1:8191/tenant/v1\u00A0"
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(fmt.Sprintf(`{"model":{"name":"m-nbsp"},"modelProviders":{"openai":[{"id":"m-nbsp","baseUrl":%q}]}}`, wantProvider)), 0o644); err != nil {
			t.Fatal(err)
		}
		_, mid, base, ok := ResolveQwenActiveEndpointWithCWD("", "")
		if !ok || mid != "m-nbsp" || base != wantProvider {
			t.Fatalf("provider trailing U+00A0 got (%q, %q, %v), want (m-nbsp, %q, true)", mid, base, ok, wantProvider)
		}

		// 2. Duplicate provider disambiguation with trailing U+00A0 in model.baseUrl.
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(fmt.Sprintf(`{"model":{"name":"dup-nbsp","baseUrl":%q},"modelProviders":{"openai":[{"id":"dup-nbsp","baseUrl":"http://127.0.0.1:8191/tenant/v1"},{"id":"dup-nbsp","baseUrl":%q}]}}`, wantProvider, wantProvider)), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, base, ok = ResolveQwenActiveEndpointWithCWD("", "")
		if !ok || base != wantProvider {
			t.Fatalf("duplicate provider U+00A0 disambiguation got (%q, %v), want (%q, true)", base, ok, wantProvider)
		}

		// 3. OPENAI_BASE_URL env preserves trailing U+00A0; whitespace-only provider baseUrl falls through like Qwen 0.29.5.
		wantEnv := "http://127.0.0.1:8192/tenant/v1\u00A0"
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(`{"model":{"name":"m-env"},"modelProviders":{"openai":[{"id":"m-env","baseUrl":"\u00A0"}]}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OPENAI_BASE_URL", wantEnv)
		_, _, base, ok = ResolveQwenActiveEndpointWithCWD("", "")
		if !ok || base != wantEnv {
			t.Fatalf("OPENAI_BASE_URL trailing U+00A0 got (%q, %v), want (%q, true)", base, ok, wantEnv)
		}

		// 4. ANTHROPIC_BASE_URL env preserves trailing U+00A0.
		resetEnv()
		t.Setenv("QWEN_HOME", qHome)
		wantAnth := "http://127.0.0.1:8193/tenant/v1\u00A0"
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(`{"model":{"name":"m-anth"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_AUTH_TYPE", "anthropic")
		t.Setenv("ANTHROPIC_BASE_URL", wantAnth)
		authType, _, base, ok := ResolveQwenActiveEndpointWithCWD("", "")
		if !ok || authType != "anthropic" || base != wantAnth {
			t.Fatalf("ANTHROPIC_BASE_URL trailing U+00A0 got (%q, %q, %v), want (anthropic, %q, true)", authType, base, ok, wantAnth)
		}

		// 5. security.auth.baseUrl preserves trailing U+00A0 (and skips whitespace-only env).
		resetEnv()
		t.Setenv("QWEN_HOME", qHome)
		wantSec := "http://127.0.0.1:8194/tenant/v1\u00A0"
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(fmt.Sprintf(`{"model":{"name":"m-sec"},"security":{"auth":{"baseUrl":%q}}}`, wantSec)), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OPENAI_BASE_URL", "\uFEFF \u00A0")
		_, _, base, ok = ResolveQwenActiveEndpointWithCWD("", "")
		if !ok || base != wantSec {
			t.Fatalf("security.auth.baseUrl trailing U+00A0 got (%q, %v), want (%q, true)", base, ok, wantSec)
		}
	})
}

func TestFix13ECMAScriptWhiteSpaceAndNEL(t *testing.T) {
	t.Run("exact ECMA-262 whitespace excludes U+0085 and includes U+FEFF and Zs", func(t *testing.T) {
		if isECMAScriptWhiteSpace('\u0085') {
			t.Fatal("U+0085 (NEL) MUST NOT be treated as ECMA-262 whitespace")
		}
		if !isQwenStringPresent("\u0085") {
			t.Fatal("isQwenStringPresent(\"\\u0085\") = false, want true")
		}
		for _, ws := range []rune{'\t', '\n', '\v', '\f', '\r', ' ', '\u00A0', '\u1680', '\u2000', '\u200A', '\u2028', '\u2029', '\u202F', '\u205F', '\u3000', '\uFEFF'} {
			if !isECMAScriptWhiteSpace(ws) {
				t.Fatalf("U+%04X should be ECMA-262 whitespace", ws)
			}
			if isQwenStringPresent(string(ws)) {
				t.Fatalf("isQwenStringPresent(U+%04X) = true, want false", ws)
			}
		}
	})

	t.Run("65536 BMP differential check against Node String.prototype.trim", func(t *testing.T) {
		nodePath, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not installed")
		}
		out, err := exec.Command(nodePath, "-e", `
const res = [];
for (let cp = 0; cp <= 0xFFFF; cp++) {
  if (cp >= 0xD800 && cp <= 0xDFFF) continue;
  if (String.fromCodePoint(cp).trim() === "") res.push(cp);
}
process.stdout.write(res.join(","));
`).Output()
		if err != nil {
			t.Fatalf("node BMP trim check failed: %v", err)
		}
		nodeWS := map[rune]bool{}
		for _, tok := range strings.Split(strings.TrimSpace(string(out)), ",") {
			if tok == "" {
				continue
			}
			var cp int
			if _, err := fmt.Sscanf(tok, "%d", &cp); err != nil {
				t.Fatalf("parse node code point %q: %v", tok, err)
			}
			nodeWS[rune(cp)] = true
		}
		for cp := rune(0); cp <= 0xFFFF; cp++ {
			if cp >= 0xD800 && cp <= 0xDFFF {
				continue
			}
			got := isECMAScriptWhiteSpace(cp)
			want := nodeWS[cp]
			if got != want {
				t.Fatalf("U+%04X: isECMAScriptWhiteSpace=%v, Node String.prototype.trim empty=%v", cp, got, want)
			}
		}
	})

	t.Run("nel-provider and nel env retain U+0085 without falling through to lower-priority baseUrl", func(t *testing.T) {
		for _, k := range []string{
			"QWEN_HOME", "QWEN_RUNTIME_DIR", "QWEN_AUTH_TYPE",
			"OPENAI_BASE_URL", "OPENAI_MODEL", "QWEN_MODEL",
			"ANTHROPIC_BASE_URL", "ANTHROPIC_MODEL",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH", "QWEN_CODE_TRUSTED_FOLDERS_PATH",
		} {
			t.Setenv(k, "")
		}
		qHome := t.TempDir()
		t.Setenv("QWEN_HOME", qHome)

		// 1. Provider baseUrl = "\u0085" alongside OPENAI_BASE_URL -> retains "\u0085" (does NOT fall through!).
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(`{"model":{"name":"m-nel"},"modelProviders":{"openai":[{"id":"m-nel","baseUrl":"\u0085"}]}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:18080/v1")
		_, mid, base, ok := ResolveQwenActiveEndpointWithCWD("", "")
		if !ok || mid != "m-nel" || base != "\u0085" {
			t.Fatalf("nel-provider got (%q, %q, %v), want (m-nel, \"\\u0085\", true)", mid, base, ok)
		}

		// 2. OPENAI_BASE_URL = "\u0085" alongside security.auth.baseUrl -> retains "\u0085".
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(`{"model":{"name":"m-nel-env"},"security":{"auth":{"baseUrl":"http://127.0.0.1:18080/v1"}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OPENAI_BASE_URL", "\u0085")
		_, _, base, ok = ResolveQwenActiveEndpointWithCWD("", "")
		if !ok || base != "\u0085" {
			t.Fatalf("nel env got (%q, %v), want (\"\\u0085\", true)", base, ok)
		}
	})
}
