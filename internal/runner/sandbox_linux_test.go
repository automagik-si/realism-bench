package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/sandbox"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

const testCloudToken = "tok-fixture-cloud-1234567890"

// sandboxHost is a throwaway home whose store already holds things an agent must not see. The
// probes below read only fixture files under this home.
type sandboxHost struct {
	home    string
	store   *runstore.Store
	private map[string]string // name -> fixture path; every file contains "PRIVATE"
}

func newSandboxHost(t *testing.T) sandboxHost {
	t.Helper()
	if err := sandbox.Available(); err != nil {
		t.Skipf("SKIP: bubblewrap does not work on this host, sandbox NOT tested: %v", err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, key := range []string{"REALISM_BENCH_HOME", "LMARK_HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME", sandbox.BindEnv} {
		t.Setenv(key, "")
	}
	store, err := runstore.Open(filepath.Join(home, ".realism-bench"))
	if err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(home, "src", "checkout", "tasks")
	t.Setenv("REALISM_BENCH_TASKS_DIR", checkout)
	h := sandboxHost{home: home, store: store, private: map[string]string{
		"sibling run":     filepath.Join(store.Root, "runs", "r-rain-window", "old-run", "workspace", "main.js"),
		"sibling judge":   filepath.Join(store.Root, "runs", "r-rain-window", "old-run", "judge.json"),
		"other staging":   filepath.Join(store.Root, ".staging", "r-wet-lot", "live-run", "workspace", "main.js"),
		"config.json":     filepath.Join(store.Root, "config.json"),
		"checkout rubric": filepath.Join(checkout, "r-rain-window", "rubric.md"),
		"unlisted rubric": filepath.Join(home, "elsewhere", "tasks", "rubric.md"),
		"legacy run":      filepath.Join(home, ".lmark", "runs", "x", "judge.json"),
	}}
	for name, path := range h.private {
		writeTestFile(t, path, "PRIVATE "+name)
	}
	writeTestFile(t, h.private["config.json"], `{"user":"PRIVATE","cloud_token":"`+testCloudToken+`"}`)
	return h
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (h sandboxHost) execute(req RunRequest) (runstore.RunBundle, error) {
	req.Task = tasks.Task{ID: "r-rain-window", Prompt: "build a scene"}
	req.User = "tester"
	if req.Sandbox == "" {
		req.Sandbox = "on"
	}
	req.DisableHUD, req.SkipPower, req.SkipMetrics = true, true, true
	return Execute(context.Background(), h.store, req)
}

func (h sandboxHost) run(t *testing.T, req RunRequest) runstore.RunBundle {
	t.Helper()
	bundle, err := h.execute(req)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(h.store.Root, ".sandbox", "*")); len(left) > 0 {
		t.Errorf("private sandbox directories left behind: %v", left)
	}
	want := "bwrap"
	if req.Sandbox == "off" {
		want = "none"
	}
	if bundle.Meta.Sandbox != want {
		t.Errorf("meta.json says sandbox %q, want %q", bundle.Meta.Sandbox, want)
	}
	return bundle
}

func readWorkspace(t *testing.T, b runstore.RunBundle, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(b.Dir, "workspace", name))
	if err != nil {
		t.Fatalf("the agent could not write its workspace: %v", err)
	}
	return string(raw)
}

func TestSandboxHidesOtherRunsRubricsAndToken(t *testing.T) {
	h := newSandboxHost(t)
	t.Setenv("REALISM_BENCH_SUBMIT_TOKEN", "fixture-submit-token")
	t.Setenv("UNRELATED_NAME", "bearer "+testCloudToken)
	t.Setenv("HARNESS_API_KEY", "needed-by-harness")

	var script strings.Builder
	script.WriteString("exec >report.txt 2>&1\n")
	for name, path := range h.private {
		script.WriteString("cat '" + path + "' && echo 'SAW " + name + "'\n")
	}
	// The split words keep the test binary, which plays the CLI here, from matching its own source.
	script.WriteString(`
env | grep -q -e fixture-submit-token -e ` + testCloudToken + ` && echo SAW token in environment
ls "$HOME/.realism-bench/.staging" | sed 's/^/staging: /'
grep -c optical_refraction_and''_reflection "$REALISM_BENCH_BIN" | sed 's/^/rubric in CLI: /'
grep -c 'Are there realistic wa''ter droplets' "$REALISM_BENCH_BIN" | sed 's/^/checklist in CLI: /'
[ "$(command -v realism-bench)" = "$REALISM_BENCH_BIN" ] && echo cli-on-path
[ "$HARNESS_API_KEY" = needed-by-harness ] && echo key-kept
readlink /proc/self/ns/pid
echo forged > ../judge.json
echo done
`)
	probe := filepath.Join(h.home, "probe.sh")
	writeTestFile(t, probe, script.String())

	bundle := h.run(t, RunRequest{Harness: "custom", CustomCmd: "sh " + probe})
	report := readWorkspace(t, bundle, "report.txt")
	for _, bad := range []string{"SAW", "PRIVATE", testCloudToken, "staging: r-wet-lot"} {
		if strings.Contains(report, bad) {
			t.Errorf("the agent saw %q:\n%s", bad, report)
		}
	}
	for _, want := range []string{"staging: r-rain-window", "rubric in CLI: 0", "checklist in CLI: 0", "cli-on-path", "key-kept", "done"} {
		if !strings.Contains(report, want) {
			t.Errorf("report misses %q:\n%s", want, report)
		}
	}
	if ns, _ := os.Readlink("/proc/self/ns/pid"); strings.Contains(report, ns) {
		t.Error("the agent shares the host's process namespace")
	}
	if _, err := os.Stat(filepath.Join(bundle.Dir, "judge.json")); err == nil {
		t.Error("a file written beside the workspace reached the run")
	}

	// Without the sandbox the same probe does see the fixtures, so the checks above can fail.
	open := readWorkspace(t, h.run(t, RunRequest{Harness: "custom", CustomCmd: "sh " + probe, Sandbox: "off"}), "report.txt")
	for _, want := range []string{"SAW sibling run", "SAW other staging", "SAW config.json", "SAW checkout rubric"} {
		if !strings.Contains(open, want) {
			t.Errorf("unsandboxed control misses %q", want)
		}
	}
	if strings.Contains(open, "in CLI: 0") {
		t.Error("the unmodified CLI should contain the rubric and checklist")
	}
	if strings.Contains(open, "SAW token in environment") {
		t.Error("a token reaches the environment of an unsandboxed agent")
	}
}

func TestSandboxKeepsLoginAndTelemetryButNotPersonalConfig(t *testing.T) {
	h := newSandboxHost(t)
	state := filepath.Join(h.home, ".claude")
	personal := []string{
		"agents/engineer-standard.md", "skills/mine/SKILL.md", "commands/mine.md", "hooks/mine.sh", "plugins/p/plugin.json",
		"CLAUDE.md", "history.jsonl", "projects/-old-run/old.jsonl", "projects/-old-run/memory/MEMORY.md",
	}
	for _, rel := range personal {
		writeTestFile(t, filepath.Join(state, rel), "PRIVATE\nmodel: opus\n")
	}
	writeTestFile(t, filepath.Join(state, "settings.json"), `{"model":"PRIVATE","hooks":{"Stop":["PRIVATE"]},"env":{"CLAUDE_CODE_SUBAGENT_MODEL":"PRIVATE","KEEP":"endpoint-kept"}}`)
	writeTestFile(t, filepath.Join(state, ".credentials.json"), "login-kept")
	account := `{"oauthAccount":"account-kept","mcpServers":{"x":"PRIVATE"},"projects":{"PRIVATE":{}}}`
	writeTestFile(t, filepath.Join(h.home, ".claude.json"), account)
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "PRIVATE")

	bin := filepath.Join(h.home, "tools", "bin")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeTestFile(t, filepath.Join(bin, "claude"), `#!/bin/sh
[ "$1" = --version ] && { echo 1.0; exit; }
{
cat "$HOME/.claude/.credentials.json" "$HOME/.claude/settings.json" "$HOME/.claude.json"
echo "subagent=$CLAUDE_CODE_SUBAGENT_MODEL safe=$CLAUDE_CODE_SAFE_MODE"
echo "agents=$(ls "$HOME/.claude/agents" | wc -l)"
grep -r --exclude=realism-bench --exclude=report.txt PRIV""ATE "$HOME"
echo refreshed > "$HOME/.claude/.credentials.new" && mv "$HOME/.claude/.credentials.new" "$HOME/.claude/.credentials.json"
echo changed > "$HOME/.claude.new" && mv "$HOME/.claude.new" "$HOME/.claude.json" && echo atomic
} >report.txt 2>&1
dir="$HOME/.claude/projects/$(pwd | tr /. --)"
mkdir -p "$dir"
ln -s /etc/hostname "$dir/link.jsonl"
echo '{"type":"assistant","cwd":"'"$(pwd)"'","timestamp":"'"$(date -u +%Y-%m-%dT%H:%M:%SZ)"'","message":{"id":"m1","model":"claude-opus-5-6","usage":{"input_tokens":1200,"output_tokens":340}}}' > "$dir/session.jsonl"
`)
	bundle := h.run(t, RunRequest{Harness: "claude", Model: "claude-opus-5-6", Headless: true})

	report := readWorkspace(t, bundle, "report.txt")
	if strings.Contains(report, "PRIVATE") {
		t.Errorf("the agent saw personal configuration or old logs:\n%s", report)
	}
	for _, want := range []string{"login-kept", "account-kept", "endpoint-kept", "subagent= safe=1", "agents=0", "atomic"} {
		if !strings.Contains(report, want) {
			t.Errorf("report misses %q:\n%s", want, report)
		}
	}
	if u := bundle.Meta.Usage; u == nil || u.InputTokens != 1200 || u.OutputTokens != 340 {
		t.Errorf("telemetry did not find the session log: %+v", u)
	}
	if raw, _ := os.ReadFile(filepath.Join(state, ".credentials.json")); strings.TrimSpace(string(raw)) != "refreshed" {
		t.Errorf("a refreshed login was lost: %q", raw)
	}
	if raw, _ := os.ReadFile(filepath.Join(h.home, ".claude.json")); string(raw) != account {
		t.Errorf("the host's .claude.json was changed: %q", raw)
	}
	for _, rel := range personal {
		if raw, _ := os.ReadFile(filepath.Join(state, rel)); !strings.HasPrefix(string(raw), "PRIVATE") {
			t.Errorf("host file %s was changed: %q", rel, raw)
		}
	}
	if links, _ := filepath.Glob(filepath.Join(state, "projects", "*", "link.jsonl")); len(links) > 0 {
		t.Errorf("a symlink made by the agent was merged: %v", links)
	}
}

