package runner

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/automagik-si/realism-bench/v2/internal/config"
	"github.com/automagik-si/realism-bench/v2/internal/sandbox"
)

// resolveSandbox decides whether this run is sandboxed and says so whenever it is not.
func resolveSandbox(req RunRequest) (bool, []sandbox.Bind, error) {
	mode, err := sandbox.ParseMode(req.Sandbox)
	if err != nil {
		return false, nil, err
	}
	const exposed = "it can read other runs, judge rubrics and your submit token"
	if req.Harness == "manual" {
		fmt.Fprintf(os.Stderr, "WARN: a manual run is never sandboxed; the agent you start runs as you, so %s\n", exposed)
		return false, nil, nil
	}
	enabled, err := sandbox.Resolve(mode)
	if err != nil {
		return false, nil, err
	}
	if !enabled {
		fmt.Fprintf(os.Stderr, "WARN: the agent is NOT sandboxed (--sandbox=%s); %s\n", mode, exposed)
		return false, nil, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false, nil, err
	}
	binds, err := sandbox.ParseBinds(req.SandboxBind, home)
	if err != nil {
		return false, nil, err
	}
	fmt.Println("▶ Agent sandbox: on (bubblewrap)")
	return true, binds, nil
}

// agentEnvKeep are the only REALISM_BENCH_*/LMARK_* variables an agent inherits: `shot` and
// `check` need them to start Chrome.
var agentEnvKeep = map[string]bool{
	"REALISM_BENCH_CHROME": true, "LMARK_CHROME": true, "REALISM_BENCH_SW_GL": true,
}

// agentBaseEnv drops this program's own variables, which can hold submit tokens and OAuth
// secrets, and any variable carrying the stored cloud token.
func agentBaseEnv(environ []string, cloudToken string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		key, val, _ := strings.Cut(kv, "=")
		own := strings.HasPrefix(key, "REALISM_BENCH_") || strings.HasPrefix(key, "LMARK_") ||
			key == "REALISM_VLLM_METRICS" // older alias; the URL can hold a password
		if (own && !agentEnvKeep[key]) || (cloudToken != "" && strings.Contains(val, cloudToken)) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// storedCloudToken reads the submit token from the store's config.json, if there is one.
func storedCloudToken(storeRoot string) string {
	var c config.Config
	if raw, err := os.ReadFile(filepath.Join(storeRoot, "config.json")); err == nil {
		_ = json.Unmarshal(raw, &c)
	}
	return strings.TrimSpace(c.CloudToken)
}

// dirsOutside returns the directories that are not inside workDir.
func dirsOutside(workDir string, dirs []string) []string {
	var out []string
	for _, d := range dirs {
		rel, err := filepath.Rel(workDir, d)
		if filepath.IsAbs(d) && (err != nil || rel == ".." || strings.HasPrefix(rel, "../")) {
			out = append(out, d)
		}
	}
	return out
}
