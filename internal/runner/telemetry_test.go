package runner

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseWattsSum(t *testing.T) {
	w, ok := parseWattsSum("86.42\n84.18\n")
	if !ok {
		t.Fatal("expected ok=true")
	}
	if math.Abs(w-170.60) > 0.01 {
		t.Fatalf("got %.2f, want 170.60", w)
	}
	w2, ok := parseWattsSum("120.5W, 95.5w")
	if !ok || math.Abs(w2-216.0) > 0.01 {
		t.Fatalf("got %.2f ok=%v, want 216.0", w2, ok)
	}
	if _, ok := parseWattsSum("N/A\n[Not Supported]"); ok {
		t.Fatal("expected ok=false for non-numeric output")
	}
}

func TestEnergyMonitorManualAndPowerCmd(t *testing.T) {
	m := StartEnergyMonitor(TelemetryOpts{ManualWatts: 180, KWhRateUSD: 0.20}, true)
	if m == nil {
		t.Fatal("expected monitor for manual watts")
	}
	e := m.Stop(1800) // 0.5 hours at 180W = 90 Wh = 0.09 kWh -> $0.018
	if e == nil {
		t.Fatal("expected EnergyInfo")
	}
	if math.Abs(e.EnergyWh-90.0) > 0.01 {
		t.Fatalf("EnergyWh = %.3f, want 90.0", e.EnergyWh)
	}
	if math.Abs(e.ElectricityUSD-0.018) > 0.0001 {
		t.Fatalf("ElectricityUSD = %.5f, want 0.018", e.ElectricityUSD)
	}

	m2 := StartEnergyMonitor(TelemetryOpts{PowerCmd: "printf '85.0\\n85.0\\n'", KWhRateUSD: 0.15}, true)
	if m2 == nil {
		t.Fatal("expected monitor for power-cmd")
	}
	time.Sleep(120 * time.Millisecond)
	e2 := m2.Stop(0)
	if e2 == nil || e2.Source != "power-cmd" || math.Abs(e2.AvgWatts-170.0) > 0.5 || e2.Samples < 2 {
		t.Fatalf("unexpected power-cmd result: %+v", e2)
	}
}

func TestVLLMMetricsDeltaAndLocalUsage(t *testing.T) {
	promptVal := 1000.0
	genVal := 200.0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "# HELP vllm:prompt_tokens_total\nvllm:prompt_tokens_total{model_name=\"qwen4\"} %.0f\nvllm:generation_tokens_total{model_name=\"qwen4\"} %.0f\n", promptVal, genVal)
	}))
	defer srv.Close()

	before := scrapeVLLMMetrics(srv.URL)
	if !before.ok || before.promptTokens != 1000 || before.genTokens != 200 {
		t.Fatalf("unexpected before snapshot: %+v", before)
	}
	promptVal = 15000
	genVal = 4200
	after := scrapeVLLMMetrics(srv.URL)

	energy := StartEnergyMonitor(TelemetryOpts{ManualWatts: 180, KWhRateUSD: 0.15}, true).Stop(600)
	usage := CollectUsage(TelemetryOpts{Harness: "omp", Model: "local/Qwen/Qwen4-35B-A3B"}, time.Now().Add(-10*time.Minute), time.Now(), true, before, after, energy)
	if usage == nil {
		t.Fatal("expected non-nil UsageInfo")
	}
	if !usage.IsLocal {
		t.Fatal("expected IsLocal=true")
	}
	if usage.InputTokens != 14000 || usage.OutputTokens != 4000 || usage.TotalTokens != 18000 {
		t.Fatalf("unexpected token deltas: %+v", usage)
	}
	if usage.CostSource != "electricity" || usage.CostUSD <= 0 {
		t.Fatalf("expected electricity cost, got %+v", usage)
	}
}

func TestIsLocalBaseURLAndDeriveMetrics(t *testing.T) {
	if !isLocalBaseURL("http://127.0.0.1:18000/v1") {
		t.Fatal("expected loopback to be local")
	}
	if isLocalBaseURL("https://api.openai.com/v1") {
		t.Fatal("expected api.openai.com to be remote")
	}
	if got := deriveMetricsURL("http://127.0.0.1:18000/v1/"); got != "http://127.0.0.1:18000/metrics" {
		t.Fatalf("deriveMetricsURL = %q", got)
	}
}

