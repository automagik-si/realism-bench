package sandbox

import (
	"strings"
	"testing"
)

func TestReduceCodexTOML(t *testing.T) {
	got, err := reduceCodexTOML([]byte(`model = "gpt-personal"
model_provider = "lab"
notify = ["run", "a#b"] # comment
model_providers.dotted.name = "kept"
[mcp_servers.notes]
command = "notes"
[model_providers.lab] # endpoint
base_url = "http://127.0.0.1:1/v1"
[model_providers.lab.http_headers]
X-Team = "a"
[[hooks.stop]]
command = "personal-hook"
[agents.worker]
model = "gpt-other"
`))
	if err != nil {
		t.Fatal(err)
	}
	want := `model_provider = "lab"
model_providers.dotted.name = "kept"
[model_providers.lab] # endpoint
base_url = "http://127.0.0.1:1/v1"
[model_providers.lab.http_headers]
X-Team = "a"
`
	if string(got) != want {
		t.Errorf("reduceCodexTOML =\n%s\nwant\n%s", got, want)
	}
}

// Anything the filter does not fully understand has to stop the run: a table it misses could
// carry personal settings into the sandbox.
func TestReduceCodexTOMLFailsClosed(t *testing.T) {
	const kept = "[model_providers.lab]\nbase_url = \"http://127.0.0.1:1/v1\"\n"
	for name, raw := range map[string]string{
		"escaped table":    kept + "[\"mcp\\u005fservers\".notes]\ncommand = \"x\"\n",
		"multiline string": "developer_instructions = \"\"\"\n[model_providers.x]\nPRIVATE\n\"\"\"\n",
		"literal string":   "developer_instructions = '''\n[model_providers.x]\n'''\n",
		"multiline array":  "notify = [\n  \"a\",\n]\n",
		"open string":      "model = \"gpt\n",
		"no value":         "model_provider\n",
		"garbage":          "}{ not toml",
		"escaped quote":    "model = \"a\\\"\n[model_providers.x]\n",
	} {
		if got, err := reduceCodexTOML([]byte(raw)); err == nil {
			t.Errorf("%s was accepted as\n%s", name, got)
		}
	}
	got, err := reduceCodexTOML([]byte(kept + `[projects."/src/[work]"] # [model_providers.x]
trust_level = "PRIVATE"
["mcp_servers".notes]
"quoted-1.0" = "PRIVATE"
`))
	if err != nil || string(got) != kept {
		t.Errorf("quoted names: %v\n%s", err, got)
	}
}

func TestReduceJSONSettings(t *testing.T) {
	got, err := keepJSON("env", "apiKeyHelper")([]byte(`{
  // personal
  "model": "opus", "hooks": {"Stop": []}, "apiKeyHelper": "/bin/key",
  "env": {"CLAUDE_CODE_SUBAGENT_MODEL": "opus", "ANTHROPIC_BASE_URL": "http://gw"},
}`))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"apiKeyHelper":"/bin/key","env":{"ANTHROPIC_BASE_URL":"http://gw"}}`; string(got) != want {
		t.Errorf("keepJSON = %s, want %s", got, want)
	}
	if _, err := keepJSON()([]byte("{broken")); err == nil {
		t.Error("an unreadable settings file must stop the run, not pass through")
	}
}

func TestParseModeAndBinds(t *testing.T) {
	t.Setenv(ModeEnv, "")
	t.Setenv(BindEnv, "")
	if m, err := ParseMode(""); err != nil || m != Auto {
		t.Errorf("default mode = %q, %v", m, err)
	}
	if _, err := ParseMode("maybe"); err == nil {
		t.Error("an unknown mode was accepted")
	}
	dir := t.TempDir()
	b, err := ParseBinds("~/,"+dir+":rw", dir)
	if err != nil || len(b) != 2 || b[0].Writable || !b[1].Writable || b[1].Path != dir {
		t.Errorf("ParseBinds = %+v, %v", b, err)
	}
	if _, err := ParseBinds("relative/path", dir); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("relative bind: %v", err)
	}
}
