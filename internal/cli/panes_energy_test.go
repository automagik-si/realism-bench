package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The parent of a parallel suite decides for all its scenes. When no sensor belongs to the
// hardware the recipe names, the suite has no energy and no child may start its own sampling.
func TestParallelSuiteRefusesSensorOfOtherHardware(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("REALISM_BENCH_HOME", root)
	for _, k := range []string{"REALISM_BENCH_POWER_CMD", "REALISM_BENCH_SKIP_POWER", "REALISM_BENCH_METRICS_URL", "REALISM_BENCH_VLLM_METRICS", "LMARK_VLLM_METRICS", "REALISM_VLLM_METRICS", "ALEX_BASE_URL"} {
		t.Setenv(k, "")
	}
	var childEnv []string
	orig := runParallelChild
	t.Cleanup(func() { runParallelChild = orig })
	runParallelChild = func(_ context.Context, _ string, _, env []string, _ *os.File) error {
		childEnv = env
		return nil
	}
	err := RunHeadlessParallelSuite(context.Background(), []string{"r-rain-window"}, SuitePaneOpts{
		SuiteID:    "suite-energy",
		Harness:    "custom",
		CustomCmd:  "true",
		NoEval:     true,
		NoSubmit:   true,
		RecipeGPUs: "1x NVIDIA RTX NONEXISTENT 9999",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(childEnv, "REALISM_BENCH_SKIP_POWER=1") {
		t.Fatal("child was left to start its own energy sampling")
	}
	raw, err := os.ReadFile(filepath.Join(root, "suites", "suite-energy", "suite.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rep map[string]any
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatal(err)
	}
	if rep["total_energy_wh"] != nil || rep["energy_source"] != nil {
		t.Fatalf("suite.json claims energy: %v Wh from %v", rep["total_energy_wh"], rep["energy_source"])
	}
}
