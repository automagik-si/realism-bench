package runstore

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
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
			want:    "local/acme/Weights",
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
		{"three segment private prefix", "internal-rack/acme/Weights", "local/acme/Weights"},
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

func TestSanitizeMetaForPublicIsIdempotent(t *testing.T) {
	cases := []struct {
		name        string
		model       string
		recipeModel string
		usage       *UsageInfo
		wantModel   string
		wantRecipe  string
	}{
		{"three segment private host and unknown org", "local/alex-swarm", "test-rack/acme/Weights", &UsageInfo{IsLocal: true}, "local/acme/Weights", "local/acme/Weights"},
		{"two segment private host", "local/alex-swarm", "test-rack/Weights", &UsageInfo{IsLocal: true}, "local/Weights", "local/Weights"},
		{"known public org", "local/alex-swarm", "Qwen/Qwen4-35B-A3B", &UsageInfo{IsLocal: true}, "Qwen/Qwen4-35B-A3B", "Qwen/Qwen4-35B-A3B"},
		{"whitespace-only recipe model keeps route", "local/route", "   ", nil, "local/route", ""},
		{"local hint without usage, energy or GPU", "local/route", "test-rack/acme/Weights", nil, "local/acme/Weights", "local/acme/Weights"},
		{"trailing slash and space", "local/route", "test-rack/Weights /", nil, "local/Weights", "local/Weights"},
		{"spaces around every segment", "local/route", " / test-rack / acme / Weights / ", nil, "local/acme/Weights", "local/acme/Weights"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := RunMeta{ID: "r1", User: "alice", Harness: "omp", Model: tc.model, Usage: tc.usage,
				Recipe: &RecipeInfo{ID: "rack/weights", Model: tc.recipeModel}}
			once := SanitizeMetaForPublic(raw)
			twice := SanitizeMetaForPublic(once)
			if once.Model != tc.wantModel || twice.Model != tc.wantModel {
				t.Fatalf("model once=%q twice=%q, want %q", once.Model, twice.Model, tc.wantModel)
			}
			if once.Recipe.Model != tc.wantRecipe || twice.Recipe.Model != tc.wantRecipe {
				t.Fatalf("recipe.model once=%q twice=%q, want %q", once.Recipe.Model, twice.Recipe.Model, tc.wantRecipe)
			}
			if raw.SystemKey() != once.SystemKey() || once.SystemKey() != twice.SystemKey() {
				t.Fatalf("system key drifted: raw=%q once=%q twice=%q", raw.SystemKey(), once.SystemKey(), twice.SystemKey())
			}
			if strings.Contains(twice.SystemKey(), "test-rack") || strings.Contains(twice.Model, "default") {
				t.Fatalf("unexpected public identity: model=%q key=%q", twice.Model, twice.SystemKey())
			}
		})
	}
}

func TestLocalModelHintMarksRunLocal(t *testing.T) {
	for _, m := range []string{"local/x", " Ollama/x", "VLLM/x", "mlx/x", "lmstudio/x"} {
		if !IsLocalModelHint(m) {
			t.Fatalf("IsLocalModelHint(%q) = false", m)
		}
	}
	if IsLocalModelHint("openai/gpt-6") {
		t.Fatal("cloud route reported as local")
	}
	raw := RunMeta{Model: "local/route", Recipe: &RecipeInfo{ID: "rack/weights", Model: "test-rack/Weights"}}
	if got := raw.PublicModel(); got != "local/Weights" {
		t.Fatalf("PublicModel = %q, want local/Weights", got)
	}
	if strings.Contains(raw.SystemKey(), "test-rack") {
		t.Fatalf("SystemKey leaked private prefix: %q", raw.SystemKey())
	}
}

func TestCanonicalModelOuterSlashSpaceIsFixedPoint(t *testing.T) {
	cases := map[string]string{
		"test-rack/Weights /":              "local/Weights",
		" / test-rack / acme / Weights / ": "local/acme/Weights",
	}
	for in, want := range cases {
		once := CanonicalModel(in, nil, true)
		if once != want || CanonicalModel(once, nil, true) != want {
			t.Fatalf("CanonicalModel(%q) once=%q twice=%q, want %q", in, once, CanonicalModel(once, nil, true), want)
		}
	}
}

func TestSanitizeMetaForPublicPersistsRouteOnlyLocality(t *testing.T) {
	raw := RunMeta{ID: "r1", User: "alice", Harness: "omp", Model: "local/route",
		Recipe: &RecipeInfo{ID: "rack/qwen", Model: "Qwen/Qwen4-35B-A3B"}}
	pub := SanitizeMetaForPublic(raw)
	if pub.Model != "Qwen/Qwen4-35B-A3B" || !pub.IsLocal {
		t.Fatalf("model=%q is_local=%v, want Qwen/Qwen4-35B-A3B and true", pub.Model, pub.IsLocal)
	}
	// A later recipe PATCH re-sanitizes the stored meta: locality must survive it.
	pub.Recipe = &RecipeInfo{ID: "rack/weights", Model: "test-rack/Weights"}
	again := SanitizeMetaForPublic(pub)
	if again.Recipe.Model != "local/Weights" || again.Model != "local/Weights" || !again.IsLocal {
		t.Fatalf("after patch: model=%q recipe.model=%q is_local=%v", again.Model, again.Recipe.Model, again.IsLocal)
	}
}

func TestIsLocalModelHintSplitsSegments(t *testing.T) {
	for _, m := range []string{" / local / Weights / ", "ollama/Weights", "/VLLM/x/", " mlx / x", "lmstudio//x"} {
		if !IsLocalModelHint(m) {
			t.Fatalf("IsLocalModelHint(%q) = false", m)
		}
	}
	for _, m := range []string{"local", " / local / ", "localhost/x", "test-rack/local", "", "openai/gpt-6"} {
		if IsLocalModelHint(m) {
			t.Fatalf("IsLocalModelHint(%q) = true", m)
		}
	}
}

