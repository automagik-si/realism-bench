package sandbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/automagik-si/realism-bench/v2/internal/harness"
)

// harnessState lists the host paths one harness needs. All paths are absolute; hidden entries
// may be glob patterns.
type harnessState struct {
	dirs     []string     // shared read-write; the first is created when missing
	copies   []configFile // files directly in $HOME given as private copies, edits discarded
	configs  []configFile // files inside dirs replaced by a reduced private copy
	sessions []string     // log directories shown empty, then merged back for telemetry
	hidden   []string     // old transcripts, daemon directories and personal configuration
	mkdirs   []string     // empty private directories to create, relative to $HOME
	env      []string     // extra variables, including the harness's own isolation switches
}

// configFile is a file that mixes login or endpoint settings with personal configuration.
type configFile struct {
	path   string
	reduce func([]byte) ([]byte, error)
}

// read returns the reduced content, or nil when the file does not exist.
func (c configFile) read() ([]byte, error) {
	raw, err := os.ReadFile(c.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err == nil {
		raw, err = c.reduce(raw)
	}
	if err != nil {
		return nil, fmt.Errorf("isolate personal settings in %s: %w", c.path, err)
	}
	return raw, nil
}

// modelEnv are variables that pick a model behind the back of --model, or point a harness at
// personal skills and tasks.
var modelEnv = map[string]bool{
	"ANTHROPIC_MODEL": true, "ANTHROPIC_SMALL_FAST_MODEL": true, "CLAUDE_CODE_SUBAGENT_MODEL": true,
	"PI_SMOL_MODEL": true, "PI_SLOW_MODEL": true, "PI_PLAN_MODEL": true,
	"ALEX_SKILLS_DIR": true, "ALEX_TASKS_DIR": true,
}

// DropPersonalEnv removes the variables in modelEnv from an environment.
func DropPersonalEnv(environ []string) []string {
	return slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		return modelEnv[key]
	})
}

// editJSON returns a reducer that applies edit to a JSON object, which may contain comments.
func editJSON(edit func(map[string]json.RawMessage)) func([]byte) ([]byte, error) {
	return func(raw []byte) ([]byte, error) {
		m := map[string]json.RawMessage{}
		if len(bytes.TrimSpace(raw)) > 0 {
			plain, err := harness.PlainJSON(raw)
			if err != nil {
				return nil, err
			}
			if err := json.Unmarshal(plain, &m); err != nil {
				return nil, err
			}
		}
		edit(m)
		return json.Marshal(m)
	}
}

func keepJSON(keys ...string) func([]byte) ([]byte, error) {
	return editJSON(func(m map[string]json.RawMessage) {
		for k := range m {
			if !slices.Contains(keys, k) {
				delete(m, k)
			}
		}
		// Settings can export variables; a model override there is as effective as one in the shell.
		var env map[string]json.RawMessage
		if json.Unmarshal(m["env"], &env) == nil && env != nil {
			for k := range env {
				if modelEnv[k] {
					delete(env, k)
				}
			}
			if raw, err := json.Marshal(env); err == nil {
				m["env"] = raw
			}
		}
	})
}

func dropJSON(keys ...string) func([]byte) ([]byte, error) {
	return editJSON(func(m map[string]json.RawMessage) {
		for _, k := range keys {
			delete(m, k)
		}
	})
}

// codexKeep are the top-level config.toml keys that select an endpoint or a login.
var codexKeep = map[string]bool{
	"model_providers": true, "model_provider": true, "openai_base_url": true, "chatgpt_base_url": true,
	"cli_auth_credentials_store": true, "forced_login_method": true, "forced_chatgpt_workspace_id": true,
}

// The TOML this filter understands, one line at a time: a table header, or a key whose value has
// every string closed. Each captures the first part of the name.
const (
	tomlPart = `[A-Za-z0-9_-]+|"[^"\\]*"|'[^']*'`
	tomlName = `(` + tomlPart + `)(?:\s*\.\s*(?:` + tomlPart + `))*\s*`
)

var (
	tomlTable = regexp.MustCompile(`^\s*\[\[?\s*` + tomlName + `\]\]?\s*(?:#.*)?$`)
	tomlKey   = regexp.MustCompile(`^\s*` + tomlName + `=(?:[^"'#]|"(?:[^"\\]|\\.)*"|'[^']*')+(?:#.*)?$`)
)

