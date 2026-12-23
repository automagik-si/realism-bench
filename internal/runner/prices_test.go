package runner

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/harness"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// Expected dollars are worked out by hand from the providers' pages, not from the table: every
// request reads and writes 1M tokens of each kind, so the cost is the sum of the page's prices.
func TestRequestCostPerModelAndTier(t *testing.T) {
	million := requestTokens{in: 1e6, cacheRead: 1e6, cacheWrite: 1e6, out: 1e6}
	const longOpenAI, longHaiku = 272_000, 100_000
	rows := []struct {
		model     string
		usd       float64 // input + cache read + cache write + output
		tierAbove int64
		tierUSD   float64
	}{
		{"claude-fable-5-2", 58.20, 0, 0},
		{"claude-fable-5-1", 72.75, 0, 0},
		{"claude-fable-5", 73.50, 0, 0},
		{"claude-opus-5-6", 29.20, 0, 0},
		{"claude-opus-5-5", 29.20, 0, 0},
		{"claude-opus-5", 36.75, 0, 0},
		{"claude-opus-4-8", 36.75, 0, 0},
		{"claude-opus-4-7", 36.75, 0, 0},
		{"claude-sonnet-5-6", 14.60, 0, 0},
		{"claude-sonnet-5-5", 14.60, 0, 0},
		{"claude-sonnet-5", 14.70, 0, 0},
		{"claude-haiku-5-5", 0.735, longHaiku, 3.675},
		{"claude-haiku-4-5", 7.35, 0, 0},
		{"claude-haiku-4-5-20251001", 7.35, 0, 0},
		{"gpt-6.3-astra", 58.40, longOpenAI, 96.80},
		{"gpt-6.2-astra", 58.40, longOpenAI, 96.80},
		{"gpt-6-astra", 73.50, longOpenAI, 122},
		{"gpt-6.2-sol", 14.60, longOpenAI, 24.20},
		{"gpt-6.1-sol", 14.60, longOpenAI, 24.20},
		{"gpt-6-sol", 14.70, longOpenAI, 24.40},
		{"gpt-6.1-terra", 7.30, longOpenAI, 12.10},
		{"gpt-6-luna", 0.735, longOpenAI, 1.22},
		{"gemini-4-carbon", 28.20, 0, 0},
		{"gemini-4-neon", 21.15, 0, 0},
		{"gemini-4-hydrogen", 10.575, 0, 0},
		{"gemini-helium", 10.575, 0, 0},
		{"alex-swarm", 0.2347, 0, 0},
	}
	tested := map[string]bool{}
	for _, r := range rows {
		tested[r.model] = true
		check := func(prompt int64, want float64) {
			t.Helper()
			got, ok := requestCostUSD(r.model, prompt, million)
			if !ok || math.Abs(got-want) > 1e-9 {
				t.Errorf("%s with a prompt of %d tokens = %v, %v, want %v", r.model, prompt, got, ok, want)
			}
		}
		if r.tierAbove == 0 {
			check(900_000, r.usd)
			continue
		}
		check(r.tierAbove, r.usd)
		check(r.tierAbove+1, r.tierUSD)
	}
	for model, p := range modelPrices {
		if !tested[model] {
			t.Errorf("%s has no expected price in this test", model)
		}
		if _, err := time.Parse(time.DateOnly, p.checked); err != nil || !strings.HasPrefix(p.source, "https://") {
			t.Errorf("%s needs a source and the date it was checked, got %q %q", model, p.source, p.checked)
		}
	}
}

func TestOneHourCacheWritesCostTwiceTheInput(t *testing.T) {
	got, ok := requestCostUSD("claude-opus-5-6", 2e6, requestTokens{cacheWrite: 1e6, cacheWrite1h: 1e6})
	if !ok || math.Abs(got-13) > 1e-9 { // 5 + 8
		t.Fatalf("cost = %v, %v, want 13", got, ok)
	}
}

