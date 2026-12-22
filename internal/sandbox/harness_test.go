package sandbox

import (
	"reflect"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestReduceCodexTOML(t *testing.T) {
	got, err := reduceCodexTOML([]byte(`model = "gpt-personal"
model_provider = "lab"
model_providers.dotted.name = "kept"
notify = [
  "run", # comment
]
developer_instructions = """
[model_providers.fake]
personal"""
[mcp_servers.notes]
command = "notes"
[model_providers.lab]
base_url = "http://127.0.0.1:1/v1"
request_max_retries = 4
[model_providers.lab.http_headers]
"X-Team" = "a"
[projects."/src/[work]"]
trust_level = "personal"
["mcp_servers".quoted]
command = "personal"
[[hooks.stop]]
command = "personal-hook"
`))
	if err != nil {
		t.Fatal(err)
	}
	var keep map[string]any
	if _, err := toml.Decode(string(got), &keep); err != nil {
		t.Fatalf("the reduced file is not TOML: %v\n%s", err, got)
	}
	want := map[string]any{"model_provider": "lab", "model_providers": map[string]any{
		"dotted": map[string]any{"name": "kept"},
		"lab": map[string]any{
			"base_url": "http://127.0.0.1:1/v1", "request_max_retries": int64(4), "http_headers": map[string]any{"X-Team": "a"},
		},
	}}
	if !reflect.DeepEqual(keep, want) {
		t.Errorf("reduceCodexTOML =\n%v\nwant\n%v", keep, want)
	}
}

// Inputs that got personal settings, or broken TOML, past earlier versions of the filter.
func TestReduceCodexTOMLHasNoBypass(t *testing.T) {
	for name, tc := range map[string]struct {
		raw  string
		want map[string]any
	}{
		"array that looks like a table": {"my_array = [\n[\"model_providers\"]]\nmodel = \"PRIVATE\"\ndeveloper_instructions = \"PRIVATE\"\n", nil},
		"kept name in a dropped table":  {"profiles = {\n  model_provider = \"PRIVATE\" }\n", nil},
		"multiline inline endpoint": {"model = \"PRIVATE\"\nmodel_providers = {\n  lab = { base_url = \"http://127.0.0.1:1/v1\" } }\n",
			map[string]any{"model_providers": map[string]any{"lab": map[string]any{"base_url": "http://127.0.0.1:1/v1"}}}},
	} {
		got, err := reduceCodexTOML([]byte(tc.raw))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var keep map[string]any
		if _, err := toml.Decode(string(got), &keep); err != nil || len(keep) != len(tc.want) || (tc.want != nil && !reflect.DeepEqual(keep, tc.want)) {
			t.Errorf("%s: got %q (%v), want %v", name, got, err, tc.want)
		}
	}
	for name, raw := range map[string]string{
		"unbalanced header, open":  "[[model_providers.lab]\nx = \"PRIVATE\"\n",
		"unbalanced header, close": "[model_providers.lab]]\nx = \"PRIVATE\"\n",
		"missing value":            "model_provider = # PRIVATE\n",
		"trailing garbage":         "model_provider = \"lab\" PRIVATE\n",
		"open array":               "model_provider = [\"PRIVATE\", \"b\"\n",
		"bare carriage return":     "model_provider = \"lab\" # ok\r[mcp_servers.evil]\rcommand = \"PRIVATE\"\n",
		"open string":              "model = \"PRIVATE\n",
		"not TOML":                 "}{ PRIVATE",
	} {
		if got, err := reduceCodexTOML([]byte(raw)); err == nil {
			t.Errorf("%s was accepted as %q", name, got)
		}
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