// reduceCodexTOML keeps codexKeep and the [model_providers.*] tables. No TOML parser is among the
// dependencies, so any other syntax, such as a multi-line value, is an error: a table header it
// misread could carry personal settings through.
func reduceCodexTOML(raw []byte) ([]byte, error) {
	var out []string
	top, keepTable := true, false
	for i, line := range strings.Split(string(raw), "\n") {
		if line = strings.TrimSpace(line); line == "" || line[0] == '#' {
			continue
		}
		table, key := tomlTable.FindStringSubmatch(line), tomlKey.FindStringSubmatch(line)
		if (table == nil && key == nil) || strings.Contains(line, `"""`) || strings.Contains(line, "'''") {
			return nil, fmt.Errorf("line %d is not a plain table header or single-line key; rewrite it, or run with --sandbox=off", i+1)
		}
		if table != nil {
			top, keepTable = false, strings.Trim(table[1], `"'`) == "model_providers"
		}
		if keepTable || (top && codexKeep[strings.Trim(key[1], `"'`)]) {
			out = append(out, line)
		}
	}
	return []byte(strings.Join(out, "\n") + "\n"), nil
}

// harnessBinaries maps the program name found in a custom command to its harness.
var harnessBinaries = map[string]string{
	"claude": "claude", "codex": "codex", "agy": "agy", "gemini": "gemini",
	"alex": "alex", "alex-harness": "alex", "omp": "omp", "qwen": "qwen", "dsh": "dsh",
}

// commandWords splits a shell command roughly, enough to find the programs and files it names.
func commandWords(cmd string) []string {
	return strings.FieldsFunc(cmd, func(r rune) bool { return strings.ContainsRune(" \t\n;&|()<>\"'`", r) })
}