func TestScrapeInferenceMetricsSGLangAndLlamaCpp(t *testing.T) {
	sglangBody := `# HELP sglang:prompt_tokens_total Total prompt tokens
sglang:prompt_tokens_total{model_name="qwen4"} 42500
sglang:generation_tokens_total{model_name="qwen4"} 9800
`
	s1 := parsePrometheusTokenMetrics(sglangBody)
	if !s1.OK || s1.Engine != "sglang" || s1.PromptTokens != 42500 || s1.GenTokens != 9800 {
		t.Fatalf("unexpected sglang snapshot: %+v", s1)
	}

	llamaBody := `llamacpp:prompt_tokens_total 12000
llamacpp:tokens_predicted_total 3400
`
	s2 := parsePrometheusTokenMetrics(llamaBody)
	if !s2.OK || s2.Engine != "llamacpp" || s2.PromptTokens != 12000 || s2.GenTokens != 3400 {
		t.Fatalf("unexpected llamacpp snapshot: %+v", s2)
	}
}

func TestParseOrchestrationAllHarnessesAndModules(t *testing.T) {
	tmp := t.TempDir()

	// 1. omp: 1 task call with 4 parallel tasks + 4 nested subagent logs
	ompTop := filepath.Join(tmp, "omp-session.jsonl")
	ompSub1 := filepath.Join(tmp, "omp-sub1.jsonl")
	ompSub2 := filepath.Join(tmp, "omp-sub2.jsonl")
	if err := os.WriteFile(ompTop, []byte(
		`{"type":"message","message":{"role":"assistant","content":[{"type":"thinking"},{"type":"toolCall","name":"task","arguments":{"tasks":[{"id":"a"},{"id":"b"},{"id":"c"},{"id":"d"}]}}]}}`+"\n"+
			`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"bash","arguments":{}},{"type":"toolCall","name":"read","arguments":{}}]}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ompSub1, []byte(`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"write","arguments":{}}]}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ompSub2, []byte(`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"write","arguments":{}}]}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oOmp := parseOmpOrchestrationFiles([]string{ompTop}, []string{ompSub1, ompSub2})
	if oOmp == nil || oOmp.SubagentsSpawned != 4 || oOmp.MaxParallelSubagents != 4 || oOmp.ParallelToolBatches != 2 || oOmp.ToolCallsTotal != 5 {
		t.Fatalf("unexpected omp orchestration: %+v", oOmp)
	}

	// 2. claude: deduplicated streaming chunks for a 3-Agent parallel turn
	claudeFile := filepath.Join(tmp, "claude.jsonl")
	if err := os.WriteFile(claudeFile, []byte(
		`{"type":"assistant","cwd":"/work","message":{"id":"msg_1","content":[{"type":"tool_use","id":"tu_1","name":"Agent"}]}}`+"\n"+
			`{"type":"assistant","cwd":"/work","message":{"id":"msg_1","content":[{"type":"tool_use","id":"tu_1","name":"Agent"},{"type":"tool_use","id":"tu_2","name":"Agent"},{"type":"tool_use","id":"tu_3","name":"Agent"}]}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	oClaude := parseClaudeOrchestrationFiles([]string{claudeFile}, "/work")
	if oClaude == nil || oClaude.SubagentsSpawned != 3 || oClaude.MaxParallelSubagents != 3 || oClaude.ParallelToolBatches != 1 || oClaude.ToolCallsTotal != 3 {
		t.Fatalf("unexpected claude orchestration: %+v", oClaude)
	}

	// 3. codex: 2 consecutive spawn_agent calls before function_call_output
	codexFile := filepath.Join(tmp, "codex.jsonl")
	if err := os.WriteFile(codexFile, []byte(
		`{"type":"session_meta","payload":{"cwd":"/work"}}`+"\n"+
			`{"type":"response_item","payload":{"type":"function_call","name":"spawn_agent"}}`+"\n"+
			`{"type":"response_item","payload":{"type":"function_call","name":"spawn_agent"}}`+"\n"+
			`{"type":"response_item","payload":{"type":"function_call_output"}}`+"\n"+
			`{"type":"response_item","payload":{"type":"function_call","name":"exec_command"}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	oCodex := parseCodexOrchestrationFiles([]string{codexFile}, "/work")
	if oCodex == nil || oCodex.SubagentsSpawned != 2 || oCodex.MaxParallelSubagents != 2 || oCodex.ParallelToolBatches != 1 || oCodex.ToolCallsTotal != 3 {
		t.Fatalf("unexpected codex orchestration: %+v", oCodex)
	}

	// 4. agy: PLANNER_RESPONSE with 4 parallel invoke_subagent calls
	agyFile := filepath.Join(tmp, "agy.jsonl")
	if err := os.WriteFile(agyFile, []byte(
		`{"type":"USER","text":"/work"}`+"\n"+
			`{"type":"PLANNER_RESPONSE","tool_calls":[{"name":"invoke_subagent"},{"name":"invoke_subagent"},{"name":"invoke_subagent"},{"name":"invoke_subagent"}]}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	oAgy := parseAgyOrchestrationFiles([]string{agyFile}, "/work")
	if oAgy == nil || oAgy.SubagentsSpawned != 4 || oAgy.MaxParallelSubagents != 4 || oAgy.ParallelToolBatches != 1 || oAgy.ToolCallsTotal != 4 {
		t.Fatalf("unexpected agy orchestration: %+v", oAgy)
	}

	// 5. Modular files counter ignores starter boilerplate and counts created modules
	ws := filepath.Join(tmp, "ws")
	for _, rel := range []string{
		"src/main.js",
		"src/realism/contract.js",
		"src/realism/prng.js",
		"src/realism/rail.js",
		"src/scene/shared.js",
		"src/modules/glassRain.js",
		"src/modules/neonSign.js",
		"src/modules/opticsPost.js",
	} {
		p := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("export {};\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := countModularFiles(ws); got != 4 {
		t.Fatalf("countModularFiles = %d, want 4", got)
	}
}

func TestAlexHarnessSessionTelemetry(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	workDir := filepath.Join(home, ".realism-bench", "runs", "r-rain-window", "alex-run-1", "workspace")
	sessDir := filepath.Join(home, ".alex-harness", "sessions", "-.realism-bench-runs-r-rain-window-alex-run-1-workspace")
	subDir := filepath.Join(sessDir, "alex-1")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	parentJSONL := filepath.Join(sessDir, "alex-1.jsonl")
	if err := os.WriteFile(parentJSONL, []byte(
		`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"spawn_agent","arguments":{"tasks":[{"id":"sky","prompt":"a"},{"id":"rain","prompt":"b"},{"id":"glass","prompt":"c"}]}}],"usage":{"input":1000,"cacheRead":900,"output":120,"reasoningTokens":80}}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	subJSONL := filepath.Join(subDir, "sky.jsonl")
	if err := os.WriteFile(subJSONL, []byte(
		`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"write","arguments":{"path":"src/sky.js"}}],"usage":{"input":400,"cacheRead":300,"output":60,"reasoningTokens":25}}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	opts := TelemetryOpts{Harness: "alex", Model: "alex-swarm", WorkDir: workDir}
	u := CollectUsage(opts, now.Add(-time.Minute), now.Add(time.Minute), false, vllmSnapshot{}, vllmSnapshot{}, nil)
	if u == nil || u.InputTokens != 1400 || u.CachedInputTokens != 1200 || u.OutputTokens != 180 || u.ReasoningTokens != 105 {
		t.Fatalf("unexpected alex usage: %+v", u)
	}
	o := CollectOrchestration(opts, now.Add(-time.Minute), now.Add(time.Minute), 10.0, u, "2.0", 1)
	if o == nil || o.Source != "alex" || o.SubagentsSpawned != 3 || o.MaxParallelSubagents != 3 || o.ParallelToolBatches != 1 || o.ToolCallsTotal != 2 {
		t.Fatalf("unexpected alex orchestration: %+v", o)
	}
}