func TestModelNamesMatchExactly(t *testing.T) {
	for name, want := range map[string]string{
		"openai/gpt-6.3-astra":     "gpt-6.3-astra",
		" GPT-6.3-Astra-XHigh ":    "gpt-6.3-astra",
		"google/gemini-4-neon-low": "gemini-4-neon",
		"claude-opus-5-5-high":     "claude-opus-5-5",
		"claude-opus-5-max":        "claude-opus-5",
		"gpt-6.3-astra-ultra":      "gpt-6.3-astra",
		"gpt-6.3-astra-off":        "gpt-6.3-astra",
		"gpt-6.3-astra-auto":       "gpt-6.3-astra",
		"alex-swarm":               "alex-swarm",
		"alex-swarm-high":          "alex-swarm",
	} {
		if got, ok := findModelPrice(name); !ok || got != modelPrices[want] {
			t.Errorf("%q = %+v, %v, want the price of %s", name, got, ok, want)
		}
	}
	for _, name := range []string{
		"", "default", "gpt-6", "gpt-6.4-astra", "gpt-6.3-astra-mini", "my-gpt-6.3-astra", "gpt-5.4", "o3",
		"claude-opus-5-7", "claude-opus-4-1", "claude-haiku-4-5-20990101", "opus", "sonnet", "haiku",
		"gemini-5-neon", "gemini-4-hydrogen-tiered-high", "gemini-3.8-flash", "deepseek/deepseek-flash",
		"Qwen/Qwen4-35B-A3B", "google/gemma-4-31B-it",
		"gpt-6.3-astra-fast", // Fast mode has its own prices
		"local/claude-opus-5-6", "Ollama/gpt-6.3-astra", "vllm/google/gemini-4-neon", "mlx/gpt-6-luna-high",
		"lmstudio/claude-haiku-5-5", "somehost/local/claude-opus-5-6",
		"local/alex-swarm", "somehost/local/alex-swarm", "alex", "alex-eco", "alex-fast", "alex-free",
	} {
		if p, ok := findModelPrice(name); ok {
			t.Errorf("%q has the price %+v, want none", name, p)
		}
	}
}

func TestCodexPricesEachRequestAtItsOwnTier(t *testing.T) {
	home, wd := usageHome(t)
	tokens := func(d time.Duration, in, cached, write, out, lin int) string {
		return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"cache_write_input_tokens":%d,"output_tokens":%d},"last_token_usage":{"input_tokens":%d}}}}`,
			at(d), in, cached, write, out, lin)
	}
	writeLog(t, codexLog(home, "root"), codexMeta("root", "root", "", wd, 0), codexTurn(time.Second, "gpt-6.3-astra"),
		codexTokens(2*time.Second, 0, 0, 0, 0, 0, 0),
		tokens(3*time.Second, 272_000, 200_000, 50_000, 1_000, 272_000),
		tokens(4*time.Second, 572_000, 450_000, 90_000, 3_000, 300_000))
	got := parseCodexSessionUsage(wd, "", usageStart, usageEnd, false)
	wantUsage(t, got, 122_000, 450_000, 3_000)
	// 22k fresh, 200k read, 50k written, 1k out: 0.176 + 0.08 + 0.50 + 0.04
	// 10k fresh, 250k read, 40k written, 2k out at the long tier: 0.16 + 0.20 + 0.80 + 0.12
	wantCost(t, got, 0.796+1.28)
}

func TestClaudePricesTierAndCacheLifetime(t *testing.T) {
	home, wd := usageHome(t)
	msg := func(id, model string, in, write5m, write1h, read, out int) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"cwd":%q,"message":{"id":%q,"model":%q,"usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d,"cache_creation":{"ephemeral_5m_input_tokens":%d,"ephemeral_1h_input_tokens":%d}}}}`,
			at(time.Second), wd, id, model, in, write5m+write1h, read, out, write5m, write1h)
	}
	writeLog(t, filepath.Join(home, ".claude", "projects", encodeClaudeDir(wd), "s.jsonl"),
		msg("a", "claude-opus-5-6", 1_000, 10_000, 20_000, 100_000, 2_000), // 0.004 + 0.05 + 0.16 + 0.02 + 0.04
		msg("b", "claude-haiku-5-5", 10_000, 20_000, 0, 70_000, 1_000),     // exactly 100k: 0.001 + 0.0025 + 0.0007 + 0.0005
		msg("c", "claude-haiku-5-5", 10_001, 20_000, 0, 70_000, 1_000),     // over it: 0.0050005 + 0.0125 + 0.0035 + 0.0025
		msg("d", "claude-haiku-5-5", 1_000, 0, 100_000, 0, 0))              // over it, 1h: 0.0005 + 0.10
	got := parseClaudeSessionUsage(wd, usageStart, usageEnd, false)
	wantUsage(t, got, 31_000+30_000+30_001+101_000, 100_000+140_000, 4_000)
	wantCost(t, got, 0.274+0.0047+0.0235005+0.1005)
}