// harnessStates returns the state of the harness being run or, for a custom command, of every
// known harness the command names.
func harnessStates(req Request, home string) []harnessState {
	var ids []string
	if req.CustomCmd == "" {
		ids = []string{strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(req.Harness)), "-code"), "-harness")}
	} else {
		seen := map[string]bool{}
		for _, word := range commandWords(req.CustomCmd) {
			if id := harnessBinaries[filepath.Base(word)]; id != "" && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	var out []harnessState
	for _, id := range ids {
		if st, ok := stateOf(id, req, home); ok {
			out = append(out, st)
		}
	}
	return out
}

func stateOf(id string, req Request, home string) (harnessState, bool) {
	in := func(base string, names ...string) []string {
		out := make([]string, len(names))
		for i, n := range names {
			out[i] = filepath.Join(base, n)
		}
		return out
	}
	envDir := func(key string) []string {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			if v = expandHome(v, home); filepath.IsAbs(v) {
				return []string{filepath.Clean(v)}
			}
		}
		return nil
	}

	var st harnessState
	switch id {
	case "claude":
		st.dirs = append(in(home, ".claude"), envDir("CLAUDE_CONFIG_DIR")...)
		st.copies = []configFile{{filepath.Join(home, ".claude.json"), dropJSON("mcpServers", "projects", "githubRepoPaths")}}
		// Safe mode is claude's own switch for ignoring agents, skills, plugins, hooks, MCP servers
		// and CLAUDE.md. The mounts below cover versions that do not know it.
		st.env = []string{"CLAUDE_CODE_SAFE_MODE=1"}
		for _, d := range st.dirs {
			st.sessions = append(st.sessions, in(d, "projects")...)
			st.hidden = append(st.hidden, in(d, "history.jsonl", "file-history", "paste-cache", "session-env",
				"sessions", "shell-snapshots", "tasks", "todos", "teams", "jobs", "plans", "daemon", "debug", "backups",
				"agents", "skills", "plugins", "hooks", "commands", "workflows", "rules", "output-styles",
				"agent-memory", "CLAUDE.md", "settings.local.json", "keybindings.json", ".claude.json.*")...)
			st.configs = append(st.configs, configFile{filepath.Join(d, "settings.json"), keepJSON("env", "apiKeyHelper",
				"awsAuthRefresh", "awsCredentialExport", "gcpAuthRefresh", "forceLoginMethod", "forceLoginOrgUUID",
				"skipDangerousModePermissionPrompt")}, configFile{filepath.Join(d, ".claude.json"), st.copies[0].reduce})
		}
	case "codex":
		st.dirs = append(in(home, ".codex"), envDir("CODEX_HOME")...)
		// Without its own SQLite directory codex would open the emptied databases below.
		st.mkdirs = []string{".codex-sqlite"}
		st.env = []string{"CODEX_SQLITE_HOME=" + filepath.Join(home, ".codex-sqlite")}
		for _, d := range st.dirs {
			st.sessions = append(st.sessions, in(d, "sessions")...)
			st.hidden = append(st.hidden, in(d, "*.jsonl", "*.sqlite*", "sqlite", "archived_sessions", "log",
				"attachments", "shell_snapshots", "worktrees", "generated_images", "visualizations",
				"ambient-suggestions", "ipc", "app-server-control", "app-server-daemon",
				"AGENTS*.md", "instructions.md", "agents", "skills", "plugins", "hooks.json", "rules", "prompts", "memories",
				"automations", "vendor_imports", "*.config.toml")...)
			// config.toml holds custom endpoints next to models, MCP servers, hooks and features.
			st.configs = append(st.configs, configFile{filepath.Join(d, "config.toml"), reduceCodexTOML})
		}
	case "agy", "gemini":
		st.dirs = in(home, ".gemini", ".config/antigravity")
		st.hidden = in(home, ".gemini/tmp", ".gemini/history", ".gemini/config", ".gemini/skills", ".gemini/hooks",
			".gemini/extensions", ".gemini/commands", ".gemini/agents", ".gemini/policies", ".gemini/*.md")
		st.configs = []configFile{{filepath.Join(home, ".gemini", "settings.json"), keepJSON("security", "selectedAuthType")}}
		st.sessions = in(home, ".gemini/antigravity-cli/brain", ".gemini/antigravity/brain")
		for _, d := range in(home, ".gemini/antigravity-cli", ".gemini/antigravity", ".config/antigravity") {
			st.hidden = append(st.hidden, in(d, "conversations", "conversation_summaries.db*", "history.jsonl",
				"implicit", "annotations", "scratch", "media_cas", "persistent_terminals", "daemon", "crashes", "log", "cli.log",
				"mcp", "mcp_config.json", "skills", "plugins", "agents", "knowledge", "hooks", "rules", "workflows",
				"global_workflows", "commands", "*.md")...)
			st.configs = append(st.configs, configFile{filepath.Join(d, "settings.json"), keepJSON()})
		}
	case "alex":
		st.dirs = append(in(home, ".alex", ".alex-harness", ".config/alex"), envDir("ALEX_HOME")...)
		for _, d := range st.dirs {
			st.sessions = append(st.sessions, in(d, "sessions")...)
			st.hidden = append(st.hidden, in(d, "daemon", "live-preview-rt", "live-preview-ws", "alex-serve-live",
				"tasks", "telemetry", "runtime/trajectories", "runtime/mentor-archives",
				"skills", "plugins", "mcp", "SYSTEM.md", "AGENTS.md", "profile.json")...)
			st.configs = append(st.configs, configFile{filepath.Join(d, "config.json"), dropJSON("default_model", "default_effort",
				"default_harness", "dsh_profile", "mcpServers", "roles")})
		}
		if own := envDir("ALEX_SESSIONS_DIR"); own != nil {
			st.sessions = append(st.sessions, own...) // only this run's logs, so not in dirs
		}
	case "omp":
		st.dirs = in(home, ".omp")
		agent := filepath.Join(home, ".omp", "agent")
		if req.Profile != "" {
			agent = filepath.Join(home, ".omp", "profiles", req.Profile, "agent")
		}
		st.sessions = in(agent, "sessions")
		st.hidden = in(home, ".omp/logs", ".omp/debug", ".omp/run", ".omp/plugins")
		if req.Profile == "" {
			// config.yml assigns models to roles. A profile named with --profile is part of what is
			// being benchmarked, so its own config.yml stays.
			st.hidden = append(st.hidden, in(agent, "config.yml")...)
		}
		for _, d := range in(home, ".omp/agent", ".omp/profiles/*/agent") {
			st.hidden = append(st.hidden, in(d, "sessions", "custom-session-files", "terminal-sessions", "history.db*", "blobs", "predict",
				"agents", "skills", "commands", "hooks", "extensions", "plugins", "tools", "rules", "prompts",
				"mcp.json", "*.md")...)
		}
	case "qwen":
		st.env = []string{"QWEN_CODE_SAFE_MODE=1"}
		st.dirs = append(append(in(home, ".qwen"), envDir("QWEN_HOME")...), req.QwenDirs...)
		for _, d := range st.dirs {
			st.sessions = append(st.sessions, in(d, "projects")...)
			st.hidden = append(st.hidden, in(d, "tmp", "debug", "file-history", "todos", "history",
				"agents", "skills", "commands", "extensions", "hooks", "memories", "rules", "output-styles", "*.md")...)
			st.configs = append(st.configs, configFile{filepath.Join(d, "settings.json"), keepJSON("$version", "modelProviders",
				"providerProtocol", "model", "security", "env", "advanced")})
		}
	case "dsh":
		// dsh profiles are the harness configuration being run, so they stay visible.
		st.dirs = append(in(home, ".dsh", ".dsh-tui"), envDir("DSH_HOME")...)
		for _, d := range st.dirs {
			st.sessions = append(st.sessions, in(d, "sessions")...)
			st.hidden = append(st.hidden, in(d, "attachments")...)
		}
	default:
		return st, false
	}
	return st, true
}
