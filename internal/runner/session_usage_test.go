package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// Synthetic session logs that copy the structure (never the content) of real ones.

var (
	usageStart = time.Date(2026, 3, 10, 15, 0, 0, 0, time.UTC)
	usageEnd   = usageStart.Add(20 * time.Minute)
)

func at(d time.Duration) string { return usageStart.Add(d).Format(time.RFC3339Nano) }

func usageHome(t *testing.T) (home, workDir string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir()) // harnesses record resolved paths
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	workDir = filepath.Join(home, ".bench", ".staging", "scene", "20260310-120000_h_model-1.5", "workspace")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return home, workDir
}

func writeLog(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, usageEnd, usageEnd); err != nil {
		t.Fatal(err)
	}
}

func wantUsage(t *testing.T, got *runstore.UsageInfo, in, cached, out int64) {
	t.Helper()
	if got == nil {
		t.Fatalf("no usage, want in=%d cached=%d out=%d", in, cached, out)
	}
	if got.InputTokens != in || got.CachedInputTokens != cached || got.OutputTokens != out || got.TotalTokens != in+cached+out {
		t.Fatalf("usage = %+v, want in=%d cached=%d out=%d", *got, in, cached, out)
	}
	sum := int64(0)
	for _, tokens := range got.ModelsServed {
		sum += tokens
	}
	if sum != got.TotalTokens {
		t.Fatalf("tokens per model add up to %d of %d: %v", sum, got.TotalTokens, got.ModelsServed)
	}
}

func wantCost(t *testing.T, got *runstore.UsageInfo, want float64) {
	t.Helper()
	if d := got.CostUSD - want; d > 1e-5 || d < -1e-5 {
		t.Fatalf("cost = %v, want %v", got.CostUSD, want)
	}
}

// ---- Codex fixtures ----

func codexMeta(id, session, parent, cwd string, started time.Duration) string {
	link := ""
	if parent != "" {
		link = fmt.Sprintf(`"parent_thread_id":%q,"forked_from_id":%q,`, parent, parent)
	}
	return fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":%q,"session_id":%q,%s"timestamp":%q,"cwd":%q}}`, at(started), id, session, link, at(started), cwd)
}

func codexTurn(d time.Duration, model string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_started"}}`, at(d)) + "\n" +
		fmt.Sprintf(`{"timestamp":%q,"type":"turn_context","payload":{"model":%q}}`, at(d), model)
}

// codexTokens writes a token_count event: cumulative input/cached/output, then the last request's.
func codexTokens(d time.Duration, in, cached, out, lin, lcached, lout int) string {
	u := func(i, c, o int) string {
		return fmt.Sprintf(`{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d,"reasoning_output_tokens":0,"total_tokens":%d}`, i, c, o, i+o)
	}
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":%s,"last_token_usage":%s}}}`, at(d), u(in, cached, out), u(lin, lcached, lout))
}

func codexLog(home, id string) string {
	return filepath.Join(home, ".codex", "sessions", usageStart.Local().Format("2006/01/02"), "rollout-"+id+".jsonl")
}