// TestSanitizeMetaForPublicWholeStructFixedPoint checks that one sanitizing pass is a fixed
// point of the whole RunMeta (not only Model), over named regressions and a cross product of
// model routes, recipe declarations and locality evidence.
func TestSanitizeMetaForPublicWholeStructFixedPoint(t *testing.T) {
	named := []struct {
		name      string
		meta      RunMeta
		wantLocal bool
		wantModel string
	}{
		{"default route with ollama recipe, no telemetry",
			RunMeta{Model: "default", Recipe: &RecipeInfo{ID: "r", Model: "ollama/Weights"}}, true, "ollama/Weights"},
		{"spaced local route without recipe",
			RunMeta{Model: " / local / Weights / "}, true, "local/Weights"},
		{"host alias hiding a local runtime",
			RunMeta{Model: "test-rack/local/Weights"}, true, "local/Weights"},
		{"recipe host alias hiding a local runtime",
			RunMeta{Model: "default", Recipe: &RecipeInfo{ID: "r", Model: "test-rack/ollama/Weights"}}, true, "ollama/Weights"},
		{"trailing slash and space recipe",
			RunMeta{Model: "local/route", Recipe: &RecipeInfo{ID: "r", Model: "test-rack/Weights /"}}, true, "local/Weights"},
		{"three segment recipe",
			RunMeta{Model: "local/route", Recipe: &RecipeInfo{ID: "r", Model: "test-rack/acme/Weights"}}, true, "local/acme/Weights"},
		{"blank recipe model keeps route",
			RunMeta{Model: "local/route", Recipe: &RecipeInfo{ID: "r", Model: "  "}}, true, "local/route"},
		{"slash-only recipe model keeps route",
			RunMeta{Model: "openai/gpt-6", Recipe: &RecipeInfo{ID: "r", Model: " / "}}, false, "openai/gpt-6"},
		{"cloud model stays cloud",
			RunMeta{Model: "test-rack/acme/Weights"}, false, "acme/Weights"},
	}
	for _, tc := range named {
		t.Run(tc.name, func(t *testing.T) {
			tc.meta.ID, tc.meta.User, tc.meta.Harness, tc.meta.Command = "r1", "alice", "omp", "omp --profile secret"
			once := SanitizeMetaForPublic(tc.meta)
			twice := SanitizeMetaForPublic(once)
			if !reflect.DeepEqual(once, twice) {
				t.Fatalf("not a fixed point:\n once=%+v\ntwice=%+v", once, twice)
			}
			if once.IsLocal != tc.wantLocal || once.Model != tc.wantModel || once.Command != "" {
				t.Fatalf("is_local=%v model=%q command=%q, want %v %q", once.IsLocal, once.Model, once.Command, tc.wantLocal, tc.wantModel)
			}
			if tc.meta.SystemKey() != once.SystemKey() || strings.Contains(once.SystemKey(), "test-rack") {
				t.Fatalf("system key raw=%q once=%q", tc.meta.SystemKey(), once.SystemKey())
			}
		})
	}

	models := []string{"", "default", "local/route", " / local / Weights / ", "ollama/Weights", "test-rack/Weights /",
		"test-rack/acme/Weights", "test-rack/local/Weights", "test-rack/qwen/Qwen4", "Qwen/Qwen4-35B-A3B", "openai/gpt-6", "x/y/z/w", "/"}
	recipes := []*RecipeInfo{nil}
	for _, rm := range append([]string{"   ", " / "}, models...) {
		recipes = append(recipes, &RecipeInfo{ID: "rack/x", Model: rm})
	}
	recipes = append(recipes, &RecipeInfo{ID: "rack/gpu", Model: "test-rack/Weights", HardwareGPUs: "2x GPU"})
	evidence := []func(*RunMeta){
		func(*RunMeta) {},
		func(m *RunMeta) { m.IsLocal = true },
		func(m *RunMeta) { m.Usage = &UsageInfo{IsLocal: true} },
		func(m *RunMeta) { m.Energy = &EnergyInfo{EnergyWh: 1} },
	}
	// Every case runs with ProducingRoute unset and set to local, host-bearing, blank, default
	// and cloud routes, so the producing route never breaks the fixed point.
	routes := []string{"", "local/alex-swarm", "test-rack/local/Weights", "test-rack/alex-swarm", "  ", "default", "openai/gpt-6"}
	n := 0
	for _, model := range models {
		for _, rec := range recipes {
			for _, ev := range evidence {
				for _, route := range routes {
					m := RunMeta{ID: "r1", User: "alice", Harness: "omp", Model: model, Effort: "high", Command: "secret", ProducingRoute: route}
					if rec != nil {
						rc := *rec
						m.Recipe = &rc
					}
					ev(&m)
					once := SanitizeMetaForPublic(m)
					twice := SanitizeMetaForPublic(once)
					if !reflect.DeepEqual(once, twice) {
						t.Fatalf("model=%q recipe=%+v: not a fixed point:\n once=%+v\ntwice=%+v", model, rec, once, twice)
					}
					// A pinned public ID survives sanitizing unchanged and keeps the fixed point.
					pinned := m
					pinned.PublicID = "t/20261101-101010_omp_run-0123456789"
					ponce := SanitizeMetaForPublic(pinned)
					if ptwice := SanitizeMetaForPublic(ponce); !reflect.DeepEqual(ponce, ptwice) || ponce.PublicID != pinned.PublicID {
						t.Fatalf("model=%q recipe=%+v: pinned not a fixed point:\n once=%+v\ntwice=%+v", model, rec, ponce, ptwice)
					}
					if ponce.PublicID = ""; !reflect.DeepEqual(ponce, once) {
						t.Fatalf("model=%q recipe=%+v: pin changed sanitizing:\n pinned=%+v\nunpinned=%+v", model, rec, ponce, once)
					}
					if m.SystemKey() != once.SystemKey() || m.PublicModel() != once.Model {
						t.Fatalf("model=%q recipe=%+v: key raw=%q once=%q, public raw=%q once=%q", model, rec, m.SystemKey(), once.SystemKey(), m.PublicModel(), once.Model)
					}
					if once.IsLocal && strings.Contains(once.Model, "test-rack") {
						t.Fatalf("model=%q recipe=%+v: local public model leaks host: %q", model, rec, once.Model)
					}
					if once.ProducingRoute != "" {
						inAliases := false
						for _, a := range once.ModelAliases {
							inAliases = inAliases || a == once.ProducingRoute
						}
						if once.ProducingRoute == "default" || (once.ProducingRoute != once.Model && !inAliases) ||
							(once.IsLocal && strings.Contains(once.ProducingRoute, "test-rack")) {
							t.Fatalf("model=%q recipe=%+v route=%q: producing_route=%q model=%q aliases=%v", model, rec, route, once.ProducingRoute, once.Model, once.ModelAliases)
						}
					} else if strings.TrimSpace(route) != "" && route != "default" {
						t.Fatalf("model=%q recipe=%+v route=%q: producing route dropped", model, rec, route)
					}
					n++
				}
			}
		}
	}
	if n < 500 {
		t.Fatalf("cross product too small: %d", n)
	}
}

func TestPublicRunIDHidesPreUpgradeHostSlugs(t *testing.T) {
	pre := RunMeta{ID: "r-rain-window/20261205-223208_manual_test-rack-weights", Task: "r-rain-window",
		Model: "local/route", Recipe: &RecipeInfo{ID: "rack/w", Model: "test-rack/Weights"}}
	pub := PublicRunID(pre)
	if !strings.HasPrefix(pub, "r-rain-window/20261205-223208_manual_run-") || strings.Contains(pub, "test-rack") || len(pub) != len("r-rain-window/20261205-223208_manual_run-")+10 {
		t.Fatalf("PublicRunID = %q", pub)
	}
	if PublicRunID(pre) != pub {
		t.Fatal("PublicRunID is not deterministic")
	}
	// Sanitizing the meta (as the server does before projecting) does not change the public ID.
	sm := SanitizeMetaForPublic(pre)
	if PublicRunID(sm) != pub {
		t.Fatalf("PublicRunID(sanitized) = %q, want %q", PublicRunID(sm), pub)
	}

	// The alias depends only on the immutable stored ID: updating the recipe (as PATCH /recipe
	// does) never changes a published public ID.
	for _, model := range []string{"Qwen/Weights", "local/Other", "", "test-rack/Weights", "openai/gpt-6"} {
		patched := pre
		patched.Recipe = &RecipeInfo{ID: "rack/w", Model: model, HardwareGPUs: "1x GPU"}
		patched.Recipe = SanitizeMetaForPublic(patched).Recipe
		if got := PublicRunID(patched); got != pub {
			t.Fatalf("PublicRunID after recipe model %q = %q, want %q", model, got, pub)
		}
	}

	// A pinned public ID overrides the derivation, even when the current recipe would make the
	// stored ID look host-neutral.
	pinned := RunMeta{ID: "r-rain-window/20261205-223208_manual_local-ryzen-weights", Model: "local/route", Recipe: &RecipeInfo{ID: "r1", Model: "ryzen/Weights"}}
	pinnedPub := PublicRunID(pinned)
	if strings.Contains(pinnedPub, "ryzen") {
		t.Fatalf("PublicRunID(pinned fixture) = %q", pinnedPub)
	}
	pinned.Recipe = &RecipeInfo{ID: "r1", Model: "Qwen/Weights"}
	if got := PublicRunID(pinned); got != pinned.ID {
		t.Fatalf("unpinned derivation after recipe change = %q, want raw %q", got, pinned.ID)
	}
	pinned.PublicID = " " + pinnedPub + " "
	if got := PublicRunID(pinned); got != pinnedPub {
		t.Fatalf("PublicRunID(pinned) = %q, want %q", got, pinnedPub)
	}

	hidden := RunMeta{ID: "r-rain-window/20261101-101010_omp_ryzen-qwen-qwen4-35b-a3b", Model: "ryzen/Qwen/Qwen4-35B-A3B", Usage: &UsageInfo{IsLocal: true}}
	if got := PublicRunID(hidden); strings.Contains(got, "ryzen") || !strings.Contains(got, "_omp_run-") {
		t.Fatalf("PublicRunID(hidden) = %q", got)
	}
	knownButPrivate := RunMeta{ID: "t/20261101-101010_omp_local-ryzen-weights", Model: "local/route", Recipe: &RecipeInfo{Model: "ryzen/Weights"}}
	if got := PublicRunID(knownButPrivate); strings.Contains(got, "ryzen") {
		t.Fatalf("PublicRunID(knownButPrivate) = %q", got)
	}

	unchanged := []RunMeta{
		{ID: "r-rain-window/20261205-223208_manual_local-weights", Model: "local/route", Recipe: &RecipeInfo{Model: "test-rack/Weights"}},
		{ID: "r-rain-window/20261205-223208_manual_local-weights-2", Model: "local/route", Recipe: &RecipeInfo{Model: "test-rack/Weights"}},
		{ID: "r-rain-window/20261205-223208_omp_openai-gpt-6", Model: "openai/gpt-6"},
		{ID: "r-rain-window/20261205-223208_omp_qwen-qwen4", Model: "local/route", Recipe: &RecipeInfo{Model: "Qwen/Qwen4"}, IsLocal: true},
		{ID: "r-rain-window/custom-run", Model: "test-rack/Weights"},
		{ID: "local-check", Model: "test-rack/Weights"},
	}
	for _, m := range unchanged {
		if got := PublicRunID(m); got != m.ID {
			t.Fatalf("PublicRunID(%q) = %q, want unchanged", m.ID, got)
		}
	}

	// IDs minted by the current store from a public model are always their own public ID.
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []RunMeta{
		{Model: "local/route", Recipe: &RecipeInfo{Model: "test-rack/Weights"}},
		{Model: "default", Recipe: &RecipeInfo{Model: "ollama/Weights"}},
		{Model: "test-rack/acme/Weights", IsLocal: true},
		{Model: "Qwen/Qwen4-35B-A3B-Instruct-2607-Thinking-FP8-Extended"},
	} {
		for i := 0; i < 2; i++ {
			id, _, err := st.NewRunDir("t", "omp", SanitizeMetaForPublic(m).Model)
			if err != nil {
				t.Fatal(err)
			}
			m.ID = id
			if got := PublicRunID(m); got != id {
				t.Fatalf("PublicRunID(%q) = %q, want unchanged", id, got)
			}
		}
	}
}

