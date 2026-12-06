// Package harness detects installed coding-agent CLIs, discovers their real models dynamically,
// and builds interactive launch commands.
package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type Info struct {
	ID          string
	Name        string
	Binary      string
	Path        string
	Version     string
	Installed   bool
	Description string
}

type ModelOption struct {
	ID      string   // Model ID passed to --model
	Label   string   // Human-friendly dropdown label
	Profile string   // Optional harness profile (e.g. omp --profile local)
	Efforts []string // Optional supported reasoning effort levels for this model
}

type LaunchOpts struct {
	Harness      string
	Profile      string
	Model        string
	Effort       string
	Yolo         bool
	Headless     bool // run non-interactively (-p / exec / headless) and exit when done
	Prompt       string
	PromptFile   string
	CustomCmd    string        // e.g. "my-agent --prompt {prompt}"
	WorkDir      string        // optional target working directory for harness settings resolution
	QwenSettings *QwenSettings // optional preloaded effective Qwen settings snapshot
}

var known = []Info{
	{ID: "agy", Name: "Antigravity CLI (agy)", Binary: "agy", Description: "Interactive Antigravity CLI (--prompt-interactive)"},
	{ID: "alex", Name: "Alex Harness (alex-harness)", Binary: "alex-harness", Description: "Automagik-native Rust harness (Full-Think Qwen4 + Visual QC)"},
	{ID: "claude", Name: "Claude Code (claude)", Binary: "claude", Description: "Interactive Claude Code CLI"},
	{ID: "codex", Name: "Codex CLI (codex)", Binary: "codex", Description: "Interactive OpenAI Codex CLI"},
	{ID: "omp", Name: "Oh-My-Pi (omp)", Binary: "omp", Description: "Interactive omp terminal coding agent"},
	{ID: "qwen", Name: "Qwen Code (qwen)", Binary: "qwen", Description: "Official Qwen Code CLI (--approval-mode yolo)"},
	{ID: "dsh", Name: "Automagik / DSH (dsh)", Binary: "dsh", Description: "Automagik DSH harness"},
	{ID: "gemini", Name: "Gemini CLI (gemini)", Binary: "gemini", Description: "Interactive Gemini CLI"},
}

// Detect returns all known harnesses with installation status and resolved binary path.
func Detect() []Info {
	out := make([]Info, len(known))
	var wg sync.WaitGroup
	for i, k := range known {
		out[i] = k
		if p, err := exec.LookPath(k.Binary); err == nil {
			out[i].Path = p
			out[i].Installed = true
			wg.Add(1)
			go func(idx int, bin string) {
				defer wg.Done()
				out[idx].Version = probeVersion(bin)
			}(i, p)
		}
	}
	wg.Wait()
	return out
}

func Lookup(id string) (Info, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	switch id {
	case "qwen-code":
		id = "qwen"
	case "alex-harness":
		id = "alex"
	}
	for _, k := range Detect() {
		if k.ID == id {
			return k, true
		}
	}
	return Info{}, false
}

// DefaultEfforts returns the native reasoning effort levels supported by a harness.
func DefaultEfforts(harnessID string) []string {
	switch strings.ToLower(strings.TrimSpace(harnessID)) {
	case "agy":
		return []string{"low", "medium", "high", "xhigh", "max"}
	case "alex", "alex-harness":
		return []string{"off", "low", "medium", "high", "xhigh"}
	case "omp":
		return []string{"off", "minimal", "low", "medium", "high", "xhigh", "max", "auto"}
	case "codex":
		return []string{"low", "medium", "high", "xhigh", "max", "ultra"}
	case "claude":
		return []string{"low", "medium", "high", "max"}
	case "qwen", "qwen-code":
		return nil
	default:
		return []string{"low", "medium", "high", "xhigh"}
	}
}