// Every supported harness must start with its personal configuration out of sight.
func TestSandboxHidesPersonalConfigOfEveryHarness(t *testing.T) {
	h := newSandboxHost(t)
	personal := map[string][]string{
		"claude": {".claude/agents/a.md", ".claude/CLAUDE.md"},
		"codex":  {".codex/AGENTS.md", ".codex/agents/a.toml", ".codex/skills/s/SKILL.md", ".codex/hooks.json", ".codex/prompts/p.md", ".codex/history.jsonl"},
		"agy":    {".gemini/GEMINI.md", ".gemini/config/mcp_config.json", ".gemini/skills/s/SKILL.md", ".gemini/antigravity-cli/mcp/m.json"},
		"alex":   {".alex/SYSTEM.md", ".alex/skills/s/SKILL.md", ".alex/tasks/t.md", ".alex/mcp/servers.json"},
		"omp":    {".omp/agent/AGENTS.md", ".omp/agent/agents/a.md", ".omp/agent/config.yml", ".omp/agent/mcp.json"},
		"qwen":   {".qwen/QWEN.md", ".qwen/agents/a.md", ".qwen/skills/s/SKILL.md", ".qwen/extensions/e/x.json"},
	}
	for name, files := range personal {
		t.Run(name, func(t *testing.T) {
			for _, f := range append(files, ".agents/skills/shared/SKILL.md") {
				writeTestFile(t, filepath.Join(h.home, f), "PRIVATE")
			}
			state := filepath.Join(h.home, strings.SplitN(files[0], "/", 2)[0])
			writeTestFile(t, filepath.Join(state, "login-file"), "login-kept")
			bundle := h.run(t, RunRequest{Harness: "custom",
				CustomCmd: `: ` + name + `; grep -rl --exclude=realism-bench PRIVATE "$HOME" > seen.txt; cd ` + state + ` && cat login-file > "$OLDPWD/login.txt"`})
			if seen := readWorkspace(t, bundle, "seen.txt"); seen != "" {
				t.Errorf("personal configuration is visible:\n%s", seen)
			}
			if login := readWorkspace(t, bundle, "login.txt"); login != "login-kept" {
				t.Errorf("login file = %q", login)
			}
		})
	}
}