// captureStderr returns what f prints as warnings.
func captureStderr(t *testing.T, f func()) string {
	t.Helper()
	stderr := os.Stderr
	defer func() { os.Stderr = stderr }()
	tmp, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer tmp.Close()
	os.Stderr = tmp
	f()
	raw, err := os.ReadFile(tmp.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func collectForTest(harness, workDir, model string, local bool, manualUSD float64) *runstore.UsageInfo {
	return CollectUsage(TelemetryOpts{Harness: harness, WorkDir: workDir, Model: model, ManualCostUSD: manualUSD}, usageStart, usageEnd, local,
		vllmSnapshot{}, vllmSnapshot{}, &runstore.EnergyInfo{ElectricityUSD: 0.002})
}

// writePricedSession writes a session of each harness with one request per model: 1000 input and
// 1000 output tokens.
func writePricedSession(t *testing.T, harness, home, wd string, models ...string) {
	t.Helper()
	var lines []string
	switch harness {
	case "claude":
		for i, m := range models {
			lines = append(lines, claudeMsg(time.Second, fmt.Sprint("m", i), wd, m, 1000, 0, 0, 1000))
		}
		writeLog(t, filepath.Join(home, ".claude", "projects", encodeClaudeDir(wd), "s.jsonl"), lines...)
	case "codex":
		lines = append(lines, codexMeta("root", "root", "", wd, 0))
		for i, m := range models {
			lines = append(lines, codexTurn(time.Second, m), codexTokens(2*time.Second, 1000*(i+1), 0, 1000*(i+1), 1000, 0, 1000))
		}
		writeLog(t, codexLog(home, "root"), lines...)
	case "agy":
		lines = append(lines, agyFirst(time.Second, "USER_EXPLICIT", "build it"))
		for _, m := range models {
			lines = append(lines, strings.Replace(agyStep(2*time.Second, wd+"/a", 1000, 0, 1000), `"model":"gemini-4-neon"`, fmt.Sprintf(`"model":%q`, m), 1))
		}
		writeLog(t, filepath.Join(home, ".gemini", "antigravity-cli", "brain", "root", ".system_generated", "logs", "transcript.jsonl"), lines...)
	}
}

func TestCollectUsageCostPerHarness(t *testing.T) {
	const paid, unknown = "gemini-4-neon", "claude-opus-9" // $0.018 per request, and none
	for _, harness := range []string{"claude", "codex", "agy"} {
		for name, tc := range map[string]struct {
			models           []string
			local            bool
			manual           float64
			usd              float64
			source, coverage string
			warns            bool
		}{
			"paid":                     {models: []string{paid}, usd: 0.018, source: "pricing_table"},
			"mixed":                    {models: []string{paid, unknown}, usd: 0.018, source: "pricing_table", coverage: "partial", warns: true},
			"mixed with a local model": {models: []string{paid, "local/" + paid}, usd: 0.018, source: "pricing_table", coverage: "partial", warns: true},
			// Never priced at the requested model instead.
			"unpriced":                   {models: []string{unknown}, warns: true},
			"local":                      {models: []string{paid, unknown}, local: true, usd: 0.002, source: "electricity"},
			"manual cost, mixed":         {models: []string{paid, unknown}, manual: 0.5, usd: 0.5, source: "manual", warns: true},
			"manual cost of a local run": {models: []string{unknown}, local: true, manual: 0.5, usd: 0.5, source: "manual"},
		} {
			t.Run(harness+"/"+name, func(t *testing.T) {
				home, wd := usageHome(t)
				writePricedSession(t, harness, home, wd, tc.models...)
				var u *runstore.UsageInfo
				warning := captureStderr(t, func() { u = collectForTest(harness, wd, paid, tc.local, tc.manual) })
				if u == nil || u.TotalTokens != int64(2000*len(tc.models)) {
					t.Fatalf("usage = %+v, want %d tokens", u, 2000*len(tc.models))
				}
				if u.CostUSD != tc.usd || u.CostSource != tc.source || u.CostCoverage != tc.coverage {
					t.Errorf("cost = %v %q %q, want %v %q %q", u.CostUSD, u.CostSource, u.CostCoverage, tc.usd, tc.source, tc.coverage)
				}
				if got := strings.Contains(warning, "no list price"); got != tc.warns {
					t.Errorf("warning = %q, want one: %v", warning, tc.warns)
				}
			})
		}
	}
}

// Harnesses compute their own total from cloud prices even when a local server answers.
func TestLocalRunIgnoresHarnessDollars(t *testing.T) {
	home, wd := usageHome(t)
	log := filepath.Join(home, ".claude", "projects", encodeClaudeDir(wd), "s.jsonl")
	total := fmt.Sprintf(`{"type":"result","timestamp":%q,"total_cost_usd":0.45}`, at(2*time.Second))
	writeLog(t, log, claudeMsg(time.Second, "m", wd, "claude-opus-5-6", 1000, 0, 0, 1000), total)
	if u := collectForTest("claude", wd, "claude-opus-5-6", true, 0); u.CostUSD != 0.002 || u.CostSource != "electricity" {
		t.Errorf("local run: %+v, want its electricity cost", u)
	}
	if u := collectForTest("claude", wd, "claude-opus-5-6", false, 0); u.CostUSD != 0.45 || u.CostSource != "harness" || u.CostCoverage != "" {
		t.Errorf("paid run: %+v, want the harness total", u)
	}
	// A second session without a total and without a price leaves the harness total incomplete.
	writeLog(t, strings.Replace(log, "s.jsonl", "s2.jsonl", 1), claudeMsg(3*time.Second, "n", wd, "claude-opus-9", 1000, 0, 0, 1000))
	if u := collectForTest("claude", wd, "claude-opus-5-6", false, 0); u.CostUSD != 0.45 || u.CostSource != "harness" || u.CostCoverage != "partial" {
		t.Errorf("harness total for one of two sessions: %+v, want it partial", u)
	}
}

func TestTotalOnlyHarness(t *testing.T) {
	for name, tc := range map[string]struct {
		in, cached, out  int64
		usd              float64
		source, coverage string
		warns            string
	}{
		"below the tier limit":             {in: 100_000, cached: 100_000, out: 10_000, usd: 1.24, source: "pricing_table"},
		"could have reached a higher tier": {in: 1e6, usd: 8, source: "pricing_table", coverage: "partial", warns: "minimum"},
		"cached only":                      {cached: 100_000, usd: 0.04, source: "pricing_table"},
		"rounds to zero":                   {cached: 1},
	} {
		t.Run(name, func(t *testing.T) {
			home, wd := usageHome(t)
			t.Setenv("ALEX_HOME", "")
			t.Setenv("ALEX_SESSIONS_DIR", "")
			dir := filepath.Join(home, ".alex", "sessions", "--"+strings.ReplaceAll(strings.TrimPrefix(wd, "/"), "/", "-"))
			writeLog(t, filepath.Join(dir, "s.jsonl"), fmt.Sprintf(`{"type":"message","message":{"usage":{"input":%d,"cacheRead":%d,"output":%d}}}`, tc.in, tc.cached, tc.out))
			var u *runstore.UsageInfo
			warning := captureStderr(t, func() { u = collectForTest("alex", wd, "openai/gpt-6.3-astra", false, 0) })
			if u == nil || u.CostUSD != tc.usd || u.CostSource != tc.source || u.CostCoverage != tc.coverage {
				t.Fatalf("usage = %+v, want %v %q %q", u, tc.usd, tc.source, tc.coverage)
			}
			if !strings.Contains(warning, tc.warns) || (tc.warns == "") != (warning == "") {
				t.Errorf("warning = %q, want %q", warning, tc.warns)
			}
		})
	}
}

func TestAlexSwarmCost(t *testing.T) {
	home, wd := usageHome(t)
	t.Setenv("ALEX_HOME", "")
	t.Setenv("ALEX_SESSIONS_DIR", "")
	dir := filepath.Join(home, ".alex", "sessions", "--"+strings.ReplaceAll(strings.TrimPrefix(wd, "/"), "/", "-"))
	msg := `{"type":"message","message":{"usage":{"input":1000000,"cacheRead":10000000,"output":1000000,"reasoningTokens":900000}}}`
	writeLog(t, filepath.Join(dir, "s.jsonl"), msg)
	writeLog(t, filepath.Join(dir, "s", "worker.jsonl"), msg)

	// Twice 0.0188 fresh + 0.019 cached + 0.1952 output; the reasoning is part of the output.
	u := collectForTest("alex", wd, "alex-swarm", false, 0)
	wantUsage(t, u, 2e6, 20e6, 2e6)
	wantCost(t, u, 0.466)
	if u.CostSource != "pricing_table" || u.CostCoverage != "" {
		t.Errorf("cost source and coverage = %q %q, want pricing_table and none", u.CostSource, u.CostCoverage)
	}
	if u := collectForTest("alex", wd, "local/alex-swarm", true, 0); u == nil || u.CostUSD != 0.002 || u.CostSource != "electricity" {
		t.Errorf("local route = %+v, want the electricity only", u)
	}
}

func TestCostThatRoundsToZeroHasNoSource(t *testing.T) {
	home, wd := usageHome(t)
	writeLog(t, filepath.Join(home, ".claude", "projects", encodeClaudeDir(wd), "s.jsonl"), claudeMsg(time.Second, "m", wd, "claude-haiku-5-5", 20, 0, 0, 0))
	if u := collectForTest("claude", wd, "", false, 0); u == nil || u.TotalTokens != 20 || u.CostUSD != 0 || u.CostSource != "" {
		t.Fatalf("usage = %+v, want tokens without a cost source", u)
	}
}

func TestClaudeDuplicateKeepsOneHourWrites(t *testing.T) {
	home, wd := usageHome(t)
	msg := func(id string, out int, breakdown string) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"cwd":%q,"message":{"id":%q,"model":"claude-opus-5-6","usage":{"input_tokens":0,"cache_creation_input_tokens":100000,"output_tokens":%d%s}}}`,
			at(time.Second), wd, id, out, breakdown)
	}
	const oneHour = `,"cache_creation":{"ephemeral_1h_input_tokens":100000}`
	writeLog(t, filepath.Join(home, ".claude", "projects", encodeClaudeDir(wd), "s.jsonl"),
		msg("a", 0, oneHour), msg("a", 0, ""), // $0.80
		msg("b", 0, oneHour), msg("b", 1000, ""), // $0.80 + $0.02
		msg("c", 0, `,"cache_creation":{"ephemeral_1h_input_tokens":-5}`)) // $0.50
	got := parseClaudeSessionUsage(wd, usageStart, usageEnd, false)
	wantUsage(t, got, 300_000, 0, 1000)
	wantCost(t, got, 0.80+0.82+0.50)
}

// Every effort a harness can put behind a model name must be stripped before the lookup.
func TestEffortNamesAreStripped(t *testing.T) {
	for _, h := range []string{"agy", "alex", "omp", "codex", "claude", "custom"} {
		for _, effort := range harness.DefaultEfforts(h) {
			if _, ok := findModelPrice("gpt-6.3-astra-" + effort); !ok {
				t.Errorf("%s effort %q hides the model's price", h, effort)
			}
		}
	}
}

func TestUnknownModelTotalWarns(t *testing.T) {
	warning := captureStderr(t, func() {
		if usd, _, ok := EstimateCloudCostUSD("mystery-3", 1e6, 0, 0); ok || usd != 0 {
			t.Errorf("unknown model = %v, %v, want no price", usd, ok)
		}
	})
	if !strings.Contains(warning, "mystery-3") {
		t.Errorf("warning = %q, want the model name", warning)
	}
}