// TestSanitizeMetaForPublicRecordsSubmittedRouteAlias checks that the submitted route a recipe
// replaces is kept, host-neutral, sorted and deduplicated, in ModelAliases, idempotently.
func TestSanitizeMetaForPublicRecordsSubmittedRouteAlias(t *testing.T) {
	m := RunMeta{ID: "r1", Model: "test-rack/alex-swarm", IsLocal: true, Recipe: &RecipeInfo{ID: "r", Model: "Qwen/Qwen4"}}
	once := SanitizeMetaForPublic(m)
	if once.Model != "Qwen/Qwen4" || !reflect.DeepEqual(once.ModelAliases, []string{"local/alex-swarm"}) {
		t.Fatalf("model=%q aliases=%v", once.Model, once.ModelAliases)
	}
	if twice := SanitizeMetaForPublic(once); !reflect.DeepEqual(once, twice) {
		t.Fatalf("not a fixed point:\n once=%+v\ntwice=%+v", once, twice)
	}
	// Existing aliases are merged, sorted and deduplicated.
	m.ModelAliases = []string{"zeta/z", "local/alex-swarm", " ", "zeta/z"}
	if got := SanitizeMetaForPublic(m).ModelAliases; !reflect.DeepEqual(got, []string{"local/alex-swarm", "zeta/z"}) {
		t.Fatalf("aliases = %v", got)
	}
	// No recipe, a matching recipe or a "default" route records nothing.
	for _, mm := range []RunMeta{
		{Model: "openai/gpt-6"},
		{Model: "openai/gpt-6", Recipe: &RecipeInfo{ID: "r", Model: "openai/gpt-6"}},
		{Model: "default", Recipe: &RecipeInfo{ID: "r", Model: "openai/gpt-6"}},
	} {
		if got := SanitizeMetaForPublic(mm).ModelAliases; got != nil {
			t.Fatalf("%+v: aliases = %v, want none", mm, got)
		}
	}
}

func TestSanitizeMetaForPublicPreservesExplicitRemoteLocality(t *testing.T) {
	raw := RunMeta{
		ID:               "r-remote-vllm",
		Model:            "vllm/remote-model",
		IsLocal:          false,
		EndpointLocality: "  REMOTE ",
	}
	once := SanitizeMetaForPublic(raw)
	if once.IsLocal {
		t.Fatalf("expected explicit remote endpoint_locality to keep IsLocal=false, got %+v", once)
	}
	if once.EndpointLocality != "remote" {
		t.Fatalf("EndpointLocality = %q, want remote", once.EndpointLocality)
	}
	if once.PublicModel() != "vllm/remote-model" {
		t.Fatalf("PublicModel() = %q, want vllm/remote-model", once.PublicModel())
	}
	if twice := SanitizeMetaForPublic(once); !reflect.DeepEqual(once, twice) {
		t.Fatalf("not idempotent:\n once=%+v\ntwice=%+v", once, twice)
	}

	// Explicit local signals still take precedence over EndpointLocality="remote".
	explicitLocal := RunMeta{
		ID:               "r-explicit-local",
		Model:            "vllm/remote-model",
		IsLocal:          true,
		EndpointLocality: "remote",
	}
	sanLocal := SanitizeMetaForPublic(explicitLocal)
	if !sanLocal.IsLocal {
		t.Fatalf("expected explicit IsLocal=true to remain true, got %+v", sanLocal)
	}
	if twice := SanitizeMetaForPublic(sanLocal); !reflect.DeepEqual(sanLocal, twice) {
		t.Fatalf("explicit local not idempotent:\n once=%+v\ntwice=%+v", sanLocal, twice)
	}
}