// DetectModels queries the harness itself (CLI / RPC / local harness cache) for real available models.
// It never invents static/hardcoded model version numbers.
func DetectModels(ctx context.Context, harnessID string) []ModelOption {
	switch strings.ToLower(strings.TrimSpace(harnessID)) {
	case "agy":
		return detectAgyModels(ctx)
	case "alex", "alex-harness":
		return detectAlexModels(ctx)
	case "omp":
		return detectOmpModels(ctx)
	case "qwen", "qwen-code":
		return detectQwenModels()
	case "codex":
		return detectCodexModels()
	case "claude":
		return detectClaudeModels()
	case "dsh":
		return detectDshProfiles()
	default:
		return nil
	}
}

func detectAlexModels(ctx context.Context) []ModelOption {
	bin, err := exec.LookPath("alex-harness")
	if err != nil {
		return nil
	}
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(tctx, bin, "models").CombinedOutput()
	if err != nil {
		return nil
	}
	efforts := DefaultEfforts("alex")
	var models []ModelOption
	for _, rawLine := range strings.Split(string(out), "\n") {
		id := strings.TrimSpace(rawLine)
		if id == "" || strings.Contains(id, " ") || strings.HasPrefix(id, "Error") {
			continue
		}
		models = append(models, ModelOption{
			ID:      id,
			Label:   id,
			Efforts: efforts,
		})
	}
	return models
}

func detectAgyModels(ctx context.Context) []ModelOption {
	bin, err := exec.LookPath("agy")
	if err != nil {
		return nil
	}
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(tctx, bin, "models").CombinedOutput()
	if err != nil {
		return nil
	}
	efforts := DefaultEfforts("agy")
	var models []ModelOption
	for _, rawLine := range strings.Split(string(out), "\n") {
		if idx := strings.LastIndex(rawLine, "\r"); idx >= 0 {
			rawLine = rawLine[idx+1:]
		}
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.Contains(strings.ToLower(line), "fetching available models") {
			continue
		}
		var id, name string
		if strings.Contains(line, "\t") {
			parts := strings.SplitN(line, "\t", 2)
			id = strings.TrimSpace(parts[0])
			name = strings.TrimSpace(parts[1])
		} else if fields := strings.Fields(line); len(fields) >= 2 {
			id = fields[0]
			name = strings.TrimSpace(strings.TrimPrefix(line, id))
		} else {
			id = line
		}
		if id == "" || strings.Contains(id, " ") {
			continue
		}
		label := id
		if name != "" {
			label = fmt.Sprintf("%-28s  %s", name, id)
		}
		models = append(models, ModelOption{ID: id, Label: label, Efforts: efforts})
	}
	return models
}