func TestCodexUsageCountsParentAndSubagentsOnce(t *testing.T) {
	home, wd := usageHome(t)
	rootMeta := codexMeta("root", "root", "", wd, time.Second)
	writeLog(t, codexLog(home, "root"), rootMeta, codexTurn(2*time.Second, "gpt-6.2-sol"),
		codexTokens(3*time.Second, 100, 0, 10, 100, 0, 10),
		codexTokens(3*time.Second, 100, 0, 10, 100, 0, 10), // restated total
		// A record larger than bufio.Scanner's old 4 MiB limit must not end the file.
		`{"type":"response_item","payload":{"type":"function_call_output","output":"`+strings.Repeat("x", 5<<20)+`"}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"spawn_agent"}}`,
		codexTokens(60*time.Second, 300, 150, 30, 200, 150, 20),
	)
	// Forked subagent: own meta, then the parent's copied meta and history, then its own turn.
	writeLog(t, codexLog(home, "kid"), codexMeta("kid", "root", "root", wd, 10*time.Second), rootMeta,
		`{"type":"response_item","payload":{"type":"function_call","name":"spawn_agent"}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"spawn_agent"}}`,
		codexTurn(11*time.Second, "gpt-6.2-sol"),
		codexTokens(12*time.Second, 1000, 900, 5, 1000, 900, 5))
	// Nested subagent working in another directory: linked by id, not by path.
	writeLog(t, codexLog(home, "grandkid"), codexMeta("grandkid", "root", "kid", filepath.Join(home, "elsewhere"), 20*time.Second),
		codexTurn(21*time.Second, "gpt-6.2-sol"), codexTokens(22*time.Second, 10, 0, 1, 10, 0, 1))

	// Not part of the run:
	big := codexTokens(30*time.Second, 1e6, 0, 1e6, 1e6, 0, 1e6)
	writeLog(t, codexLog(home, "other"), codexMeta("other", "other", "", filepath.Dir(wd), 5*time.Second), codexTurn(6*time.Second, "gpt-6.2-sol"), `{"type":"response_item","payload":{"text":"`+wd+`"}}`, big)
	writeLog(t, codexLog(home, "otherkid"), codexMeta("otherkid", "other", "other", wd, 5*time.Second), codexTurn(6*time.Second, "gpt-6.2-sol"), big)
	writeLog(t, codexLog(home, "judge"), codexMeta("judge", "judge", "", wd, 20*time.Minute+5*time.Second), codexTurn(20*time.Minute+5*time.Second, "gpt-6.2-sol"),
		codexTokens(20*time.Minute+10*time.Second, 1e6, 0, 1e6, 1e6, 0, 1e6))

	got := parseCodexSessionUsage(wd, "gpt-6.2-sol", usageStart, usageEnd, false)
	wantUsage(t, got, 150+100+10, 150+900, 30+5+1)
	wantCost(t, got, (260*2.0+1050*0.10+36*10.0)/1e6)

	if o := parseCodexOrchestration(wd, usageStart, usageEnd); o == nil || o.SubagentsSpawned != 1 {
		t.Fatalf("orchestration = %+v, want the root's single spawn", o)
	}
}

func TestCodexRolloutLinks(t *testing.T) {
	home, wd := usageHome(t)
	elsewhere := filepath.Join(home, "elsewhere")
	log := func(id, meta string, in int) {
		writeLog(t, codexLog(home, id), meta, codexTurn(2*time.Second, "gpt-6.2-sol"), codexTokens(3*time.Second, in, 0, 0, in, 0, 0))
	}
	meta := func(ts, payload string) string {
		return fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{%s}}`, ts, payload)
	}
	log("root", codexMeta("root", "root", "", wd, 0), 1)
	log("by-source", meta(at(0), fmt.Sprintf(`"id":"by-source","cwd":%q,"source":{"subagent":{"thread_spawn":{"parent_thread_id":"root"}}}`, elsewhere)), 10)
	log("by-session", meta(at(0), fmt.Sprintf(`"id":"by-session","session_id":"root","source":"exec","cwd":%q`, elsewhere)), 100)
	log("no-id", meta(at(0), fmt.Sprintf(`"cwd":%q`, wd)), 1000)

	log("unrelated", meta(at(0), fmt.Sprintf(`"id":"unrelated","parent_thread_id":"gone","cwd":%q`, elsewhere)), 1e6)
	log("fork", meta(at(0), fmt.Sprintf(`"id":"fork","session_id":"fork","forked_from_id":"root","cwd":%q`, elsewhere)), 1e6)
	log("judge", meta(at(20*time.Minute+5*time.Second), fmt.Sprintf(`"id":"judge","cwd":%q`, wd)), 1e6)

	wantUsage(t, parseCodexSessionUsage(wd, "gpt-6.2-sol", usageStart, usageEnd, false), 1111, 0, 0)
}

func TestCodexUsageExcludesInheritedTotals(t *testing.T) {
	turn := codexTurn(2*time.Second, "gpt-6.2-sol")
	for name, log := range map[string][]string{
		// A continued reviewer session restates its predecessor's total before its first turn.
		"restated before first turn": {
			codexTokens(time.Second, 5000, 4000, 50, 500, 400, 5), turn,
			codexTokens(3*time.Second, 5100, 4060, 57, 100, 60, 7)},
		"restated single request": {
			codexTokens(time.Second, 500, 400, 5, 500, 400, 5), turn,
			codexTokens(3*time.Second, 600, 460, 12, 100, 60, 7)},
		"first own request on an inherited total": {
			turn, codexTokens(3*time.Second, 5100, 4060, 57, 100, 60, 7)},
		// Resume appends to the same rollout, so earlier turns sit before the run window.
		"resumed": {
			codexTurn(-2*time.Hour, "gpt-6.2-sol"), codexTokens(-2*time.Hour, 5000, 4000, 50, 5000, 4000, 50), turn,
			codexTokens(3*time.Second, 5100, 4060, 57, 100, 60, 7)},
		"no turn markers": {codexTokens(3*time.Second, 100, 60, 7, 100, 60, 7)},
	} {
		t.Run(name, func(t *testing.T) {
			home, wd := usageHome(t)
			writeLog(t, codexLog(home, "root"), append([]string{codexMeta("root", "root", "", wd, 0)}, log...)...)
			wantUsage(t, parseCodexSessionUsage(wd, "gpt-6.2-sol", usageStart, usageEnd, false), 40, 60, 7)
		})
	}
}

// ---- Claude Code fixtures ----

func claudeMsg(d time.Duration, id, cwd, model string, in, create, read, out int) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"cwd":%q,"message":{"id":%q,"model":%q,"usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d}}}`,
		at(d), cwd, id, model, in, create, read, out)
}

