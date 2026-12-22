package sandbox

import (
	"strings"
	"testing"
)

func TestReduceCodexTOML(t *testing.T) {
	got, err := reduceCodexTOML([]byte(`model = "gpt-personal"
model_provider = "lab"
notify = [
  "run",
]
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
[model_providers.lab] # endpoint
base_url = "http://127.0.0.1:1/v1"
[model_providers.lab.http_headers]
X-Team = "a"
`
	if string(got) != want {
		t.Errorf("reduceCodexTOML =\n%s\nwant\n%s", got, want)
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