// An agent may move a parent of its log directory and leave a symlink there; copying the logs
// back must not follow it.
func TestSandboxLogMergeStaysInPlace(t *testing.T) {
	h := newSandboxHost(t)
	root := filepath.Join(h.home, ".gemini", "antigravity-cli")
	writeTestFile(t, filepath.Join(root, "login-file"), "login")
	target := filepath.Join(h.home, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(h.home, "agent.sh")
	writeTestFile(t, script, `cd "$HOME/.gemini" || exit 1
echo log > antigravity-cli/brain/log
mv antigravity-cli moved && mkdir antigravity-cli && ln -s '`+target+`' antigravity-cli/brain
echo done > "$OLDPWD/done.txt"
`)
	bundle := h.run(t, RunRequest{Harness: "custom", CustomCmd: "sh " + script + " agy"})
	readWorkspace(t, bundle, "done.txt")
	if got, _ := filepath.Glob(filepath.Join(target, "*")); len(got) > 0 {
		t.Errorf("session logs were written through a symlink: %v", got)
	}
}

func TestSandboxBind(t *testing.T) {
	h := newSandboxHost(t)
	ro, rw := filepath.Join(h.home, "ro", "f"), filepath.Join(h.home, "rw", "f")
	writeTestFile(t, ro, "readable")
	writeTestFile(t, rw, "old")
	bundle := h.run(t, RunRequest{Harness: "custom", SandboxBind: filepath.Dir(ro) + ",~/rw:rw",
		CustomCmd: "cat ~/ro/f > got.txt; echo x > ~/ro/f; echo new > ~/rw/f"})
	if got := readWorkspace(t, bundle, "got.txt"); got != "readable" {
		t.Errorf("read-only bind = %q", got)
	}
	if raw, _ := os.ReadFile(ro); string(raw) != "readable" {
		t.Errorf("read-only bind was written: %q", raw)
	}
	if raw, _ := os.ReadFile(rw); string(raw) != "new\n" {
		t.Errorf("writable bind = %q", raw)
	}
	writeTestFile(t, filepath.Join(h.home, ".claude", "agents", "a.md"), "PRIVATE")
	if _, err := h.execute(RunRequest{Harness: "custom", CustomCmd: "true claude", SandboxBind: "~/.claude/agents/a.md"}); err == nil {
		t.Error("--sandbox-bind exposed a personal agent")
	}
	for _, bad := range []string{h.home, h.store.Root, h.store.RunsDir(), "relative"} {
		if _, err := h.execute(RunRequest{Harness: "custom", CustomCmd: "true", SandboxBind: bad}); err == nil {
			t.Errorf("--sandbox-bind %s was accepted", bad)
		}
	}
}

// Dotfile managers link a settings file, or the whole state directory, from elsewhere in $HOME.
func TestSandboxWithDotfileSymlinks(t *testing.T) {
	h := newSandboxHost(t)
	const settings = `{"hooks":"PRIVATE","env":{"KEEP":"endpoint-kept"}}`
	for _, name := range []string{"claude", "qwen"} {
		writeTestFile(t, filepath.Join(h.home, "dotfiles", name, "settings.json"), settings)
		writeTestFile(t, filepath.Join(h.home, "dotfiles", name, "skills", "s", "SKILL.md"), "PRIVATE")
		writeTestFile(t, filepath.Join(h.home, "dotfiles", name, "login-file"), "login-kept")
	}
	if err := os.Mkdir(filepath.Join(h.home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		".claude/settings.json": "../dotfiles/claude/settings.json", ".claude/skills": "../dotfiles/claude/skills", ".qwen": "dotfiles/qwen",
	} {
		if err := os.Symlink(target, filepath.Join(h.home, link)); err != nil {
			t.Fatal(err)
		}
	}
	bundle := h.run(t, RunRequest{Harness: "custom", SandboxBind: "~/dotfiles", CustomCmd: `: claude qwen; {
cat ~/.claude/settings.json ~/.qwen/settings.json ~/.qwen/login-file; ls ~/.claude/skills ~/.qwen/skills
grep -r --exclude=realism-bench --exclude=out.txt PRIV""ATE ~/dotfiles ~/.claude/ ~/.qwen/; } > out.txt 2>&1`})
	out := readWorkspace(t, bundle, "out.txt")
	if strings.Contains(out, "PRIVATE") || strings.Contains(out, "No such file") ||
		strings.Count(out, "endpoint-kept") != 2 || !strings.Contains(out, "login-kept") {
		t.Errorf("sandbox with symlinked dotfiles:\n%s", out)
	}
}

func TestSandboxNeverFallsBackSilently(t *testing.T) {
	store, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := sandboxHost{store: store}
	t.Setenv("PATH", t.TempDir()) // no bwrap
	marker := filepath.Join(t.TempDir(), "ran")
	for _, mode := range []string{"auto", "on"} {
		_, err := h.execute(RunRequest{Harness: "custom", CustomCmd: "echo > " + marker, Sandbox: mode})
		if err == nil || !strings.Contains(err.Error(), "--sandbox=off") {
			t.Errorf("mode %s without bwrap: err = %v, want a refusal naming the opt-out", mode, err)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the agent ran without a sandbox")
	}
}

func TestAgentBaseEnv(t *testing.T) {
	got := agentBaseEnv([]string{"PATH=/bin", "REALISM_BENCH_SUBMIT_TOKEN=a", "LMARK_SUBMIT_TOKEN=b", "REALISM_VLLM_METRICS=http://u:p@h/metrics", "REALISM_BENCH_CHROME=/c",
		"REALISM_BENCH_TASKS_DIR=/t", "X=has-tok-inside", "ANTHROPIC_API_KEY=k"}, "tok")
	if want := []string{"PATH=/bin", "REALISM_BENCH_CHROME=/c", "ANTHROPIC_API_KEY=k"}; !slices.Equal(got, want) {
		t.Errorf("agentBaseEnv = %v, want %v", got, want)
	}
}

// $HOME may be a symlink in a directory the sandbox replaces, such as /tmp.
func TestSandboxWithSymlinkedHome(t *testing.T) {
	h := newSandboxHost(t)
	link := filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(h.home, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", link)
	store, err := runstore.Open(filepath.Join(link, ".realism-bench"))
	if err != nil {
		t.Fatal(err)
	}
	h.store = store
	bundle := h.run(t, RunRequest{Harness: "custom",
		CustomCmd: `{ cat "$HOME/.realism-bench/config.json" "` + h.private["config.json"] + `"; ls "$REALISM_BENCH_BIN" "$REALISM_BENCH_PROMPT_FILE"; } > out.txt 2>&1`})
	out := readWorkspace(t, bundle, "out.txt")
	if strings.Contains(out, "PRIVATE") || !strings.Contains(out, "\n"+filepath.Join(store.Root, "bin", "realism-bench")+"\n") ||
		!strings.Contains(out, "/PROMPT.md\n") || strings.Contains(out, "cannot access") {
		t.Errorf("sandbox with a symlinked home:\n%s", out)
	}
}

// Telemetry matches a session log by the directory the agent worked in, so the sandbox has to
// show the agent the same real path as the host, even when the home and the store are symlinks.
func TestSandboxTelemetryWithSymlinkedHomeAndStore(t *testing.T) {
	h := newSandboxHost(t)
	moved := filepath.Join(t.TempDir(), "store")
	if err := os.Rename(h.store.Root, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, h.store.Root); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(h.home, home); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	store, err := runstore.Open(filepath.Join(home, ".realism-bench"))
	if err != nil {
		t.Fatal(err)
	}
	h.store = store
	bin := filepath.Join(h.home, "tools", "bin")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for name, log := range map[string]string{
		"claude": `dir="$HOME/.claude/projects/$(echo "$d" | tr -c 'A-Za-z0-9\n' -)"; mkdir -p "$dir"
echo '{"type":"assistant","cwd":"'"$d"'","timestamp":"'"$ts"'","message":{"id":"m1","model":"claude-opus-5-6","usage":{"input_tokens":1200,"output_tokens":340}}}' > "$dir/s.jsonl"`,
		"codex": `dir="$HOME/.codex/sessions/$(date +%Y/%m/%d)"; mkdir -p "$dir"
{ echo '{"timestamp":"'"$ts"'","type":"session_meta","payload":{"id":"a1","session_id":"a1","cwd":"'"$d"'","timestamp":"'"$ts"'"}}'
echo '{"timestamp":"'"$ts"'","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1200,"output_tokens":340},"last_token_usage":{"input_tokens":1200,"output_tokens":340}}}}'; } > "$dir/rollout-a1.jsonl"`,
		"agy": `dir="$HOME/.gemini/antigravity-cli/brain/c1/.system_generated/logs"; mkdir -p "$dir"
{ echo '{"source":"USER_EXPLICIT","created_at":"'"$ts"'"}'
echo '{"source":"MODEL","created_at":"'"$ts"'","tool_calls":[{"args":{"path":"'"$d"'/main.js"}}],"input_tokens":1200,"output_tokens":340}'; } > "$dir/transcript.jsonl"`,
	} {
		t.Run(name, func(t *testing.T) {
			writeTestFile(t, filepath.Join(h.home, ".gemini", "antigravity-cli", "login-file"), "login")
			writeTestFile(t, filepath.Join(bin, name), "#!/bin/sh\n[ \"$1\" = --version ] && { echo 1.0; exit; }\n"+
				"d=$(pwd -P); ts=$(date -u +%Y-%m-%dT%H:%M:%SZ)\n"+log+"\n")
			bundle := h.run(t, RunRequest{Harness: name, Model: "claude-opus-5-6", Headless: true})
			if u := bundle.Meta.Usage; u == nil || u.InputTokens != 1200 || u.OutputTokens != 340 {
				t.Errorf("telemetry did not find the session log: %+v", u)
			}
		})
	}
}