// TestSaveMetaIsAtomicAndNeverWritesThroughLinks checks that SaveMeta replaces meta.json instead
// of writing into it: a hard link or symlink planted as meta.json leaves its target untouched.
func TestSaveMetaIsAtomicAndNeverWritesThroughLinks(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, dir, err := st.NewRunDir("t", "omp", "m")
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.txt")
	const body = "precious\n"
	for name, plant := range map[string]func(string) error{
		"hard link": func(p string) error { return os.Link(outside, p) },
		"symlink":   func(p string) error { return os.Symlink(outside, p) },
	} {
		if err := os.WriteFile(outside, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		metaPath := filepath.Join(dir, "meta.json")
		_ = os.Remove(metaPath)
		if err := plant(metaPath); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveMeta(dir, RunMeta{ID: "t/x", Task: "t", Model: "m"}); err != nil {
			t.Fatalf("%s: SaveMeta: %v", name, err)
		}
		if raw, err := os.ReadFile(outside); err != nil || string(raw) != body {
			t.Fatalf("%s: outside file written through: %q %v", name, raw, err)
		}
		fi, err := os.Lstat(metaPath)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o644 {
			t.Fatalf("%s: meta.json not a fresh regular 0644 file: %v %v", name, fi, err)
		}
		if oi, _ := os.Stat(outside); os.SameFile(fi, oi) {
			t.Fatalf("%s: meta.json still shares the outside inode", name)
		}
		if tmps, _ := filepath.Glob(filepath.Join(dir, ".meta.json.tmp-*")); len(tmps) != 0 {
			t.Fatalf("%s: temp files left behind: %v", name, tmps)
		}
	}
}

// TestLoadRefusesPathsInsideRunDirectories checks that only run roots resolve: an explicit ID
// pointing into a run's quarantine (or any nested, dot or empty segment) is refused even when it
// holds a complete meta.json.
func TestLoadRefusesPathsInsideRunDirectories(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runID, dir, err := st.NewRunDir("t", "omp", "m")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(dir, RunMeta{ID: runID, Task: "t", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	q := filepath.Join(dir, ".quarantine-123", "nested")
	if err := os.MkdirAll(q, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{filepath.Dir(q), q} {
		if err := st.SaveMeta(d, RunMeta{ID: "forged", Task: "t", Model: "forged"}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "judge.json"), []byte(`{"judge_model":"self","overall":100}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if b, err := st.Load(runID); err != nil || b.Meta.Model != "m" {
		t.Fatalf("run root not loadable: %+v %v", b, err)
	}
	for _, id := range []string{
		runID + "/.quarantine-123",
		runID + "/.quarantine-123/nested",
		"/" + runID + "/.quarantine-123/",
		runID + "/workspace",
		"t/.quarantine-123",
		"t//" + filepath.Base(dir),
		"./" + runID,
		"t/../t/" + filepath.Base(dir),
		".quarantine-123",
	} {
		if b, err := st.Load(id); err == nil {
			t.Fatalf("Load(%q) = %+v, want refusal", id, b.Meta)
		}
	}
}

// seedStoreRun writes a loadable run (meta.json plus a judge report) at dir with the given ID.
func seedStoreRun(t *testing.T, st *Store, dir, id string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(dir, RunMeta{ID: id, Task: strings.SplitN(id, "/", 2)[0], Model: "m"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "judge.json"), []byte(`{"judge_model":"self","overall":100}`), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestLoadAndListRefuseSymlinkedAndDotDirs checks that direct lookup, abbreviated lookup and
// enumeration apply one rule: task and run folders must be real directories whose names do not
// start with a dot. Symlinked and dot-prefixed task or run folders holding a complete run are
// refused by all three.
func TestLoadAndListRefuseSymlinkedAndDotDirs(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runs := st.RunsDir()
	// One genuine run, so the refusals below are not an empty store.
	seedStoreRun(t, st, filepath.Join(runs, "real", "run-ok"), "real/run-ok")

	// Run material outside the store that symlinks point at.
	outsideTask := t.TempDir()
	seedStoreRun(t, st, filepath.Join(outsideTask, "run-via-task-link"), "linktask/run-via-task-link")
	outsideRun := filepath.Join(t.TempDir(), "run-target")
	seedStoreRun(t, st, outsideRun, "real/run-link")

	if err := os.Symlink(outsideTask, filepath.Join(runs, "linktask")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideRun, filepath.Join(runs, "real", "run-link")); err != nil {
		t.Fatal(err)
	}
	seedStoreRun(t, st, filepath.Join(runs, ".hidden", "run1"), ".hidden/run1")
	seedStoreRun(t, st, filepath.Join(runs, "task", ".hidden"), "task/.hidden")
	// A real task folder that holds only a dot run must not resolve through it either.
	seedStoreRun(t, st, filepath.Join(runs, "task", ".hidden2"), "task/hidden2-forged")

	listed, err := st.List("")
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].Meta.ID != "real/run-ok" {
		ids := []string{}
		for _, b := range listed {
			ids = append(ids, b.Meta.ID)
		}
		t.Fatalf("List = %v, want only real/run-ok", ids)
	}
	for _, filter := range []string{"linktask", ".hidden", "task"} {
		if got, _ := st.List(filter); len(got) != 0 {
			t.Fatalf("List(%q) = %d runs, want 0", filter, len(got))
		}
	}
	if b, err := st.Load("real/run-ok"); err != nil || b.Meta.ID != "real/run-ok" {
		t.Fatalf("genuine run not loadable: %+v %v", b.Meta, err)
	}
	for _, id := range []string{
		"linktask/run-via-task-link", // symlinked task folder, direct lookup
		"run-via-task-link",          // symlinked task folder, abbreviated lookup
		"real/run-link",              // symlinked run folder, direct lookup
		"run-link",                   // symlinked run folder, abbreviated lookup
		".hidden/run1",               // dot task folder
		"task/.hidden",               // dot run folder
		"hidden2-forged",             // abbreviated lookup of a dot run folder's meta ID
	} {
		if b, err := st.Load(id); err == nil {
			t.Fatalf("Load(%q) = %+v (dir %s), want refusal", id, b.Meta, b.Dir)
		}
	}
}

// TestStoreEntryNameRule pins the one component-validity rule RunDir, Load and List share.
func TestStoreEntryNameRule(t *testing.T) {
	for name, want := range map[string]bool{
		"version..two": true, "20261206-000000_manual_version..two": true, "gpt-6.2-sol": true, "r-rain-window": true,
		"": false, ".": false, "..": false, ".hidden": false, "a/../b": false, "a/b": false, `a\b`: false,
		"a\x00b": false, " a": false, "a ": false,
	} {
		if got := isStoreEntryName(name); got != want {
			t.Errorf("isStoreEntryName(%q) = %v, want %v", name, got, want)
		}
	}
	if got := cleanSlug("gpt-6.2-sol"); got != "gpt-6.2-sol" {
		t.Errorf("cleanSlug kept single dots as %q", got)
	}
	for _, in := range []string{"version..two", "version...two", "a.....b", "..x..", "x/../y"} {
		if got := cleanSlug(in); strings.Contains(got, "..") || got == "" {
			t.Errorf("cleanSlug(%q) = %q, want no \"..\"", in, got)
		}
	}
}

// TestNewRunIDsForDoubleDotModelRoundTrip checks that a model named "version..two" mints a run
// ID without "..", through both ReserveStagingRunDir and NewRunDir, and that the published run
// is listed and loadable by that ID.
func TestNewRunIDsForDoubleDotModelRoundTrip(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runID, stageDir, finalDir, err := st.ReserveStagingRunDir("r-rain-window", "manual", "version..two")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(runID, "..") || !strings.HasSuffix(runID, "_manual_version-two") {
		t.Fatalf("staged run ID = %q, want a clean version-two slug", runID)
	}
	if err := st.SaveMeta(stageDir, RunMeta{ID: runID, Task: "r-rain-window", Model: "version..two"}); err != nil {
		t.Fatal(err)
	}
	if !atomicNoReplaceSupported {
		err := st.PublishStagedRunDir(stageDir, finalDir)
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("PublishStagedRunDir err = %v, want errors.ErrUnsupported", err)
		}
		assertPathMissing(t, finalDir)
		if fi, err := os.Lstat(stageDir); err != nil || !fi.IsDir() {
			t.Fatalf("staged dir not intact after unsupported publish: fi=%v err=%v", fi, err)
		}
		if fi, err := os.Lstat(filepath.Join(stageDir, "meta.json")); err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("staged meta.json not intact after unsupported publish: fi=%v err=%v", fi, err)
		}
		directID, directDir, err := st.NewRunDir("r-rain-window", "manual", "version..two")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(directID, "..") || !strings.HasSuffix(directID, "_manual_version-two") {
			t.Fatalf("NewRunDir ID = %q, want a clean version-two slug", directID)
		}
		if err := st.SaveMeta(directDir, RunMeta{ID: directID, Task: "r-rain-window", Model: "version..two"}); err != nil {
			t.Fatal(err)
		}
		listed, err := st.List("")
		if err != nil || len(listed) != 1 || listed[0].Meta.ID != directID {
			t.Fatalf("List = %+v, %v; want 1 run (%q)", listed, err, directID)
		}
		got, err := st.Load(directID)
		if err != nil || got.Meta.ID != directID || got.Dir != directDir {
			t.Fatalf("Load(%q) = %+v %v", directID, got.Meta, err)
		}
		return
	}
	if err := st.PublishStagedRunDir(stageDir, finalDir); err != nil {
		t.Fatal(err)
	}
	directID, directDir, err := st.NewRunDir("r-rain-window", "manual", "version..two")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(directID, "..") || directID == runID {
		t.Fatalf("NewRunDir ID = %q (staged %q)", directID, runID)
	}
	if err := st.SaveMeta(directDir, RunMeta{ID: directID, Task: "r-rain-window", Model: "version..two"}); err != nil {
		t.Fatal(err)
	}
	listed, err := st.List("")
	if err != nil || len(listed) != 2 {
		t.Fatalf("List = %d runs, %v; want 2", len(listed), err)
	}
	for _, b := range listed {
		got, err := st.Load(b.Meta.ID)
		if err != nil || got.Meta.ID != b.Meta.ID || got.Dir != b.Dir {
			t.Fatalf("Load(%q) of a listed run: %+v %v", b.Meta.ID, got.Meta, err)
		}
	}
}

// TestIssuedDoubleDotRunIDRoundTripsThroughListAndLoad checks that a run folder minted before
// slugs collapsed dots ("..._version..two") is listed and loadable by its ID, while ".", "..",
// dot-prefixed, nested and symlinked components are refused by both List and Load.
func TestIssuedDoubleDotRunIDRoundTripsThroughListAndLoad(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runs := st.RunsDir()
	const issued = "r-rain-window/20261206-000000_manual_version..two"
	seedStoreRun(t, st, filepath.Join(runs, filepath.FromSlash(issued)), issued)
	seedStoreRun(t, st, filepath.Join(runs, "r-rain-window", ".hidden"), "r-rain-window/.hidden")
	seedStoreRun(t, st, filepath.Join(runs, ".hidden", "run1"), ".hidden/run1")
	outside := filepath.Join(t.TempDir(), "linked..run")
	seedStoreRun(t, st, outside, "r-rain-window/linked..run")
	if err := os.Symlink(outside, filepath.Join(runs, "r-rain-window", "linked..run")); err != nil {
		t.Fatal(err)
	}

	listed, err := st.List("")
	if err != nil || len(listed) != 1 || listed[0].Meta.ID != issued {
		t.Fatalf("List = %+v %v, want only %s", listed, err, issued)
	}
	for _, id := range []string{issued, "20261206-000000_manual_version..two", "/" + issued + "/"} {
		b, err := st.Load(id)
		if err != nil || b.Meta.ID != issued || b.Dir != listed[0].Dir {
			t.Fatalf("Load(%q) = %+v %v, want the listed run", id, b.Meta, err)
		}
	}
	for _, id := range []string{
		".", "..", "r-rain-window/.", "r-rain-window/..", "../r-rain-window",
		".hidden", ".hidden/run1", "r-rain-window/.hidden",
		"a/../b", "r-rain-window/../r-rain-window/20261206-000000_manual_version..two",
		"r-rain-window/linked..run", "linked..run",
	} {
		if b, err := st.Load(id); err == nil {
			t.Fatalf("Load(%q) = %+v (dir %s), want refusal", id, b.Meta, b.Dir)
		}
	}
}

// TestPaddedRunIDsNeverResolveToUnpaddedSibling checks that whitespace in a run ID is validated
// as supplied: List skips padded task and run folders, and RunDir and Load refuse a leading-space
// task, a trailing-space run and a padded abbreviation instead of resolving them to the unpadded
// run.
func TestPaddedRunIDsNeverResolveToUnpaddedSibling(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runs := st.RunsDir()
	const issued = "r-rain-window/20261206-000000_manual_version..two"
	seedStoreRun(t, st, filepath.Join(runs, filepath.FromSlash(issued)), issued)
	seedStoreRun(t, st, filepath.Join(runs, " r-rain-window", "20261206-000000_manual_version..two"), " r-rain-window/20261206-000000_manual_version..two")
	seedStoreRun(t, st, filepath.Join(runs, "r-rain-window", "20261206-000000_manual_version..two "), "r-rain-window/20261206-000000_manual_version..two ")

	listed, err := st.List("")
	if err != nil || len(listed) != 1 || listed[0].Meta.ID != issued {
		t.Fatalf("List = %+v %v, want only %s", listed, err, issued)
	}
	if b, err := st.Load(issued); err != nil || b.Dir != listed[0].Dir {
		t.Fatalf("Load(%q) = %+v %v, want the listed run", issued, b.Meta, err)
	}
	for _, id := range []string{
		" " + issued,
		issued + " ",
		" 20261206-000000_manual_version..two ",
		"20261206-000000_manual_version..two ",
	} {
		if dir, err := st.RunDir(id); err == nil {
			t.Fatalf("RunDir(%q) = %s, want refusal", id, dir)
		}
		if b, err := st.Load(id); err == nil {
			t.Fatalf("Load(%q) = %+v (dir %s), want refusal", id, b.Meta, b.Dir)
		}
	}
}

// TestRunDirReservationReturnsLookupErrors checks that ReserveStagingRunDir and NewRunDir return
// a lookup error that a different suffix cannot fix (an inaccessible task folder, or a task path
// that is a file) promptly instead of trying further suffixes.
func TestRunDirReservationReturnsLookupErrors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(st.RunsDir(), "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if err := os.WriteFile(filepath.Join(st.RunsDir(), "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	within := func(name string, fn func() error) error {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- fn() }()
		select {
		case err := <-done:
			return err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "%s kept retrying", name)
			return nil
		}
	}
	reserve := func(task string) func() error {
		return func() error { _, _, _, err := st.ReserveStagingRunDir(task, "omp", "m"); return err }
	}
	newDir := func(task string) func() error {
		return func() error { _, _, err := st.NewRunDir(task, "omp", "m"); return err }
	}
	if err := within("ReserveStagingRunDir(locked)", reserve("locked")); err == nil || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("ReserveStagingRunDir on an inaccessible task folder: %v, want permission error", err)
	}
	if err := within("NewRunDir(locked)", newDir("locked")); err == nil || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("NewRunDir on an inaccessible task folder: %v, want permission error", err)
	}
	if err := within("ReserveStagingRunDir(file)", reserve("file")); err == nil {
		t.Fatal("ReserveStagingRunDir under a task path that is a file succeeded")
	}
	if err := within("NewRunDir(file)", newDir("file")); err == nil {
		t.Fatal("NewRunDir under a task path that is a file succeeded")
	}
}

// TestReserveStagingRunDirIsPrivateAndUnique checks that a staged run lives outside RunsDir in
// a 0700 folder, is invisible to Load and List until published, never reuses a leaf already
// published or staged, and that publishing moves it to the reserved final directory.
func TestReserveStagingRunDirIsPrivateAndUnique(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runID, stageDir, finalDir, err := st.ReserveStagingRunDir("t", "omp", "m")
	if err != nil {
		t.Fatal(err)
	}
	if rel, err := filepath.Rel(st.StagingDir(), stageDir); err != nil || strings.HasPrefix(rel, "..") {
		t.Fatalf("stage dir %s not under %s", stageDir, st.StagingDir())
	}
	if want := filepath.Join(st.RunsDir(), filepath.FromSlash(runID)); finalDir != want {
		t.Fatalf("final dir = %s, want %s", finalDir, want)
	}
	for _, d := range []string{st.StagingDir(), filepath.Dir(stageDir), stageDir} {
		if fi, err := os.Lstat(d); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s not a private 0700 directory: %v %v", d, fi, err)
		}
	}
	for _, sub := range []string{"workspace", "screenshots", "offrail", "segments"} {
		if !isValidStoreDir(filepath.Join(stageDir, sub)) {
			t.Fatalf("staged %s missing", sub)
		}
	}
	if err := st.SaveMeta(stageDir, RunMeta{ID: runID, Task: "t", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Load(runID); err == nil {
		t.Fatal("staged run loadable before publish")
	}
	if got, _ := st.List(""); len(got) != 0 {
		t.Fatalf("staged run listed before publish: %d", len(got))
	}

	// A second reservation in the same second never reuses the staged leaf.
	id2, stage2, _, err := st.ReserveStagingRunDir("t", "omp", "m")
	if err != nil || id2 == runID || stage2 == stageDir {
		t.Fatalf("second reservation reused the leaf: %q %q %v", id2, stage2, err)
	}

	if !atomicNoReplaceSupported {
		err := st.PublishStagedRunDir(stageDir, finalDir)
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("PublishStagedRunDir err = %v, want errors.ErrUnsupported", err)
		}
		assertPathMissing(t, finalDir)
		if fi, err := os.Lstat(stageDir); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("staged dir not intact at 0700 after unsupported publish: fi=%v err=%v", fi, err)
		}
		if fi, err := os.Lstat(filepath.Join(stageDir, "meta.json")); err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("staged meta.json not intact after unsupported publish: fi=%v err=%v", fi, err)
		}
		if _, err := st.Load(runID); err == nil {
			t.Fatal("unpublished staged run became loadable")
		}
		if got, err := st.List(""); err != nil || len(got) != 0 {
			t.Fatalf("List after unsupported publish = %d runs, %v; want 0", len(got), err)
		}
	} else {
		if err := st.PublishStagedRunDir(stageDir, finalDir); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Lstat(finalDir); err != nil || fi.Mode().Perm() != 0o755 {
			t.Fatalf("published run dir: %v %v", fi, err)
		}
		if b, err := st.Load(runID); err != nil || b.Meta.ID != runID {
			t.Fatalf("published run not loadable: %+v %v", b.Meta, err)
		}
		// Nor a leaf that is already published.
		if id3, _, _, err := st.ReserveStagingRunDir("t", "omp", "m"); err != nil || id3 == runID || id3 == id2 {
			t.Fatalf("third reservation reused a leaf: %q %v", id3, err)
		}
		// Publishing never replaces an existing run.
		if err := st.PublishStagedRunDir(stage2, finalDir); err == nil {
			t.Fatal("publish replaced an existing run directory")
		}
	}
	for _, bad := range []string{"", ".x", "a/b", "../t"} {
		if _, _, _, err := st.ReserveStagingRunDir(bad, "omp", "m"); err == nil {
			t.Fatalf("ReserveStagingRunDir(%q) accepted", bad)
		}
	}
}

func TestVoteTierFieldsRoundTripAndLegacyLines(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	legacyArena := `{"id":"v0","task":"t1","run_a":"a","run_b":"b","outcome":"A","voter":"local-voter","created_at":"2026-01-01T00:00:00Z"}` + "\n"
	legacyReality := `{"id":"r0","suite_version":"2.0","task":"t1","clip_id":"a","is_real":false,"guess":"ai","watch_ms":10,"voter":"anon-judge","created_at":"2026-01-01T00:00:00Z"}` + "\n"
	if err := os.WriteFile(st.VotesPath(), []byte(legacyArena), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.RealityVotesPath(), []byte(legacyReality), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendVote(VoteRecord{ID: "v1", Task: "t1", RunA: "a", RunB: "b", Outcome: "B", Voter: "h", ArenaID: "visual-realism", VoterTier: VoterTierPublicPasskey}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendRealityVote(RealityVote{ID: "r1", Task: "t1", ClipID: "a", Guess: "ai", Voter: "h", ArenaID: "visual-realism", VoterTier: VoterTierPublicPasskey}); err != nil {
		t.Fatal(err)
	}
	votes, err := st.ListVotes("")
	if err != nil || len(votes) != 2 {
		t.Fatalf("ListVotes = %+v, %v", votes, err)
	}
	if votes[0].VoterTier != "" || votes[0].ArenaID != "" || IsVerifiedVoterTier(votes[0].VoterTier) || votes[0].Voter != "local-voter" {
		t.Fatalf("legacy arena vote must read as unverified: %+v", votes[0])
	}
	if votes[1].VoterTier != VoterTierPublicPasskey || votes[1].ArenaID != "visual-realism" || !IsVerifiedVoterTier(votes[1].VoterTier) {
		t.Fatalf("verified arena vote lost its tier: %+v", votes[1])
	}
	rvs, err := st.ListRealityVotes("")
	if err != nil || len(rvs) != 2 {
		t.Fatalf("ListRealityVotes = %+v, %v", rvs, err)
	}
	if rvs[0].VoterTier != "" || IsVerifiedVoterTier(rvs[0].VoterTier) || rvs[1].VoterTier != VoterTierPublicPasskey || rvs[1].ArenaID != "visual-realism" {
		t.Fatalf("reality vote tiers wrong: %+v", rvs)
	}
	raw, _ := os.ReadFile(st.VotesPath())
	if !strings.HasPrefix(string(raw), legacyArena) {
		t.Fatal("legacy line must be preserved byte for byte")
	}
}

func TestReadJSONLHandlesHugeAndUnterminatedLines(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("q", 200<<10)
	if err := st.AppendVote(VoteRecord{ID: "big", Task: "t", Voter: big}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendVote(VoteRecord{ID: "small", Task: "t"}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(st.VotesPath(), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	// A blank line, then a final record without a trailing newline (e.g. a crash mid-append of
	// the newline) is still delivered.
	if _, err := f.WriteString("\n   \n{\"id\":\"tail\",\"task\":\"t\"}"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	votes, err := st.ListVotes("t")
	if err != nil {
		t.Fatalf("ListVotes: %v", err)
	}
	if len(votes) != 3 || votes[0].ID != "big" || votes[0].Voter != big || votes[1].ID != "small" || votes[2].ID != "tail" {
		t.Fatalf("unexpected votes: %d", len(votes))
	}

	// A read error (a directory where the ledger belongs) is returned, not swallowed.
	st2, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(st2.RealityVotesPath(), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := st2.ListRealityVotes(""); err == nil {
		t.Fatal("a ledger read error must be returned")
	}
	if votes, err := st2.ListVotes(""); err != nil || len(votes) != 0 {
		t.Fatalf("a missing ledger is empty: %v %v", votes, err)
	}
}

func TestIsPlaceholderModelEffortSuffixOrder(t *testing.T) {
	placeholders := []string{
		"",
		"   ",
		"///",
		"default",
		"DEFAULT",
		"local/default",
		"openai/default-high",
		"unknown",
		"local/unknown-medium",
		"none",
		"null",
		"n/a",
		"N/A",
		"local/n/a",
		"local/n/a-high",
		"n/a-fast",
		"local/n/a-ultra-fast",
		"host/local/N/A-max",
		"provider/n/a-minimal",
		"provider/n/a-xhigh",
	}
	for _, m := range placeholders {
		if !IsPlaceholderModel(m) {
			t.Errorf("IsPlaceholderModel(%q) = false, want true", m)
		}
	}

	concrete := []string{
		"Qwen/Qwen4-35B-A3B",
		"Qwen/Qwen4-35B-A3B-high",
		"claude-opus-4-6-fast",
		"openai/gpt-5.4-xhigh",
		"local/banana-high",
		"n/a-model",
	}
	for _, m := range concrete {
		if IsPlaceholderModel(m) {
			t.Errorf("IsPlaceholderModel(%q) = true, want false", m)
		}
	}
}

func TestNewRunDirRejectsUnsafeTaskNamesWithoutCreatingDirs(t *testing.T) {
	base := t.TempDir()
	storeRoot := filepath.Join(base, "nested", "store")
	st, err := Open(storeRoot)
	if err != nil {
		t.Fatal(err)
	}

	snapshotTree := func() map[string]struct{} {
		t.Helper()
		seen := map[string]struct{}{}
		err := filepath.Walk(base, func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(base, p)
			if err != nil {
				return err
			}
			seen[rel] = struct{}{}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return seen
	}

	before := snapshotTree()
	badTasks := []string{
		"../escaped",
		"../../outside",
		"a/b",
		`a\b`,
		".",
		"..",
		".hidden",
		"",
		"a..b",
		"task\x00name",
		" task",
		"task ",
		strings.Repeat("a", 129),
	}
	for _, task := range badTasks {
		if ValidTaskName(task) {
			t.Errorf("ValidTaskName(%q) = true, want false", task)
		}
		if runID, dir, err := st.NewRunDir(task, "omp", "Qwen/Qwen4-35B-A3B"); err == nil {
			t.Fatalf("NewRunDir(%q) succeeded: runID=%q dir=%q, want error", task, runID, dir)
		}
		after := snapshotTree()
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("NewRunDir(%q) mutated filesystem:\nbefore=%v\nafter=%v", task, before, after)
		}
	}

	// Valid task names continue to work.
	for _, task := range []string{"r-rain-window", "dusk-regatta", "viewer", "task_v2.0"} {
		if !ValidTaskName(task) {
			t.Errorf("ValidTaskName(%q) = false, want true", task)
		}
	}
	if _, dir, err := st.NewRunDir("r-rain-window", "omp", "Qwen/Qwen4-35B-A3B"); err != nil {
		t.Fatalf("NewRunDir(valid) failed: %v", err)
	} else if !isStrictlyWithinDir(st.RunsDir(), dir) {
		t.Fatalf("NewRunDir(valid) dir=%q not strictly within RunsDir=%q", dir, st.RunsDir())
	}
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("directory %s was mutated, entries=%v", dir, names)
	}
}

func assertPathMissing(t *testing.T, path string) {
	t.Helper()
	if fi, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path %s must not exist (got fi=%v err=%v)", path, fi, err)
	}
}

func TestRunDirCreationRefusesSymlinksWithoutMutatingTargets(t *testing.T) {
	const task = "r-rain-window"

	t.Run("NewRunDir refuses symlinked runs/<task>", func(t *testing.T) {
		st, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		external := t.TempDir()
		if err := os.Symlink(external, filepath.Join(st.RunsDir(), task)); err != nil {
			t.Fatal(err)
		}
		if runID, dir, err := st.NewRunDir(task, "omp", "Qwen/Qwen4-35B-A3B"); err == nil {
			t.Fatalf("NewRunDir followed symlinked task dir: runID=%q dir=%q", runID, dir)
		}
		assertDirEmpty(t, external)
	})

	t.Run("NewRunDir refuses symlinked runs dir", func(t *testing.T) {
		st, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		external := t.TempDir()
		if err := os.Remove(st.RunsDir()); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(external, st.RunsDir()); err != nil {
			t.Fatal(err)
		}
		if runID, dir, err := st.NewRunDir(task, "omp", "Qwen/Qwen4-35B-A3B"); err == nil {
			t.Fatalf("NewRunDir followed symlinked runs dir: runID=%q dir=%q", runID, dir)
		}
		assertDirEmpty(t, external)
	})

	t.Run("NewRunDir refuses dangling symlink at runs/<task>", func(t *testing.T) {
		st, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		danglingTarget := filepath.Join(t.TempDir(), "must-not-exist")
		if err := os.Symlink(danglingTarget, filepath.Join(st.RunsDir(), task)); err != nil {
			t.Fatal(err)
		}
		if runID, dir, err := st.NewRunDir(task, "omp", "Qwen/Qwen4-35B-A3B"); err == nil {
			t.Fatalf("NewRunDir followed dangling task symlink: runID=%q dir=%q", runID, dir)
		}
		assertPathMissing(t, danglingTarget)
	})

	t.Run("ReserveStagingRunDir refuses symlinked .staging without creating runs/<task>", func(t *testing.T) {
		st, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		external := t.TempDir()
		if err := os.Symlink(external, st.StagingDir()); err != nil {
			t.Fatal(err)
		}
		if runID, stageDir, finalDir, err := st.ReserveStagingRunDir(task, "omp", "Qwen/Qwen4-35B-A3B"); err == nil {
			t.Fatalf("ReserveStagingRunDir followed symlinked .staging: runID=%q stageDir=%q finalDir=%q", runID, stageDir, finalDir)
		}
		assertDirEmpty(t, external)
		assertPathMissing(t, filepath.Join(st.RunsDir(), task))
	})

	t.Run("ReserveStagingRunDir refuses symlinked .staging/<task> without creating runs/<task>", func(t *testing.T) {
		st, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		external := t.TempDir()
		if err := os.Mkdir(st.StagingDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(external, filepath.Join(st.StagingDir(), task)); err != nil {
			t.Fatal(err)
		}
		if runID, stageDir, finalDir, err := st.ReserveStagingRunDir(task, "omp", "Qwen/Qwen4-35B-A3B"); err == nil {
			t.Fatalf("ReserveStagingRunDir followed symlinked .staging/<task>: runID=%q stageDir=%q finalDir=%q", runID, stageDir, finalDir)
		}
		assertDirEmpty(t, external)
		assertPathMissing(t, filepath.Join(st.RunsDir(), task))
	})

	t.Run("ReserveStagingRunDir refuses symlinked runs/<task> leaving external and .staging empty", func(t *testing.T) {
		st, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		external := t.TempDir()
		if err := os.Mkdir(st.StagingDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(external, filepath.Join(st.RunsDir(), task)); err != nil {
			t.Fatal(err)
		}
		if runID, stageDir, finalDir, err := st.ReserveStagingRunDir(task, "omp", "Qwen/Qwen4-35B-A3B"); err == nil {
			t.Fatalf("ReserveStagingRunDir accepted symlinked runs/<task>: runID=%q stageDir=%q finalDir=%q", runID, stageDir, finalDir)
		}
		assertDirEmpty(t, external)
		assertDirEmpty(t, st.StagingDir())
	})

	t.Run("ReserveStagingRunDir refuses symlinked runs dir leaving external and .staging empty", func(t *testing.T) {
		st, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		external := t.TempDir()
		if err := os.Mkdir(st.StagingDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(st.RunsDir()); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(external, st.RunsDir()); err != nil {
			t.Fatal(err)
		}
		if runID, stageDir, finalDir, err := st.ReserveStagingRunDir(task, "omp", "Qwen/Qwen4-35B-A3B"); err == nil {
			t.Fatalf("ReserveStagingRunDir accepted symlinked runs dir: runID=%q stageDir=%q finalDir=%q", runID, stageDir, finalDir)
		}
		assertDirEmpty(t, external)
		assertDirEmpty(t, st.StagingDir())
	})

	t.Run("PublishStagedRunDir refuses symlinked runs/<task> keeping stage private", func(t *testing.T) {
		st, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		_, stageDir, finalDir, err := st.ReserveStagingRunDir(task, "omp", "Qwen/Qwen4-35B-A3B")
		if err != nil {
			t.Fatal(err)
		}
		external := t.TempDir()
		if err := os.Symlink(external, filepath.Join(st.RunsDir(), task)); err != nil {
			t.Fatal(err)
		}
		if err := st.PublishStagedRunDir(stageDir, finalDir); err == nil {
			t.Fatalf("PublishStagedRunDir published through symlinked runs/<task>")
		}
		assertDirEmpty(t, external)
		if fi, err := os.Lstat(stageDir); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("staged dir mode changed after failed publish: fi=%v err=%v", fi, err)
		}
	})

	t.Run("PublishStagedRunDir refuses symlinked runs dir keeping stage private", func(t *testing.T) {
		st, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		_, stageDir, finalDir, err := st.ReserveStagingRunDir(task, "omp", "Qwen/Qwen4-35B-A3B")
		if err != nil {
			t.Fatal(err)
		}
		external := t.TempDir()
		if err := os.Remove(st.RunsDir()); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(external, st.RunsDir()); err != nil {
			t.Fatal(err)
		}
		if err := st.PublishStagedRunDir(stageDir, finalDir); err == nil {
			t.Fatalf("PublishStagedRunDir published through symlinked runs dir")
		}
		assertDirEmpty(t, external)
		if fi, err := os.Lstat(stageDir); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("staged dir mode changed after failed publish: fi=%v err=%v", fi, err)
		}
	})

	t.Run("PublishStagedRunDir refuses replacing existing destination keeping stage private", func(t *testing.T) {
		st, err := Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		_, stageDir, finalDir, err := st.ReserveStagingRunDir(task, "omp", "Qwen/Qwen4-35B-A3B")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stageDir, "staged.txt"), []byte("new-staged-data"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(finalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		sentinelPath := filepath.Join(finalDir, "sentinel.txt")
		if err := os.WriteFile(sentinelPath, []byte("keep-existing"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := st.PublishStagedRunDir(stageDir, finalDir); err == nil {
			t.Fatalf("PublishStagedRunDir replaced existing destination %s", finalDir)
		}
		if fi, err := os.Lstat(stageDir); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("staged dir mode changed after collision: fi=%v err=%v", fi, err)
		}
		got, err := os.ReadFile(sentinelPath)
		if err != nil || string(got) != "keep-existing" {
			t.Fatalf("existing destination was modified: got=%q err=%v", string(got), err)
		}
		assertPathMissing(t, filepath.Join(finalDir, "staged.txt"))
	})
}

func TestSanitizeRoleModelForPublic(t *testing.T) {
	allowed := []string{
		"claude-sonnet-4-6",
		"Qwen/Qwen4-35B-A3B",
		"openai/gpt-5.1-codex-max",
		"qwen/qwen3:32b",
		"qwen4:35b",
		"org/qwen:v2.1",
		"qwen4:q4_k_m",
		"  deepseek/deepseek-v3  ",
	}
	for _, raw := range allowed {
		if got := SanitizeRoleModelForPublic(raw); got != strings.TrimSpace(raw) {
			t.Errorf("SanitizeRoleModelForPublic(%q) = %q, want %q", raw, got, strings.TrimSpace(raw))
		}
	}

	projected := map[string]string{
		"http://127.0.0.1:8000/v1/qwen":         "local/qwen",
		"http://127.0.0.1:8000/v1/qwen?key=1#f": "local/qwen",
		"~/models/qwen":                         "local/qwen",
		"/home/alice/weights/Qwen4-35B":         "local/Qwen4-35B",
		"gpu-box.local/Qwen4-35B":               "local/Qwen4-35B",
		"box.home.arpa/qwen4:35b":               "local/qwen4:35b",
		"box.internal:8000/qwen4:35b":           "local/qwen4:35b",
		"node.ts.net/Qwen4-35B-A3B":             "local/Qwen4-35B-A3B",
		"10.0.0.5:8000/Qwen4-35B":               "local/Qwen4-35B",
		"[::1]:8000/qwen4":                      "local/qwen4",
		"[::1]./qwen4:35b":                      "local/qwen4:35b",
		"localhost/Qwen4-35B":                   "local/Qwen4-35B",
	}
	for raw, want := range projected {
		if got := SanitizeRoleModelForPublic(raw); got != want {
			t.Errorf("SanitizeRoleModelForPublic(%q) = %q, want %q", raw, got, want)
		}
	}

	rejected := []string{
		"",
		"   ",
		"/etc/passwd",
		"C:/models/qwen4",
		"C:/Users/alice/Qwen4-35B",
		"https://api.openai.com/v1/models",
		"http://localhost:8000/v1/models",
		"http://localhost:8000/v1/users",
		`\\server\share\model`,
		"../secret/model",
		"org/model?key=1",
		"org/model#frag",
		"user@host/model",
		"org/my model",
		"a/b/c",
		"org/",
		".hidden/model",
		"org/.hidden",
		"127.0.0.1/model",
		"10.0.0.5.",
		"10.0.0.5:32b",
		"10.0.0.5.:32b",
		"[2001:db8::1]:32b",
		"2001:db8::1",
		"myhost:8000/model",
		"vllm:11434",
		"localhost/model",
		"LOCALHOST.",
		"box.home.arpa",
		"box.home.arpa:32b",
		"box.internal:8000",
		"svc.internal/model",
		"nas.lan/model",
		"mac.home./model",
		"srv.corp/model",
		"gw.intranet/model",
		"node.ts.net/model",
		"qwen:192.0.2.10",
		"qwen:192.0.2.10.",
		"org/qwen:192.0.2.10",
		"qwen:[2001:db8::1]",
		"qwen:2001:db8::1",
		"qwen:localhost",
		"qwen:sub.localhost",
		"qwen:box.home.arpa",
		"qwen:box.local",
		"qwen:box.internal",
		"qwen:box.lan",
		"qwen:box.home",
		"qwen:box.corp",
		"qwen:box.intranet",
		"qwen:box.ts.net",
		"/home/alice/models/qwen:box.home.arpa",
		"http://box.home.arpa/v1/qwen:192.0.2.10",
		"[::1]./qwen:box.internal",
		"org.with.dot/qwen4",
		strings.Repeat("a", 129),
	}
	for _, raw := range rejected {
		if got := SanitizeRoleModelForPublic(raw); got != "" {
			t.Errorf("SanitizeRoleModelForPublic(%q) = %q, want empty", raw, got)
		}
	}
}

func TestSanitizeMetaForPublicSanitizesOrchestration(t *testing.T) {
	raw := RunMeta{
		ID:      "r-rain-window/20261205-120000_alex_qwen",
		Task:    "r-rain-window",
		User:    "demo",
		Harness: "alex",
		Model:   "Qwen/Qwen4-35B-A3B",
		Orchestration: &OrchestrationInfo{
			OrchestratorModel:       "node.ts.net/Qwen4-35B",
			OrchestratorModelSource: "explicit",
			WorkerModel:             "Qwen/Qwen4-35B-A3B",
			VerifierModel:           "http://localhost:8000/v1/models",
			SubagentsSucceeded:      2,
			SubagentsFailed:         1,
			WorkerHandoffs:          3,
			Source:                  "alex",
		},
	}
	once := SanitizeMetaForPublic(raw)
	if once.Orchestration == nil {
		t.Fatal("expected Orchestration to be preserved")
	}
	if once.Orchestration.OrchestratorModel != "local/Qwen4-35B" {
		t.Fatalf("OrchestratorModel = %q, want local/Qwen4-35B", once.Orchestration.OrchestratorModel)
	}
	if once.Orchestration.OrchestratorModelSource != "" {
		t.Fatalf("OrchestratorModelSource leaked publicly: %q", once.Orchestration.OrchestratorModelSource)
	}
	if once.Orchestration.WorkerModel != "Qwen/Qwen4-35B-A3B" {
		t.Fatalf("WorkerModel = %q, want Qwen/Qwen4-35B-A3B", once.Orchestration.WorkerModel)
	}
	if once.Orchestration.VerifierModel != "" {
		t.Fatalf("VerifierModel leaked: %q", once.Orchestration.VerifierModel)
	}
	if once.Orchestration.SubagentsSucceeded != 2 || once.Orchestration.WorkerHandoffs != 3 {
		t.Fatalf("unexpected counters: %+v", once.Orchestration)
	}
	if raw.Orchestration.OrchestratorModel != "node.ts.net/Qwen4-35B" {
		t.Fatal("SanitizeMetaForPublic mutated caller Orchestration")
	}
	if twice := SanitizeMetaForPublic(once); !reflect.DeepEqual(once, twice) {
		t.Fatalf("SanitizeMetaForPublic not idempotent:\nonce=%+v\ntwice=%+v", once.Orchestration, twice.Orchestration)
	}
}

func TestSanitizeOrchestrationSourceAndSuiteID(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"alex", "alex"},
		{"  ALEX ", "alex"},
		{"omp", "omp"},
		{"claude", "claude"},
		{"codex", "codex"},
		{"agy", "agy"},
		{"qwen", "qwen"},
		{"workspace", "workspace"},
		{"/private/source/marker", ""},
		{"box.home.arpa/alex", ""},
		{"10.0.0.1:8000", ""},
		{"unknown-harness", ""},
		{"", ""},
	} {
		if got := SanitizeOrchestrationSourceForPublic(tc.raw); got != tc.want {
			t.Errorf("SanitizeOrchestrationSourceForPublic(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"suite-20261214-120000-qwen", "suite-20261214-120000-qwen"},
		{"suite-dec12", "suite-dec12"},
		{"suite_1", "suite_1"},
		{"2.0", "2.0"},
		{"v2.0", "v2.0"},
		{"2.1.0", "2.1.0"},
		{"/home/alice/private-suite", ""},
		{`C:\Users\alice\suite`, ""},
		{"box.home.arpa", ""},
		{"node.ts.net", ""},
		{"10.0.0.1", ""},
		{"192.168.1.5:8000", ""},
		{"localhost", ""},
		{"http://localhost:8000/suite", ""},
		{"../escape", ""},
		{"user@host", ""},
		{"", ""},
	} {
		if got := SanitizeSuiteIDForPublic(tc.raw); got != tc.want {
			t.Errorf("SanitizeSuiteIDForPublic(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	raw := &OrchestrationInfo{
		Source:                  "/private/source/path-marker",
		SuiteID:                 "/private/suite/path-marker",
		OrchestratorModel:       "node.home.arpa:8000/anthropic/claude-opus-4-6",
		OrchestratorModelSource: "parsed",
		WorkerModel:             "Qwen/Qwen4-35B-A3B",
		SubagentsSpawned:        4,
	}
	san := SanitizeOrchestrationForPublic(raw)
	if san.Source != "" || san.SuiteID != "" || san.OrchestratorModelSource != "" {
		t.Fatalf("expected unsafe source/suite_id/provenance cleared, got %+v", san)
	}
	if san.OrchestratorModel != "local/claude-opus-4-6" || san.WorkerModel != "Qwen/Qwen4-35B-A3B" || san.SubagentsSpawned != 4 {
		t.Fatalf("unexpected sanitized orchestration: %+v", san)
	}
	if raw.Source != "/private/source/path-marker" || raw.SuiteID != "/private/suite/path-marker" {
		t.Fatal("SanitizeOrchestrationForPublic mutated caller struct")
	}
	if again := SanitizeOrchestrationForPublic(san); !reflect.DeepEqual(san, again) {
		t.Fatalf("SanitizeOrchestrationForPublic not idempotent: %+v vs %+v", san, again)
	}
}

func TestSanitizeMetaForPublicWhatReallyRan(t *testing.T) {
	stored := RunMeta{Model: "local/m", IsLocal: true, ModelAliases: []string{UnknownModel}, Sandbox: "/srv/private/bin/bwrap", Usage: &UsageInfo{
		TotalTokens: 10, ModelsServed: map[string]int64{"/srv/private/w/m": 1, "/mnt/private/w/m": 2, UnknownModel: 3, "/srv/private/w/x": 4}}}
	pub := SanitizeMetaForPublic(stored)
	if want := map[string]int64{"local/m": 3, UnknownModel: 3, HiddenModel: 4}; !reflect.DeepEqual(pub.Usage.ModelsServed, want) || pub.Sandbox != "" {
		t.Errorf("public: %v, sandbox %q", pub.Usage.ModelsServed, pub.Sandbox)
	}
	if again := SanitizeMetaForPublic(pub); !reflect.DeepEqual(again, pub) {
		t.Errorf("a second pass changed %+v to %+v", pub, again)
	}
	if len(stored.Usage.ModelsServed) != 4 {
		t.Errorf("the stored names were changed: %v", stored.Usage.ModelsServed)
	}
	for _, s := range []string{"bwrap", "none"} {
		if got := SanitizeMetaForPublic(RunMeta{Sandbox: s}).Sandbox; got != s {
			t.Errorf("sandbox %q became %q", s, got)
		}
	}
}

func TestPublicServedName(t *testing.T) {
	for name, want := range map[string][2]string{ // on a remote and on a local run
		"claude-opus-5-6[1m]":                  {"claude-opus-5-6[1m]", "claude-opus-5-6[1m]"},
		"side-model@2026-01-01":                {HiddenModel, HiddenModel},
		"qwen4@20260101":                       {HiddenModel, HiddenModel},
		"Qwen/Qwen4-35B@4e5f06d72b5a":          {HiddenModel, HiddenModel},
		"claude-opus-5-6@main":                 {"hidden-anthropic", "hidden-anthropic"},
		"qwen4.Q4_K_M.gguf":                    {"qwen4.Q4_K_M.gguf", "qwen4.Q4_K_M.gguf"},
		"Llama-3.1-8B-v0.3.1":                  {"Llama-3.1-8B-v0.3.1", "Llama-3.1-8B-v0.3.1"},
		"us.anthropic.claude-opus-5-6-v1:0":    {"us.anthropic.claude-opus-5-6-v1:0", "us.anthropic.claude-opus-5-6-v1:0"},
		"side.model":                           {HiddenModel, HiddenModel},
		"box.alice.example":                    {HiddenModel, HiddenModel},
		"alice:secret":                         {HiddenModel, HiddenModel},
		"alice@10.0.0.5":                       {HiddenModel, HiddenModel},
		"/srv/alice/gemma-4":                   {"hidden-google", "hidden-google"},
		"anthropic.claude-opus-5-6-v1:0":       {"anthropic.claude-opus-5-6-v1:0", "anthropic.claude-opus-5-6-v1:0"},
		"Qwen/Qwen4-35B-A3B":                   {"Qwen/Qwen4-35B-A3B", "Qwen/Qwen4-35B-A3B"},
		"openrouter/anthropic/claude-opus-5-6": {"openrouter/anthropic/claude-opus-5-6", "openrouter/anthropic/claude-opus-5-6"},
		"hf/TheOrg/Some-7B":                    {"hf/TheOrg/Some-7B", "hf/TheOrg/Some-7B"},
		"my-host/Qwen/Qwen4-35B":               {"Qwen/Qwen4-35B", "Qwen/Qwen4-35B"},
		"my-host/qwen4":                        {"my-host/qwen4", "local/qwen4"},
		"local/alice/qwen4":                    {HiddenModel, HiddenModel},
		"/home/alice/w/claude-opus-5-6":        {"local/claude-opus-5-6", "local/claude-opus-5-6"},
		"/home/alice/anthropic/custom":         {"hidden-anthropic", "hidden-anthropic"},
		`C:\Users\alice\qwen4.gguf`:            {HiddenModel, HiddenModel},
		"http://10.0.0.5:8000/v1/qwen4":        {"local/qwen4", "local/qwen4"},
		"gpt-oss:20b":                          {"gpt-oss:20b", "gpt-oss:20b"},
		HiddenModel:                            {HiddenModel, HiddenModel},
		UnknownModel:                           {UnknownModel, UnknownModel},
	} {
		for i, local := range []bool{false, true} {
			got := publicServedName(name, local)
			if got != want[i] || publicServedName(got, local) != got {
				t.Errorf("%s, local=%v: %s, then %s, want %s", name, local, got, publicServedName(got, local), want[i])
			}
		}
	}
}

func TestSettleModelsServed(t *testing.T) {
	for _, tc := range []struct {
		total        int64
		served, want map[string]int64
	}{
		{5, nil, nil},
		{5, map[string]int64{"a": 5}, map[string]int64{"a": 5}},
		{5, map[string]int64{"a": 2, UnknownModel: 1}, map[string]int64{"a": 2, UnknownModel: 3}},
		{5, map[string]int64{"a": 6}, nil},
	} {
		u := UsageInfo{TotalTokens: tc.total, ModelsServed: tc.served}
		u.SettleModelsServed()
		if err := u.CheckModelsServed(); err != nil || !reflect.DeepEqual(u.ModelsServed, tc.want) {
			t.Errorf("%d: %v, want %v (%v)", tc.total, u.ModelsServed, tc.want, err)
		}
	}
}

func TestHiddenNamesAreNoModels(t *testing.T) {
	for name, want := range map[string]bool{"hidden-name": true, "HIDDEN-ANTHROPIC": true, "local/hidden-google[1m]": true, "hidden-gem-7b": false} {
		if got := IsPlaceholderModel(name); got != want {
			t.Errorf("%s: placeholder = %v, want %v", name, got, want)
		}
	}
}

func TestComparableModel(t *testing.T) {
	for name, want := range map[string][2]string{ // what the name says, and what it says without the precision
		"claude-opus-5-6@20260101[1m]":                {"claude-opus-5-6", "claude-opus-5-6"},
		"us.anthropic.claude-opus-5.6-v1:0[1m]":       {"claude-opus-5-6", "claude-opus-5-6"},
		"anthropic.claude-opus-5-6-20260101-v1:0":     {"claude-opus-5-6", "claude-opus-5-6"},
		"global.anthropic.claude-opus-5-6-v1":         {"claude-opus-5-6", "claude-opus-5-6"},
		"openai.gpt-oss-120b-1:0":                     {"gpt-oss-120b", "gpt-oss-120b"},
		"us.deepseek.r1-v2:0":                         {"r1-v2", "r1-v2"},
		"side.model-v1":                               {"side-model-v1", "side-model-v1"},
		"us-gov.meta.llama4-maverick-17b-v1:0:200k":   {"llama4-maverick-17b", "llama4-maverick-17b"},
		"qwen.qwen3.8-27b-v1:0":                       {"qwen3-8-27b", "qwen3-8-27b"},
		"Qwen3.8-27B":                                 {"qwen3-8-27b", "qwen3-8-27b"},
		"NexaAI/Octopus-v2":                           {"octopus-v2", "octopus-v2"},
		"ex@mple/side-model@20260101":                 {"side-model", "side-model"},
		"example/side-model@refs/pr/1":                {"side-model", "side-model"},
		"qwen4:latest":                                {"qwen4", "qwen4"},
		"qwen4:235b":                                  {"qwen4:235b", "qwen4:235b"},
		"qwen4:35b-q4_K_M":                            {"qwen4:35b-q4_k_m", "qwen4:35b"},
		"qwen4:instruct":                              {"qwen4:instruct", "qwen4:instruct"},
		"hf.co/x/Qwen4-GGUF:Q4_K_M":                   {"qwen4-gguf:q4_k_m", "qwen4"},
		`C:\\w\\Qwen4.UD-Q4_K_XL-00001-of-00002.gguf`: {"qwen4-ud-q4_k_xl", "qwen4"},
		"mistral.Q4_K_M.gguf":                         {"mistral-q4_k_m", "mistral"},
		"Qwen/Qwen4-FP8":                              {"qwen4-fp8", "qwen4-fp8"}, // published as a model of its own
		"-high":                                       {"", ""},
		"deepseek-ai/deepseek-v4/":                    {"deepseek-v4", "deepseek-v4"},
		"Qwen4-35B.IQ3_XXS.gguf":                      {"qwen4-35b-iq3_xxs", "qwen4-35b"},
		"qwen4:q4_k_m_evil":                           {"qwen4:q4_k_m_evil", "qwen4:q4_k_m_evil"},
	} {
		if key, weights := comparableModel(name); key != want[0] || weights != want[1] {
			t.Errorf("%s: %q and %q, want %q", name, key, weights, want)
		}
	}
}

// A route that names no model counts as none, for the first cleaning and for the next one.
func TestDefaultRouteIsNoRoute(t *testing.T) {
	for _, route := range []string{"", "default", "/", " "} {
		m := RunMeta{Model: "qwen/qwen4-35b-a3b", ProducingRoute: route, ModelAliases: []string{"local/nightly"}, IsLocal: true,
			Usage: &UsageInfo{TotalTokens: 9, ModelsServed: map[string]int64{"nightly": 9}}}
		once := SanitizeMetaForPublic(m)
		if m.Route() != "local/nightly" || once.Usage.ModelsServed["nightly"] != 9 || !reflect.DeepEqual(SanitizeMetaForPublic(once), once) {
			t.Errorf("route %q: %q, served %v", route, m.Route(), once.Usage.ModelsServed)
		}
	}
}