// detectOmpModels queries live models via `omp --mode=rpc` (`get_available_models`)
// and also scans custom `~/.omp/profiles/<name>/agent/models.yml` profiles.
func detectOmpModels(ctx context.Context) []ModelOption {
	var models []ModelOption
	seen := map[string]bool{}
	efforts := DefaultEfforts("omp")

	// 1. Scan custom omp profiles first (e.g. ~/.omp/profiles/<name>/agent/models.yml)
	if home, err := os.UserHomeDir(); err == nil {
		profDirs, _ := filepath.Glob(filepath.Join(home, ".omp", "profiles", "*"))
		sort.Strings(profDirs)
		for _, pd := range profDirs {
			profName := filepath.Base(pd)
			for _, m := range parseOmpModelsYAML(filepath.Join(pd, "agent", "models.yml"), profName) {
				key := m.Profile + "|" + m.ID
				if !seen[key] {
					seen[key] = true
					models = append(models, m)
				}
			}
		}
	}

	// 2. Query default omp live via `omp --mode=rpc` -> `get_available_models`
	if bin, err := exec.LookPath("omp"); err == nil {
		tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		cmd := exec.CommandContext(tctx, bin, "--mode=rpc")
		stdin, err1 := cmd.StdinPipe()
		stdout, err2 := cmd.StdoutPipe()
		if err1 == nil && err2 == nil && cmd.Start() == nil {
			sc := bufio.NewScanner(stdout)
			sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
			sent := false
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if line == "" || !strings.HasPrefix(line, "{") {
					continue
				}
				var env struct {
					ID      string          `json:"id"`
					Type    string          `json:"type"`
					Command string          `json:"command"`
					Data    json.RawMessage `json:"data"`
				}
				if json.Unmarshal([]byte(line), &env) != nil {
					continue
				}
				if env.Type == "ready" && !sent {
					_, _ = stdin.Write([]byte(`{"id":"lmark-models","type":"get_available_models"}` + "\n"))
					sent = true
					continue
				}
				if env.ID == "lmark-models" || env.Command == "get_available_models" {
					var payload struct {
						Models []struct {
							Provider  string `json:"provider"`
							ID        string `json:"id"`
							Name      string `json:"name"`
							Reasoning bool   `json:"reasoning"`
						} `json:"models"`
					}
					if json.Unmarshal(env.Data, &payload) == nil {
						for _, m := range payload.Models {
							if m.ID == "" {
								continue
							}
							fullID := m.ID
							if m.Provider != "" && !strings.HasPrefix(m.ID, m.Provider+"/") {
								fullID = m.Provider + "/" + m.ID
							}
							key := "|" + fullID
							if seen[key] {
								continue
							}
							seen[key] = true
							title := m.Name
							if title == "" {
								title = m.ID
							}
							var mEff []string
							if m.Reasoning {
								mEff = efforts
							}
							models = append(models, ModelOption{
								ID:      fullID,
								Label:   fmt.Sprintf("%-28s  %s", title, fullID),
								Efforts: mEff,
							})
						}
					}
					break
				}
			}
			_ = stdin.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
		}
	}
	return models
}

// parseOmpModelsYAML extracts provider/model entries from an omp models.yml without external YAML deps.
func parseOmpModelsYAML(path, profileName string) []ModelOption {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []ModelOption
	inProviders := false
	curProvider := ""
	inModels := false
	curID := ""
	curName := ""
	var curEfforts []string

	flush := func() {
		if curID == "" {
			return
		}
		fullID := curID
		if curProvider != "" && !strings.HasPrefix(curID, curProvider+"/") {
			fullID = curProvider + "/" + curID
		}
		title := curName
		if title == "" {
			title = curID
		}
		eff := curEfforts
		if len(eff) == 0 {
			eff = DefaultEfforts("omp")
		}
		out = append(out, ModelOption{
			ID:      fullID,
			Profile: profileName,
			Label:   fmt.Sprintf("[%s] %-22s  %s", profileName, title, fullID),
			Efforts: eff,
		})
		curID, curName, curEfforts = "", "", nil
	}

	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if indent == 0 {
			flush()
			inProviders = trimmed == "providers:"
			curProvider = ""
			inModels = false
			continue
		}
		if !inProviders {
			continue
		}
		if indent == 2 && strings.HasSuffix(trimmed, ":") && !strings.HasPrefix(trimmed, "-") {
			flush()
			curProvider = strings.TrimSuffix(trimmed, ":")
			inModels = false
			continue
		}
		if indent == 4 && trimmed == "models:" {
			inModels = true
			continue
		}
		if !inModels {
			continue
		}
		if strings.HasPrefix(trimmed, "- id:") {
			flush()
			curID = strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "- id:")), `"'`)
		} else if strings.HasPrefix(trimmed, "id:") && curID == "" {
			curID = strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "id:")), `"'`)
		} else if strings.HasPrefix(trimmed, "name:") {
			curName = strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "name:")), `"'`)
		} else if strings.HasPrefix(trimmed, "efforts:") {
			v := strings.TrimSpace(strings.TrimPrefix(trimmed, "efforts:"))
			v = strings.Trim(v, "[]")
			for _, part := range strings.Split(v, ",") {
				e := strings.Trim(strings.TrimSpace(part), `"'`)
				if e != "" {
					curEfforts = append(curEfforts, e)
				}
			}
		}
	}
	flush()
	return out
}

