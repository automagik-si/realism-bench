package runner

import (
	"fmt"
	"maps"
	"path/filepath"
	"strings"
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
				claudeMsg(2*time.Second, "m2", wd, " ", 5, 0, 0, 0),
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
			writeLog(t, top, `{"type":"model_change","model":"zai/glm-5.2"}`, msg("glm-5.2"), msg("glm-5.2"),
				`{"type":"model_change","model":"zai/glm-5.2-air"}`, `{"type":"message","message":{"model":" ","usage":{"input":7}}}`)
			writeLog(t, sub, msg("deepseek-v4-flash"))
			return parseOmpStyleUsageFiles([]string{top, sub})
		}, map[string]int64{"glm-5.2": 8642, "zai/glm-5.2-air": 7, "deepseek-v4-flash": 4321}},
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
			writeLog(t, filepath.Join(rt, "projects", encodeQwenDir(wd), "chats", "s.jsonl"), msg("a", "Qwen/Qwen4-35B-A3B"), msg("a", "Qwen/Qwen4-35B-A3B"), msg("b", "side-model"), msg("c", ""),
				strings.Replace(msg("d", ""), `"usageMetadata"`, `"message":{"model":"inner-model"},"usageMetadata"`, 1))
			return parseQwenSessionUsageWithRuntimeDirs(wd, []string{rt}, usageStart, usageEnd)
		}, map[string]int64{"Qwen/Qwen4-35B-A3B": 105, "side-model": 105, "inner-model": 105, "unknown": 105}},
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
			if err := got.CheckModelsServed(); err != nil {
				t.Errorf("%s, local=%v: the server would refuse this run: %v", name, local, err)
			}
		}
	}
}

// A log with impossible counts still gives a run that the server accepts.
func TestUsageOfABrokenLogCanBeSubmitted(t *testing.T) {
	const good, negative = `{"type":"message","message":{"model":"glm-5.2","usage":{"input":100}}}`, `{"type":"message","message":{"model":"glm-5.2-air","usage":{"input":-30}}}`
	for name, tc := range map[string]struct {
		lines []string
		want  map[string]int64
	}{
		"good":             {[]string{good}, map[string]int64{"glm-5.2": 100}},
		"negative request": {[]string{good, negative}, nil},
		"nothing left":     {[]string{negative}, nil},
	} {
		home, wd := usageHome(t)
		sessions := filepath.Join(home, "sessions")
		t.Setenv("ALEX_SESSIONS_DIR", sessions)
		writeLog(t, filepath.Join(sessions, encodeSessionDir(wd), "s.jsonl"), append([]string{fmt.Sprintf(`{"type":"session_meta","cwd":%q,"timestamp":%q}`, wd, at(time.Second))}, tc.lines...)...)
		got := CollectUsage(TelemetryOpts{Harness: "alex", WorkDir: wd, Model: "glm-5.2"}, usageStart, usageEnd, false, vllmSnapshot{}, vllmSnapshot{}, nil)
		if got == nil {
			if name == "good" {
				t.Error("the log was not read")
			}
			continue
		}
		if err := got.CheckModelsServed(); err != nil || !maps.Equal(got.ModelsServed, tc.want) {
			t.Errorf("%s: %+v: %v", name, got, err)
		}
	}
}
