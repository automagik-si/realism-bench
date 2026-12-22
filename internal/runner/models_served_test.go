package runner

import (
	"fmt"
	"maps"
	"path/filepath"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// Every harness records its tokens under the exact names in its logs, subagents included, and
// tokens without a name under "unknown", never under the model that was asked for.
func TestUsageNamesTheModelsServed(t *testing.T) {
	const asked = "asked-model"
	for name, tc := range map[string]struct {
		parse func(home, wd string, local bool) *runstore.UsageInfo
		want  map[string]int64
	}{
		"codex": {func(home, wd string, local bool) *runstore.UsageInfo {
			writeLog(t, codexLog(home, "root"), codexMeta("root", "root", "", wd, 0),
				codexTokens(time.Second, 5, 0, 1, 5, 0, 1),
				codexTurn(2*time.Second, "gpt-6.2-sol"), codexTokens(3*time.Second, 105, 60, 11, 100, 60, 10),
				codexTurn(4*time.Second, "gpt-6-luna"), codexTokens(5*time.Second, 112, 60, 12, 7, 0, 1))
			writeLog(t, codexLog(home, "kid"), codexMeta("kid", "root", "root", wd, time.Second), codexTokens(3*time.Second, 40, 0, 2, 40, 0, 2))
			return parseCodexSessionUsage(wd, asked, usageStart, usageEnd, local)
		}, map[string]int64{"gpt-6.2-sol": 110, "gpt-6-luna": 8, "unknown": 42}},
		"claude": {func(home, wd string, local bool) *runstore.UsageInfo {
			session := filepath.Join(home, ".claude", "projects", encodeClaudeDir(wd), "s")
			writeLog(t, session+".jsonl",
				claudeMsg(time.Second, "m1", wd, "claude-opus-5-6[1m]", 1, 20, 300, 4000),
				claudeMsg(2*time.Second, "m2", wd, "", 5, 0, 0, 0),
				claudeMsg(3*time.Second, "m3", wd, "<synthetic>", 0, 0, 0, 0))
			writeLog(t, filepath.Join(session, "subagents", "agent-a.jsonl"), claudeMsg(4*time.Second, "a1", wd, "claude-haiku-5-5", 6, 0, 0, 1))
			return parseClaudeSessionUsage(wd, usageStart, usageEnd, local)
		}, map[string]int64{"claude-opus-5-6[1m]": 4321, "claude-haiku-5-5": 7, "unknown": 5}},
		"agy": {func(home, wd string, local bool) *runstore.UsageInfo {
			row := func(d time.Duration, model string, in int) string {
				return fmt.Sprintf(`{"source":"MODEL","created_at":%q,"model":%q,"input_tokens":%d,"cache_read_tokens":10,"output_tokens":1,"tool_calls":[{"args":{"Path":"%s/x"}}]}`, at(d), model, in, wd)
			}
			writeLog(t, filepath.Join(home, ".gemini", "antigravity-cli", "brain", "root", ".system_generated", "logs", "transcript.jsonl"),
				agyFirst(time.Second, "USER_EXPLICIT", "build it"), row(2*time.Second, "gemini-4-neon-tiered", 100), row(3*time.Second, "gemini-4-neon", 5), row(4*time.Second, "", 1))
			return parseAgySessionUsage(wd, asked, usageStart, usageEnd, local)
		}, map[string]int64{"gemini-4-neon-tiered": 111, "gemini-4-neon": 16, "unknown": 12}},
		"omp": {func(home, _ string, _ bool) *runstore.UsageInfo {
			msg := func(model string) string {
				return fmt.Sprintf(`{"type":"message","message":{"model":%q,"usage":{"input":1,"output":20,"cacheRead":300,"cacheWrite":4000,"reasoningTokens":9}}}`, model)
			}
			top, sub := filepath.Join(home, "top.jsonl"), filepath.Join(home, "sub.jsonl")
			writeLog(t, top, `{"type":"model_change","model":"zai/glm-5.2"}`, msg("glm-5.2"), msg("glm-5.2"))
			writeLog(t, sub, msg("deepseek-v4-flash"))
			return parseOmpStyleUsageFiles([]string{top, sub})
		}, map[string]int64{"glm-5.2": 8642, "deepseek-v4-flash": 4321}},
		"alex": {func(home, _ string, _ bool) *runstore.UsageInfo {
			const msg = `{"type":"message","message":{"usage":{"input":10,"output":1}}}`
			top, sub, bare := filepath.Join(home, "top.jsonl"), filepath.Join(home, "sub.jsonl"), filepath.Join(home, "bare.jsonl")
			writeLog(t, top, `{"type":"session_meta","model":"Qwen/Qwen4-35B-A3B"}`, msg, msg)
			writeLog(t, sub, `{"type":"session_meta","model":"Qwen/Qwen4-35B-A3B-FP8"}`, msg)
			writeLog(t, bare, msg)
			return parseOmpStyleUsageFiles([]string{top, sub, bare})
		}, map[string]int64{"Qwen/Qwen4-35B-A3B": 22, "Qwen/Qwen4-35B-A3B-FP8": 11, "unknown": 11}},
		"qwen": {func(home, wd string, _ bool) *runstore.UsageInfo {
			msg := func(id, model string) string {
				return fmt.Sprintf(`{"type":"assistant","uuid":%q,"timestamp":%q,"cwd":%q,"model":%q,"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":40,"candidatesTokenCount":5,"totalTokenCount":105}}`, id, at(time.Second), wd, model)
			}
			rt := filepath.Join(home, ".qwen")
			writeLog(t, filepath.Join(rt, "projects", encodeQwenDir(wd), "chats", "s.jsonl"), msg("a", "Qwen/Qwen4-35B-A3B"), msg("a", "Qwen/Qwen4-35B-A3B"), msg("b", "side-model"), msg("c", ""))
			return parseQwenSessionUsageWithRuntimeDirs(wd, []string{rt}, usageStart, usageEnd)
		}, map[string]int64{"Qwen/Qwen4-35B-A3B": 105, "side-model": 105, "unknown": 105}},
	} {
		for _, local := range []bool{false, true} {
			home, wd := usageHome(t)
			got := tc.parse(home, wd, local)
			if got == nil {
				t.Errorf("%s, local=%v: no usage", name, local)
				continue
			}
			if !maps.Equal(got.ModelsServed, tc.want) {
				t.Errorf("%s, local=%v: served %v, want %v", name, local, got.ModelsServed, tc.want)
			}
			sum := int64(0)
			for _, tokens := range got.ModelsServed {
				sum += tokens
			}
			if sum != got.TotalTokens {
				t.Errorf("%s, local=%v: tokens per model add up to %d of %d", name, local, sum, got.TotalTokens)
			}
		}
	}
}
