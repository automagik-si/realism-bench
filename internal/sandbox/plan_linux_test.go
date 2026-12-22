package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// These tests inspect the mount plan, so they also run where bwrap does not work.

// planHome is a throwaway $HOME with a run in its store.
type planHome struct {
	t   *testing.T
	dir string
}

func newPlanHome(t *testing.T) planHome {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("PATH", "/usr/bin")
	for _, key := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "ALEX_HOME", "ALEX_SESSIONS_DIR", "QWEN_HOME", "DSH_HOME"} {
		t.Setenv(key, "")
	}
	h := planHome{t, dir}
	h.write("store/run/workspace/index.html", "")
	return h
}

func (h planHome) path(rel string) string { return filepath.Join(h.dir, rel) }

func (h planHome) write(rel, content string) string {
	h.t.Helper()
	path := h.path(rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		h.t.Fatal(err)
	}
	return path
}

func (h planHome) link(target, rel string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(h.path(rel)), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.Symlink(target, h.path(rel)); err != nil {
		h.t.Fatal(err)
	}
}

func (h planHome) tryPlan(req Request) (*planner, error) {
	h.t.Helper()
	req.StoreRoot, req.WorkDir = h.path("store"), h.path("store/run/workspace")
	p, err := buildPlan(req)
	if err == nil {
		h.t.Cleanup(p.out.discard)
	}
	return p, err
}

func (h planHome) plan(req Request) *planner {
	h.t.Helper()
	p, err := h.tryPlan(req)
	if err != nil {
		h.t.Fatalf("buildPlan: %v", err)
	}
	return p
}

// refused checks that the plan fails with a message containing want.
func (h planHome) refused(req Request, want string) {
	h.t.Helper()
	if _, err := h.tryPlan(req); err == nil || !strings.Contains(err.Error(), want) {
		h.t.Errorf("err = %v, want a refusal containing %q", err, want)
	}
}

// sees returns the content the agent would read at path, or "" when nothing is there.
func (p *planner) sees(path string) string {
	for range 20 {
		m, ok := covering(p.masks, path)
		if !ok {
			m, ok = covering(p.binds, path)
		}
		src := path
		switch {
		case ok && m.kind == "--tmpfs":
			return ""
		case ok && m.kind == "--symlink":
			path = m.src + strings.TrimPrefix(path, m.dst)
			continue
		case ok:
			src = m.src + strings.TrimPrefix(path, m.dst)
		case within(path, p.home):
			src = filepath.Join(p.private, "home", strings.TrimPrefix(path, p.home))
		}
		// Follow the outermost symlink inside the mount, then look at the plan again.
		next := ""
		for at, rest := path, ""; at != "/" && at != m.dst; at, rest = filepath.Dir(at), "/"+filepath.Base(at)+rest {
			if target, err := os.Readlink(strings.TrimSuffix(src, rest)); err == nil {
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(at), target)
				}
				next = target + rest
			}
		}
		if next == "" {
			raw, _ := os.ReadFile(src)
			return string(raw)
		}
		path = next
	}
	return ""
}

func covering(mounts map[string]mount, path string) (best mount, ok bool) {
	for dst, m := range mounts {
		if within(path, dst) && len(dst) > len(best.dst) {
			best, ok = m, true
		}
	}
	return best, ok
}

