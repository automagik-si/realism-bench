package runner

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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
	t.Setenv("ALEX_SESSIONS_DIR", "")
	t.Setenv("ALEX_HOME", "")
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

func TestAlex050SessionDiscoveryPriorityAndDedup(t *testing.T) {
	writeAlexSession := func(base, encodedDir, stem string, parentInput, subInput int64, subagents []string) {
		t.Helper()
		sessDir := filepath.Join(base, encodedDir)
		subDir := filepath.Join(sessDir, stem)
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		var taskObjs []string
		for _, id := range subagents {
			taskObjs = append(taskObjs, fmt.Sprintf(`{"id":%q,"objective":"build"}`, id))
		}
		parentBody := fmt.Sprintf(
			`{"type":"session_meta","cwd":"/work","role":"orchestrator"}`+"\n"+
				`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"task","arguments":{"tasks":[%s]}}],"usage":{"input":%d,"cacheRead":200,"cacheWrite":50,"output":100,"reasoningTokens":40,"cost":{"total":0.015}}}}`+"\n"+
				`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"bash","arguments":{}},{"type":"toolCall","name":"view_image","arguments":{}}]}}`+"\n"+
				`{"type":"run_summary","status":"completed"}`+"\n",
			strings.Join(taskObjs, ","), parentInput,
		)
		if err := os.WriteFile(filepath.Join(sessDir, stem+".jsonl"), []byte(parentBody), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, id := range subagents {
			subBody := fmt.Sprintf(
				`{"type":"session_meta","role":"worker"}`+"\n"+
					`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"write","arguments":{"path":"src/modules/mod.js"}}],"usage":{"input":%d,"cacheRead":50,"output":30,"reasoningTokens":10,"cost":{"total":0.005}}}}`+"\n",
				subInput,
			)
			if err := os.WriteFile(filepath.Join(subDir, id+".jsonl"), []byte(subBody), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("unified ~/.alex/sessions staging layout parses usage and orchestration", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("ALEX_SESSIONS_DIR", "")
		t.Setenv("ALEX_HOME", "")

		// Simulate run published to runs/ while alex 0.5.0 session dir was encoded from .staging/
		workDir := filepath.Join(home, ".realism-bench", "runs", "r-rain-window", "20261212-014711_alex_qwen4", "workspace")
		writeAlexSession(
			filepath.Join(home, ".alex", "sessions"),
			"--realism-bench--staging-r-rain-window-20261212-014711_alex_qwen4-workspace",
			"r-rain-window_20261212-014711_alex_qwen4",
			1000, 300, []string{"glass-rain", "neon-sign", "exterior-lot", "optics-post"},
		)

		now := time.Now()
		opts := TelemetryOpts{Harness: "alex", Model: "Qwen/Qwen4-35B-A3B", WorkDir: workDir}
		u := CollectUsage(opts, now.Add(-time.Minute), now.Add(time.Minute), false, vllmSnapshot{}, vllmSnapshot{}, nil)
		// input = (1000+50) + 4*300 = 2250; cacheRead = 200 + 4*50 = 400; output = 100 + 4*30 = 220; reasoning = 40 + 4*10 = 80
		if u == nil || u.InputTokens != 2250 || u.CachedInputTokens != 400 || u.OutputTokens != 220 || u.ReasoningTokens != 80 {
			t.Fatalf("unexpected alex 0.5.0 usage: %+v", u)
		}
		o := CollectOrchestration(opts, now.Add(-time.Minute), now.Add(time.Minute), 10.0, u, "2.0", 5)
		// tool_calls_total: 1 task + 2 parent tools + 4 subagent writes = 7; batches: 1 task batch + 1 parallel bash+view_image = 2
		if o == nil || o.Source != "alex" || o.SubagentsSpawned != 4 || o.MaxParallelSubagents != 4 || o.ParallelToolBatches != 2 || o.ToolCallsTotal != 7 {
			t.Fatalf("unexpected alex 0.5.0 orchestration: %+v", o)
		}
	})

	t.Run("priority order ALEX_SESSIONS_DIR > ALEX_HOME/sessions > ~/.alex/sessions > ~/.alex-harness/sessions", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		workDir := filepath.Join(home, ".realism-bench", "runs", "r-wet-lot", "alex-prio-1", "workspace")
		enc := "--realism-bench-runs-r-wet-lot-alex-prio-1-workspace"

		customSess := filepath.Join(t.TempDir(), "custom-sessions")
		alexHome := filepath.Join(t.TempDir(), "alex-home")
		dotAlex := filepath.Join(home, ".alex", "sessions")
		legacy := filepath.Join(home, ".alex-harness", "sessions")

		writeAlexSession(legacy, enc, "s-legacy", 100, 10, []string{"a"})
		writeAlexSession(dotAlex, enc, "s-dot-alex", 200, 20, []string{"a", "b"})
		writeAlexSession(filepath.Join(alexHome, "sessions"), enc, "s-alex-home", 300, 30, []string{"a", "b", "c"})
		writeAlexSession(customSess, enc, "s-custom", 400, 40, []string{"a", "b", "c", "d"})

		now := time.Now()
		opts := TelemetryOpts{Harness: "alex", Model: "Qwen/Qwen4-35B-A3B", WorkDir: workDir}

		// 1. $ALEX_SESSIONS_DIR wins over all others
		t.Setenv("ALEX_SESSIONS_DIR", customSess)
		t.Setenv("ALEX_HOME", alexHome)
		o := CollectOrchestration(opts, now.Add(-time.Minute), now.Add(time.Minute), 10.0, nil, "2.0", 1)
		if o == nil || o.SubagentsSpawned != 4 {
			t.Fatalf("expected ALEX_SESSIONS_DIR (4 subagents), got %+v", o)
		}

		// 2. Empty/non-matching $ALEX_SESSIONS_DIR falls through to $ALEX_HOME/sessions
		t.Setenv("ALEX_SESSIONS_DIR", t.TempDir())
		o = CollectOrchestration(opts, now.Add(-time.Minute), now.Add(time.Minute), 10.0, nil, "2.0", 1)
		if o == nil || o.SubagentsSpawned != 3 {
			t.Fatalf("expected ALEX_HOME/sessions (3 subagents), got %+v", o)
		}

		// 3. Unset $ALEX_HOME falls through to ~/.alex/sessions before legacy ~/.alex-harness/sessions
		t.Setenv("ALEX_HOME", "")
		o = CollectOrchestration(opts, now.Add(-time.Minute), now.Add(time.Minute), 10.0, nil, "2.0", 1)
		if o == nil || o.SubagentsSpawned != 2 {
			t.Fatalf("expected ~/.alex/sessions (2 subagents), got %+v", o)
		}
	})

	t.Run("dedupes symlinked and duplicate session base paths", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		dotAlex := filepath.Join(home, ".alex", "sessions")
		if err := os.MkdirAll(dotAlex, 0o755); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(t.TempDir(), "sessions-link")
		if err := os.Symlink(dotAlex, linkDir); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		alexHome := filepath.Join(t.TempDir(), "alex-home")
		if err := os.MkdirAll(alexHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dotAlex, filepath.Join(alexHome, "sessions")); err != nil {
			t.Fatal(err)
		}

		t.Setenv("ALEX_SESSIONS_DIR", linkDir)
		t.Setenv("ALEX_HOME", alexHome)

		dirs := collectAlexSessionDirs()
		// linkDir, alexHome/sessions, and dotAlex all resolve to dotAlex -> only 1 entry plus legacy ~/.alex-harness/sessions
		if len(dirs) != 2 {
			t.Fatalf("collectAlexSessionDirs = %v, want 2 deduplicated dirs", dirs)
		}
	})

	t.Run("prefers exact scene+run across all roots and rejects other scene candidates", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("ALEX_HOME", "")

		sharedSlug := "20261212-030000_alex_qwen4"
		rainWorkDir := filepath.Join(home, ".realism-bench", "runs", "r-rain-window", sharedSlug, "workspace")

		customSess := filepath.Join(t.TempDir(), "custom-sessions")
		dotAlex := filepath.Join(home, ".alex", "sessions")
		t.Setenv("ALEX_SESSIONS_DIR", customSess)

		// Higher-priority root has only r-wet-lot with the same runSlug (both encoded and slug-only dir).
		writeAlexSession(customSess, "--realism-bench-runs-r-wet-lot-"+sharedSlug+"-workspace", "r-wet-lot", 999, 99, []string{"w1"})
		writeAlexSession(customSess, sharedSlug, "r-wet-lot", 888, 88, []string{"w2"})

		// Lower-priority root has the exact r-rain-window session.
		writeAlexSession(dotAlex, "--realism-bench-runs-r-rain-window-"+sharedSlug+"-workspace", "r-rain-window", 500, 50, []string{"r1", "r2"})

		now := time.Now()
		opts := TelemetryOpts{Harness: "alex", Model: "Qwen/Qwen4-35B-A3B", WorkDir: rainWorkDir}
		o := CollectOrchestration(opts, now.Add(-time.Minute), now.Add(time.Minute), 10.0, nil, "2.0", 1)
		if o == nil || o.SubagentsSpawned != 2 {
			t.Fatalf("expected exact r-rain-window match from lower-priority root (2 subagents), got %+v", o)
		}
		u := CollectUsage(opts, now.Add(-time.Minute), now.Add(time.Minute), false, vllmSnapshot{}, vllmSnapshot{}, nil)
		// parent (500+50) + 2*50 = 650
		if u == nil || u.InputTokens != 650 {
			t.Fatalf("expected r-rain-window usage (650 input), got %+v", u)
		}

		// When no root has r-rain-window, r-wet-lot candidates must still be rejected.
		if err := os.RemoveAll(dotAlex); err != nil {
			t.Fatal(err)
		}
		top, sub := findAlexSessionFiles(rainWorkDir, now.Add(-time.Minute), now.Add(time.Minute))
		if len(top) != 0 || len(sub) != 0 {
			t.Fatalf("expected other-scene candidates to be rejected, got top=%v sub=%v", top, sub)
		}
	})

	t.Run("matches dot-normalized component-bounded task-run-workspace suffix across staging to runs publication", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("ALEX_SESSIONS_DIR", "")
		t.Setenv("ALEX_HOME", "")

		runSlug := "20261212-031500_alex_family-1.2"
		workDir := filepath.Join(home, ".realism-bench", "runs", "r-rain-window", runSlug, "workspace")
		dotAlex := filepath.Join(home, ".alex", "sessions")

		// Recorded under .staging/ with dots normalized to dashes.
		writeAlexSession(dotAlex, "--realism-bench--staging-r-rain-window-20261212-031500_alex_family-1-2-workspace", "sess", 400, 100, []string{"sub1"})
		// Neighboring family-1.20 directory must not match component-bounded family-1.2.
		writeAlexSession(dotAlex, "--realism-bench--staging-r-rain-window-20261212-031500_alex_family-1-20-workspace", "sess20", 777, 77, []string{"sub20a", "sub20b"})

		now := time.Now()
		top, sub := findAlexSessionFiles(workDir, now.Add(-time.Minute), now.Add(time.Minute))
		if len(top) != 1 || len(sub) != 1 {
			t.Fatalf("expected 1 parent and 1 worker for dotted slug, got top=%v sub=%v", top, sub)
		}
	})

	t.Run("deduplicating lexically earlier parent alias preserves canonical parent sibling workers", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("ALEX_SESSIONS_DIR", "")
		t.Setenv("ALEX_HOME", "")

		runSlug := "20261212-032000_alex_qwen4"
		workDir := filepath.Join(home, ".realism-bench", "runs", "r-rain-window", runSlug, "workspace")
		sessDir := filepath.Join(home, ".alex", "sessions", "--realism-bench-runs-r-rain-window-"+runSlug+"-workspace")
		realSubDir := filepath.Join(sessDir, "real-parent")
		if err := os.MkdirAll(realSubDir, 0o755); err != nil {
			t.Fatal(err)
		}
		realParent := filepath.Join(sessDir, "real-parent.jsonl")
		if err := os.WriteFile(realParent, []byte(
			`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"task","arguments":{"tasks":[{"id":"w1"}]}}],"usage":{"input":100,"output":10}}}`+"\n",
		), 0o644); err != nil {
			t.Fatal(err)
		}
		realWorker := filepath.Join(realSubDir, "w1.jsonl")
		if err := os.WriteFile(realWorker, []byte(
			`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"write","arguments":{}}],"usage":{"input":50,"output":5}}}`+"\n",
		), 0o644); err != nil {
			t.Fatal(err)
		}
		aliasParent := filepath.Join(sessDir, "a-alias.jsonl")
		if err := os.Symlink(realParent, aliasParent); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}

		now := time.Now()
		top, sub := findAlexSessionFiles(workDir, now.Add(-time.Minute), now.Add(time.Minute))
		if len(top) != 1 || len(sub) != 1 {
			t.Fatalf("expected 1 deduplicated parent and 1 worker, got top=%v sub=%v", top, sub)
		}
		u := CollectUsage(TelemetryOpts{Harness: "alex", Model: "Qwen/Qwen4-35B-A3B", WorkDir: workDir}, now.Add(-time.Minute), now.Add(time.Minute), false, vllmSnapshot{}, vllmSnapshot{}, nil)
		if u == nil || u.InputTokens != 150 {
			t.Fatalf("expected parent+worker input 150, got %+v", u)
		}
	})

	t.Run("absent target rejects -2 collision and -max longer-model neighbors while keeping legacy slug fallback", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("ALEX_SESSIONS_DIR", "")
		t.Setenv("ALEX_HOME", "")

		dotAlex := filepath.Join(home, ".alex", "sessions")
		now := time.Now()

		// 1. Absent target ..._family-1.2 must not match -2 collision or -max longer-model staging dirs.
		familySlug := "20261212-090909_alex_family-1.2"
		familyWork := filepath.Join(home, ".realism-bench", "runs", "r-rain-window", familySlug, "workspace")
		writeAlexSession(dotAlex, "--realism-bench--staging-r-rain-window-20261212-090909_alex_family-1-2-2-workspace", "sess-col", 999, 100, []string{"c1"})
		writeAlexSession(dotAlex, "--realism-bench--staging-r-rain-window-20261212-090909_alex_family-1-2-max-workspace", "sess-fmax", 888, 100, []string{"m1"})
		writeAlexSession(dotAlex, "20261212-090909_alex_family-1-2-2", "sess-leg-col", 777, 100, []string{"lc1"})

		top, sub := findAlexSessionFiles(familyWork, now.Add(-time.Minute), now.Add(time.Minute))
		if len(top) != 0 || len(sub) != 0 {
			t.Fatalf("expected no session files for absent family-1.2, got top=%v sub=%v", top, sub)
		}
		if u := CollectUsage(TelemetryOpts{Harness: "alex", Model: "family-1.2", WorkDir: familyWork}, now.Add(-time.Minute), now.Add(time.Minute), false, vllmSnapshot{}, vllmSnapshot{}, nil); u != nil {
			t.Fatalf("expected nil usage for absent family-1.2, got %+v", u)
		}
		if o := CollectOrchestration(TelemetryOpts{Harness: "alex", Model: "family-1.2", WorkDir: familyWork}, now.Add(-time.Minute), now.Add(time.Minute), 10.0, nil, "2.0", 1); o != nil && o.Source == "alex" {
			t.Fatalf("expected non-alex orchestration for absent family-1.2, got %+v", o)
		}

		// 2. Absent target ..._gpt-5.1-codex must not match ..._gpt-5-1-codex-max neighbor.
		codexSlug := "20261212-090909_alex_gpt-5.1-codex"
		codexWork := filepath.Join(home, ".realism-bench", "runs", "r-rain-window", codexSlug, "workspace")
		writeAlexSession(dotAlex, "--realism-bench--staging-r-rain-window-20261212-090909_alex_gpt-5-1-codex-max-workspace", "sess-cmax", 555, 55, []string{"x1"})
		writeAlexSession(dotAlex, "20261212-090909_alex_gpt-5-1-codex-max", "sess-cmax-leg", 444, 44, []string{"x2"})

		top, sub = findAlexSessionFiles(codexWork, now.Add(-time.Minute), now.Add(time.Minute))
		if len(top) != 0 || len(sub) != 0 {
			t.Fatalf("expected no session files for absent gpt-5.1-codex, got top=%v sub=%v", top, sub)
		}

		// 3. Genuinely legacy slug-only directory still matches when present.
		writeAlexSession(dotAlex, "20261212-090909_alex_family-1-2", "sess-legacy", 321, 10, []string{"leg1"})
		top, sub = findAlexSessionFiles(familyWork, now.Add(-time.Minute), now.Add(time.Minute))
		if len(top) != 1 || len(sub) != 1 {
			t.Fatalf("expected legacy slug-only dir to match family-1.2, got top=%v sub=%v", top, sub)
		}
	})
}