// detectCodexModels reads real cached models + per-model reasoning efforts from ~/.codex/models_cache.json.
func detectCodexModels() []ModelOption {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(home, ".codex", "models_cache.json"))
	if err != nil {
		return nil
	}
	var payload struct {
		Models []struct {
			Slug                     string `json:"slug"`
			DisplayName              string `json:"display_name"`
			SupportedReasoningLevels []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return nil
	}
	out := make([]ModelOption, 0, len(payload.Models))
	for _, m := range payload.Models {
		if m.Slug == "" {
			continue
		}
		title := m.DisplayName
		if title == "" {
			title = m.Slug
		}
		var efforts []string
		for _, rl := range m.SupportedReasoningLevels {
			if rl.Effort != "" {
				efforts = append(efforts, rl.Effort)
			}
		}
		if len(efforts) == 0 {
			efforts = DefaultEfforts("codex")
		}
		out = append(out, ModelOption{
			ID:      m.Slug,
			Label:   fmt.Sprintf("%-24s  %s", title, m.Slug),
			Efforts: efforts,
		})
	}
	return out
}

// detectClaudeModels reads configured & observed models from ~/.claude/settings.json and ~/.claude/stats-cache.json,
// plus Claude Code's native shorthand aliases (opus, sonnet, haiku) — never invented version numbers.
func detectClaudeModels() []ModelOption {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	efforts := DefaultEfforts("claude")
	seen := map[string]bool{}
	var out []ModelOption
	add := func(id, label string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		if label == "" {
			label = id
		}
		out = append(out, ModelOption{ID: id, Label: label, Efforts: efforts})
	}

	// 1. User's configured model / availableModels in ~/.claude/settings.json
	if raw, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json")); err == nil {
		var s struct {
			Model           string   `json:"model"`
			AvailableModels []string `json:"availableModels"`
		}
		if json.Unmarshal(raw, &s) == nil {
			if s.Model != "" {
				add(s.Model, fmt.Sprintf("%-24s  (configured in settings.json)", s.Model))
			}
			for _, m := range s.AvailableModels {
				add(m, m)
			}
		}
	}

	// 2. Native Claude Code built-in aliases
	add("opus", "opus                      (latest Opus alias)")
	add("sonnet", "sonnet                    (latest Sonnet alias)")
	add("haiku", "haiku                     (latest Haiku alias)")

	// 3. Real model IDs observed in ~/.claude/stats-cache.json
	if raw, err := os.ReadFile(filepath.Join(home, ".claude", "stats-cache.json")); err == nil {
		var sc struct {
			ModelUsage map[string]json.RawMessage `json:"modelUsage"`
		}
		if json.Unmarshal(raw, &sc) == nil {
			keys := make([]string, 0, len(sc.ModelUsage))
			for k := range sc.ModelUsage {
				keys = append(keys, k)
			}
			sort.Sort(sort.Reverse(sort.StringSlice(keys)))
			for _, k := range keys {
				add(k, k)
			}
		}
	}
	return out
}

// detectQwenModels reads configured models from QwenSettingsPath() (QWEN_HOME/settings.json,
// or ~/.qwen/settings.json) respecting providerProtocol and QWEN_AUTH_TYPE, plus auth-specific
// model env vars (e.g. OPENAI_MODEL / QWEN_MODEL), without inventing static/hardcoded model versions.
func detectQwenModels() []ModelOption {
	seen := map[string]bool{}
	var out []ModelOption
	add := func(id, name string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		name = strings.TrimSpace(name)
		label := id
		if name != "" && name != id {
			label = fmt.Sprintf("%-28s  %s", name, id)
		}
		out = append(out, ModelOption{ID: id, Label: label})
	}

	cwd, _ := os.Getwd()
	cfg, err := LoadEffectiveQwenSettings(cwd)
	authType := resolveQwenSelectedAuthType(cfg)
	invalidIDs := invalidQwenProviderModelIDsForAuth(cfg, authType)

	if err == nil {
		for _, m := range CollectQwenProviderModels(cfg, authType) {
			add(m.ID, m.Name)
		}
		if authType == "openai" {
			for _, m := range CollectQwenProviderModels(cfg, "openai-responses") {
				add(m.ID, m.Name)
			}
		}
		if saved := stripRuntimeSnapshotPrefix(cfg.Model.Name); saved != "" && isQwenDiscoveryModelSelectable(cfg, authType, saved, invalidIDs) {
			add(saved, "")
		}
	}

	for _, envKey := range qwenAuthEnvModelVars(authType) {
		if rawModel, ok := cfg.lookupEnv(envKey); ok {
			if envModel := strings.TrimSpace(rawModel); envModel != "" && isQwenDiscoveryModelSelectable(cfg, authType, envModel, invalidIDs) {
				add(envModel, "")
			}
		}
	}
	return out
}