func TestClaudeUsageCountsEachResponseOnce(t *testing.T) {
	home, wd := usageHome(t)
	const haiku, opus = "claude-haiku-5-5", "claude-opus-5-5"
	proj := filepath.Join(home, ".claude", "projects", encodeClaudeDir(wd))
	if strings.ContainsAny(filepath.Base(proj), "_./") {
		t.Fatalf("project dir %q keeps characters Claude Code replaces", proj)
	}
	user := fmt.Sprintf(`{"type":"user","timestamp":%q,"cwd":%q}`, at(time.Second), wd)
	writeLog(t, filepath.Join(proj, "s1.jsonl"), `{"type":"queue-operation"}`, user,
		claudeMsg(-time.Hour, "m0", wd, haiku, 9000, 0, 0, 9000), // copied from an earlier session on resume
		claudeMsg(2*time.Second, "m1", wd, haiku, 10, 100, 0, 1), // partial usage while streaming
		claudeMsg(2*time.Second, "m1", wd, haiku, 10, 100, 0, 50),
		`{"type":"user","message":{"content":"`+strings.Repeat("x", 5<<20)+`"}}`,
		claudeMsg(9*time.Second, "m2", filepath.Join(wd, "src"), haiku, 1, 0, 200, 5), // agent changed directory
	)
	sub := filepath.Join(proj, "s1", "subagents")
	// Forked subagent: starts with a partial copy of the parent message that spawned it.
	writeLog(t, filepath.Join(sub, "agent-a.jsonl"), `{"type":"fork-context-ref"}`,
		claudeMsg(2*time.Second, "m1", wd, haiku, 10, 100, 0, 8),
		claudeMsg(4*time.Second, "a1", wd, opus, 20, 0, 0, 7))
	writeLog(t, filepath.Join(sub, "workflows", "wf", "agent-b.jsonl"), claudeMsg(5*time.Second, "b1", wd, opus, 30, 0, 0, 3))
	writeLog(t, filepath.Join(sub, "agent-a.meta.json"), claudeMsg(5*time.Second, "zz", wd, opus, 1e6, 0, 0, 1e6))
	// Forked session: repeats a message of the first one, then adds its own.
	writeLog(t, filepath.Join(proj, "s2.jsonl"), user,
		claudeMsg(2*time.Second, "m1", wd, haiku, 10, 100, 0, 50),
		claudeMsg(12*time.Second, "f1", wd, haiku, 2, 0, 0, 2))

	// Not part of the run: a directory whose encoded name collides, and a later judge.
	other := strings.Replace(wd, "model-1.5", "model-1-5", 1)
	writeLog(t, filepath.Join(proj, "s3.jsonl"), claudeMsg(5*time.Second, "x1", other, opus, 1e6, 0, 0, 1e6))
	writeLog(t, filepath.Join(proj, "s4.jsonl"), claudeMsg(20*time.Minute+5*time.Second, "j1", wd, opus, 1e6, 0, 0, 1e6),
		fmt.Sprintf(`{"type":"assistant","timestamp":%q,"cwd":%q,"message":{"id":"j2","content":[{"type":"tool_use","id":"t9","name":"Agent"}]}}`, at(21*time.Minute), wd))

	got := parseClaudeSessionUsage(wd, usageStart, usageEnd, false)
	wantUsage(t, got, 110+1+20+30+2, 200, 50+5+7+3+2)
	haikuUSD := 13*0.10 + 100*0.125 + 200*0.01 + 57*0.50
	opusUSD := 50*4.0 + 10*20.0
	wantCost(t, got, (haikuUSD+opusUSD)/1e6)

	if o := parseClaudeOrchestration(wd, usageStart, usageEnd); o != nil {
		t.Fatalf("orchestration = %+v, want none: only the judge used a tool", o)
	}
}

