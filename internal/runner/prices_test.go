package runner

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
		{"claude-opus-5-6", 29.20, 0, 0},
		{"claude-opus-5-5", 29.20, 0, 0},
		{"claude-opus-5", 36.75, 0, 0},
		{"claude-sonnet-5-6", 14.60, 0, 0},
		{"claude-sonnet-5-5", 14.60, 0, 0},
		{"claude-sonnet-5", 14.70, 0, 0},
		{"claude-haiku-5-5", 0.735, longHaiku, 3.675},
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
	} {
		if got, ok := findModelPrice(name); !ok || got != modelPrices[want] {
			t.Errorf("%q = %+v, %v, want the price of %s", name, got, ok, want)
		}
	}
	for _, name := range []string{
		"", "default", "gpt-6", "gpt-6.4-astra", "gpt-6.3-astra-mini", "my-gpt-6.3-astra", "gpt-5.4", "o3",
		"claude-opus-5-7", "claude-opus-4-1", "claude-haiku-4-5", "opus", "sonnet", "haiku",
		"gemini-5-neon", "gemini-4-hydrogen-tiered-high", "gemini-3.8-flash", "deepseek/deepseek-flash",
		"Qwen/Qwen4-35B-A3B", "google/gemma-4-31B-it",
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
	got := parseCodexSessionUsage(wd, "", usageStart, usageEnd)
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
	got := parseClaudeSessionUsage(wd, usageStart, usageEnd)
	wantUsage(t, got, 31_000+30_000+30_001+101_000, 100_000+140_000, 4_000)
	wantCost(t, got, 0.274+0.0047+0.0235005+0.1005)
}

// CollectUsage must not price a run at the requested model when another, unpriced one served it,
// and must not give a local run a list price.
func TestCollectUsageDoesNotGuessAPrice(t *testing.T) {
	home, wd := usageHome(t)
	collect := func(model string, local bool) *runstore.UsageInfo {
		return CollectUsage(TelemetryOpts{Harness: "claude", WorkDir: wd, Model: model}, usageStart, usageEnd, local,
			vllmSnapshot{}, vllmSnapshot{}, &runstore.EnergyInfo{ElectricityUSD: 0.002})
	}
	log := filepath.Join(home, ".claude", "projects", encodeClaudeDir(wd), "s.jsonl")

	writeLog(t, log, claudeMsg(time.Second, "m", wd, "claude-opus-9", 1000, 0, 0, 1000))
	if u := collect("claude-opus-5-6", false); u == nil || u.TotalTokens != 2000 || u.CostUSD != 0 || u.CostSource != "" {
		t.Errorf("unpriced model: %+v, want tokens without a cost", u)
	}
	writeLog(t, log, claudeMsg(time.Second, "m", wd, "claude-opus-5-6", 1000, 0, 0, 1000))
	if u := collect("claude-opus-5-6", false); u == nil || u.CostUSD != 0.024 || u.CostSource != "pricing_table" {
		t.Errorf("paid run: %+v, want $0.024 from the table", u)
	}
	if u := collect("claude-opus-5-6", true); u == nil || u.CostUSD != 0.002 || u.CostSource != "electricity" {
		t.Errorf("local run: %+v, want its electricity cost", u)
	}
}

func TestRunTotalsUseTheLowerTierWithAWarning(t *testing.T) {
	estimate := func(model string, in, cached, out int64) (usd float64, ok bool, warning string) {
		stderr := os.Stderr
		defer func() { os.Stderr = stderr }()
		f, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		os.Stderr = f
		usd, ok = EstimateCloudCostUSD(model, in, cached, out)
		raw, _ := os.ReadFile(f.Name())
		return usd, ok, string(raw)
	}
	if usd, ok, warning := estimate("gpt-6.3-astra", 100_000, 100_000, 10_000); !ok || math.Abs(usd-1.24) > 1e-9 || warning != "" {
		t.Errorf("small total = %v, %v, %q, want 1.24 without a warning", usd, ok, warning)
	}
	if usd, ok, warning := estimate("gpt-6.3-astra", 1e6, 0, 0); !ok || math.Abs(usd-8) > 1e-9 || !strings.Contains(warning, "minimum") {
		t.Errorf("large total = %v, %v, %q, want 8 and a warning", usd, ok, warning)
	}
	if usd, ok, warning := estimate("mystery-3", 1e6, 0, 0); ok || usd != 0 || !strings.Contains(warning, "mystery-3") {
		t.Errorf("unknown model = %v, %v, %q, want no price and a warning", usd, ok, warning)
	}
}