func TestPlanHidesOldAlexSessions(t *testing.T) {
	h := newPlanHome(t)
	old := h.write("logs/alex/old.jsonl", "PRIVATE")
	t.Setenv("ALEX_SESSIONS_DIR", h.path("logs/alex"))
	p := h.plan(Request{Harness: "alex"})
	if p.sees(old) != "" {
		t.Error("an old session in ALEX_SESSIONS_DIR is visible")
	}
	// What the agent logs there still has to come back for telemetry.
	m := p.masks[h.path("logs/alex")]
	if m.kind != "--bind" || !within(m.src, p.private) {
		t.Fatalf("ALEX_SESSIONS_DIR is not a private writable directory: %+v", m)
	}
	if err := os.WriteFile(filepath.Join(m.src, "new.jsonl"), []byte("log"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.out.Finish(); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(h.path("logs/alex/new.jsonl")); string(raw) != "log" {
		t.Errorf("merged log = %q", raw)
	}

	h.link(h.path("logs/alex"), "alex-link")
	t.Setenv("ALEX_SESSIONS_DIR", h.path("alex-link"))
	if p = h.plan(Request{Harness: "alex"}); p.sees(old) != "" || p.sees(h.path("alex-link/old.jsonl")) != "" {
		t.Error("an old session is visible through a symlinked ALEX_SESSIONS_DIR")
	}
	if p.binds[h.path("alex-link")].kind != "--symlink" {
		t.Error("the agent cannot reach a symlinked ALEX_SESSIONS_DIR")
	}
	t.Setenv("ALEX_SESSIONS_DIR", h.dir)
	h.refused(Request{Harness: "alex"}, "home directory")
}

func TestPlanReducesClaudeConfigDir(t *testing.T) {
	h := newPlanHome(t)
	account := h.write("cc/.claude.json", `{"oauthAccount":"kept","mcpServers":{"x":"PRIVATE"},"projects":{"PRIVATE":{}}}`)
	backup := h.write("cc/.claude.json.backup.1", "PRIVATE")
	t.Setenv("CLAUDE_CONFIG_DIR", h.path("cc"))
	p := h.plan(Request{Harness: "claude"})
	if got := p.sees(account); got != `{"oauthAccount":"kept"}` {
		t.Errorf(".claude.json = %s", got)
	}
	if p.sees(backup) != "" {
		t.Error("a backup of .claude.json is visible")
	}
}

func TestPlanWithRelativeTasksDir(t *testing.T) {
	h := newPlanHome(t)
	checkout, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{".git", "tasks"} {
		if err := os.Mkdir(filepath.Join(checkout, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(checkout)
	t.Setenv("REALISM_BENCH_TASKS_DIR", "tasks")
	p := h.plan(Request{Harness: "claude", TasksDir: tasks.FindTasksDir()})
	if !p.isSecret(checkout) {
		t.Errorf("the checkout around a relative tasks directory is not hidden: %v", p.secrets)
	}
}

func TestPlanMountsOnlyWhatAToolNeeds(t *testing.T) {
	h := newPlanHome(t)
	private := []string{
		h.write(".cargo/credentials.toml", "PRIVATE"), h.write(".cargo/registry/src/x.rs", "PRIVATE"),
		h.write("go/pkg/mod/realism-bench/rubric.md", "PRIVATE"), h.write(".bun/install/cache/x", "PRIVATE"),
		h.write("py/notes.txt", "PRIVATE"), h.write("node/lib/node_modules/realism-bench/tasks/rubric.md", "PRIVATE"),
	}
	needed := []string{
		h.write(".cargo/bin/alex-harness", "tool"), h.write("go/bin/gotool", "tool"), h.write(".bun/bin/bun", "tool"),
		h.write("py/bin/python3", "tool"), h.write("py/lib/python3/os.py", "tool"),
		h.write("node/bin/node", "tool"), h.write("node/lib/node_modules/npm/bin/npm-cli.js", "tool"), h.write("node/lib/node_modules/npm/lib/npm.js", "tool"),
	}
	p := h.plan(Request{Harness: "custom", CustomCmd: strings.Join(needed, " ")})
	for _, path := range private {
		if p.sees(path) != "" {
			t.Errorf("%s is visible", path)
		}
	}
	for _, path := range needed {
		if p.sees(path) != "tool" {
			t.Errorf("%s is missing", path)
		}
	}
}

func TestPlanHidesPersonalConfig(t *testing.T) {
	h := newPlanHome(t)
	for harness, files := range map[string][]string{
		"codex": {".codex/instructions.md"},
		"agy": {
			".config/antigravity/mcp_config.json", ".config/antigravity/rules/r.md", ".config/antigravity/skills/s/SKILL.md",
			".gemini/antigravity/mcp_config.json", ".gemini/antigravity/global_workflows/w.md",
			".gemini/antigravity-cli/mcp_config.json", ".gemini/antigravity-cli/hooks/h", ".gemini/antigravity-cli/rules/r.md",
			".gemini/antigravity-cli/workflows/w.md", ".gemini/antigravity-cli/commands/c.md",
		},
	} {
		for _, f := range files {
			h.write(f, "PRIVATE")
		}
		p := h.plan(Request{Harness: harness})
		for _, f := range files {
			if p.sees(h.path(f)) != "" {
				t.Errorf("%s: %s is visible", harness, f)
			}
		}
	}
}

func TestPlanWithDotfileSymlinks(t *testing.T) {
	h := newPlanHome(t)
	const settings = `{"hooks":"PRIVATE","env":{"ANTHROPIC_BASE_URL":"http://gw"}}`
	const reduced = `{"env":{"ANTHROPIC_BASE_URL":"http://gw"}}`

	// A symlinked file, even through a second link, is read through: the agent sees the reduced copy.
	h.write("dotfiles/settings.json", settings)
	h.write(".claude/.credentials.json", "login")
	h.link(h.path("dotfiles/settings.json"), "hop/settings.json")
	h.link("../hop/settings.json", ".claude/settings.json")
	if got := h.plan(Request{Harness: "claude"}).sees(h.path(".claude/settings.json")); got != reduced {
		t.Errorf("symlinked settings.json = %q", got)
	}

	// Relative links resolve against the real directory they are in, not the path that led there.
	h.write("dotfiles/shared/settings.json", settings)
	h.link("../shared/settings.json", "dotfiles/hop/settings.json")
	h.link("../hop/settings.json", "dotfiles/cc/settings.json")
	h.link("dotfiles/cc", "cc")
	t.Setenv("CLAUDE_CONFIG_DIR", h.path("cc"))
	if got := h.plan(Request{Harness: "claude"}).sees(h.path("cc/settings.json")); got != reduced {
		t.Errorf("settings.json behind two relative links in a symlinked directory = %q", got)
	}

	// The whole state directory can be a symlink too; the masks must hold on both paths.
	h.write("dotfiles/qwen/settings.json", settings)
	skill := h.write("dotfiles/qwen/skills/s/SKILL.md", "PRIVATE")
	h.write("dotfiles/qwen/login", "login")
	h.link(h.path("dotfiles/qwen"), ".qwen")
	p := h.plan(Request{Harness: "qwen"})
	if p.sees(h.path(".qwen/login")) != "login" {
		t.Error("the login in a symlinked state directory is missing")
	}
	for _, path := range []string{skill, h.path(".qwen/skills/s/SKILL.md")} {
		if p.sees(path) != "" {
			t.Errorf("%s is visible", path)
		}
	}
	if got := p.sees(h.path(".qwen/settings.json")); got != reduced {
		t.Errorf("settings.json in a symlinked state directory = %q", got)
	}
}

func TestPlanBindCannotExposePersonalConfig(t *testing.T) {
	h := newPlanHome(t)
	skill := h.write("dotfiles/skills/s/SKILL.md", "PRIVATE")
	other := h.write("dotfiles/bin/helper", "helper")
	h.link(h.path("dotfiles/skills"), ".claude/skills")
	agent := h.write(".claude/agents/a.md", "PRIVATE")

	p := h.plan(Request{Harness: "claude", Binds: []Bind{{Path: h.path("dotfiles")}}})
	if p.sees(skill) != "" || p.sees(h.path(".claude/skills/s/SKILL.md")) != "" {
		t.Error("binding a directory exposed the personal configuration linked into it")
	}
	if p.sees(other) != "helper" {
		t.Error("the bind itself is missing")
	}

	// ~/.claude.json is a private copy, so the original must stay out as well.
	const account = `{"oauthAccount":"kept","mcpServers":"PRIVATE"}`
	h.write(".claude.json", account)
	h.refused(Request{Harness: "claude", Binds: []Bind{{Path: h.path(".claude.json")}}}, "hidden from agents")
	if err := os.Rename(h.path(".claude.json"), h.path("dotfiles/claude.json")); err != nil {
		t.Fatal(err)
	}
	h.link("dotfiles/claude.json", ".claude.json")
	p = h.plan(Request{Harness: "claude", Binds: []Bind{{Path: h.path("dotfiles")}}})
	for _, path := range []string{h.path(".claude.json"), h.path("dotfiles/claude.json")} {
		if got := p.sees(path); got != `{"oauthAccount":"kept"}` {
			t.Errorf("%s = %s", path, got)
		}
	}
	for _, path := range []string{agent, filepath.Dir(agent), skill, h.path(".claude.json")} {
		h.refused(Request{Harness: "claude", Binds: []Bind{{Path: path}}}, "hidden from agents")
	}
}

func TestFinishCleansUpOnceAfterAgentRemovesWritePermission(t *testing.T) {
	h := newPlanHome(t)
	p := h.plan(Request{Harness: "claude"})
	locked := filepath.Join(p.private, "home", "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if err := p.out.Finish(); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(p.private); err == nil {
		t.Error("the private directory was left behind")
	}

	p = h.plan(Request{Harness: "claude"})
	p.out.closeSessions() // makes copying the logs fail
	if err := os.WriteFile(filepath.Join(p.out.sessions[0].private, "log"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.out.Finish(); err == nil {
		t.Error("a log that could not be copied was not reported")
	}
	if err := p.out.Finish(); err != nil {
		t.Errorf("Finish ran twice: %v", err)
	}
}

// Telemetry looks for the workspace's real path, so its symlinked path must stay a symlink.
func TestPlanLinksWorkspaceWithSymlinkedHomeAndStore(t *testing.T) {
	h := newPlanHome(t)
	moved := filepath.Join(t.TempDir(), "store")
	if err := os.Rename(h.path("store"), moved); err != nil {
		t.Fatal(err)
	}
	h.link(moved, "store")
	link := planHome{t, filepath.Join(t.TempDir(), "home-link")}
	if err := os.Symlink(h.dir, link.dir); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", link.dir)
	real, err := filepath.EvalSymlinks(filepath.Join(moved, "run/workspace"))
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(link.plan(Request{Harness: "claude"}).args(), " ")
	if want := " --bind " + real + " " + real + " --symlink " + real + " " + h.path("store/run/workspace") +
		" --chdir " + link.path("store/run/workspace"); !strings.HasSuffix(args, want) {
		t.Errorf("args = %s\nwant them to end in %s", args, want)
	}
}

// With capabilities in its own namespace the agent could unmount its private home and read the
// real one below it.
func TestPlanGivesNoPrivilegesAndCoversHome(t *testing.T) {
	h := newPlanHome(t)
	p := h.plan(Request{Harness: "claude"})
	args := p.args()
	for _, bad := range []string{"--cap-add", "--uid", "--gid"} {
		if slices.Contains(args, bad) {
			t.Errorf("bwrap is started with %s", bad)
		}
	}
	if want := " --bind " + filepath.Join(p.private, "home") + " " + h.dir + " "; !strings.Contains(strings.Join(args, " "), want) {
		t.Errorf("the private home is not mounted: %v", args)
	}
}