func TestClaudeUsageCostAndDuplicates(t *testing.T) {
	home, wd := usageHome(t)
	link := strings.Replace(wd, "model-1.5", "model_1.5", 1) // same encoded project directory
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(wd, link); err != nil {
		t.Fatal(err)
	}
	proj := filepath.Join(home, ".claude", "projects", encodeClaudeDir(link))
	const opus = "claude-opus-5-5"
	writeLog(t, filepath.Join(proj, "s1.jsonl"),
		claudeMsg(time.Second, "", wd, opus, 10, 0, 0, 1),
		fmt.Sprintf(`{"type":"result","timestamp":%q,"total_cost_usd":0.05}`, at(2*time.Second)))
	writeLog(t, filepath.Join(proj, "s2.jsonl"),
		claudeMsg(3*time.Second, "m1", wd, opus, 500, 1000, 2000, 50),
		claudeMsg(3*time.Second, "m1", wd, opus, 0, 0, 0, 50))
	got := parseClaudeSessionUsage(link, usageStart, usageEnd, false)
	wantUsage(t, got, 10+1500, 2000, 1+50)
	wantCost(t, got, 0.05+(500*4.0+1000*5.0+2000*0.20+50*20.0)/1e6)
}

func TestUsageWarnsWhenNothingIsPriced(t *testing.T) {
	home, wd := usageHome(t)
	writeLog(t, codexLog(home, "root"), codexMeta("root", "root", "", wd, 0), codexTurn(time.Second, "mystery-1"), codexTokens(2*time.Second, 10, 0, 1, 10, 0, 1))
	writeLog(t, filepath.Join(home, ".claude", "projects", encodeClaudeDir(wd), "s.jsonl"), claudeMsg(time.Second, "m", wd, "mystery-2", 1, 0, 0, 1))
	stderr := os.Stderr
	defer func() { os.Stderr = stderr }()
	f, err := os.Create(filepath.Join(home, "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	os.Stderr = f
	parseCodexSessionUsage(wd, "", usageStart, usageEnd, false)
	parseClaudeSessionUsage(wd, usageStart, usageEnd, false)
	os.Stderr = stderr
	raw, _ := os.ReadFile(f.Name())
	if !strings.Contains(string(raw), "mystery-1") || !strings.Contains(string(raw), "mystery-2") {
		t.Fatalf("unpriced models not reported: %q", raw)
	}
}

// ---- agy fixtures ----

func agyFirst(d time.Duration, source, content string) string {
	return fmt.Sprintf(`{"step_index":0,"source":%q,"type":"USER_INPUT","created_at":%q,"content":%q}`, source, at(d), content)
}

func agyStep(d time.Duration, path string, in, cached, out int) string {
	return fmt.Sprintf(`{"source":"MODEL","type":"PLANNER_RESPONSE","created_at":%q,"model":"gemini-4-neon","input_tokens":%d,"cache_read_tokens":%d,"output_tokens":%d,"tool_calls":[{"name":"read_file","args":{"Path":"\"%s\""}}]}`,
		at(d), in, cached, out, path)
}

func agyResult(d time.Duration, content string) string {
	return fmt.Sprintf(`{"source":"MODEL","type":"GENERIC","created_at":%q,"content":%q}`, at(d), content)
}

func agyCreated(id string) string {
	return "Created At: x\nCompleted At: y\nCreated the following subagent:\n{\n  \"conversationId\": \"" + id + "\",\n  \"workspaceUris\": []\n}"
}

func TestAgyUsageFollowsSubagentLinks(t *testing.T) {
	home, wd := usageHome(t)
	log := func(id string) string {
		return filepath.Join(home, ".gemini", "antigravity-cli", "brain", id, ".system_generated", "logs", "transcript.jsonl")
	}
	writeLog(t, log("root"), agyFirst(time.Second, "USER_EXPLICIT", "build it"),
		agyStep(2*time.Second, wd+"/PROMPT.md", 100, 0, 10),
		agyResult(3*time.Second, agyCreated("kid")),
		agyResult(3*time.Second, "Showing lines 1 to 9\n"+agyCreated("quoted")),
		`{"source":"MODEL","type":"GENERIC","content":"`+strings.Repeat("x", 5<<20)+`"}`,
		strings.Replace(agyResult(4*time.Second, agyCreated("quoted")), "GENERIC", "PLANNER_RESPONSE", 1), // model prose
		agyStep(60*time.Second, "x", 50, 100, 20))
	writeLog(t, log("kid"), agyFirst(3*time.Second, "SYSTEM", "task"), agyStep(4*time.Second, "x", 7, 70, 3),
		agyResult(5*time.Second, agyCreated("grandkid")), agyResult(5*time.Second, agyCreated("root")))
	writeLog(t, log("grandkid"), agyFirst(5*time.Second, "SYSTEM", "task"), agyStep(6*time.Second, "x", 1, 0, 1))

	// Not part of the run, although all of them name its workspace:
	huge := agyStep(30*time.Second, wd+"/src", 1e6, 0, 1e6)
	writeLog(t, log("quoted"), agyFirst(5*time.Second, "SYSTEM", wd), huge)
	writeLog(t, log("supervisor"), agyFirst(-time.Hour, "USER_EXPLICIT", "watch "+wd), huge)
	writeLog(t, log("mention"), agyFirst(time.Second, "USER_EXPLICIT", "about "+wd), agyStep(2*time.Second, wd+"-other/x", 1e6, 0, 1e6))
	writeLog(t, log("backup"), agyFirst(time.Second, "USER_EXPLICIT", "copy"), agyStep(2*time.Second, "/backup"+wd+"/x", 1e6, 0, 1e6))
	writeLog(t, log("later"), agyFirst(0, "USER_EXPLICIT", "wait"), agyStep(time.Second, "x", 1e6, 0, 1e6), agyStep(21*time.Minute, wd+"/x", 1, 0, 1))
	writeLog(t, log("inspector"), agyFirst(9*time.Second, "USER_EXPLICIT", "inspect"), huge)
	writeLog(t, log("judge"), agyFirst(20*time.Minute+5*time.Second, "USER_EXPLICIT", "judge"), agyStep(20*time.Minute+6*time.Second, wd, 1e6, 0, 1e6))

	got := parseAgySessionUsage(wd, "gemini-4-neon", usageStart, usageEnd, false)
	wantUsage(t, got, 100+50+7+1, 100+70, 10+20+3+1)
	wantCost(t, got, (158*3.0+170*0.15+34*15.0)/1e6)
}

func TestJSONLScanner(t *testing.T) {
	long := strings.Repeat("a", 5<<20)
	sc := newJSONLScanner(strings.NewReader("one\n"+long+"\nlast"), "log")
	var sizes []int
	for sc.Scan() {
		sizes = append(sizes, len(strings.TrimSuffix(sc.Text(), "\n")))
	}
	if fmt.Sprint(sizes) != fmt.Sprint([]int{3, 5 << 20, 4}) || sc.Err() != nil {
		t.Fatalf("records %v, err %v", sizes, sc.Err())
	}

	// An oversized record is skipped; the ones after it are still read.
	huge := io.LimitReader(zeros{}, maxJSONLLine+1)
	sc = newJSONLScanner(io.MultiReader(strings.NewReader("one\n"), huge, strings.NewReader("\nlast\n")), "log")
	got := ""
	for sc.Scan() {
		got += sc.Text()
	}
	if got != "one\nlast\n" || sc.Err() != nil {
		t.Fatalf("read %d bytes, err %v; want the records around the oversized one", len(got), sc.Err())
	}

	broken := errors.New("disk gone")
	sc = newJSONLScanner(io.MultiReader(strings.NewReader("one\n"), iotest.ErrReader(broken)), "log")
	for sc.Scan() {
	}
	if !errors.Is(sc.Err(), broken) {
		t.Fatalf("read error lost: %v", sc.Err())
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = '0'
	}
	return len(p), nil
}