func detectDshProfiles() []ModelOption {
	var out []ModelOption
	seen := map[string]bool{}
	if home, err := os.UserHomeDir(); err == nil {
		dshHome := os.Getenv("DSH_HOME")
		if dshHome == "" {
			dshHome = filepath.Join(home, ".dsh")
		}
		if entries, err := os.ReadDir(filepath.Join(dshHome, "profiles")); err == nil {
			for _, e := range entries {
				name := e.Name()
				if !e.IsDir() || name == "node_modules" || strings.EqualFold(name, "desktop") || strings.HasPrefix(name, ".") {
					continue
				}
				seen[name] = true
				out = append(out, ModelOption{
					ID:      name,
					Profile: name,
					Label:   fmt.Sprintf("profile: %s", name),
				})
			}
		}
	}
	if !seen["headless"] {
		out = append(out, ModelOption{
			ID:      "headless",
			Profile: "headless",
			Label:   "profile: headless           (built-in non-interactive)",
		})
	}
	return out
}

func probeVersion(bin string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").CombinedOutput()
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(strings.Split(strings.TrimSpace(string(out)), "\n")[0])
	if len(line) > 64 {
		line = line[:64]
	}
	return line
}

// BuildCommand returns argv (binary + args) to launch the chosen harness interactively.
// For "manual", returns nil argv (caller waits for user to finish in their IDE).
func BuildCommand(opts LaunchOpts) ([]string, error) {
	h := strings.ToLower(strings.TrimSpace(opts.Harness))
	if h == "manual" {
		return nil, nil
	}
	if h == "custom" || strings.TrimSpace(opts.CustomCmd) != "" {
		tpl := strings.TrimSpace(opts.CustomCmd)
		if tpl == "" {
			return nil, fmt.Errorf("custom harness requires --cmd")
		}
		tpl = strings.ReplaceAll(tpl, "{prompt_file}", opts.PromptFile)
		tpl = strings.ReplaceAll(tpl, "{prompt}", "$LMARK_PROMPT")
		return []string{"sh", "-c", tpl}, nil
	}

	switch h {
	case "agy":
		args := []string{"agy"}
		if opts.Model != "" {
			args = append(args, "--model", opts.Model)
		}
		if opts.Effort != "" {
			args = append(args, "--effort", opts.Effort)
		}
		if opts.Yolo {
			args = append(args, "--dangerously-skip-permissions")
		}
		if opts.Prompt != "" {
			if opts.Headless {
				args = append(args, "--print", opts.Prompt)
			} else {
				args = append(args, "-i", opts.Prompt)
			}
		}
		return args, nil

	case "claude":
		args := []string{"claude"}
		if opts.Model != "" {
			args = append(args, "--model", opts.Model)
		}
		if opts.Effort != "" {
			args = append(args, "--effort", opts.Effort)
		}
		if opts.Yolo {
			args = append(args, "--dangerously-skip-permissions")
		}
		if opts.Prompt != "" {
			if opts.Headless {
				args = append(args, "-p", opts.Prompt)
			} else {
				args = append(args, opts.Prompt)
			}
		}
		return args, nil

	case "codex":
		args := []string{"codex"}
		if opts.Headless {
			args = append(args, "exec")
		}
		if opts.Model != "" {
			args = append(args, "--model", opts.Model)
		}
		if opts.Effort != "" {
			args = append(args, "-c", "model_reasoning_effort="+opts.Effort)
		}
		if opts.Yolo {
			args = append(args, "--dangerously-bypass-approvals-and-sandbox")
		}
		if opts.Prompt != "" {
			args = append(args, opts.Prompt)
		}
		return args, nil

	case "alex", "alex-harness":
		args := []string{"alex-harness", "run", "--visual-qc"}
		if opts.Model != "" {
			args = append(args, "--model", opts.Model)
		}
		if opts.Effort != "" {
			args = append(args, "--thinking", opts.Effort)
		}
		if opts.Yolo {
			args = append(args, "--yolo")
		}
		if opts.Headless {
			args = append(args, "--headless")
		}
		if opts.PromptFile != "" {
			args = append(args, "--prompt-file", opts.PromptFile)
		} else if opts.Prompt != "" {
			args = append(args, "-p", opts.Prompt)
		}
		return args, nil

	case "omp":
		args := []string{"omp"}
		if opts.Profile != "" {
			args = append(args, "--profile", opts.Profile)
		}
		if opts.Model != "" {
			args = append(args, "--model", opts.Model)
		}
		if opts.Effort != "" {
			args = append(args, "--thinking", opts.Effort)
		}
		if opts.Yolo {
			args = append(args, "--auto-approve", "--approval-mode", "yolo")
		}
		if opts.Headless {
			args = append(args, "-p")
		}
		if opts.Prompt != "" {
			args = append(args, opts.Prompt)
		}
		return args, nil

	case "dsh":
		prof := opts.Profile
		if prof == "" {
			prof = opts.Model
		}
		if opts.Headless {
			prof = "headless"
		}
		if prof == "" {
			prof = "dsh-tui"
		}
		args := []string{"dsh", "--profile", prof}
		if prof == "headless" {
			if opts.Yolo {
				args = append(args, "--approval-policy", "never")
			}
			if opts.Prompt != "" {
				args = append(args, opts.Prompt)
			}
		} else if opts.Prompt != "" {
			args = append(args, "--", opts.Prompt)
		}
		return args, nil

	case "gemini":
		args := []string{"gemini"}
		if opts.Model != "" {
			args = append(args, "--model", opts.Model)
		}
		if opts.Yolo {
			args = append(args, "--yolo")
		}
		if opts.Prompt != "" {
			if opts.Headless {
				args = append(args, "-p", opts.Prompt)
			} else {
				args = append(args, "-i", opts.Prompt)
			}
		}
		return args, nil

	case "qwen", "qwen-code":
		if opts.Headless && strings.TrimSpace(opts.Prompt) == "" {
			return nil, fmt.Errorf("qwen headless mode requires a prompt")
		}
		args := []string{"qwen"}
		var cfg QwenSettings
		if opts.QwenSettings != nil {
			cfg = *opts.QwenSettings
		} else {
			workDir := strings.TrimSpace(opts.WorkDir)
			if workDir == "" {
				workDir, _ = os.Getwd()
			}
			cfg, _ = LoadEffectiveQwenSettings(workDir)
		}
		authType := resolveQwenSelectedAuthType(cfg)
		args = append(args, "--auth-type="+authType)
		if opts.Model != "" {
			args = append(args, "--model="+opts.Model)
		}
		if opts.Yolo {
			args = append(args, "--approval-mode=yolo")
		}
		if opts.Headless {
			args = append(args, "--prompt="+opts.Prompt)
		} else if opts.Prompt != "" {
			args = append(args, "--prompt-interactive="+opts.Prompt)
		}
		return args, nil

	default:
		if _, err := exec.LookPath(h); err != nil {
			return nil, fmt.Errorf("unknown harness %q (not found on PATH)", opts.Harness)
		}
		args := []string{h}
		if opts.Prompt != "" {
			args = append(args, opts.Prompt)
		}
		return args, nil
	}
}
