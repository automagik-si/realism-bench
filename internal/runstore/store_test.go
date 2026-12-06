package runstore

import (
	"strings"
	"testing"
)

func TestCanonicalModelStripsPrivateHostPrefixes(t *testing.T) {
	cases := []struct {
		name    string
		model   string
		recipe  *RecipeInfo
		isLocal bool
		want    string
	}{
		{
			name:  "three segment private host prefix stripped",
			model: "gpu-box/Qwen/Qwen4-35B-A3B",
			want:  "Qwen/Qwen4-35B-A3B",
		},
		{
			name:    "two segment private host alias on local run",
			model:   "workstation01/Qwen4-35B-A3B",
			isLocal: true,
			want:    "local/Qwen4-35B-A3B",
		},
		{
			name:    "two segment with matching recipe canonical model",
			model:   "workstation01/Qwen4-35B-A3B",
			recipe:  &RecipeInfo{ID: "qwen4/strata", Model: "Qwen/Qwen4-35B-A3B"},
			isLocal: true,
			want:    "Qwen/Qwen4-35B-A3B",
		},
		{
			name:  "standard cloud org/model preserved",
			model: "deepseek/deepseek-flash",
			want:  "deepseek/deepseek-flash",
		},
		{
			name:    "standard three segment local runtime prefix preserved",
			model:   "local/Qwen/Qwen4-35B-A3B",
			isLocal: true,
			want:    "local/Qwen/Qwen4-35B-A3B",
		},
		{
			name:    "standard local runtime prefix preserved",
			model:   "local/Qwen4-35B-A3B",
			isLocal: true,
			want:    "local/Qwen4-35B-A3B",
		},
		{
			name:    "recipe model overrides LiteLLM swarm route alias",
			model:   "local/alex-swarm",
			recipe:  &RecipeInfo{ID: "qwen4/alex-swarm", Model: "Qwen/Qwen4-35B-A3B"},
			isLocal: true,
			want:    "Qwen/Qwen4-35B-A3B",
		},
		{
			name:    "recipe model overrides LiteLLM bench route alias",
			model:   "local/qwen4-bench-strata-fp16",
			recipe:  &RecipeInfo{ID: "qwen4/strata-fp16", Model: "Qwen/Qwen4-35B-A3B"},
			isLocal: true,
			want:    "Qwen/Qwen4-35B-A3B",
		},
		{
			name:    "recipe model with private host prefix is itself canonicalized",
			model:   "local/alex-swarm",
			recipe:  &RecipeInfo{ID: "qwen4/alex-swarm", Model: "gpu-box/Qwen/Qwen4-35B-A3B"},
			isLocal: true,
			want:    "Qwen/Qwen4-35B-A3B",
		},
		{
			name:    "local recipe model with two segment private prefix stripped",
			model:   "local/alex-swarm",
			recipe:  &RecipeInfo{ID: "rack/weights", Model: "internal-rack/Weights"},
			isLocal: true,
			want:    "local/Weights",
		},
		{
			name:    "local recipe model with three segment private prefix stripped",
			model:   "local/alex-swarm",
			recipe:  &RecipeInfo{ID: "rack/weights", Model: "internal-rack/acme/Weights"},
			isLocal: true,
			want:    "acme/Weights",
		},
		{
			name:    "local recipe model with public org prefix preserved",
			model:   "local/alex-swarm",
			recipe:  &RecipeInfo{ID: "qwen4/strata", Model: "Qwen/Qwen4-35B-A3B"},
			isLocal: true,
			want:    "Qwen/Qwen4-35B-A3B",
		},
		{
			name:    "local recipe model with meta-llama prefix preserved",
			model:   "local/llama-route",
			recipe:  &RecipeInfo{ID: "llama/strata", Model: "meta-llama/Llama-5-70B"},
			isLocal: true,
			want:    "meta-llama/Llama-5-70B",
		},
		{
			name:    "recipe with blank model falls back to run model",
			model:   "local/alex-swarm",
			recipe:  &RecipeInfo{ID: "qwen4/alex-swarm", Model: "   "},
			isLocal: true,
			want:    "local/alex-swarm",
		},
		{
			name:   "recipe model used even when run model is empty",
			model:  "",
			recipe: &RecipeInfo{ID: "qwen4/strata", Model: "Qwen/Qwen4-35B-A3B"},
			want:   "Qwen/Qwen4-35B-A3B",
		},
		{
			name:  "empty model without recipe is default",
			model: "  ",
			want:  "default",
		},
		{
			name:  "single segment model preserved",
			model: "gpt-6.2-sol",
			want:  "gpt-6.2-sol",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CanonicalModel(tc.model, tc.recipe, tc.isLocal)
			if got != tc.want {
				t.Fatalf("CanonicalModel(%q, isLocal=%v) = %q, want %q", tc.model, tc.isLocal, got, tc.want)
			}
		})
	}
}

func TestSanitizeMetaAndRunDirHostNeutral(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runID, _, err := store.NewRunDir("r-rain-window", "omp", "privatebox/Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(runID, "privatebox") {
		t.Fatalf("expected host-neutral run ID, got %q", runID)
	}
	if !strings.Contains(runID, "qwen-qwen4-35b-a3b") {
		t.Fatalf("expected canonical model slug in run ID, got %q", runID)
	}

	raw := RunMeta{
		ID:      runID,
		Task:    "r-rain-window",
		User:    "alice",
		Harness: "omp",
		Model:   "privatebox/Qwen/Qwen4-35B-A3B",
		Effort:  "high",
		Command: "omp --profile secret --model privatebox/Qwen/Qwen4-35B-A3B -p long prompt",
		Usage:   &UsageInfo{IsLocal: true},
	}
	pub := SanitizeMetaForPublic(raw)
	if pub.Model != "Qwen/Qwen4-35B-A3B" {
		t.Fatalf("unexpected public model: %q", pub.Model)
	}
	if pub.Command != "" {
		t.Fatalf("expected command stripped, got %q", pub.Command)
	}
	if strings.Contains(raw.SystemKey(), "privatebox") {
		t.Fatalf("SystemKey leaked private host prefix: %q", raw.SystemKey())
	}
}

func TestSanitizeMetaForPublicSanitizesNestedRecipeModel(t *testing.T) {
	cases := []struct {
		name   string
		recipe string
		want   string
	}{
		{"two segment private prefix", "internal-rack/Weights", "local/Weights"},
		{"three segment private prefix", "internal-rack/acme/Weights", "acme/Weights"},
		{"public org prefix", "Qwen/Qwen4-35B-A3B", "Qwen/Qwen4-35B-A3B"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &RecipeInfo{ID: "rack/weights", Model: tc.recipe, HardwareGPUs: "1x GPU"}
			raw := RunMeta{ID: "r1", Model: "local/alex-swarm", Recipe: rec}
			pub := SanitizeMetaForPublic(raw)
			if pub.Recipe == nil || pub.Recipe.Model != tc.want {
				t.Fatalf("recipe.model = %+v, want %q", pub.Recipe, tc.want)
			}
			if pub.Model != tc.want {
				t.Fatalf("model = %q, want %q", pub.Model, tc.want)
			}
			if rec.Model != tc.recipe {
				t.Fatalf("SanitizeMetaForPublic mutated the caller's recipe: %q", rec.Model)
			}
			if strings.Contains(pub.Recipe.Model, "internal-rack") {
				t.Fatalf("private host prefix leaked into recipe.model: %q", pub.Recipe.Model)
			}
		})
	}
}