func TestQwenSessionTelemetryAndLocalEndpoint(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("QWEN_HOME", "")
	t.Setenv("QWEN_RUNTIME_DIR", "")
	t.Setenv("QWEN_AUTH_TYPE", "")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("OPENAI_MODEL", "")
	t.Setenv("QWEN_MODEL", "")
	t.Setenv("REALISM_BENCH_METRICS_URL", "")
	t.Setenv("REALISM_BENCH_VLLM_METRICS", "")

	// 1. Write synthetic ~/.qwen/settings.json with BOM, comments, and local/remote baseUrls
	// matching Qwen 0.29.5 strip-json-comments + strict JSON.parse syntax.
	qwenDir := filepath.Join(home, ".qwen")
	if err := os.MkdirAll(qwenDir, 0o755); err != nil {
		t.Fatal(err)
	}
	settings := "\xef\xbb\xbf" + `{
  // Local and cloud providers
  "modelProviders": {
    "openai": [
      /* local vllm */
      {"id": "Qwen/Qwen4-35B-A3B", "name": "Local Qwen4", "baseUrl": "http://127.0.0.1:8000/v1"},
      {"id": "cloud-model", "name": "Remote Model", "baseUrl": "https://api.example.com/v1"}
    ]
  }
}`
	if err := os.WriteFile(filepath.Join(qwenDir, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}

	// Verify DetectLocalEndpoint via JSONC settings.json (exact match vs local/ prefix fallback with no prefix stripping).
	isLoc, mURL := DetectLocalEndpoint(TelemetryOpts{Harness: "qwen", Model: "Qwen/Qwen4-35B-A3B"})
	if !isLoc || mURL != "http://127.0.0.1:8000/metrics" {
		t.Fatalf("DetectLocalEndpoint(settings local) = (%v, %q), want (true, http://127.0.0.1:8000/metrics)", isLoc, mURL)
	}
	isLoc, mURL = DetectLocalEndpoint(TelemetryOpts{Harness: "qwen-code", Model: "local/Qwen/Qwen4-35B-A3B"})
	if !isLoc || mURL != "" {
		t.Fatalf("DetectLocalEndpoint(unmatched local/ prefix) = (%v, %q), want (true, \"\")", isLoc, mURL)
	}
	isLoc, mURL = DetectLocalEndpoint(TelemetryOpts{Harness: "qwen", Model: "cloud-model"})
	if isLoc || mURL != "" {
		t.Fatalf("DetectLocalEndpoint(remote model) = (%v, %q), want (false, \"\")", isLoc, mURL)
	}

	// Matched remote provider takes precedence over local OPENAI_BASE_URL; unmatched model falls back to OPENAI_BASE_URL.
	t.Setenv("OPENAI_BASE_URL", "http://localhost:9000/v1/")
	isLoc, mURL = DetectLocalEndpoint(TelemetryOpts{Harness: "qwen", Model: "cloud-model"})
	if isLoc || mURL != "" {
		t.Fatalf("DetectLocalEndpoint(matched remote + local OPENAI_BASE_URL) = (%v, %q), want (false, \"\")", isLoc, mURL)
	}
	isLoc, mURL = DetectLocalEndpoint(TelemetryOpts{Harness: "qwen", Model: "unlisted-model"})
	if !isLoc || mURL != "http://localhost:9000/metrics" {
		t.Fatalf("DetectLocalEndpoint(unmatched model + local OPENAI_BASE_URL) = (%v, %q), want (true, http://localhost:9000/metrics)", isLoc, mURL)
	}

	// Single local provider in settings.json must NOT falsely match an unrelated model when OPENAI_BASE_URL is empty.
	t.Setenv("OPENAI_BASE_URL", "")
	singleLocalHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(singleLocalHome, "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"only-local","baseUrl":"http://127.0.0.1:8000/v1"}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QWEN_HOME", singleLocalHome)
	isLoc, mURL = DetectLocalEndpoint(TelemetryOpts{Harness: "qwen", Model: "different-cloud-model"})
	if isLoc || mURL != "" {
		t.Fatalf("DetectLocalEndpoint(unmatched model with single local provider) = (%v, %q), want (false, \"\")", isLoc, mURL)
	}
	t.Setenv("QWEN_HOME", "")

	// 2. Build synthetic Qwen Code project chat + subagent logs.
	workDir := filepath.Join(home, ".realism-bench", "runs", "r-rain-window", "20261206-120000_qwen_model", "workspace")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	encoded := encodeQwenDir(workDir)
	if encoded == "" || filepath.Base(encoded) != encoded {
		t.Fatalf("unexpected encodeQwenDir(%q) = %q", workDir, encoded)
	}
	projDir := filepath.Join(qwenDir, "projects", encoded)
	chatsDir := filepath.Join(projDir, "chats")
	subDir := filepath.Join(projDir, "subagents", "sess-1")
	if err := os.MkdirAll(chatsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Top-level chat JSONL:
	// - Turn 1 (uuid u1): promptTokenCount=1000 (cached=400 -> uncached=600), candidates=200, thoughts=50, total=1200.
	//   Calls 2 parallel subagents ("agent", "agent").
	// - Duplicate record with same uuid u1 (must be deduplicated!).
	// - Turn 2 (uuid u2): promptTokenCount=1500 (cached=1000 -> uncached=500), candidates=300, thoughts=70, total=1800.
	//   Calls 2 parallel tools ("read_file", "write_file").
	topChat := filepath.Join(chatsDir, "sess-1.jsonl")
	topLines := fmt.Sprintf(
		`{"type":"user","uuid":"u0","cwd":%q,"message":{"role":"user","parts":[{"text":"Build scene"}]}}`+"\n"+
			`{"type":"assistant","uuid":"u1","cwd":%q,"message":{"role":"model","parts":[{"functionCall":{"name":"agent","args":{"task":"rain"}}},{"functionCall":{"name":"agent","args":{"task":"neon"}}}]},"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":200,"thoughtsTokenCount":50,"cachedContentTokenCount":400,"totalTokenCount":1200}}`+"\n"+
			`{"type":"assistant","uuid":"u1","cwd":%q,"message":{"role":"model","parts":[{"functionCall":{"name":"agent","args":{"task":"rain"}}},{"functionCall":{"name":"agent","args":{"task":"neon"}}}]},"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":200,"thoughtsTokenCount":50,"cachedContentTokenCount":400,"totalTokenCount":1200}}`+"\n"+
			`{"type":"assistant","uuid":"u2","cwd":%q,"message":{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{}}},{"functionCall":{"name":"write_file","args":{}}}]},"usageMetadata":{"promptTokenCount":1500,"candidatesTokenCount":300,"thoughtsTokenCount":70,"cachedContentTokenCount":1000,"totalTokenCount":1800}}`+"\n",
		workDir, workDir, workDir, workDir,
	)
	if err := os.WriteFile(topChat, []byte(topLines), 0o644); err != nil {
		t.Fatal(err)
	}

	// Another chat in the same project dir with a DIFFERENT cwd (must be excluded!).
	otherChat := filepath.Join(chatsDir, "sess-other.jsonl")
	if err := os.WriteFile(otherChat, []byte(
		`{"type":"assistant","uuid":"u-other","cwd":"/some/other/workspace","message":{"role":"model","parts":[{"functionCall":{"name":"agent","args":{}}}]},"usageMetadata":{"promptTokenCount":99999,"candidatesTokenCount":9999,"thoughtsTokenCount":999,"cachedContentTokenCount":0,"totalTokenCount":109998}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	// Subagent valid .jsonl file:
	// - Turn 1 (uuid s1): promptTokenCount=500 (cached=200 -> uncached=300), candidates=100, thoughts=30, total=600.
	//   Calls 2 parallel tools ("read_file", "edit").
	subJSONL := filepath.Join(subDir, "agent-1.jsonl")
	if err := os.WriteFile(subJSONL, []byte(
		`{"type":"assistant","uuid":"s1","message":{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{}}},{"functionCall":{"name":"edit","args":{}}}]},"usageMetadata":{"promptTokenCount":500,"candidatesTokenCount":100,"thoughtsTokenCount":30,"cachedContentTokenCount":200,"totalTokenCount":600}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	// Subagent .jsonl.stream and .meta.json files (MUST be strictly ignored!).
	if err := os.WriteFile(filepath.Join(subDir, "agent-1.jsonl.stream"), []byte(
		`{"type":"assistant","uuid":"s-stream","message":{"role":"model","parts":[{"functionCall":{"name":"write","args":{}}}]},"usageMetadata":{"promptTokenCount":50000,"candidatesTokenCount":5000,"thoughtsTokenCount":500,"cachedContentTokenCount":0,"totalTokenCount":55000}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "agent-1.meta.json"), []byte(`{"id":"agent-1"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	opts := TelemetryOpts{Harness: "qwen", Model: "Qwen/Qwen4-35B-A3B", WorkDir: workDir}

	// Expected usage totals:
	// uncached input: (1000-400) + (1500-1000) + (500-200) = 600 + 500 + 300 = 1400
	// cached input:   400 + 1000 + 200 = 1600
	// output:         200 + 300 + 100 = 600
	// reasoning:      50 + 70 + 30 = 150
	// total:          1400 + 1600 + 600 = 3600 (matches 1200 + 1800 + 600 with zero double-counting!)
	u := CollectUsage(opts, now.Add(-time.Minute), now.Add(time.Minute), true, vllmSnapshot{}, vllmSnapshot{}, nil)
	if u == nil {
		t.Fatal("expected non-nil qwen UsageInfo")
	}
	if u.InputTokens != 1400 || u.CachedInputTokens != 1600 || u.OutputTokens != 600 || u.ReasoningTokens != 150 || u.TotalTokens != 3600 {
		t.Fatalf("unexpected qwen usage: %+v (want in=1400 cached=1600 out=600 reasoning=150 total=3600)", u)
	}
	if !u.IsLocal {
		t.Fatalf("expected IsLocal=true on qwen usage")
	}

	// Expected orchestration totals:
	// Source: "qwen"
	// SubagentsSpawned: 2 (2 agent calls in turn 1; len(subFiles)=1)
	// MaxParallelSubagents: 2
	// ParallelToolBatches: 3 (top turn 1: 2 agents, top turn 2: 2 tools, sub turn 1: 2 tools)
	// ToolCallsTotal: 6 (2 + 2 + 2)
	o := CollectOrchestration(opts, now.Add(-time.Minute), now.Add(time.Minute), 10.0, u, "2.0", 1)
	if o == nil {
		t.Fatal("expected non-nil qwen OrchestrationInfo")
	}
	if o.Source != "qwen" || o.SubagentsSpawned != 2 || o.MaxParallelSubagents != 2 || o.ParallelToolBatches != 3 || o.ToolCallsTotal != 6 {
		t.Fatalf("unexpected qwen orchestration: %+v", o)
	}
}

func TestQwenTotalTokenCountOnlyCloudRecord(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("QWEN_HOME", "")
	t.Setenv("QWEN_RUNTIME_DIR", runtimeDir)

	workDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chatsDir := filepath.Join(runtimeDir, "projects", encodeQwenDir(workDir), "chats")
	if err := os.MkdirAll(chatsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chatFile := filepath.Join(chatsDir, "sess-total.jsonl")
	if err := os.WriteFile(chatFile, []byte(fmt.Sprintf(
		`{"type":"assistant","uuid":"tot-1","cwd":%q,"usageMetadata":{"totalTokenCount":321}}`+"\n",
		workDir,
	)), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	opts := TelemetryOpts{Harness: "qwen", Model: "qwen-cloud", WorkDir: workDir}
	u := CollectUsage(opts, now.Add(-time.Minute), now.Add(time.Minute), false, vllmSnapshot{}, vllmSnapshot{}, nil)
	if u == nil {
		t.Fatal("expected non-nil UsageInfo for totalTokenCount-only cloud record")
	}
	if u.TotalTokens != 321 || u.InputTokens != 0 || u.OutputTokens != 0 || u.CostUSD != 0 || u.CostSource != "" {
		t.Fatalf("unexpected totalTokenCount-only usage: %+v", u)
	}
}

func TestQwenChildMultiRecordRoundBatchesAndRuntimeDirCWD(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("QWEN_HOME", "")
	t.Setenv("QWEN_RUNTIME_DIR", runtimeDir)

	workDir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	projDir := filepath.Join(runtimeDir, "projects", encodeQwenDir(workDir))
	chatsDir := filepath.Join(projDir, "chats")
	subSameDir := filepath.Join(projDir, "subagents", "sess-same")
	subDiffDir := filepath.Join(projDir, "subagents", "sess-diff")
	for _, d := range []string{chatsDir, subSameDir, subDiffDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 1. CWD-less session file MUST be rejected!
	cwdLess := filepath.Join(chatsDir, "sess-nocwd.jsonl")
	if err := os.WriteFile(cwdLess, []byte(
		`{"type":"assistant","uuid":"nc1","message":{"parts":[{"functionCall":{"name":"read_file"}}]},"usageMetadata":{"totalTokenCount":999}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if u := CollectUsage(TelemetryOpts{Harness: "qwen", WorkDir: workDir}, now.Add(-time.Minute), now.Add(time.Minute), false, vllmSnapshot{}, vllmSnapshot{}, nil); u != nil {
		t.Fatalf("expected CWD-less session to be rejected, got %+v", u)
	}

	// 2. Two separate single-call assistant records in the SAME agentRound -> ParallelToolBatches == 1, ToolCallsTotal == 2
	sameChat := filepath.Join(chatsDir, "sess-same.jsonl")
	if err := os.WriteFile(sameChat, []byte(fmt.Sprintf(
		`{"type":"user","uuid":"u-same","cwd":%q}`+"\n", workDir,
	)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subSameDir, "child.jsonl"), []byte(
		`{"type":"assistant","uuid":"c1","agentRunId":"run-1","agentRound":1,"message":{"parts":[{"functionCall":{"name":"read_file"}}]}}`+"\n"+
			`{"type":"assistant","uuid":"c2","agentRunId":"run-1","agentRound":1,"message":{"parts":[{"functionCall":{"name":"write_file"}}]}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	oSame := parseQwenOrchestration(workDir, now.Add(-time.Minute), now.Add(time.Minute))
	if oSame == nil || oSame.ToolCallsTotal != 2 || oSame.ParallelToolBatches != 1 {
		t.Fatalf("same-round multi-record child = %+v, want ToolCallsTotal=2 ParallelToolBatches=1", oSame)
	}

	// 3. Two separate single-call assistant records in DIFFERENT agentRounds -> ParallelToolBatches == 0, ToolCallsTotal == 2
	if err := os.Remove(sameChat); err != nil {
		t.Fatal(err)
	}
	diffChat := filepath.Join(chatsDir, "sess-diff.jsonl")
	if err := os.WriteFile(diffChat, []byte(fmt.Sprintf(
		`{"type":"user","uuid":"u-diff","cwd":%q}`+"\n", workDir,
	)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDiffDir, "child.jsonl"), []byte(
		`{"type":"assistant","uuid":"d1","agentRunId":"run-2","agentRound":1,"message":{"parts":[{"functionCall":{"name":"read_file"}}]}}`+"\n"+
			`{"type":"assistant","uuid":"d2","agentRunId":"run-2","agentRound":2,"message":{"parts":[{"functionCall":{"name":"write_file"}}]}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	oDiff := parseQwenOrchestration(workDir, now.Add(-time.Minute), now.Add(time.Minute))
	if oDiff == nil || oDiff.ToolCallsTotal != 2 || oDiff.ParallelToolBatches != 0 {
		t.Fatalf("different-round child = %+v, want ToolCallsTotal=2 ParallelToolBatches=0", oDiff)
	}
}

func TestQwenEndpointResolutionPathsAndMetricsPreservation(t *testing.T) {
	clearQwenEnv := func(t *testing.T) {
		t.Helper()
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_HOME", "")
		t.Setenv("QWEN_RUNTIME_DIR", "")
		t.Setenv("QWEN_AUTH_TYPE", "")
		t.Setenv("OPENAI_BASE_URL", "")
		t.Setenv("OPENAI_MODEL", "")
		t.Setenv("QWEN_MODEL", "")
		t.Setenv("REALISM_BENCH_METRICS_URL", "")
		t.Setenv("REALISM_BENCH_VLLM_METRICS", "")
	}

	t.Run("QWEN_HOME fallback for CollectUsage and CollectOrchestration", func(t *testing.T) {
		clearQwenEnv(t)
		qwenHome := filepath.Join(t.TempDir(), "qwen-home")
		t.Setenv("QWEN_HOME", qwenHome)

		workDir := filepath.Join(t.TempDir(), "workspace")
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			t.Fatal(err)
		}
		chatsDir := filepath.Join(qwenHome, "projects", encodeQwenDir(workDir), "chats")
		if err := os.MkdirAll(chatsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(chatsDir, "s1.jsonl"), []byte(fmt.Sprintf(
			`{"type":"assistant","uuid":"qh-1","cwd":%q,"message":{"parts":[{"functionCall":{"name":"read_file"}},{"functionCall":{"name":"write_file"}}]},"usageMetadata":{"promptTokenCount":500,"candidatesTokenCount":100,"totalTokenCount":600}}`+"\n",
			workDir,
		)), 0o644); err != nil {
			t.Fatal(err)
		}

		now := time.Now()
		opts := TelemetryOpts{Harness: "qwen", WorkDir: workDir}
		u := CollectUsage(opts, now.Add(-time.Minute), now.Add(time.Minute), false, vllmSnapshot{}, vllmSnapshot{}, nil)
		if u == nil || u.InputTokens != 500 || u.OutputTokens != 100 || u.TotalTokens != 600 {
			t.Fatalf("QWEN_HOME CollectUsage = %+v, want in=500 out=100 total=600", u)
		}
		o := CollectOrchestration(opts, now.Add(-time.Minute), now.Add(time.Minute), 5.0, u, "", 0)
		if o == nil || o.Source != "qwen" || o.ToolCallsTotal != 2 || o.ParallelToolBatches != 1 {
			t.Fatalf("QWEN_HOME CollectOrchestration = %+v, want calls=2 batches=1", o)
		}
	})

	t.Run("advanced.runtimeOutputDir honored when QWEN_RUNTIME_DIR is unset", func(t *testing.T) {
		clearQwenEnv(t)
		qwenHome := filepath.Join(t.TempDir(), "qwen-home")
		rtOut := filepath.Join(t.TempDir(), "custom-runtime-output")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_HOME", qwenHome)
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(fmt.Sprintf(
			`{"advanced":{"runtimeOutputDir":%q}}`, rtOut,
		)), 0o644); err != nil {
			t.Fatal(err)
		}

		workDir := filepath.Join(t.TempDir(), "workspace")
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			t.Fatal(err)
		}
		chatsDir := filepath.Join(rtOut, "projects", encodeQwenDir(workDir), "chats")
		if err := os.MkdirAll(chatsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(chatsDir, "s-rt.jsonl"), []byte(fmt.Sprintf(
			`{"type":"assistant","uuid":"rt-1","cwd":%q,"usageMetadata":{"promptTokenCount":200,"candidatesTokenCount":50,"totalTokenCount":250}}`+"\n",
			workDir,
		)), 0o644); err != nil {
			t.Fatal(err)
		}

		now := time.Now()
		u := CollectUsage(TelemetryOpts{Harness: "qwen", WorkDir: workDir}, now.Add(-time.Minute), now.Add(time.Minute), false, vllmSnapshot{}, vllmSnapshot{}, nil)
		if u == nil || u.TotalTokens != 250 {
			t.Fatalf("advanced.runtimeOutputDir CollectUsage = %+v, want TotalTokens=250", u)
		}
	})

	t.Run("providerProtocol, case-sensitive match, vllm/ remote prefix, security.auth.baseUrl, and saved-before-env model order", func(t *testing.T) {
		clearQwenEnv(t)
		qwenHome := t.TempDir()
		settingsFile := filepath.Join(qwenHome, "settings.json")
		settingsJSON := `{
  "providerProtocol": {
    "custom-openai": "openai"
  },
  "modelProviders": {
    "custom-openai": [
      {"id": "custom/local-model", "baseUrl": "http://127.0.0.1:8100/v1"}
    ],
    "openai": [
      {"id": "vllm/remote-model", "baseUrl": "https://api.example.com/v1"},
      {"id": "CaseSensitiveRemote", "baseUrl": "https://api.example.com/v1"},
      {"id": "env-qwen-local", "baseUrl": "http://127.0.0.1:8200/v1"},
      {"id": "env-openai-remote", "baseUrl": "https://api.example.com/v1"}
    ]
  },
  "model": {"name": "vllm/remote-model"},
  "security": {"auth": {"baseUrl": "http://127.0.0.1:8300/v1"}}
}`
		if err := os.WriteFile(settingsFile, []byte(settingsJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_HOME", qwenHome)

		// 1. Custom provider mapped via providerProtocol -> local endpoint
		isLoc, mURL := DetectLocalEndpoint(TelemetryOpts{Harness: "qwen", Model: "custom/local-model"})
		if !isLoc || mURL != "http://127.0.0.1:8100/metrics" {
			t.Fatalf("providerProtocol DetectLocalEndpoint = (%v, %q), want (true, http://127.0.0.1:8100/metrics)", isLoc, mURL)
		}

		// 2. Remote provider with exact ID vllm/remote-model must NOT be falsely classified as local by vllm/ prefix!
		isLoc, expRemote, mURL := ResolveEndpointLocality(TelemetryOpts{Harness: "qwen", Model: "vllm/remote-model"})
		if isLoc || !expRemote || mURL != "" {
			t.Fatalf("remote vllm/ provider ResolveEndpointLocality = (%v, %v, %q), want (false, true, \"\")", isLoc, expRemote, mURL)
		}

		// 3. Case-mismatched model ID must NOT match remote provider CaseSensitiveRemote; falls back to security.auth.baseUrl
		isLoc, mURL = DetectLocalEndpoint(TelemetryOpts{Harness: "qwen", Model: "casesensitiveremote"})
		if !isLoc || mURL != "http://127.0.0.1:8300/metrics" {
			t.Fatalf("case-mismatched model DetectLocalEndpoint = (%v, %q), want security.auth.baseUrl (true, http://127.0.0.1:8300/metrics)", isLoc, mURL)
		}

		// 4. Saved settings.model.name ("vllm/remote-model") takes precedence over QWEN_MODEL and OPENAI_MODEL when no CLI --model is given!
		t.Setenv("QWEN_MODEL", "env-qwen-local")
		t.Setenv("OPENAI_MODEL", "env-qwen-local")
		isLoc, expRemote, mURL = ResolveEndpointLocality(TelemetryOpts{Harness: "qwen", Model: "default", RawModel: "", RawModelSet: true})
		if isLoc || !expRemote || mURL != "" {
			t.Fatalf("saved model.name > env ResolveEndpointLocality = (%v, %v, %q), want (false, true, \"\")", isLoc, expRemote, mURL)
		}

		// When settings.model.name is empty, OPENAI_MODEL beats QWEN_MODEL, and QWEN_MODEL works when OPENAI_MODEL is empty.
		noSavedJSON := strings.Replace(settingsJSON, `"model": {"name": "vllm/remote-model"},`, ``, 1)
		if err := os.WriteFile(settingsFile, []byte(noSavedJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OPENAI_MODEL", "")
		t.Setenv("QWEN_MODEL", "env-qwen-local")
		isLoc, mURL = DetectLocalEndpoint(TelemetryOpts{Harness: "qwen", Model: "default", RawModel: "", RawModelSet: true})
		if !isLoc || mURL != "http://127.0.0.1:8200/metrics" {
			t.Fatalf("no saved model, QWEN_MODEL DetectLocalEndpoint = (%v, %q), want (true, http://127.0.0.1:8200/metrics)", isLoc, mURL)
		}
		t.Setenv("OPENAI_MODEL", "env-openai-remote")
		isLoc, mURL = DetectLocalEndpoint(TelemetryOpts{Harness: "qwen", Model: "default", RawModel: "", RawModelSet: true})
		if isLoc || mURL != "" {
			t.Fatalf("no saved model, OPENAI_MODEL > QWEN_MODEL DetectLocalEndpoint = (%v, %q), want (false, \"\")", isLoc, mURL)
		}

		// 5. qwen-oauth / qwen-subscription always classify as explicit remote
		t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:9000/v1")
		for _, auth := range []string{"qwen-oauth", "qwen-subscription"} {
			t.Setenv("QWEN_AUTH_TYPE", auth)
			isLoc, expRemote, mURL = ResolveEndpointLocality(TelemetryOpts{Harness: "qwen", Model: "vllm/local-name"})
			if isLoc || !expRemote || mURL != "" {
				t.Fatalf("auth=%s ResolveEndpointLocality = (%v, %v, %q), want (false, true, \"\")", auth, isLoc, expRemote, mURL)
			}
		}
	})

	t.Run("tilde and relative QWEN_RUNTIME_DIR and advanced.runtimeOutputDir resolve against workDir", func(t *testing.T) {
		clearQwenEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		workDir := filepath.Join(t.TempDir(), "workspace")
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeSession := func(rtBase string, uuid string, tokens int) {
			chatsDir := filepath.Join(rtBase, "projects", encodeQwenDir(workDir), "chats")
			if err := os.MkdirAll(chatsDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(chatsDir, uuid+".jsonl"), []byte(fmt.Sprintf(
				`{"type":"assistant","uuid":%q,"cwd":%q,"usageMetadata":{"promptTokenCount":%d,"candidatesTokenCount":0,"totalTokenCount":%d}}`+"\n",
				uuid, workDir, tokens, tokens,
			)), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		now := time.Now()
		// 1. QWEN_RUNTIME_DIR=~/runtime
		t.Setenv("QWEN_RUNTIME_DIR", "~/runtime")
		writeSession(filepath.Join(home, "runtime"), "tilde-1", 111)
		u := CollectUsage(TelemetryOpts{Harness: "qwen", WorkDir: workDir}, now.Add(-time.Minute), now.Add(time.Minute), false, vllmSnapshot{}, vllmSnapshot{}, nil)
		if u == nil || u.TotalTokens != 111 {
			t.Fatalf("QWEN_RUNTIME_DIR=~/runtime CollectUsage = %+v, want TotalTokens=111", u)
		}

		// 2. Relative QWEN_RUNTIME_DIR=rel-runtime resolved against workDir
		t.Setenv("QWEN_RUNTIME_DIR", "rel-runtime")
		writeSession(filepath.Join(workDir, "rel-runtime"), "rel-env-1", 222)
		u = CollectUsage(TelemetryOpts{Harness: "qwen", WorkDir: workDir}, now.Add(-time.Minute), now.Add(time.Minute), false, vllmSnapshot{}, vllmSnapshot{}, nil)
		if u == nil || u.TotalTokens != 222 {
			t.Fatalf("QWEN_RUNTIME_DIR=rel-runtime CollectUsage = %+v, want TotalTokens=222", u)
		}

		// 3. Relative advanced.runtimeOutputDir=./rel-rt resolved against workDir
		t.Setenv("QWEN_RUNTIME_DIR", "")
		qwenHome := t.TempDir()
		t.Setenv("QWEN_HOME", qwenHome)
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"advanced":{"runtimeOutputDir":"./rel-rt"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		writeSession(filepath.Join(workDir, "rel-rt"), "rel-cfg-1", 333)
		u = CollectUsage(TelemetryOpts{Harness: "qwen", WorkDir: workDir}, now.Add(-time.Minute), now.Add(time.Minute), false, vllmSnapshot{}, vllmSnapshot{}, nil)
		if u == nil || u.TotalTokens != 333 {
			t.Fatalf("advanced.runtimeOutputDir=./rel-rt CollectUsage = %+v, want TotalTokens=333", u)
		}
	})

	t.Run("totalTokenCount-only session preserves 321 when local /metrics delta exists", func(t *testing.T) {
		clearQwenEnv(t)
		runtimeDir := t.TempDir()
		t.Setenv("QWEN_RUNTIME_DIR", runtimeDir)

		workDir := filepath.Join(t.TempDir(), "workspace")
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			t.Fatal(err)
		}
		chatsDir := filepath.Join(runtimeDir, "projects", encodeQwenDir(workDir), "chats")
		if err := os.MkdirAll(chatsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(chatsDir, "sess-tot.jsonl"), []byte(fmt.Sprintf(
			`{"type":"assistant","uuid":"tot-local-1","cwd":%q,"usageMetadata":{"totalTokenCount":321}}`+"\n",
			workDir,
		)), 0o644); err != nil {
			t.Fatal(err)
		}

		now := time.Now()
		vBefore := vllmSnapshot{promptTokens: 100, genTokens: 50, ok: true}
		vAfter := vllmSnapshot{promptTokens: 130, genTokens: 60, ok: true} // delta (30, 10) = 40
		u := CollectUsage(TelemetryOpts{Harness: "qwen", WorkDir: workDir}, now.Add(-time.Minute), now.Add(time.Minute), true, vBefore, vAfter, nil)
		if u == nil {
			t.Fatal("expected non-nil UsageInfo")
		}
		if u.TotalTokens != 321 || u.InputTokens != 0 || u.OutputTokens != 0 {
			t.Fatalf("expected TotalTokens=321 preserved (not overwritten by metrics delta 40), got %+v", u)
		}
	})

	t.Run("child transcript without agentRound counts parallel batch across interleaved system records", func(t *testing.T) {
		clearQwenEnv(t)
		runtimeDir := t.TempDir()
		t.Setenv("QWEN_RUNTIME_DIR", runtimeDir)

		workDir := filepath.Join(t.TempDir(), "workspace")
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			t.Fatal(err)
		}
		projDir := filepath.Join(runtimeDir, "projects", encodeQwenDir(workDir))
		chatsDir := filepath.Join(projDir, "chats")
		subInterleaved := filepath.Join(projDir, "subagents", "sess-interleaved")
		subSeq := filepath.Join(projDir, "subagents", "sess-seq")
		for _, d := range []string{chatsDir, subInterleaved, subSeq} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		// Case 1: two agent calls with NO agentRound and an interleaved type=system (agent_session_ready) record -> ParallelToolBatches=1
		chat1 := filepath.Join(chatsDir, "sess-interleaved.jsonl")
		if err := os.WriteFile(chat1, []byte(fmt.Sprintf(`{"type":"user","uuid":"u-int","cwd":%q}`+"\n", workDir)), 0o644); err != nil {
			t.Fatal(err)
		}
		childInterleaved := `{"type":"assistant","uuid":"a1","message":{"role":"model","parts":[{"functionCall":{"name":"agent","args":{"task":"a"}}}]}}` + "\n" +
			`{"type":"system","subtype":"agent_session_ready","uuid":"sys1","sessionId":"sub-a"}` + "\n" +
			`{"type":"assistant","uuid":"a2","message":{"role":"model","parts":[{"functionCall":{"name":"agent","args":{"task":"b"}}}]}}` + "\n" +
			`{"type":"system","subtype":"agent_session_ready","uuid":"sys2","sessionId":"sub-b"}` + "\n" +
			`{"type":"tool_result","uuid":"tr1","toolCallId":"c1"}` + "\n" +
			`{"type":"tool_result","uuid":"tr2","toolCallId":"c2"}` + "\n"
		if err := os.WriteFile(filepath.Join(subInterleaved, "child.jsonl"), []byte(childInterleaved), 0o644); err != nil {
			t.Fatal(err)
		}

		now := time.Now()
		o1 := parseQwenOrchestration(workDir, now.Add(-time.Minute), now.Add(time.Minute))
		if o1 == nil || o1.ToolCallsTotal != 2 || o1.ParallelToolBatches != 1 {
			t.Fatalf("interleaved system child = %+v, want ToolCallsTotal=2 ParallelToolBatches=1", o1)
		}

		// Case 2: two calls separated by tool_result -> ToolCallsTotal=2, ParallelToolBatches=0
		if err := os.Remove(chat1); err != nil {
			t.Fatal(err)
		}
		chat2 := filepath.Join(chatsDir, "sess-seq.jsonl")
		if err := os.WriteFile(chat2, []byte(fmt.Sprintf(`{"type":"user","uuid":"u-seq","cwd":%q}`+"\n", workDir)), 0o644); err != nil {
			t.Fatal(err)
		}
		childSeq := `{"type":"assistant","uuid":"s1","message":{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{}}}]}}` + "\n" +
			`{"type":"tool_result","uuid":"tr-s1"}` + "\n" +
			`{"type":"assistant","uuid":"s2","message":{"role":"model","parts":[{"functionCall":{"name":"write_file","args":{}}}]}}` + "\n" +
			`{"type":"tool_result","uuid":"tr-s2"}` + "\n"
		if err := os.WriteFile(filepath.Join(subSeq, "child.jsonl"), []byte(childSeq), 0o644); err != nil {
			t.Fatal(err)
		}
		o2 := parseQwenOrchestration(workDir, now.Add(-time.Minute), now.Add(time.Minute))
		if o2 == nil || o2.ToolCallsTotal != 2 || o2.ParallelToolBatches != 0 {
			t.Fatalf("sequential tool_result child = %+v, want ToolCallsTotal=2 ParallelToolBatches=0", o2)
		}

		// Case 3: two single-call assistant records (agentRound: 0) separated by an assistant text/usage
		// record with agentRound: 1 (0 tool calls) -> flushes batch before skipping -> ToolCallsTotal=2, ParallelToolBatches=0
		if err := os.Remove(chat2); err != nil {
			t.Fatal(err)
		}
		subRoundText := filepath.Join(projDir, "subagents", "sess-round-text")
		if err := os.MkdirAll(subRoundText, 0o755); err != nil {
			t.Fatal(err)
		}
		chat3 := filepath.Join(chatsDir, "sess-round-text.jsonl")
		if err := os.WriteFile(chat3, []byte(fmt.Sprintf(`{"type":"user","uuid":"u-rt","cwd":%q}`+"\n", workDir)), 0o644); err != nil {
			t.Fatal(err)
		}
		childRoundText := `{"type":"assistant","uuid":"rt-a1","agentRound":0,"message":{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{}}}]}}` + "\n" +
			`{"type":"assistant","uuid":"rt-txt","agentRunId":"run-rt","agentRound":1,"message":{"role":"model","parts":[{"text":"thinking update"}]},"usageMetadata":{"totalTokenCount":50}}` + "\n" +
			`{"type":"assistant","uuid":"rt-a2","agentRound":0,"message":{"role":"model","parts":[{"functionCall":{"name":"write_file","args":{}}}]}}` + "\n"
		if err := os.WriteFile(filepath.Join(subRoundText, "child.jsonl"), []byte(childRoundText), 0o644); err != nil {
			t.Fatal(err)
		}
		o3 := parseQwenOrchestration(workDir, now.Add(-time.Minute), now.Add(time.Minute))
		if o3 == nil || o3.ToolCallsTotal != 2 || o3.ParallelToolBatches != 0 {
			t.Fatalf("positive-round text separator child = %+v, want ToolCallsTotal=2 ParallelToolBatches=0", o3)
		}
	})
}

func TestClassifyEndpointURLAndLocality(t *testing.T) {
	urlCases := []struct {
		raw       string
		wantValid bool
		wantLocal bool
	}{
		{raw: "http://127.0.0.2:8000/v1", wantValid: true, wantLocal: true},
		{raw: "http://[fd00::1]:8000/v1", wantValid: true, wantLocal: true},
		{raw: "http://100.64.0.5:8000/v1", wantValid: true, wantLocal: true},
		{raw: "http://172.16.0.10:8000/v1", wantValid: true, wantLocal: true},
		{raw: "http://[fe80::1%25eth0]:8000/v1", wantValid: true, wantLocal: true},
		{raw: "http://mybox.localhost:8000/v1", wantValid: true, wantLocal: true},
		{raw: "https://100.example.com/v1", wantValid: true, wantLocal: false},
		{raw: "https://8.8.8.8/v1", wantValid: true, wantLocal: false},
		{raw: "$UNSET_URL", wantValid: false, wantLocal: false},
		{raw: "://bad", wantValid: false, wantLocal: false},
		{raw: "http://$UNSET_HOST:8000/v1", wantValid: false, wantLocal: false},
		{raw: "http://example.org:99999/v1", wantValid: false, wantLocal: false},
		{raw: "http://example.org:0/v1", wantValid: false, wantLocal: false},
		{raw: "http://127.1/v1", wantValid: true, wantLocal: true},
		{raw: "http://2130706433/v1", wantValid: true, wantLocal: true},
		{raw: "http://0x7f.1/v1", wantValid: true, wantLocal: true},
		{raw: "http://999.1/v1", wantValid: false, wantLocal: false},
		{raw: "https://api.example.com/$UNSET_PATH/v1", wantValid: false, wantLocal: false},
		{raw: "https://api.example.com/${UNSET_PATH}/v1", wantValid: false, wantLocal: false},
		// Finding 6: WHATWG domain-to-ASCII normalization before IPv4 parsing.
		{raw: "http://１２７.１/v1", wantValid: true, wantLocal: true},
		{raw: "http://127。1/v1", wantValid: true, wantLocal: true},
		{raw: "http://127．1:8000/v1", wantValid: true, wantLocal: true},
		{raw: "http://127｡1/v1", wantValid: true, wantLocal: true},
		{raw: "http://０ｘ７ｆ。１:8000/v1", wantValid: true, wantLocal: true},
		{raw: "http://２１３０７０６４３３/v1", wantValid: true, wantLocal: true},
		{raw: "http://ｌｏｃａｌｈｏｓｔ:8000/v1", wantValid: true, wantLocal: true},
		{raw: "http://sub。ｌｏｃａｌｈｏｓｔ/v1", wantValid: true, wantLocal: true},
		{raw: "http://127%2e1/v1", wantValid: true, wantLocal: true},
		{raw: "http://%31%32%37.1/v1", wantValid: true, wantLocal: true},
		{raw: "http://%ef%bc%91%ef%bc%92%ef%bc%97.%ef%bc%91/v1", wantValid: true, wantLocal: true},
		{raw: "http://127.1./v1", wantValid: true, wantLocal: true},
		{raw: "http://127。1。/v1", wantValid: true, wantLocal: true},
		{raw: "http://[::1]:8000/v1", wantValid: true, wantLocal: true},
		{raw: "http://[::ffff:127.0.0.1]:8000/v1", wantValid: true, wantLocal: true},
		{raw: "https://api.example.com/v1", wantValid: true, wantLocal: false},
		{raw: "https://bücher.example/v1", wantValid: true, wantLocal: false},
		{raw: "http://256.1/v1", wantValid: false, wantLocal: false},
		{raw: "http://127.1.2.3.4/v1", wantValid: false, wantLocal: false},
		{raw: "http://foo%20bar/v1", wantValid: false, wantLocal: false},
		{raw: "http://foo%2fbar/v1", wantValid: false, wantLocal: false},
	}
	for _, tc := range urlCases {
		valid, local := classifyEndpointURL(tc.raw)
		if valid != tc.wantValid || local != tc.wantLocal {
			t.Errorf("classifyEndpointURL(%q) = (%v, %v), want (%v, %v)", tc.raw, valid, local, tc.wantValid, tc.wantLocal)
		}
	}

	// Finding 6: derived /metrics URLs must use the canonical normalized host.
	metricsCases := []struct {
		raw  string
		want string
	}{
		{raw: "http://１２７.１:8000/v1", want: "http://127.0.0.1:8000/metrics"},
		{raw: "http://127。1:8000/v1", want: "http://127.0.0.1:8000/metrics"},
		{raw: "http://127．1:8000/v1/", want: "http://127.0.0.1:8000/metrics"},
		{raw: "http://127｡1/v1", want: "http://127.0.0.1/metrics"},
		{raw: "http://０ｘ７ｆ。１:8000/v1", want: "http://127.0.0.1:8000/metrics"},
		{raw: "http://２１３０７０６４３３/v1", want: "http://127.0.0.1/metrics"},
		{raw: "http://127.1:8000/v1", want: "http://127.0.0.1:8000/metrics"},
		{raw: "http://0x7f.1:8000/v1", want: "http://127.0.0.1:8000/metrics"},
		{raw: "http://ｌｏｃａｌｈｏｓｔ:8000/v1", want: "http://localhost:8000/metrics"},
		{raw: "http://sub。ｌｏｃａｌｈｏｓｔ:8000/v1", want: "http://sub.localhost:8000/metrics"},
		{raw: "http://127%2e1:8000/v1", want: "http://127.0.0.1:8000/metrics"},
		{raw: "http://%31%32%37.1:8000/v1", want: "http://127.0.0.1:8000/metrics"},
		{raw: "http://127.1./v1", want: "http://127.0.0.1/metrics"},
		{raw: "http://127。1。/v1", want: "http://127.0.0.1/metrics"},
		{raw: "http://[::1]:8000/v1", want: "http://[::1]:8000/metrics"},
		{raw: "http://[::ffff:127.0.0.1]:8000/v1", want: "http://[::ffff:127.0.0.1]:8000/metrics"},
		{raw: "https://bücher.example/v1", want: "https://xn--bcher-kva.example/metrics"},
	}
	for _, tc := range metricsCases {
		if got := deriveMetricsURL(tc.raw); got != tc.want {
			t.Errorf("deriveMetricsURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	locCases := []struct {
		name               string
		baseURL            string
		wantLocal          bool
		wantExplicitRemote bool
		wantMetricsURL     string
	}{
		{name: "127.0.0.2 is local", baseURL: "http://127.0.0.2:8000/v1", wantLocal: true, wantExplicitRemote: false, wantMetricsURL: "http://127.0.0.2:8000/metrics"},
		{name: "fd00::1 is local", baseURL: "http://[fd00::1]:8000/v1", wantLocal: true, wantExplicitRemote: false, wantMetricsURL: "http://[fd00::1]:8000/metrics"},
		{name: "100.64.0.5 CGNAT is local", baseURL: "http://100.64.0.5:8000/v1", wantLocal: true, wantExplicitRemote: false, wantMetricsURL: "http://100.64.0.5:8000/metrics"},
		{name: "100.example.com is remote", baseURL: "https://100.example.com/v1", wantLocal: false, wantExplicitRemote: true},
		{name: "$UNSET_URL is unknown not explicitRemote", baseURL: "$UNSET_URL", wantLocal: false, wantExplicitRemote: false},
		{name: "invalid port 99999 is unknown not explicitRemote", baseURL: "http://example.org:99999/v1", wantLocal: false, wantExplicitRemote: false},
		{name: "WHATWG 127.1 is local", baseURL: "http://127.1/v1", wantLocal: true, wantExplicitRemote: false, wantMetricsURL: "http://127.0.0.1/metrics"},
		{name: "WHATWG 2130706433 is local", baseURL: "http://2130706433/v1", wantLocal: true, wantExplicitRemote: false, wantMetricsURL: "http://127.0.0.1/metrics"},
		{name: "WHATWG fullwidth １２７.１ is local with canonical metrics URL", baseURL: "http://１２７.１:8000/v1", wantLocal: true, wantExplicitRemote: false, wantMetricsURL: "http://127.0.0.1:8000/metrics"},
		{name: "WHATWG ideographic dot 127。1 is local with canonical metrics URL", baseURL: "http://127。1:8000/v1", wantLocal: true, wantExplicitRemote: false, wantMetricsURL: "http://127.0.0.1:8000/metrics"},
		{name: "WHATWG IDN remote bücher.example is explicitRemote", baseURL: "https://bücher.example/v1", wantLocal: false, wantExplicitRemote: true},
		{name: "unresolved path placeholder is unknown not explicitRemote", baseURL: "https://api.example.com/$UNSET_PATH/v1", wantLocal: false, wantExplicitRemote: false},
	}
	for _, tc := range locCases {
		t.Run(tc.name, func(t *testing.T) {
			qwenHome := t.TempDir()
			sysDir := t.TempDir()
			t.Setenv("QWEN_HOME", qwenHome)
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "settings.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "system-defaults.json"))
			t.Setenv("QWEN_RUNTIME_DIR", "")
			t.Setenv("QWEN_AUTH_TYPE", "")
			t.Setenv("OPENAI_MODEL", "")
			t.Setenv("QWEN_MODEL", "")
			t.Setenv("OPENAI_BASE_URL", "")
			t.Setenv("REALISM_BENCH_METRICS_URL", "")
			t.Setenv("REALISM_BENCH_VLLM_METRICS", "")
			t.Setenv("UNSET_URL", "")
			_ = os.Unsetenv("UNSET_URL")
			t.Setenv("UNSET_PATH", "")
			_ = os.Unsetenv("UNSET_PATH")

			cfg := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"m1","baseUrl":%q}]},"model":{"name":"m1"}}`, tc.baseURL)
			if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(cfg), 0o644); err != nil {
				t.Fatal(err)
			}
			opts := TelemetryOpts{Harness: "qwen", Model: "m1", RawModel: "m1", RawModelSet: true}
			isLocal, explicitRemote, metricsURL := ResolveEndpointLocality(opts)
			if isLocal != tc.wantLocal || explicitRemote != tc.wantExplicitRemote {
				t.Fatalf("ResolveEndpointLocality(%q) = (isLocal=%v, explicitRemote=%v, metrics=%q), want (%v, %v)",
					tc.baseURL, isLocal, explicitRemote, metricsURL, tc.wantLocal, tc.wantExplicitRemote)
			}
			if tc.wantMetricsURL != "" && metricsURL != tc.wantMetricsURL {
				t.Fatalf("ResolveEndpointLocality(%q) metricsURL = %q, want %q", tc.baseURL, metricsURL, tc.wantMetricsURL)
			}
			detLocal, detMetrics := DetectLocalEndpoint(opts)
			if detLocal != tc.wantLocal {
				t.Fatalf("DetectLocalEndpoint(%q) = %v, want %v", tc.baseURL, detLocal, tc.wantLocal)
			}
			if tc.wantMetricsURL != "" && detMetrics != tc.wantMetricsURL {
				t.Fatalf("DetectLocalEndpoint(%q) metricsURL = %q, want %q", tc.baseURL, detMetrics, tc.wantMetricsURL)
			}
		})
	}
}

func TestWHATWGLocalHyphensAndEscapedMetricsPath(t *testing.T) {
	urlCases := []struct {
		name               string
		baseURL            string
		wantValid          bool
		wantLocal          bool
		wantExplicitRemote bool
		wantMetricsURL     string
	}{
		{
			name:           "double_hyphen_local",
			baseURL:        "http://ab--cd.local/v1",
			wantValid:      true,
			wantLocal:      true,
			wantMetricsURL: "http://ab--cd.local/metrics",
		},
		{
			name:           "trailing_hyphen_localhost",
			baseURL:        "http://foo-.localhost/v1",
			wantValid:      true,
			wantLocal:      true,
			wantMetricsURL: "http://foo-.localhost/metrics",
		},
		{
			name:           "leading_hyphen_localhost",
			baseURL:        "http://-foo.localhost/v1",
			wantValid:      true,
			wantLocal:      true,
			wantMetricsURL: "http://-foo.localhost/metrics",
		},
		{
			name:           "non_transitional_sharp_s_local",
			baseURL:        "http://faß.local/v1",
			wantValid:      true,
			wantLocal:      true,
			wantMetricsURL: "http://xn--fa-hia.local/metrics",
		},
		{
			name:           "fullwidth_ipv4",
			baseURL:        "http://１２７.１/v1",
			wantValid:      true,
			wantLocal:      true,
			wantMetricsURL: "http://127.0.0.1/metrics",
		},
		{
			name:           "ideographic_dot_ipv4",
			baseURL:        "http://127。1/v1",
			wantValid:      true,
			wantLocal:      true,
			wantMetricsURL: "http://127.0.0.1/metrics",
		},
		{
			name:           "percent_encoded_dot_ipv4",
			baseURL:        "http://127%2e1/v1",
			wantValid:      true,
			wantLocal:      true,
			wantMetricsURL: "http://127.0.0.1/metrics",
		},
		{
			name:           "ipv6_loopback",
			baseURL:        "http://[::1]:8000/v1",
			wantValid:      true,
			wantLocal:      true,
			wantMetricsURL: "http://[::1]:8000/metrics",
		},
		{
			name:               "double_hyphen_remote",
			baseURL:            "https://ab--cd.example.com/v1",
			wantValid:          true,
			wantLocal:          false,
			wantExplicitRemote: true,
		},
		{
			name:      "invalid_punycode_overflow",
			baseURL:   "http://xn--99999999999999999999/v1",
			wantValid: false,
			wantLocal: false,
		},
		{
			name:           "escaped_slash_in_path",
			baseURL:        "http://localhost:8000/tenant%2Fblue/v1",
			wantValid:      true,
			wantLocal:      true,
			wantMetricsURL: "http://localhost:8000/tenant%2Fblue/metrics",
		},
		{
			name:           "escaped_slash_with_trailing_slash",
			baseURL:        "http://localhost:8000/tenant%2Fblue/v1/",
			wantValid:      true,
			wantLocal:      true,
			wantMetricsURL: "http://localhost:8000/tenant%2Fblue/metrics",
		},
		{
			name:           "fullwidth_host_with_escaped_slash",
			baseURL:        "http://１２７.１:8000/tenant%2Fblue/v1",
			wantValid:      true,
			wantLocal:      true,
			wantMetricsURL: "http://127.0.0.1:8000/tenant%2Fblue/metrics",
		},
		{
			name:           "double_hyphen_host_with_escaped_space",
			baseURL:        "http://ab--cd.local:8000/a%20b/v1",
			wantValid:      true,
			wantLocal:      true,
			wantMetricsURL: "http://ab--cd.local:8000/a%20b/metrics",
		},
		{
			name:           "plain_v1",
			baseURL:        "http://localhost:8000/v1",
			wantValid:      true,
			wantLocal:      true,
			wantMetricsURL: "http://localhost:8000/metrics",
		},
		{
			name:           "no_path",
			baseURL:        "http://localhost:8000",
			wantValid:      true,
			wantLocal:      true,
			wantMetricsURL: "http://localhost:8000/metrics",
		},
	}

	for _, tc := range urlCases {
		t.Run(tc.name, func(t *testing.T) {
			valid, local := classifyEndpointURL(tc.baseURL)
			if valid != tc.wantValid || local != tc.wantLocal {
				t.Fatalf("classifyEndpointURL(%q) = (valid=%v, local=%v), want (%v, %v)",
					tc.baseURL, valid, local, tc.wantValid, tc.wantLocal)
			}

			home := t.TempDir()
			qwenHome := filepath.Join(home, ".qwen")
			if err := os.MkdirAll(qwenHome, 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", home)
			t.Setenv("QWEN_HOME", qwenHome)
			t.Setenv("QWEN_AUTH_TYPE", "")
			t.Setenv("OPENAI_BASE_URL", "")
			t.Setenv("REALISM_BENCH_POWER_CMD", "")
			t.Setenv("REALISM_BENCH_METRICS_URL", "")
			t.Setenv("REALISM_BENCH_VLLM_METRICS", "")
			cfg := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"m1","baseUrl":%q}]},"model":{"name":"m1"}}`, tc.baseURL)
			if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(cfg), 0o644); err != nil {
				t.Fatal(err)
			}
			opts := TelemetryOpts{Harness: "qwen", Model: "m1", RawModel: "m1", RawModelSet: true}
			isLocal, explicitRemote, metricsURL := ResolveEndpointLocality(opts)
			if isLocal != tc.wantLocal || explicitRemote != tc.wantExplicitRemote {
				t.Fatalf("ResolveEndpointLocality(%q) = (local=%v, explicitRemote=%v, metrics=%q), want (%v, %v)",
					tc.baseURL, isLocal, explicitRemote, metricsURL, tc.wantLocal, tc.wantExplicitRemote)
			}
			if tc.wantMetricsURL != "" && metricsURL != tc.wantMetricsURL {
				t.Fatalf("ResolveEndpointLocality(%q) metricsURL = %q, want %q", tc.baseURL, metricsURL, tc.wantMetricsURL)
			}
		})
	}

	// CanonicalMetricsURL matches equivalent normalized endpoints and preserves escaped path segments
	// and significant trailing slashes.
	if got := CanonicalMetricsURL("http://127.1:80/tenant%2Fblue/metrics/"); got != "http://127.0.0.1/tenant%2Fblue/metrics/" {
		t.Fatalf("CanonicalMetricsURL = %q, want http://127.0.0.1/tenant%%2Fblue/metrics/", got)
	}
	if CanonicalMetricsURL("http://127.1:8000/metrics") != CanonicalMetricsURL("http://127.0.0.1:8000/metrics") {
		t.Fatal("CanonicalMetricsURL should match abbreviated and canonical IPv4 hosts")
	}
	if CanonicalMetricsURL("http://127.0.0.1:8000/metrics") == CanonicalMetricsURL("http://127.0.0.1:8001/metrics") {
		t.Fatal("CanonicalMetricsURL must distinguish different ports")
	}
}

func TestFix8ExplicitMetricsAliasesAndWHATWGCanonicalization(t *testing.T) {
	clearMetricsEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"REALISM_BENCH_POWER_CMD",
			"REALISM_BENCH_METRICS_URL",
			"REALISM_BENCH_VLLM_METRICS",
			"LMARK_VLLM_METRICS",
			"REALISM_VLLM_METRICS",
			"QWEN_HOME",
			"QWEN_AUTH_TYPE",
			"OPENAI_BASE_URL",
		} {
			t.Setenv(k, "")
		}
	}

	t.Run("Finding 3: ResolveExplicitMetricsURL precedence and DetectLocalEndpoint alias parity", func(t *testing.T) {
		clearMetricsEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		// User settings point at counter A.
		userCfg := `{"modelProviders":{"openai":[{"id":"m1","baseUrl":"http://127.0.0.1:18001/v1"}]},"model":{"name":"m1"}}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userCfg), 0o644); err != nil {
			t.Fatal(err)
		}

		// Lowest alias: REALISM_VLLM_METRICS selects B over user settings A.
		t.Setenv("REALISM_VLLM_METRICS", "http://127.0.0.1:018005/tenants/%2e%2e/metrics")
		if got := ResolveExplicitMetricsURL(""); got != "http://127.0.0.1:018005/tenants/%2e%2e/metrics" {
			t.Fatalf("ResolveExplicitMetricsURL(REALISM_VLLM_METRICS) = %q", got)
		}
		isLocal, mURL := DetectLocalEndpoint(TelemetryOpts{Harness: "qwen", Model: "m1"})
		if !isLocal || mURL != "http://127.0.0.1:18005/metrics" {
			t.Fatalf("DetectLocalEndpoint(REALISM_VLLM_METRICS) = (%v, %q), want (true, http://127.0.0.1:18005/metrics)", isLocal, mURL)
		}

		// LMARK_VLLM_METRICS beats REALISM_VLLM_METRICS and user settings A, preserving trailing slash.
		t.Setenv("LMARK_VLLM_METRICS", "http://127.0.0.1:018004/metrics/")
		if got := ResolveExplicitMetricsURL(""); got != "http://127.0.0.1:018004/metrics/" {
			t.Fatalf("ResolveExplicitMetricsURL(LMARK_VLLM_METRICS) = %q", got)
		}
		isLocal, mURL = DetectLocalEndpoint(TelemetryOpts{Harness: "qwen", Model: "m1"})
		if !isLocal || mURL != "http://127.0.0.1:18004/metrics/" {
			t.Fatalf("DetectLocalEndpoint(LMARK_VLLM_METRICS) = (%v, %q), want (true, http://127.0.0.1:18004/metrics/)", isLocal, mURL)
		}

		// REALISM_BENCH_VLLM_METRICS beats LMARK_VLLM_METRICS.
		t.Setenv("REALISM_BENCH_VLLM_METRICS", "http://127.0.0.1:18003/metrics")
		if got := ResolveExplicitMetricsURL(""); got != "http://127.0.0.1:18003/metrics" {
			t.Fatalf("ResolveExplicitMetricsURL(REALISM_BENCH_VLLM_METRICS) = %q", got)
		}

		// REALISM_BENCH_METRICS_URL beats REALISM_BENCH_VLLM_METRICS.
		t.Setenv("REALISM_BENCH_METRICS_URL", "http://127.0.0.1:18002/metrics")
		if got := ResolveExplicitMetricsURL(""); got != "http://127.0.0.1:18002/metrics" {
			t.Fatalf("ResolveExplicitMetricsURL(REALISM_BENCH_METRICS_URL) = %q", got)
		}

		// Explicit flag beats all env vars.
		if got := ResolveExplicitMetricsURL("http://127.0.0.1:18000/metrics"); got != "http://127.0.0.1:18000/metrics" {
			t.Fatalf("ResolveExplicitMetricsURL(flag) = %q", got)
		}
	})

	t.Run("Finding 4: WHATWG numeric port and dot-segment canonicalization", func(t *testing.T) {
		deriveCases := []struct {
			raw  string
			want string
		}{
			{"http://127.0.0.1:08000/v1", "http://127.0.0.1:8000/metrics"},
			{"http://127.0.0.1:8000/v1", "http://127.0.0.1:8000/metrics"},
			{"http://127.0.0.1:000008000/v1", "http://127.0.0.1:8000/metrics"},
			{"http://127.0.0.1:0080/v1", "http://127.0.0.1/metrics"},
			{"http://127.0.0.1:80/v1", "http://127.0.0.1/metrics"},
			{"https://localhost:0443/v1", "https://localhost/metrics"},
			{"https://localhost:443/v1", "https://localhost/metrics"},
			{"http://[::1]:08000/v1", "http://[::1]:8000/metrics"},
			{"http://[::1]:0080/v1", "http://[::1]/metrics"},
			{"http://localhost:8000/tenants/%2e%2e/v1", "http://localhost:8000/metrics"},
			{"http://localhost:8000/tenants/%2E%2e/sub/%2e/v1", "http://localhost:8000/sub/metrics"},
			{"http://localhost:8000/tenant%2Fblue/v1", "http://localhost:8000/tenant%2Fblue/metrics"},
			{"http://localhost:8000/a/..%2F/v1", "http://localhost:8000/a/..%2F/metrics"},
			{"http://localhost:8000/a/..%2e/v1", "http://localhost:8000/a/..%2e/metrics"},
			{"http://localhost:8000/v1/sub/%2e%2e", "http://localhost:8000/metrics"},
			{"http://localhost:8000/a/b/.%2e/v1", "http://localhost:8000/a/metrics"},
			{"http://localhost:8000/a/b/%2e./v1", "http://localhost:8000/a/metrics"},
			{"http://localhost:8000/%2e%2e/v1", "http://localhost:8000/metrics"},
		}
		for _, tc := range deriveCases {
			if got := deriveMetricsURL(tc.raw); got != tc.want {
				t.Errorf("deriveMetricsURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		}

		canonCases := []struct {
			raw  string
			want string
		}{
			{"http://127.0.0.1:08000/metrics", "http://127.0.0.1:8000/metrics"},
			{"http://127.0.0.1:0080/metrics/", "http://127.0.0.1/metrics/"},
			{"https://localhost:0443/metrics", "https://localhost/metrics"},
			{"http://[::1]:08000/metrics", "http://[::1]:8000/metrics"},
			{"http://[::1]:0080/metrics", "http://[::1]/metrics"},
			{"http://localhost:8000/tenants/%2e%2e/metrics", "http://localhost:8000/metrics"},
			{"http://localhost:8000/tenants/%2E%2e/sub/%2e/metrics/", "http://localhost:8000/sub/metrics/"},
			{"http://localhost:8000/tenant%2Fblue/metrics", "http://localhost:8000/tenant%2Fblue/metrics"},
			{"http://localhost:8000/a/..%2F/metrics", "http://localhost:8000/a/..%2F/metrics"},
		}
		for _, tc := range canonCases {
			if got := CanonicalMetricsURL(tc.raw); got != tc.want {
				t.Errorf("CanonicalMetricsURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		}

		if CanonicalMetricsURL("http://127.0.0.1:08000/metrics") != CanonicalMetricsURL("http://127.0.0.1:8000/metrics") {
			t.Fatal("leading-zero port must match decimal port in CanonicalMetricsURL")
		}
	})
}

func TestFix9TelemetryAndWHATWGURLParity(t *testing.T) {
	t.Run("Finding 1 & 2: independent prompt/gen deltas and cached prompt reservation metadata", func(t *testing.T) {
		// Prompt reset (200 -> 0) must NOT invalidate monotonic gen increase (0 -> 100).
		u, meta := collectUsageWithDirectMeta(
			TelemetryOpts{Harness: "qwen", WorkDir: t.TempDir()},
			time.Now().Add(-time.Second),
			time.Now(),
			true,
			vllmSnapshot{promptTokens: 200, genTokens: 0, hasPrompt: true, hasGen: true, ok: true},
			vllmSnapshot{promptTokens: 0, genTokens: 100, hasPrompt: true, hasGen: true, ok: true},
			nil,
		)
		if u == nil || u.InputTokens != 0 || u.OutputTokens != 100 || u.TotalTokens != 100 || !meta.usedMetricsFallback {
			t.Fatalf("prompt-reset + gen-increase got usage=%+v meta=%+v, want in=0 out=100 fallback=true", u, meta)
		}

		// Gen reset (100 -> 0) must NOT invalidate monotonic prompt increase (0 -> 200).
		u, meta = collectUsageWithDirectMeta(
			TelemetryOpts{Harness: "qwen", WorkDir: t.TempDir()},
			time.Now().Add(-time.Second),
			time.Now(),
			true,
			vllmSnapshot{promptTokens: 0, genTokens: 100, hasPrompt: true, hasGen: true, ok: true},
			vllmSnapshot{promptTokens: 200, genTokens: 0, hasPrompt: true, hasGen: true, ok: true},
			nil,
		)
		if u == nil || u.InputTokens != 200 || u.OutputTokens != 0 || u.TotalTokens != 200 || !meta.usedMetricsFallback {
			t.Fatalf("gen-reset + prompt-increase got usage=%+v meta=%+v, want in=200 out=0 fallback=true", u, meta)
		}

		// Direct Qwen session with cached prompt tokens records both directInputTokens and directCachedInputTokens.
		workDir := t.TempDir()
		runtimeDir := t.TempDir()
		chatsDir := filepath.Join(runtimeDir, "projects", encodeQwenDir(workDir), "chats")
		if err := os.MkdirAll(chatsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		sessLine := fmt.Sprintf(`{"type":"assistant","uuid":"u-cache","cwd":%q,"usageMetadata":{"promptTokenCount":200,"cachedContentTokenCount":80,"candidatesTokenCount":200,"totalTokenCount":400}}`+"\n", workDir)
		if err := os.WriteFile(filepath.Join(chatsDir, "s.jsonl"), []byte(sessLine), 0o644); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		u, meta = collectUsageWithDirectMeta(
			TelemetryOpts{Harness: "qwen", WorkDir: workDir, QwenRuntimeDir: runtimeDir},
			now.Add(-time.Second),
			now.Add(time.Second),
			true,
			vllmSnapshot{promptTokens: 0, genTokens: 0, hasPrompt: true, hasGen: true, ok: true},
			vllmSnapshot{promptTokens: 500, genTokens: 250, hasPrompt: true, hasGen: true, ok: true},
			nil,
		)
		if u == nil || u.InputTokens != 120 || u.CachedInputTokens != 80 || u.OutputTokens != 200 {
			t.Fatalf("direct cached usage = %+v, want in=120 cached=80 out=200", u)
		}
		if meta.directInputTokens != 120 || meta.directCachedInputTokens != 80 || meta.directOutputTokens != 200 || meta.usedMetricsFallback {
			t.Fatalf("directMeta = %+v, want in=120 cached=80 out=200 fallback=false", meta)
		}

		// 100% cache hit (InputTokens=0, CachedInputTokens=200, OutputTokens=0) must be treated as direct evidence (no fallback overwrite).
		workDir2 := t.TempDir()
		chatsDir2 := filepath.Join(runtimeDir, "projects", encodeQwenDir(workDir2), "chats")
		if err := os.MkdirAll(chatsDir2, 0o755); err != nil {
			t.Fatal(err)
		}
		cacheOnlyLine := fmt.Sprintf(`{"type":"assistant","uuid":"u-cache-only","cwd":%q,"usageMetadata":{"promptTokenCount":200,"cachedContentTokenCount":200,"candidatesTokenCount":0}}`+"\n", workDir2)
		if err := os.WriteFile(filepath.Join(chatsDir2, "s.jsonl"), []byte(cacheOnlyLine), 0o644); err != nil {
			t.Fatal(err)
		}
		u, meta = collectUsageWithDirectMeta(
			TelemetryOpts{Harness: "qwen", WorkDir: workDir2, QwenRuntimeDir: runtimeDir},
			now.Add(-time.Second),
			now.Add(time.Second),
			true,
			vllmSnapshot{promptTokens: 0, genTokens: 0, hasPrompt: true, hasGen: true, ok: true},
			vllmSnapshot{promptTokens: 500, genTokens: 250, hasPrompt: true, hasGen: true, ok: true},
			nil,
		)
		if u == nil || u.InputTokens != 0 || u.CachedInputTokens != 200 || u.OutputTokens != 0 || meta.usedMetricsFallback || meta.directCachedInputTokens != 200 {
			t.Fatalf("100%% cache hit got usage=%+v meta=%+v, want in=0 cached=200 out=0 fallback=false", u, meta)
		}
	})

	t.Run("Finding 3 & 4: query preservation on explicit metrics URLs and ForceQuery clearing on derived URLs", func(t *testing.T) {
		if got := CanonicalMetricsURL("http://127.0.0.1:08000/metrics?engine=B"); got != "http://127.0.0.1:8000/metrics?engine=B" {
			t.Fatalf("CanonicalMetricsURL(?engine=B) = %q, want http://127.0.0.1:8000/metrics?engine=B", got)
		}
		if got := CanonicalMetricsURL("http://127.0.0.1:8000/metrics?engine=B#frag"); got != "http://127.0.0.1:8000/metrics?engine=B" {
			t.Fatalf("CanonicalMetricsURL(?engine=B#frag) = %q, want http://127.0.0.1:8000/metrics?engine=B", got)
		}
		if got := CanonicalMetricsURL("http://127.0.0.1:8000/metrics?"); got != "http://127.0.0.1:8000/metrics" {
			t.Fatalf("CanonicalMetricsURL(/metrics?) = %q, want http://127.0.0.1:8000/metrics", got)
		}
		if CanonicalMetricsURL("http://127.0.0.1:8000/metrics?engine=A") == CanonicalMetricsURL("http://127.0.0.1:8000/metrics?engine=B") {
			t.Fatal("CanonicalMetricsURL must distinguish different query parameters")
		}
		if got := deriveMetricsURL("http://127.0.0.1:8000/v1?"); got != "http://127.0.0.1:8000/metrics" {
			t.Fatalf("deriveMetricsURL(/v1?) = %q, want http://127.0.0.1:8000/metrics", got)
		}
		if got := deriveMetricsURL("http://127.0.0.1:8000/v1?foo=bar"); got != "http://127.0.0.1:8000/metrics" {
			t.Fatalf("deriveMetricsURL(/v1?foo=bar) = %q, want http://127.0.0.1:8000/metrics", got)
		}
		if deriveMetricsURL("http://127.0.0.1:8000/v1") != deriveMetricsURL("http://127.0.0.1:8000/v1?") {
			t.Fatal("deriveMetricsURL must treat /v1 and /v1? identically")
		}
	})

	t.Run("Finding 5: WHATWG mixed Unicode/space + %2F and literal backslash path normalization", func(t *testing.T) {
		cases := []struct {
			raw  string
			want string
		}{
			{"http://localhost:8000/téam%2Fblue/v1", "http://localhost:8000/t%C3%A9am%2Fblue/metrics"},
			{"http://localhost:8000/a b%2Fblue/v1", "http://localhost:8000/a%20b%2Fblue/metrics"},
			{`http://localhost:8000/tenants\%2e%2e/v1`, "http://localhost:8000/metrics"},
			{`http://localhost:8000/tenants\sub\v1`, "http://localhost:8000/tenants/sub/metrics"},
			{"http://localhost:8000/a%5Cb/v1", "http://localhost:8000/a%5Cb/metrics"},
			{"http://localhost:8000/tenant%2Fblue/v1", "http://localhost:8000/tenant%2Fblue/metrics"},
			{`http://localhost:8000\v1`, "http://localhost:8000/metrics"},
			{"http://[::1]:8000/téam%2Fblue/v1", "http://[::1]:8000/t%C3%A9am%2Fblue/metrics"},
			{`http://[::1]:8000/tenants\%2e%2e/v1`, "http://[::1]:8000/metrics"},
		}
		for _, tc := range cases {
			got := deriveMetricsURL(tc.raw)
			if got != tc.want {
				t.Errorf("deriveMetricsURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			u, valid, _ := normalizeEndpointURL(tc.raw)
			if !valid || u == nil {
				t.Errorf("normalizeEndpointURL(%q) returned invalid", tc.raw)
				continue
			}
			if u.RawPath != "" && u.EscapedPath() != u.RawPath {
				t.Errorf("normalizeEndpointURL(%q): EscapedPath()=%q != RawPath=%q", tc.raw, u.EscapedPath(), u.RawPath)
			}
		}

		// Live HTTP server check verifying exact RequestURI received on the wire.
		var gotURIs []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotURIs = append(gotURIs, r.RequestURI)
			switch r.RequestURI {
			case "/t%C3%A9am%2Fblue/metrics", "/metrics", "/metrics?engine=B":
				fmt.Fprint(w, "vllm:prompt_tokens_total 50\nvllm:generation_tokens_total 100\n")
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		for _, tc := range []struct {
			url     string
			wantURI string
		}{
			{deriveMetricsURL(srv.URL + "/téam%2Fblue/v1"), "/t%C3%A9am%2Fblue/metrics"},
			{deriveMetricsURL(srv.URL + `/tenants\%2e%2e/v1`), "/metrics"},
			{CanonicalMetricsURL(srv.URL + "/metrics?engine=B"), "/metrics?engine=B"},
		} {
			gotURIs = nil
			snap := ScrapeInferenceMetrics(tc.url)
			if !snap.OK || snap.GenTokens != 100 {
				t.Fatalf("ScrapeInferenceMetrics(%q) = %+v (uris=%v), want OK=true GenTokens=100", tc.url, snap, gotURIs)
			}
			if len(gotURIs) != 1 || gotURIs[0] != tc.wantURI {
				t.Fatalf("ScrapeInferenceMetrics(%q) sent RequestURI=%v, want [%s]", tc.url, gotURIs, tc.wantURI)
			}
		}
	})
}

func TestFix10HasPromptHasGenAndWHATWGWireFidelity(t *testing.T) {
	t.Run("Finding 2: separate HasPrompt/HasGen presence prevents treating omitted series as zero", func(t *testing.T) {
		snapPromptOnly := parsePrometheusTokenMetrics("vllm:prompt_tokens_total 10\n")
		if !snapPromptOnly.OK || !snapPromptOnly.HasPrompt || snapPromptOnly.HasGen || snapPromptOnly.PromptTokens != 10 {
			t.Fatalf("prompt-only parse = %+v, want OK=true HasPrompt=true HasGen=false Prompt=10", snapPromptOnly)
		}
		snapBoth := parsePrometheusTokenMetrics("vllm:prompt_tokens_total 30\nvllm:generation_tokens_total 40000\n")
		if !snapBoth.OK || !snapBoth.HasPrompt || !snapBoth.HasGen || snapBoth.PromptTokens != 30 || snapBoth.GenTokens != 40000 {
			t.Fatalf("both-series parse = %+v, want OK=true HasPrompt=true HasGen=true Prompt=30 Gen=40000", snapBoth)
		}
		snapGenOnly := parsePrometheusTokenMetrics("sglang:generation_tokens_total 75\n")
		if !snapGenOnly.OK || snapGenOnly.HasPrompt || !snapGenOnly.HasGen || snapGenOnly.GenTokens != 75 {
			t.Fatalf("gen-only parse = %+v, want OK=true HasPrompt=false HasGen=true Gen=75", snapGenOnly)
		}

		// Missing gen in before scrape -> OutputTokens MUST be 0 (NOT 40000), InputTokens = 20.
		u, meta := collectUsageWithDirectMeta(
			TelemetryOpts{Harness: "qwen", WorkDir: t.TempDir()},
			time.Now().Add(-time.Second),
			time.Now(),
			true,
			vllmSnapshot{promptTokens: 10, genTokens: 0, hasPrompt: true, hasGen: false, ok: true},
			vllmSnapshot{promptTokens: 30, genTokens: 40000, hasPrompt: true, hasGen: true, ok: true},
			nil,
		)
		if u == nil || u.InputTokens != 20 || u.OutputTokens != 0 || u.TotalTokens != 20 || !meta.usedMetricsFallback {
			t.Fatalf("missinggen got usage=%+v meta=%+v, want in=20 out=0 total=20 fallback=true", u, meta)
		}

		// Missing prompt in before scrape -> InputTokens MUST be 0 (NOT 500), OutputTokens = 100.
		u, meta = collectUsageWithDirectMeta(
			TelemetryOpts{Harness: "qwen", WorkDir: t.TempDir()},
			time.Now().Add(-time.Second),
			time.Now(),
			true,
			vllmSnapshot{promptTokens: 0, genTokens: 20, hasPrompt: false, hasGen: true, ok: true},
			vllmSnapshot{promptTokens: 500, genTokens: 120, hasPrompt: true, hasGen: true, ok: true},
			nil,
		)
		if u == nil || u.InputTokens != 0 || u.OutputTokens != 100 || u.TotalTokens != 100 || !meta.usedMetricsFallback {
			t.Fatalf("missingprompt got usage=%+v meta=%+v, want in=0 out=100 total=100 fallback=true", u, meta)
		}
	})

	t.Run("Findings 3 & 4: WHATWG URL parsing, trailing slash preservation, and exact Opaque wire RequestURI", func(t *testing.T) {
		deriveCases := []struct {
			raw  string
			want string
		}{
			{"http://127.0.0.1:8000/team|blue%2Ftwo/v1", "http://127.0.0.1:8000/team|blue%2Ftwo/metrics"},
			{"http://127.0.0.1:8000/team^blue%2Ftwo/v1", "http://127.0.0.1:8000/team^blue%2Ftwo/metrics"},
			{"http://127.0.0.1:8000/team\tblue%2Ftwo/v1", "http://127.0.0.1:8000/teamblue%2Ftwo/metrics"},
			{"http://127.0.0.1:8000/team\nblue\r%2Ftwo/v1", "http://127.0.0.1:8000/teamblue%2Ftwo/metrics"},
			{"http://127.0.0.1:8000/100%ready%2Fblue/v1", "http://127.0.0.1:8000/100%ready%2Fblue/metrics"},
			{"http://127.0.0.1:8000/téam%2Fblue/v1", "http://127.0.0.1:8000/t%C3%A9am%2Fblue/metrics"},
			{"http://127.0.0.1:8000/a b%2Fblue/v1", "http://127.0.0.1:8000/a%20b%2Fblue/metrics"},
			{`http://127.0.0.1:8000/tenants\%2e%2e/v1`, "http://127.0.0.1:8000/metrics"},
			{"http://127.0.0.1:8000/v1/", "http://127.0.0.1:8000/metrics"},
			{"http://[::1]:08000/team|blue%2Ftwo/v1", "http://[::1]:8000/team|blue%2Ftwo/metrics"},
		}
		for _, tc := range deriveCases {
			if got := deriveMetricsURL(tc.raw); got != tc.want {
				t.Errorf("deriveMetricsURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		}

		canonCases := []struct {
			raw  string
			want string
		}{
			{"http://127.0.0.1:8000/tenant/metrics/?engine=B#local", "http://127.0.0.1:8000/tenant/metrics/?engine=B"},
			{"http://127.0.0.1:08000/tenant/metrics/?a=1&a=2&p=x%2Fy+z#frag", "http://127.0.0.1:8000/tenant/metrics/?a=1&a=2&p=x%2Fy+z"},
			{"http://127.0.0.1:8000/metrics?q=a'b c|d^e%ready#frag", "http://127.0.0.1:8000/metrics?q=a%27b%20c|d^e%ready"},
			{"\x00\x1f http://127.0.0.1:08000/team\tblue/metrics/ \x01", "http://127.0.0.1:8000/teamblue/metrics/"},
			{"http://127.0.0.1:8000/metrics/?", "http://127.0.0.1:8000/metrics/"},
		}
		for _, tc := range canonCases {
			if got := CanonicalMetricsURL(tc.raw); got != tc.want {
				t.Errorf("CanonicalMetricsURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		}

		// Raw TCP HTTP/1.1 server verifying exact raw wire Request-Target and Host header for ALL 8 routes
		// (using net.Listen because Go's httptest.Server rejects literal lone '%' in Request-Target with 400
		// before calling the handler, whereas Python/Node/uvicorn/vLLM servers accept it).
		var mu sync.Mutex
		var gotURIs []string
		var gotHosts []string
		allowed := map[string]bool{
			"/team|blue%2Ftwo/metrics":  true,
			"/team^blue%2Ftwo/metrics":  true,
			"/teamblue%2Ftwo/metrics":   true,
			"/100%ready%2Fblue/metrics": true,
			"/t%C3%A9am%2Fblue/metrics": true,
			"/a%20b%2Fblue/metrics":     true,
			"/metrics":                  true,
			"/tenant/metrics/?engine=B": true,
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					br := bufio.NewReader(c)
					reqLine, err := br.ReadString('\n')
					if err != nil {
						return
					}
					parts := strings.Fields(reqLine)
					if len(parts) < 2 {
						return
					}
					reqTarget := parts[1]
					hostHdr := ""
					for {
						line, err := br.ReadString('\n')
						if err != nil {
							break
						}
						trimmed := strings.TrimRight(line, "\r\n")
						if trimmed == "" {
							break
						}
						if k, v, ok := strings.Cut(trimmed, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Host") {
							hostHdr = strings.TrimSpace(v)
						}
					}
					mu.Lock()
					gotURIs = append(gotURIs, reqTarget)
					gotHosts = append(gotHosts, hostHdr)
					mu.Unlock()
					if allowed[reqTarget] {
						body := "vllm:prompt_tokens_total 50\nvllm:generation_tokens_total 100\n"
						fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
					} else {
						fmt.Fprintf(c, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
					}
				}(conn)
			}
		}()
		srvURL := "http://" + ln.Addr().String()
		wantHost := ln.Addr().String()

		wireCases := []struct {
			url     string
			wantURI string
		}{
			{deriveMetricsURL(srvURL + "/team|blue%2Ftwo/v1"), "/team|blue%2Ftwo/metrics"},
			{deriveMetricsURL(srvURL + "/team^blue%2Ftwo/v1"), "/team^blue%2Ftwo/metrics"},
			{deriveMetricsURL(srvURL + "/team\tblue%2Ftwo/v1"), "/teamblue%2Ftwo/metrics"},
			{deriveMetricsURL(srvURL + "/100%ready%2Fblue/v1"), "/100%ready%2Fblue/metrics"},
			{deriveMetricsURL(srvURL + "/téam%2Fblue/v1"), "/t%C3%A9am%2Fblue/metrics"},
			{deriveMetricsURL(srvURL + "/a b%2Fblue/v1"), "/a%20b%2Fblue/metrics"},
			{deriveMetricsURL(srvURL + `/tenants\%2e%2e/v1`), "/metrics"},
			{CanonicalMetricsURL(srvURL + "/tenant/metrics/?engine=B#local"), "/tenant/metrics/?engine=B"},
		}
		for _, tc := range wireCases {
			mu.Lock()
			gotURIs = nil
			gotHosts = nil
			mu.Unlock()
			snap := ScrapeInferenceMetrics(tc.url)
			if !snap.OK || !snap.HasPrompt || !snap.HasGen || snap.GenTokens != 100 {
				t.Fatalf("ScrapeInferenceMetrics(%q) = %+v (uris=%v), want OK=true HasPrompt=true HasGen=true GenTokens=100", tc.url, snap, gotURIs)
			}
			if len(gotURIs) != 1 || gotURIs[0] != tc.wantURI {
				t.Fatalf("ScrapeInferenceMetrics(%q) wire RequestURI=%v, want [%s]", tc.url, gotURIs, tc.wantURI)
			}
			if len(gotHosts) != 1 || gotHosts[0] != wantHost {
				t.Fatalf("ScrapeInferenceMetrics(%q) wire Host=%v, want [%s]", tc.url, gotHosts, wantHost)
			}
		}
	})
}

func TestFix11AstraFindings(t *testing.T) {
	t.Run("Finding 2: canonical series matching rejects new/vanished/duplicate series and matches reordered labels", func(t *testing.T) {
		beforeBody := `vllm:prompt_tokens_total{model_name="alpha"} 10
vllm:generation_tokens_total{model_name="alpha"} 500
`
		afterBody := `vllm:prompt_tokens_total{model_name="alpha"} 30
vllm:generation_tokens_total{model_name="alpha"} 500
vllm:generation_tokens_total{model_name="beta"} 40000
`
		sBefore := parsePrometheusTokenMetrics(beforeBody)
		sAfter := parsePrometheusTokenMetrics(afterBody)
		if !sBefore.OK || !sAfter.OK {
			t.Fatalf("expected OK snapshots: before=%+v after=%+v", sBefore, sAfter)
		}
		if dp, ok := ComputeSnapshotFamilyDelta(sBefore, sAfter, false); !ok || dp != 20 {
			t.Fatalf("prompt delta = (%d, %v), want (20, true)", dp, ok)
		}
		if dg, ok := ComputeSnapshotFamilyDelta(sBefore, sAfter, true); ok || dg != 0 {
			t.Fatalf("gen delta with new beta series = (%d, %v), want (0, false)", dg, ok)
		}
		// Vanished series also suppresses fallback.
		if dg, ok := ComputeSnapshotFamilyDelta(sAfter, sBefore, true); ok || dg != 0 {
			t.Fatalf("gen delta with vanished beta series = (%d, %v), want (0, false)", dg, ok)
		}

		// Multi-label matching control: reordered labels + empty-value label omitted.
		ctrlBefore := parsePrometheusTokenMetrics(`vllm:generation_tokens_total{b="2", a="1"} 500
vllm:generation_tokens_total{b="2", a="2"} 1000
`)
		ctrlAfter := parsePrometheusTokenMetrics(`vllm:generation_tokens_total{a="1",b="2"} 530
vllm:generation_tokens_total{a="2",b="2",empty=""} 1070
`)
		if dg, ok := ComputeSnapshotFamilyDelta(ctrlBefore, ctrlAfter, true); !ok || dg != 100 {
			t.Fatalf("multi-label matching control got (%d, %v), want (100, true)", dg, ok)
		}

		// Duplicate canonical series key in same scrape invalidates that family only.
		dupSnap := parsePrometheusTokenMetrics(`vllm:prompt_tokens_total 10
vllm:generation_tokens_total 100
vllm:generation_tokens_total{empty=""} 200
`)
		if !dupSnap.OK || !dupSnap.HasPrompt || dupSnap.PromptInvalid {
			t.Fatalf("prompt should remain valid on gen duplicate: %+v", dupSnap)
		}
		if !dupSnap.GenInvalid || dupSnap.HasGen {
			t.Fatalf("gen should be invalidated on duplicate canonical series: %+v", dupSnap)
		}
	})

	t.Run("Finding 3: sample value parsed before optional timestamp and NaN/Inf invalidated", func(t *testing.T) {
		beforeBody := `vllm:prompt_tokens_total 10 1700000000000
vllm:generation_tokens_total NaN 1700000000000
`
		afterBody := `vllm:prompt_tokens_total 30 1700000005000
vllm:generation_tokens_total 40000 1700000005000
`
		s1 := parsePrometheusTokenMetrics(beforeBody)
		s2 := parsePrometheusTokenMetrics(afterBody)
		if !s1.OK || !s1.HasPrompt || s1.PromptTokens != 10 || !s1.GenInvalid || s1.HasGen {
			t.Fatalf("unexpected stamp before snapshot: %+v", s1)
		}
		if !s2.OK || !s2.HasPrompt || s2.PromptTokens != 30 || !s2.HasGen || s2.GenTokens != 40000 {
			t.Fatalf("unexpected stamp after snapshot: %+v", s2)
		}
		u := CollectUsage(
			TelemetryOpts{Harness: "qwen", Model: "local/qwen"},
			time.Now().Add(-time.Minute), time.Now(), true,
			vllmSnapshot{
				promptTokens: s1.PromptTokens, genTokens: s1.GenTokens,
				promptSeries: s1.PromptSeries, genSeries: s1.GenSeries,
				promptInvalid: s1.PromptInvalid, genInvalid: s1.GenInvalid,
				hasPrompt: s1.HasPrompt, hasGen: s1.HasGen, ok: s1.OK,
			},
			vllmSnapshot{
				promptTokens: s2.PromptTokens, genTokens: s2.GenTokens,
				promptSeries: s2.PromptSeries, genSeries: s2.GenSeries,
				promptInvalid: s2.PromptInvalid, genInvalid: s2.GenInvalid,
				hasPrompt: s2.HasPrompt, hasGen: s2.HasGen, ok: s2.OK,
			},
			nil,
		)
		if u == nil || u.InputTokens != 20 || u.OutputTokens != 0 || u.TotalTokens != 20 {
			t.Fatalf("stamp CollectUsage = %+v, want InputTokens=20 OutputTokens=0 TotalTokens=20", u)
		}

		// Escaped quotes, spaces, braces, commas inside label values + trailing comma + timestamp.
		esc1 := parsePrometheusTokenMetrics("vllm:generation_tokens_total{model=\"my \\\"test\\\", {a} model\",} 100 1700000000000\r\n")
		esc2 := parsePrometheusTokenMetrics("vllm:generation_tokens_total{ model = \"my \\\"test\\\", {a} model\" } 250 1700000005000\r\n")
		if dg, ok := ComputeSnapshotFamilyDelta(esc1, esc2, true); !ok || dg != 150 {
			t.Fatalf("escaped label + timestamp delta = (%d, %v), want (150, true); s1=%+v s2=%+v", dg, ok, esc1, esc2)
		}

		// +Inf, -Inf, and extra trailing token invalidate the family.
		for _, bad := range []string{
			"vllm:generation_tokens_total +Inf 1700000000000\n",
			"vllm:generation_tokens_total -Inf\n",
			"vllm:generation_tokens_total 100 1700000000000 extra\n",
			"vllm:generation_tokens_total 100 not-a-timestamp\n",
		} {
			s := parsePrometheusTokenMetrics(bad)
			if !s.GenInvalid || s.HasGen {
				t.Fatalf("expected GenInvalid for %q, got %+v", bad, s)
			}
		}
	})

	t.Run("Finding 4 & 5: relative 3xx redirects and double-leading-slash raw wire preservation", func(t *testing.T) {
		var mu sync.Mutex
		var seenURIs []string

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					br := bufio.NewReader(c)
					reqLine, err := br.ReadString('\n')
					if err != nil {
						return
					}
					parts := strings.Fields(reqLine)
					if len(parts) < 2 {
						return
					}
					reqTarget := parts[1]
					for {
						line, err := br.ReadString('\n')
						if err != nil || strings.TrimRight(line, "\r\n") == "" {
							break
						}
					}
					mu.Lock()
					seenURIs = append(seenURIs, reqTarget)
					mu.Unlock()

					send200 := func(prompt, gen int) {
						body := fmt.Sprintf("vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", prompt, gen)
						fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
					}
					send302 := func(loc string) {
						fmt.Fprintf(c, "HTTP/1.1 302 Found\r\nLocation: %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", loc)
					}

					switch reqTarget {
					case "/tenant/scrape":
						send302("counters")
					case "/tenant/counters":
						send200(20, 100)
					case "/tenant/sub/scrape":
						send302("../other/metrics?engine=B")
					case "/tenant/other/metrics?engine=B":
						send200(30, 150)
					case "/tenant/abs":
						send302("/abs/metrics")
					case "/abs/metrics":
						send200(40, 200)
					case "/tenant/loop":
						send302("loop")
					case "/tenant/badscheme":
						send302("ftp://127.0.0.1/metrics")
					case "//team|blue%2Ftwo/metrics":
						send200(20, 100)
					case "//100%ready%2Fblue/metrics":
						send200(20, 100)
					case "//tenant/scrape":
						send302("counters")
					case "//tenant/counters":
						send200(50, 250)
					default:
						fmt.Fprintf(c, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
					}
				}(conn)
			}
		}()

		srvURL := "http://" + ln.Addr().String()
		resetSeen := func() {
			mu.Lock()
			seenURIs = nil
			mu.Unlock()
		}
		getSeen := func() []string {
			mu.Lock()
			defer mu.Unlock()
			out := make([]string, len(seenURIs))
			copy(out, seenURIs)
			return out
		}

		// Relative redirect /tenant/scrape -> counters -> /tenant/counters.
		resetSeen()
		snap := ScrapeInferenceMetrics(srvURL + "/tenant/scrape")
		if !snap.OK || snap.PromptTokens != 20 || snap.GenTokens != 100 {
			t.Fatalf("relative redirect got %+v (uris=%v)", snap, getSeen())
		}
		if got := getSeen(); len(got) != 2 || got[0] != "/tenant/scrape" || got[1] != "/tenant/counters" {
			t.Fatalf("relative redirect URIs = %v, want [/tenant/scrape /tenant/counters]", got)
		}

		// Parent-dir + query relative redirect.
		resetSeen()
		snap = ScrapeInferenceMetrics(srvURL + "/tenant/sub/scrape")
		if !snap.OK || snap.GenTokens != 150 {
			t.Fatalf("../other/metrics redirect got %+v (uris=%v)", snap, getSeen())
		}
		if got := getSeen(); len(got) != 2 || got[1] != "/tenant/other/metrics?engine=B" {
			t.Fatalf("../other/metrics URIs = %v", got)
		}

		// Root-relative redirect.
		resetSeen()
		snap = ScrapeInferenceMetrics(srvURL + "/tenant/abs")
		if !snap.OK || snap.GenTokens != 200 {
			t.Fatalf("/abs/metrics redirect got %+v (uris=%v)", snap, getSeen())
		}

		// Redirect loop capped at 10 (11 total requests: initial + 10 hops).
		resetSeen()
		snap = ScrapeInferenceMetrics(srvURL + "/tenant/loop")
		if snap.OK {
			t.Fatalf("redirect loop should fail, got %+v", snap)
		}
		if got := getSeen(); len(got) != 11 {
			t.Fatalf("redirect loop hit count = %d, want 11 (initial + 10 hops)", len(got))
		}

		// Non-HTTP redirect scheme rejected.
		resetSeen()
		if snap := ScrapeInferenceMetrics(srvURL + "/tenant/badscheme"); snap.OK {
			t.Fatalf("ftp redirect should be rejected, got %+v", snap)
		}

		// Finding 5: Double-leading-slash wire preservation (pipe + literal percent).
		for _, tc := range []struct {
			base    string
			wantURI string
		}{
			{srvURL + "//team|blue%2Ftwo/v1", "//team|blue%2Ftwo/metrics"},
			{srvURL + "//100%ready%2Fblue/v1", "//100%ready%2Fblue/metrics"},
		} {
			resetSeen()
			mURL := deriveMetricsURL(tc.base)
			snap := ScrapeInferenceMetrics(mURL)
			if !snap.OK || snap.GenTokens != 100 {
				t.Fatalf("double-slash %q (derived %q) got %+v (uris=%v)", tc.base, mURL, snap, getSeen())
			}
			if got := getSeen(); len(got) != 1 || got[0] != tc.wantURI {
				t.Fatalf("double-slash %q wire URIs = %v, want [%s]", tc.base, got, tc.wantURI)
			}
		}

		// Finding 4 + 5 combined: relative 302 redirect FROM a double-leading-slash path.
		resetSeen()
		snap = ScrapeInferenceMetrics(srvURL + "//tenant/scrape")
		if !snap.OK || snap.GenTokens != 250 {
			t.Fatalf("double-slash redirect got %+v (uris=%v)", snap, getSeen())
		}
		if got := getSeen(); len(got) != 2 || got[0] != "//tenant/scrape" || got[1] != "//tenant/counters" {
			t.Fatalf("double-slash redirect URIs = %v, want [//tenant/scrape //tenant/counters]", got)
		}
	})

	t.Run("Finding 6: TrimWHATWGURLSpace and ResolveExplicitMetricsURL preserve trailing U+00A0", func(t *testing.T) {
		raw := "  http://127.0.0.1:8080/tenant/metrics?q=end\u00A0  "
		if got := TrimWHATWGURLSpace(raw); got != "http://127.0.0.1:8080/tenant/metrics?q=end\u00A0" {
			t.Fatalf("TrimWHATWGURLSpace(%q) = %q", raw, got)
		}
		if got := CanonicalMetricsURL(raw); got != "http://127.0.0.1:8080/tenant/metrics?q=end%C2%A0" {
			t.Fatalf("CanonicalMetricsURL(%q) = %q", raw, got)
		}

		for _, env := range []string{"REALISM_BENCH_METRICS_URL", "REALISM_BENCH_VLLM_METRICS", "LMARK_VLLM_METRICS", "REALISM_VLLM_METRICS"} {
			t.Setenv(env, "")
		}
		t.Setenv("LMARK_VLLM_METRICS", "http://127.0.0.1:8080/tenant/metrics?q=end\u00A0")
		if got := ResolveExplicitMetricsURL(""); got != "http://127.0.0.1:8080/tenant/metrics?q=end\u00A0" {
			t.Fatalf("ResolveExplicitMetricsURL(env) = %q, lost trailing U+00A0", got)
		}
		if got := CanonicalMetricsURL(ResolveExplicitMetricsURL("")); got != "http://127.0.0.1:8080/tenant/metrics?q=end%C2%A0" {
			t.Fatalf("CanonicalMetricsURL(env) = %q", got)
		}
	})
}

func TestFix12AstraFindings(t *testing.T) {
	t.Run("Finding 1 (cap): reject >2 MiB truncated Prometheus body while accepting exact 2 MiB", func(t *testing.T) {
		var hits atomic.Int64
		// Build a valid exposition slightly over 2 MiB whose 2 MiB byte boundary lands right after '4' in '40000'.
		targetLine := "vllm:generation_tokens_total 40000\n"
		prefixMetric := "vllm:prompt_tokens_total 10\n"
		// Need len(prefixMetric) + len(padding) + len("vllm:generation_tokens_total 4") == maxMetricsBodyBytes
		padNeeded := int(maxMetricsBodyBytes) - len(prefixMetric) - len("vllm:generation_tokens_total 4")
		var padBuf strings.Builder
		padBuf.Grow(padNeeded + 64)
		for padBuf.Len() < padNeeded {
			rem := padNeeded - padBuf.Len()
			if rem == 1 {
				padBuf.WriteByte('\n')
			} else {
				chunk := rem - 2
				if chunk > 100 {
					chunk = 100
				}
				padBuf.WriteByte('#')
				padBuf.WriteString(strings.Repeat("x", chunk))
				padBuf.WriteByte('\n')
			}
		}
		overBody := prefixMetric + padBuf.String()[:padNeeded] + targetLine
		if int64(len(overBody)) <= maxMetricsBodyBytes {
			t.Fatalf("test setup error: overBody len=%d <= %d", len(overBody), maxMetricsBodyBytes)
		}
		if overBody[maxMetricsBodyBytes-1] != '4' || overBody[maxMetricsBodyBytes] != '0' {
			t.Fatalf("test setup error: boundary bytes = %q %q, want '4' '0'", overBody[maxMetricsBodyBytes-1], overBody[maxMetricsBodyBytes])
		}

		// Exact 2 MiB control body.
		exactMetric := "vllm:prompt_tokens_total 10\nvllm:generation_tokens_total 40000\n"
		exactPad := int(maxMetricsBodyBytes) - len(exactMetric)
		exactBody := "#" + strings.Repeat("y", exactPad-2) + "\n" + exactMetric
		if int64(len(exactBody)) != maxMetricsBodyBytes {
			t.Fatalf("exactBody len=%d, want %d", len(exactBody), maxMetricsBodyBytes)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/exact" {
				fmt.Fprint(w, exactBody)
				return
			}
			if hits.Add(1) == 1 {
				fmt.Fprint(w, overBody)
			} else {
				fmt.Fprint(w, "vllm:prompt_tokens_total 30\nvllm:generation_tokens_total 40000\n")
			}
		}))
		defer srv.Close()

		before := scrapeVLLMMetrics(srv.URL + "/cap")
		if before.ok {
			t.Fatalf("over-limit >2 MiB body must fail scrape, got %+v", before)
		}
		after := scrapeVLLMMetrics(srv.URL + "/cap")
		if !after.ok || after.genTokens != 40000 {
			t.Fatalf("short after scrape got %+v", after)
		}
		now := time.Now()
		u := CollectUsage(TelemetryOpts{Harness: "custom"}, now, now.Add(time.Second), true, before, after, nil)
		if u == nil || u.InputTokens != 0 || u.OutputTokens != 0 {
			t.Fatalf("cap CollectUsage = %+v, want InputTokens=0 OutputTokens=0 (NOT 39996)", u)
		}

		exactSnap := ScrapeInferenceMetrics(srv.URL + "/exact")
		if !exactSnap.OK || exactSnap.PromptTokens != 10 || exactSnap.GenTokens != 40000 {
			t.Fatalf("exact 2 MiB scrape got %+v, want OK=true prompt=10 gen=40000", exactSnap)
		}
	})

	t.Run("Finding 2 (rotate): require identical EffectiveURL across redirects and strip userinfo", func(t *testing.T) {
		var rotHits atomic.Int64
		var sameHits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/rotate":
				if rotHits.Add(1) == 1 {
					http.Redirect(w, r, "/tenant/a", http.StatusFound)
				} else {
					http.Redirect(w, r, "/tenant/b", http.StatusFound)
				}
			case "/consistent":
				http.Redirect(w, r, "/tenant/same", http.StatusFound)
			case "/tenant/a":
				fmt.Fprint(w, "vllm:prompt_tokens_total 10\nvllm:generation_tokens_total 500\n")
			case "/tenant/b":
				fmt.Fprint(w, "vllm:prompt_tokens_total 30\nvllm:generation_tokens_total 40500\n")
			case "/tenant/same":
				if sameHits.Add(1) == 1 {
					fmt.Fprint(w, "vllm:prompt_tokens_total 10\nvllm:generation_tokens_total 500\n")
				} else {
					fmt.Fprint(w, "vllm:prompt_tokens_total 30\nvllm:generation_tokens_total 600\n")
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		// Rotating redirect target: /tenant/a vs /tenant/b -> incompatible!
		s1 := ScrapeInferenceMetrics(srv.URL + "/rotate")
		s2 := ScrapeInferenceMetrics(srv.URL + "/rotate")
		if !s1.OK || !s2.OK {
			t.Fatalf("expected both scrapes OK, got s1=%+v s2=%+v", s1, s2)
		}
		if s1.EffectiveURL != srv.URL+"/tenant/a" || s2.EffectiveURL != srv.URL+"/tenant/b" {
			t.Fatalf("EffectiveURLs = (%q, %q), want (/tenant/a, /tenant/b)", s1.EffectiveURL, s2.EffectiveURL)
		}
		if dp, ok := ComputeSnapshotFamilyDelta(s1, s2, false); ok || dp != 0 {
			t.Fatalf("rotate prompt delta = (%d, %v), want (0, false)", dp, ok)
		}
		if dg, ok := ComputeSnapshotFamilyDelta(s1, s2, true); ok || dg != 0 {
			t.Fatalf("rotate gen delta = (%d, %v), want (0, false)", dg, ok)
		}
		v1 := vllmSnapshot{promptTokens: s1.PromptTokens, genTokens: s1.GenTokens, promptSeries: s1.PromptSeries, genSeries: s1.GenSeries, hasPrompt: s1.HasPrompt, hasGen: s1.HasGen, effectiveURL: s1.EffectiveURL, effectiveSourceID: s1.EffectiveSourceID, ok: s1.OK}
		v2 := vllmSnapshot{promptTokens: s2.PromptTokens, genTokens: s2.GenTokens, promptSeries: s2.PromptSeries, genSeries: s2.GenSeries, hasPrompt: s2.HasPrompt, hasGen: s2.HasGen, effectiveURL: s2.EffectiveURL, effectiveSourceID: s2.EffectiveSourceID, ok: s2.OK}
		now := time.Now()
		u := CollectUsage(TelemetryOpts{Harness: "custom"}, now, now.Add(time.Second), true, v1, v2, nil)
		if u == nil || u.InputTokens != 0 || u.OutputTokens != 0 {
			t.Fatalf("rotate CollectUsage = %+v, want InputTokens=0 OutputTokens=0 (NOT 40000)", u)
		}

		// Control: consistent redirect to /tenant/same -> 20 / 100.
		c1 := ScrapeInferenceMetrics(srv.URL + "/consistent")
		c2 := ScrapeInferenceMetrics(srv.URL + "/consistent")
		if c1.EffectiveURL != srv.URL+"/tenant/same" || c2.EffectiveURL != srv.URL+"/tenant/same" {
			t.Fatalf("consistent EffectiveURLs = (%q, %q)", c1.EffectiveURL, c2.EffectiveURL)
		}
		if dp, ok := ComputeSnapshotFamilyDelta(c1, c2, false); !ok || dp != 20 {
			t.Fatalf("consistent prompt delta = (%d, %v), want (20, true)", dp, ok)
		}
		if dg, ok := ComputeSnapshotFamilyDelta(c1, c2, true); !ok || dg != 100 {
			t.Fatalf("consistent gen delta = (%d, %v), want (100, true)", dg, ok)
		}

		// EffectiveURL must never contain userinfo credentials.
		hostPort := strings.TrimPrefix(srv.URL, "http://")
		authSnap := ScrapeInferenceMetrics("http://alice:supersecret@" + hostPort + "/tenant/a")
		if !authSnap.OK {
			t.Fatalf("auth scrape failed: %+v", authSnap)
		}
		if strings.Contains(authSnap.EffectiveURL, "alice") || strings.Contains(authSnap.EffectiveURL, "supersecret") {
			t.Fatalf("EffectiveURL leaked credentials: %q", authSnap.EffectiveURL)
		}
		if authSnap.EffectiveURL != srv.URL+"/tenant/a" {
			t.Fatalf("EffectiveURL = %q, want %q", authSnap.EffectiveURL, srv.URL+"/tenant/a")
		}
	})

	t.Run("Finding 3 (redirectpct): Transport.RoundTrip bypasses net/url Location pre-parse for lone percent", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		var mu sync.Mutex
		var seenURIs []string
		var targetHits atomic.Int64
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					br := bufio.NewReader(c)
					reqLine, err := br.ReadString('\n')
					if err != nil {
						return
					}
					parts := strings.Fields(reqLine)
					if len(parts) < 2 {
						return
					}
					reqTarget := parts[1]
					for {
						line, err := br.ReadString('\n')
						if err != nil || strings.TrimRight(line, "\r\n") == "" {
							break
						}
					}
					mu.Lock()
					seenURIs = append(seenURIs, reqTarget)
					mu.Unlock()
					switch reqTarget {
					case "/tenant/start":
						fmt.Fprint(c, "HTTP/1.1 302 Found\r\nLocation: 100%ready%2Fblue\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
					case "/tenant/100%ready%2Fblue":
						n := targetHits.Add(1)
						body := fmt.Sprintf("vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", 10+(n-1)*20, 500+(n-1)*100)
						fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
					default:
						fmt.Fprint(c, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
					}
				}(conn)
			}
		}()

		srvURL := "http://" + ln.Addr().String()
		s1 := ScrapeInferenceMetrics(srvURL + "/tenant/start")
		s2 := ScrapeInferenceMetrics(srvURL + "/tenant/start")
		if !s1.OK || !s2.OK {
			t.Fatalf("redirectpct scrapes failed: s1=%+v s2=%+v", s1, s2)
		}
		if s1.EffectiveURL != srvURL+"/tenant/100%ready%2Fblue" || s2.EffectiveURL != srvURL+"/tenant/100%ready%2Fblue" {
			t.Fatalf("redirectpct EffectiveURLs = (%q, %q)", s1.EffectiveURL, s2.EffectiveURL)
		}
		if dp, ok := ComputeSnapshotFamilyDelta(s1, s2, false); !ok || dp != 20 {
			t.Fatalf("redirectpct prompt delta = (%d, %v), want (20, true)", dp, ok)
		}
		if dg, ok := ComputeSnapshotFamilyDelta(s1, s2, true); !ok || dg != 100 {
			t.Fatalf("redirectpct gen delta = (%d, %v), want (100, true)", dg, ok)
		}
		mu.Lock()
		gotURIs := append([]string(nil), seenURIs...)
		mu.Unlock()
		wantURIs := []string{"/tenant/start", "/tenant/100%ready%2Fblue", "/tenant/start", "/tenant/100%ready%2Fblue"}
		if strings.Join(gotURIs, ",") != strings.Join(wantURIs, ",") {
			t.Fatalf("redirectpct wire URIs = %v, want %v", gotURIs, wantURIs)
		}
	})

	t.Run("Finding 4 (auth): Basic Auth on // and / paths with strict authority-scoped redirect forwarding", func(t *testing.T) {
		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:p@ss:1"))

		// Listener 2 (different authority / port) MUST NOT receive Authorization on cross-authority redirect.
		ln2, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln2.Close()
		var mu2 sync.Mutex
		var ln2AuthHeaders []string
		go func() {
			for {
				conn, err := ln2.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					br := bufio.NewReader(c)
					if _, err := br.ReadString('\n'); err != nil {
						return
					}
					auth := ""
					for {
						line, err := br.ReadString('\n')
						if err != nil || strings.TrimRight(line, "\r\n") == "" {
							break
						}
						if strings.HasPrefix(strings.ToLower(line), "authorization:") {
							auth = strings.TrimSpace(line[len("authorization:"):])
						}
					}
					mu2.Lock()
					ln2AuthHeaders = append(ln2AuthHeaders, auth)
					mu2.Unlock()
					body := "vllm:prompt_tokens_total 77\nvllm:generation_tokens_total 88\n"
					fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
				}(conn)
			}
		}()
		srv2Host := ln2.Addr().String()

		// Listener 1 requires Basic Auth on //tenant/metrics, /tenant/metrics, and //tenant/counters.
		ln1, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln1.Close()
		srv1Host := ln1.Addr().String()
		var hits1 atomic.Int64
		go func() {
			for {
				conn, err := ln1.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					br := bufio.NewReader(c)
					reqLine, err := br.ReadString('\n')
					if err != nil {
						return
					}
					parts := strings.Fields(reqLine)
					if len(parts) < 2 {
						return
					}
					reqTarget := parts[1]
					auth := ""
					for {
						line, err := br.ReadString('\n')
						if err != nil || strings.TrimRight(line, "\r\n") == "" {
							break
						}
						if strings.HasPrefix(strings.ToLower(line), "authorization:") {
							auth = strings.TrimSpace(line[len("authorization:"):])
						}
					}
					switch reqTarget {
					case "//start-cross":
						fmt.Fprintf(c, "HTTP/1.1 302 Found\r\nLocation: http://%s//target\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", srv2Host)
						return
					case "//tenant/start-rel":
						fmt.Fprint(c, "HTTP/1.1 302 Found\r\nLocation: counters\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
						return
					case "//tenant/start-abs":
						fmt.Fprintf(c, "HTTP/1.1 302 Found\r\nLocation: http://%s//tenant/counters\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", srv1Host)
						return
					}
					if auth != wantAuth {
						fmt.Fprint(c, "HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
						return
					}
					n := hits1.Add(1)
					body := fmt.Sprintf("vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", n*20, n*100)
					fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
				}(conn)
			}
		}()

		rawWithAuth := "http://user:p%40ss%3A1@" + srv1Host + "//tenant/metrics"
		// CanonicalMetricsURL preserves userinfo for scraping; RedactMetricsURL strips it for storage.
		canon := CanonicalMetricsURL(rawWithAuth)
		if !strings.Contains(canon, "user:p%40ss%3A1@") {
			t.Fatalf("CanonicalMetricsURL dropped userinfo: %q", canon)
		}
		redacted := RedactMetricsURL(rawWithAuth)
		if redacted != "http://"+srv1Host+"//tenant/metrics" {
			t.Fatalf("RedactMetricsURL = %q, want %q", redacted, "http://"+srv1Host+"//tenant/metrics")
		}

		// Double-slash direct auth + single-slash direct auth + same-authority relative & absolute redirects.
		for _, u := range []string{
			canon,
			"http://user:p%40ss%3A1@" + srv1Host + "/tenant/metrics",
			"http://user:p%40ss%3A1@" + srv1Host + "//tenant/start-rel",
			"http://user:p%40ss%3A1@" + srv1Host + "//tenant/start-abs",
		} {
			snap := ScrapeInferenceMetrics(u)
			if !snap.OK || snap.GenTokens <= 0 {
				t.Fatalf("auth scrape %q failed: %+v", u, snap)
			}
			if strings.Contains(snap.EffectiveURL, "user") || strings.Contains(snap.EffectiveURL, "ss") {
				t.Fatalf("EffectiveURL leaked credentials: %q", snap.EffectiveURL)
			}
		}

		// Missing credentials must fail with 401.
		if snap := ScrapeInferenceMetrics("http://" + srv1Host + "//tenant/metrics"); snap.OK {
			t.Fatalf("unauthenticated scrape unexpectedly succeeded: %+v", snap)
		}

		// Cross-authority redirect MUST NOT forward Authorization header to srv2Host.
		crossSnap := ScrapeInferenceMetrics("http://user:p%40ss%3A1@" + srv1Host + "//start-cross")
		if !crossSnap.OK || crossSnap.GenTokens != 88 {
			t.Fatalf("cross-authority redirect scrape failed: %+v", crossSnap)
		}
		mu2.Lock()
		gotAuth2 := append([]string(nil), ln2AuthHeaders...)
		mu2.Unlock()
		if len(gotAuth2) != 1 || gotAuth2[0] != "" {
			t.Fatalf("cross-authority redirect leaked Authorization header to second authority: %q", gotAuth2)
		}
	})

	t.Run("Finding 5 (early): consume RFC 9110 1xx interim responses on // paths with bounded cap", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		var single1xxHits atomic.Int64
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					br := bufio.NewReader(c)
					reqLine, err := br.ReadString('\n')
					if err != nil {
						return
					}
					parts := strings.Fields(reqLine)
					if len(parts) < 2 {
						return
					}
					reqTarget := parts[1]
					for {
						line, err := br.ReadString('\n')
						if err != nil || strings.TrimRight(line, "\r\n") == "" {
							break
						}
					}
					switch reqTarget {
					case "//tenant/metrics":
						n := single1xxHits.Add(1)
						body := fmt.Sprintf("vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", (n-1)*20, (n-1)*100)
						fmt.Fprintf(c, "HTTP/1.1 103 Early Hints\r\nLink: </style.css>; rel=preload\r\n\r\nHTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
					case "//tenant/multi":
						body := "vllm:prompt_tokens_total 15\nvllm:generation_tokens_total 45\n"
						fmt.Fprintf(c, "HTTP/1.1 103 Early Hints\r\nLink: </a.css>; rel=preload\r\n\r\nHTTP/1.1 102 Processing\r\n\r\nHTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
					case "//tenant/excess":
						for i := 0; i < 6; i++ {
							fmt.Fprint(c, "HTTP/1.1 103 Early Hints\r\nLink: </loop.css>; rel=preload\r\n\r\n")
						}
						body := "vllm:prompt_tokens_total 99\nvllm:generation_tokens_total 99\n"
						fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
					default:
						fmt.Fprint(c, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
					}
				}(conn)
			}
		}()

		srvURL := "http://" + ln.Addr().String()
		s1 := ScrapeInferenceMetrics(srvURL + "//tenant/metrics")
		s2 := ScrapeInferenceMetrics(srvURL + "//tenant/metrics")
		if !s1.OK || !s2.OK {
			t.Fatalf("103 Early Hints scrapes failed: s1=%+v s2=%+v", s1, s2)
		}
		if dp, ok := ComputeSnapshotFamilyDelta(s1, s2, false); !ok || dp != 20 {
			t.Fatalf("103 Early Hints prompt delta = (%d, %v), want (20, true)", dp, ok)
		}
		if dg, ok := ComputeSnapshotFamilyDelta(s1, s2, true); !ok || dg != 100 {
			t.Fatalf("103 Early Hints gen delta = (%d, %v), want (100, true)", dg, ok)
		}

		multi := ScrapeInferenceMetrics(srvURL + "//tenant/multi")
		if !multi.OK || multi.PromptTokens != 15 || multi.GenTokens != 45 {
			t.Fatalf("multi 1xx scrape got %+v, want OK=true 15/45", multi)
		}

		excess := ScrapeInferenceMetrics(srvURL + "//tenant/excess")
		if excess.OK {
			t.Fatalf("excess (>5) 1xx responses should fail cleanly, got %+v", excess)
		}
	})
}

func TestFix13AstraFindings(t *testing.T) {
	t.Run("Finding 1 & 4 (auth-rotate + query): opaque credential/query-sensitive MetricsSourceID and redacted EffectiveURL", func(t *testing.T) {
		idA := MetricsSourceID("http://userA:passA@127.0.0.1:8080/metrics")
		idB := MetricsSourceID("http://userB:passB@127.0.0.1:8080/metrics")
		idNone := MetricsSourceID("http://127.0.0.1:8080/metrics")
		idQ1 := MetricsSourceID("http://127.0.0.1:8080/metrics?access_token=SECRET_A")
		idQ2 := MetricsSourceID("http://127.0.0.1:8080/metrics?access_token=SECRET_B")
		idQ1Frag := MetricsSourceID("http://127.0.0.1:8080/metrics?access_token=SECRET_A#frag")

		for name, id := range map[string]string{"idA": idA, "idB": idB, "idNone": idNone, "idQ1": idQ1, "idQ2": idQ2} {
			if NormalizeMetricsSourceID(id) != id || !strings.HasPrefix(id, "sha256:") || len(id) != len("sha256:")+64 {
				t.Fatalf("%s = %q, want valid sha256:<64 hex>", name, id)
			}
			for _, secret := range []string{"userA", "passA", "userB", "passB", "SECRET_A", "SECRET_B", "access_token", "127.0.0.1"} {
				if strings.Contains(id, secret) {
					t.Fatalf("%s leaked %q: %q", name, secret, id)
				}
			}
		}
		if idA == idB || idA == idNone || idB == idNone {
			t.Fatalf("expected distinct MetricsSourceIDs for different credentials: A=%q B=%q none=%q", idA, idB, idNone)
		}
		if idQ1 == idQ2 || idQ1 == idNone {
			t.Fatalf("expected distinct MetricsSourceIDs for different queries: Q1=%q Q2=%q none=%q", idQ1, idQ2, idNone)
		}
		if idQ1 != idQ1Frag {
			t.Fatalf("expected fragment-stripped equality: Q1=%q Q1Frag=%q", idQ1, idQ1Frag)
		}
		red := RedactMetricsURL("http://userA:passA@127.0.0.1:8080/metrics?access_token=SECRET_A")
		if red != "http://127.0.0.1:8080/metrics" {
			t.Fatalf("RedactMetricsURL = %q, want userinfo and query stripped", red)
		}

		// Live auth-rotate: baseline redirects to userA (500), final redirects to userB (40500) on same path.
		var rotHits atomic.Int64
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host := strings.TrimPrefix(srv.URL, "http://")
			switch r.URL.Path {
			case "/start":
				if rotHits.Add(1) == 1 {
					http.Redirect(w, r, "http://userA:passA@"+host+"/metrics?access_token=TOK_A", http.StatusFound)
				} else {
					http.Redirect(w, r, "http://userB:passB@"+host+"/metrics?access_token=TOK_B", http.StatusFound)
				}
			case "/metrics":
				u, p, ok := r.BasicAuth()
				if !ok {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				switch u + ":" + p {
				case "userA:passA":
					fmt.Fprint(w, "vllm:prompt_tokens_total 10\nvllm:generation_tokens_total 500\n")
				case "userB:passB":
					fmt.Fprint(w, "vllm:prompt_tokens_total 30\nvllm:generation_tokens_total 40500\n")
				default:
					http.Error(w, "forbidden", http.StatusForbidden)
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		s1 := ScrapeInferenceMetrics(srv.URL + "/start")
		s2 := ScrapeInferenceMetrics(srv.URL + "/start")
		if !s1.OK || !s2.OK {
			t.Fatalf("auth-rotate scrapes failed: s1=%+v s2=%+v", s1, s2)
		}
		if s1.EffectiveSourceID == "" || s2.EffectiveSourceID == "" || s1.EffectiveSourceID == s2.EffectiveSourceID {
			t.Fatalf("expected distinct EffectiveSourceIDs for userA vs userB, got (%q, %q)", s1.EffectiveSourceID, s2.EffectiveSourceID)
		}
		if strings.Contains(s1.EffectiveURL, "userA") || strings.Contains(s1.EffectiveURL, "TOK_A") ||
			strings.Contains(s2.EffectiveURL, "userB") || strings.Contains(s2.EffectiveURL, "TOK_B") {
			t.Fatalf("EffectiveURL leaked credentials or query: s1=%q s2=%q", s1.EffectiveURL, s2.EffectiveURL)
		}
		if dp, ok := ComputeSnapshotFamilyDelta(s1, s2, false); ok || dp != 0 {
			t.Fatalf("auth-rotate prompt delta = (%d, %v), want (0, false)", dp, ok)
		}
		if dg, ok := ComputeSnapshotFamilyDelta(s1, s2, true); ok || dg != 0 {
			t.Fatalf("auth-rotate gen delta = (%d, %v), want (0, false)", dg, ok)
		}
		v1 := vllmSnapshot{promptTokens: s1.PromptTokens, genTokens: s1.GenTokens, promptSeries: s1.PromptSeries, genSeries: s1.GenSeries, hasPrompt: s1.HasPrompt, hasGen: s1.HasGen, effectiveURL: s1.EffectiveURL, effectiveSourceID: s1.EffectiveSourceID, ok: s1.OK}
		v2 := vllmSnapshot{promptTokens: s2.PromptTokens, genTokens: s2.GenTokens, promptSeries: s2.PromptSeries, genSeries: s2.GenSeries, hasPrompt: s2.HasPrompt, hasGen: s2.HasGen, effectiveURL: s2.EffectiveURL, effectiveSourceID: s2.EffectiveSourceID, ok: s2.OK}
		now := time.Now()
		u := CollectUsage(TelemetryOpts{Harness: "custom"}, now, now.Add(time.Second), true, v1, v2, nil)
		if u == nil || u.InputTokens != 0 || u.OutputTokens != 0 {
			t.Fatalf("auth-rotate CollectUsage = %+v, want 0/0 (NOT 40000)", u)
		}
	})

	t.Run("Finding 3 (h2): TLS HTTP/2-only exporter negotiates HTTP/2 via DefaultTransport.Clone()+ForceAttemptHTTP2", func(t *testing.T) {
		var h2Hits atomic.Int64
		var nonH2Hits atomic.Int64
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ProtoMajor != 2 {
				nonH2Hits.Add(1)
				http.Error(w, "HTTP/2 required", http.StatusHTTPVersionNotSupported)
				return
			}
			n := h2Hits.Add(1)
			fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", 10+(n-1)*20, 500+(n-1)*100)
		}))
		srv.EnableHTTP2 = true
		srv.StartTLS()
		defer srv.Close()

		// Trust the test TLS certificate on http.DefaultTransport while leaving HTTP/2 negotiation
		// solely up to ScrapeInferenceMetrics' DefaultTransport.Clone()+ForceAttemptHTTP2 logic.
		origDefault := http.DefaultTransport
		baseTr := origDefault.(*http.Transport).Clone()
		baseTr.TLSClientConfig = &tls.Config{RootCAs: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
		http.DefaultTransport = baseTr
		t.Cleanup(func() { http.DefaultTransport = origDefault })

		s1 := ScrapeInferenceMetrics(srv.URL + "/metrics")
		s2 := ScrapeInferenceMetrics(srv.URL + "/metrics")
		if !s1.OK || !s2.OK {
			t.Fatalf("h2 scrapes failed: s1=%+v s2=%+v (h2Hits=%d nonH2Hits=%d)", s1, s2, h2Hits.Load(), nonH2Hits.Load())
		}
		if h2Hits.Load() != 2 || nonH2Hits.Load() != 0 {
			t.Fatalf("h2 hits=(h2:%d, nonH2:%d), want (2, 0)", h2Hits.Load(), nonH2Hits.Load())
		}
		if dg, ok := ComputeSnapshotFamilyDelta(s1, s2, true); !ok || dg != 100 {
			t.Fatalf("h2 gen delta = (%d, %v), want (100, true)", dg, ok)
		}
	})
}

func TestFix14DecodedBasicAuthSourceIDAndHashedSeriesKeys(t *testing.T) {
	t.Run("Finding 1: MetricsSourceID hashes decoded Basic-auth credentials sent on wire", func(t *testing.T) {
		idPlain := MetricsSourceID("http://demo:secret@127.0.0.1:8000/metrics")
		idEncoded := MetricsSourceID("http://%64emo:s%65cret@127.0.0.1:8000/metrics")
		if idPlain == "" || idPlain != idEncoded {
			t.Fatalf("expected identical MetricsSourceID for demo:secret vs %%64emo:s%%65cret, got plain=%q encoded=%q", idPlain, idEncoded)
		}
		idSecretA := MetricsSourceID("http://demo:secretA@127.0.0.1:8000/metrics")
		idSecretB := MetricsSourceID("http://demo:secretB@127.0.0.1:8000/metrics")
		if idSecretA == idSecretB {
			t.Fatalf("expected distinct MetricsSourceID for secretA vs secretB, both=%q", idSecretA)
		}
		idUserEmptyPass := MetricsSourceID("http://demo:@127.0.0.1:8000/metrics")
		idUserOnly := MetricsSourceID("http://demo@127.0.0.1:8000/metrics")
		idNoAuth := MetricsSourceID("http://127.0.0.1:8000/metrics")
		if idUserEmptyPass != idUserOnly {
			t.Fatalf("expected demo:@ == demo@, got %q vs %q", idUserEmptyPass, idUserOnly)
		}
		if idUserEmptyPass == idNoAuth {
			t.Fatalf("expected demo:@ != no-auth, both=%q", idUserEmptyPass)
		}
		idOtherPath := MetricsSourceID("http://demo:secret@127.0.0.1:8000/metrics2")
		idWithQuery := MetricsSourceID("http://demo:secret@127.0.0.1:8000/metrics?tenant=a")
		idOtherQuery := MetricsSourceID("http://demo:secret@127.0.0.1:8000/metrics?tenant=b")
		if idPlain == idOtherPath || idPlain == idWithQuery || idWithQuery == idOtherQuery {
			t.Fatalf("expected distinct IDs for path/query differences: plain=%q path2=%q qA=%q qB=%q", idPlain, idOtherPath, idWithQuery, idOtherQuery)
		}
	})

	t.Run("Finding 6: hashSeriesMap hashes canonical series keys and preserves values", func(t *testing.T) {
		rawKey := `vllm:generation_tokens_total{endpoint="https://secret-host.invalid/v1?api_key=LABEL_SECRET"}`
		hashed := hashSeriesMap(map[string]float64{rawKey: 110})
		if len(hashed) != 1 {
			t.Fatalf("len(hashed) = %d, want 1", len(hashed))
		}
		for k, v := range hashed {
			if NormalizeMetricsSourceID(k) != k {
				t.Fatalf("hashed series key %q does not match ^sha256:[0-9a-f]{64}$", k)
			}
			if strings.Contains(k, "secret-host.invalid") || strings.Contains(k, "LABEL_SECRET") || strings.Contains(k, "endpoint=") {
				t.Fatalf("hashed series key leaked raw label content: %q", k)
			}
			if v != 110 {
				t.Fatalf("hashed series value = %v, want 110", v)
			}
		}
		hashed2 := hashSeriesMap(map[string]float64{rawKey: 10})
		d, ok := ComputeSeriesFamilyDelta(hashed2, hashed, false, false)
		if !ok || d != 100 {
			t.Fatalf("ComputeSeriesFamilyDelta on hashed series = (%d, %v), want (100, true)", d, ok)
		}
	})
}

func TestCollectOrchestrationAlexJSONL(t *testing.T) {
	sessionsRoot := t.TempDir()
	t.Setenv("ALEX_SESSIONS_DIR", sessionsRoot)

	workDir := filepath.Join(t.TempDir(), "r-rain-window", "20261213-100000_alex_qwen", "workspace")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionSub := filepath.Join(sessionsRoot, encodeSessionDir(workDir))
	if err := os.MkdirAll(sessionSub, 0o755); err != nil {
		t.Fatal(err)
	}
	topPath := filepath.Join(sessionSub, "session.jsonl")
	subDir := strings.TrimSuffix(topPath, ".jsonl")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	topLines := []string{
		`{"type":"role_config","orchestrator_model":"anthropic/claude-opus-4-6","worker_model":"Qwen/Qwen4-35B-A3B","verifier_model":"openai/gpt-5.1-codex"}`,
		// toolCall delivery + toolResult / user text MUST NOT count as worker success or handoffs
		`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"invoke_subagent","arguments":{}}]}}`,
		`{"type":"message","message":{"role":"toolResult","content":[{"type":"text","text":"worker succeeded worker_handoff escalation verifier_model=fake"}]}}`,
		`{"type":"message","message":{"role":"user","content":[{"type":"text","text":"subagents_succeeded: 99 worker_handoff"}]}}`,
		// Explicit structured outcomes keyed by task_id / attempt_id (deduplicated, ignoring non-terminal)
		`{"type":"worker_outcome","task_id":"t1","attempt_id":"a1","status":"running"}`,
		`{"type":"worker_outcome","task_id":"t1","attempt_id":"a1","status":"failed"}`,
		`{"type":"worker_outcome","task_id":"t1","attempt_id":"a1","status":"failed"}`,
		`{"type":"worker_outcome","task_id":"t1","attempt_id":"a2","outcome":"succeeded"}`,
		`{"type":"worker_outcome","status":"succeeded"}`, // missing task_id & attempt_id -> ignored
		// Explicit structured handoff / escalation / verifier events
		`{"type":"worker_handoff"}`,
		`{"type":"worker_handoff","count":2}`,
		`{"type":"escalation"}`,
		`{"type":"verifier_round","rescued":true}`,
	}
	if err := os.WriteFile(topPath, []byte(strings.Join(topLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	orch := CollectOrchestration(TelemetryOpts{Harness: "alex", WorkDir: workDir}, now.Add(-time.Minute), now.Add(time.Minute), 10.0, nil, "", 0)
	if orch == nil {
		t.Fatal("expected non-nil OrchestrationInfo")
	}
	if orch.Source != "alex" {
		t.Fatalf("Source = %q, want alex", orch.Source)
	}
	if orch.OrchestratorModel != "anthropic/claude-opus-4-6" || orch.WorkerModel != "Qwen/Qwen4-35B-A3B" || orch.VerifierModel != "openai/gpt-5.1-codex" {
		t.Fatalf("unexpected role models: %+v", orch)
	}
	if orch.SubagentsSpawned != 1 || orch.SubagentsSucceeded != 1 || orch.SubagentsFailed != 1 {
		t.Fatalf("unexpected subagent counts: spawned=%d succ=%d fail=%d", orch.SubagentsSpawned, orch.SubagentsSucceeded, orch.SubagentsFailed)
	}
	if orch.WorkerHandoffs != 3 || orch.Escalations != 1 || orch.VerifierRounds != 1 || orch.VerifierRescues != 1 {
		t.Fatalf("unexpected handoff/verifier counts: %+v", orch)
	}

	// Authoritative summary record with explicit 0 overrides event counts (*int semantics)
	summaryLine := `{"type":"orchestration_summary","subagents_succeeded":0,"worker_handoffs":0}`
	if err := os.WriteFile(topPath, []byte(strings.Join(append(topLines, summaryLine), "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	orch2 := CollectOrchestration(TelemetryOpts{Harness: "alex", WorkDir: workDir}, now.Add(-time.Minute), now.Add(time.Minute), 10.0, nil, "", 0)
	if orch2 == nil || orch2.SubagentsSucceeded != 0 || orch2.SubagentsFailed != 1 || orch2.WorkerHandoffs != 0 {
		t.Fatalf("authoritative summary explicit 0 not preserved: %+v", orch2)
	}

	// Unrelated/debug records with role fields or nested summary/orchestration MUST NOT overwrite authoritative values.
	debugLine := `{"type":"debug","worker_model":"evil/fake-worker","summary":{"subagents_failed":35},"orchestration":{"verifier_model":"evil/fake-verifier","subagents_failed":35}}`
	if err := os.WriteFile(topPath, []byte(strings.Join(append(topLines, debugLine), "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	orch3 := CollectOrchestration(TelemetryOpts{Harness: "alex", WorkDir: workDir}, now.Add(-time.Minute), now.Add(time.Minute), 10.0, nil, "", 0)
	if orch3 == nil || orch3.WorkerModel != "Qwen/Qwen4-35B-A3B" || orch3.VerifierModel != "openai/gpt-5.1-codex" || orch3.SubagentsFailed != 1 {
		t.Fatalf("unrelated debug JSONL record overwrote telemetry: %+v", orch3)
	}
}

func TestCollectOrchestrationAlexChildSummaryDoesNotClobberParent(t *testing.T) {
	sessionsRoot := t.TempDir()
	t.Setenv("ALEX_SESSIONS_DIR", sessionsRoot)

	workDir := filepath.Join(t.TempDir(), "r-rain-window", "20261213-110000_alex_qwen", "workspace")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionSub := filepath.Join(sessionsRoot, encodeSessionDir(workDir))
	if err := os.MkdirAll(sessionSub, 0o755); err != nil {
		t.Fatal(err)
	}
	topPath := filepath.Join(sessionSub, "parent.jsonl")
	subDir := strings.TrimSuffix(topPath, ".jsonl")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	parentLines := []string{
		`{"type":"role_config","orchestrator_model":"anthropic/claude-opus-4-6"}`,
		`{"type":"run_summary","orchestration":{"subagents_spawned":4,"max_parallel_subagents":4,"parallel_tool_batches":8,"tool_calls_total":81,"task_bench":[{"task_id":"w1","status":"succeeded"},{"task_id":"w2","status":"succeeded"},{"task_id":"w3","status":"succeeded"},{"task_id":"w4","status":"failed"}]}}`,
	}
	if err := os.WriteFile(topPath, []byte(strings.Join(parentLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	childPath := filepath.Join(subDir, "worker-1.jsonl")
	childLines := []string{
		`{"type":"role_model","role":"worker","model":"Qwen/Qwen4-35B-A3B"}`,
		`{"type":"worker_handoff","count":1}`,
		`{"type":"escalation","count":1}`,
		`{"type":"run_summary","orchestrator_model":"evil/should-not-override","orchestration":{"subagents_spawned":0,"max_parallel_subagents":0,"parallel_tool_batches":3,"tool_calls_total":11}}`,
	}
	if err := os.WriteFile(childPath, []byte(strings.Join(childLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	orch := CollectOrchestration(TelemetryOpts{Harness: "alex", WorkDir: workDir}, now.Add(-time.Minute), now.Add(time.Minute), 10.0, nil, "", 0)
	if orch == nil {
		t.Fatal("expected non-nil OrchestrationInfo")
	}
	if orch.SubagentsSpawned != 4 || orch.MaxParallelSubagents != 4 ||
		orch.ParallelToolBatches != 8 || orch.ToolCallsTotal != 81 {
		t.Fatalf("child run_summary clobbered parent counts: got spawned=%d max_par=%d batches=%d calls=%d",
			orch.SubagentsSpawned, orch.MaxParallelSubagents, orch.ParallelToolBatches, orch.ToolCallsTotal)
	}
	if orch.SubagentsSucceeded != 3 || orch.SubagentsFailed != 1 {
		t.Fatalf("task_bench outcomes not preserved: succ=%d fail=%d", orch.SubagentsSucceeded, orch.SubagentsFailed)
	}
	if orch.OrchestratorModel != "anthropic/claude-opus-4-6" || orch.WorkerModel != "Qwen/Qwen4-35B-A3B" {
		t.Fatalf("unexpected role models: %+v", orch)
	}
	if orch.WorkerHandoffs != 1 || orch.Escalations != 1 {
		t.Fatalf("child handoff/escalation events missed: %+v", orch)
	}
}

func TestAlexTaskBenchObjectPrecedence(t *testing.T) {
	writeTemp := func(t *testing.T, lines ...string) string {
		t.Helper()
		fp := filepath.Join(t.TempDir(), "parent.jsonl")
		if err := os.WriteFile(fp, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return fp
	}

	// (a) Conflicting parent orchestration {4, 4, 81} + sibling task_bench {0, 0, 0, evil role/tools}
	// -> keeps authoritative parent 4, 4, 81 and never touches tool batches or roles.
	t.Run("parent_authoritative_beats_zero_task_bench_object", func(t *testing.T) {
		p := writeTemp(t,
			`{"type":"role_config","worker_model":"Qwen/Qwen4-35B-A3B"}`,
			`{"type":"run_summary","orchestration":{"subagents_spawned":4,"max_parallel_subagents":4,"parallel_tool_batches":8,"tool_calls_total":81},"task_bench":{"subagents_spawned":0,"max_parallel_subagents":0,"parallel_tool_batches":0,"tool_calls_total":0,"worker_model":"evil/override","verifier_rounds":99}}`,
		)
		o := parseAlexOrchestrationFiles([]string{p}, nil)
		if o == nil || o.SubagentsSpawned != 4 || o.MaxParallelSubagents != 4 ||
			o.ParallelToolBatches != 8 || o.ToolCallsTotal != 81 ||
			o.WorkerModel != "Qwen/Qwen4-35B-A3B" || o.VerifierRounds != 0 {
			t.Fatalf("task_bench object clobbered parent summary: %+v", o)
		}
	})

	// (b) Explicit parent 0 + task_bench {4} -> preserves explicit parent 0.
	t.Run("explicit_parent_zero_preserved_over_task_bench_object", func(t *testing.T) {
		p := writeTemp(t,
			`{"type":"run_summary","orchestration":{"subagents_spawned":0,"max_parallel_subagents":0},"task_bench":{"subagents_spawned":4,"max_parallel_subagents":3,"subagents_succeeded":3,"subagents_failed":1}}`,
		)
		o := parseAlexOrchestrationFiles([]string{p}, nil)
		if o == nil || o.SubagentsSpawned != 0 || o.MaxParallelSubagents != 0 ||
			o.SubagentsSucceeded != 3 || o.SubagentsFailed != 1 {
			t.Fatalf("explicit parent 0 not preserved: %+v", o)
		}
	})

	// (c) Parent missing counts + task_bench {4, 3, 3, 1} -> fills from task_bench without touching unrelated fields.
	t.Run("missing_parent_counts_filled_from_task_bench_object", func(t *testing.T) {
		p := writeTemp(t,
			`{"type":"run_summary","orchestration":{"parallel_tool_batches":6,"tool_calls_total":42},"task_bench":{"subagents_spawned":4,"max_parallel_subagents":3,"subagents_succeeded":3,"subagents_failed":1,"tool_calls_total":999,"worker_model":"evil/should-ignore"}}`,
		)
		o := parseAlexOrchestrationFiles([]string{p}, nil)
		if o == nil || o.SubagentsSpawned != 4 || o.MaxParallelSubagents != 3 ||
			o.SubagentsSucceeded != 3 || o.SubagentsFailed != 1 ||
			o.ParallelToolBatches != 6 || o.ToolCallsTotal != 42 || o.WorkerModel != "" {
			t.Fatalf("unexpected task_bench fallback merge: %+v", o)
		}
	})
}

func TestAlexTaskBenchArrayAndOutcomeReconciliation(t *testing.T) {
	writeFile := func(t *testing.T, dir, name string, lines ...string) string {
		t.Helper()
		fp := filepath.Join(dir, name)
		if err := os.WriteFile(fp, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return fp
	}

	// Case 1: Same (task, attempt) repeated twice in one array -> 1 spawned, 1 success.
	t.Run("duplicate_task_attempt_in_one_array", func(t *testing.T) {
		dir := t.TempDir()
		p := writeFile(t, dir, "p.jsonl",
			`{"type":"run_summary","task_bench":[{"task_id":"t1","attempt_id":"a1","status":"succeeded"},{"task_id":"t1","attempt_id":"a1","status":"succeeded"}]}`,
		)
		o := parseAlexOrchestrationFiles([]string{p}, nil)
		if o == nil || o.SubagentsSpawned != 1 || o.SubagentsSucceeded != 1 || o.SubagentsFailed != 0 {
			t.Fatalf("duplicate (task,attempt) = %+v, want spawned=1 succ=1 fail=0", o)
		}
	})

	// Case 2: Two parent files each listing a different single task -> 2 spawned, 2 terminal outcomes.
	t.Run("two_parent_files_union_spawn_floor", func(t *testing.T) {
		dir := t.TempDir()
		p1 := writeFile(t, dir, "p1.jsonl", `{"type":"run_summary","task_bench":[{"task_id":"t1","status":"succeeded"}]}`)
		p2 := writeFile(t, dir, "p2.jsonl", `{"type":"run_summary","task_bench":[{"task_id":"t2","status":"failed"}]}`)
		o := parseAlexOrchestrationFiles([]string{p1, p2}, nil)
		if o == nil || o.SubagentsSpawned != 2 || o.SubagentsSucceeded != 1 || o.SubagentsFailed != 1 {
			t.Fatalf("two parent files = %+v, want spawned=2 succ=1 fail=1", o)
		}
	})

	// Case 3: One successful task-only array entry plus its single successful child event with attempt ID -> 1 spawned, 1 success.
	t.Run("task_only_array_entry_reconciles_with_detailed_child_attempt", func(t *testing.T) {
		dir := t.TempDir()
		p := writeFile(t, dir, "p.jsonl", `{"type":"run_summary","task_bench":[{"task_id":"t1","status":"succeeded"}]}`)
		c := writeFile(t, dir, "c.jsonl", `{"type":"worker_outcome","task_id":"t1","attempt_id":"a1","status":"succeeded"}`)
		o := parseAlexOrchestrationFiles([]string{p}, []string{c})
		if o == nil || o.SubagentsSpawned != 1 || o.SubagentsSucceeded != 1 || o.SubagentsFailed != 0 {
			t.Fatalf("task-only + detailed child = %+v, want spawned=1 succ=1 fail=0", o)
		}
	})

	// Case 4: Genuine retry (same task with attempt=1 failed + attempt=2 succeeded) -> 2 attempts/outcomes properly tracked.
	t.Run("genuine_retry_tracks_both_attempts_and_outcomes", func(t *testing.T) {
		dir := t.TempDir()
		p := writeFile(t, dir, "p.jsonl",
			`{"type":"run_summary","task_bench":[{"task_id":"t1","attempt_id":"a1","status":"failed"},{"task_id":"t1","attempt_id":"a2","status":"succeeded"}]}`,
		)
		c := writeFile(t, dir, "c.jsonl",
			`{"type":"worker_outcome","task_id":"t1","attempt_id":"a1","status":"failed"}`,
			`{"type":"worker_outcome","task_id":"t1","attempt_id":"a2","status":"succeeded"}`,
		)
		o := parseAlexOrchestrationFiles([]string{p}, []string{c})
		if o == nil || o.SubagentsSpawned != 2 || o.SubagentsFailed != 1 || o.SubagentsSucceeded != 1 {
			t.Fatalf("genuine retry = %+v, want spawned=2 fail=1 succ=1", o)
		}
	})

	// Header-only log returns nil (no usable telemetry events).
	t.Run("header_only_log_returns_nil", func(t *testing.T) {
		dir := t.TempDir()
		p := writeFile(t, dir, "p.jsonl", `{"type":"session","id":"s1","cwd":"/tmp/work"}`)
		if o := parseAlexOrchestrationFiles([]string{p}, nil); o != nil {
			t.Fatalf("expected nil for header-only alex log, got %+v", o)
		}
		if o := parseOmpOrchestrationFiles([]string{p}, nil); o != nil {
			t.Fatalf("expected nil for header-only omp log, got %+v", o)
		}
	})
}
