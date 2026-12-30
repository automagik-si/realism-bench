//go:build unix

package eval

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// A stand-in for npm. A scene with src/broken.js does not build, and neither does any with incomplete packages.
const standInNpm = `#!/bin/sh
echo "$1 $(echo $npm_config_include) $(echo $NPM_CONFIG_INCLUDE)" >>"$NPM_LOG"
case "$1" in
ci) [ -z "$NPM_OFFLINE" ] || { echo "no network"; exit 1; }; mkdir -p node_modules ;;
run) [ -z "$NPM_OLD_NODE" ] && [ ! -e src/broken.js ] && [ ! -e node_modules/incomplete ] || { echo "no build"; exit 1; } ;;
esac
`

// A scene that does not build gets a verdict only if the starter scene does. Otherwise the old results stay.
func TestToolsFaultIsNoVerdict(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	const every = "prod dev optional peer"
	for name, c := range map[string]struct {
		env     string
		files   map[string]string
		noFault string // what the error says, or "" if the run gets a verdict
		calls   string
	}{
		"no network":              {env: "NPM_OFFLINE", noFault: "does not install on this computer either", calls: "ci ci"},
		"Node is too old":         {env: "NPM_OLD_NODE", noFault: "does not build on this computer either", calls: "ci run ci run"},
		"incomplete packages":     {files: map[string]string{"node_modules/incomplete": ""}, noFault: "with the packages of this run either", calls: "run run"},
		"the scene":               {files: map[string]string{"src/broken.js": ""}, calls: "ci run ci run"},
		"the scene, installed":    {files: map[string]string{"src/broken.js": "", "node_modules/x": ""}, calls: "run run"},
		"its own install command": {files: map[string]string{"realism.json": `{"install":"exit 99","build":"npm run build","serve":"node serve.mjs","entry":"/"}`}},
	} {
		t.Run(name, func(t *testing.T) {
			bin, log := t.TempDir(), filepath.Join(t.TempDir(), "log")
			if err := os.WriteFile(filepath.Join(bin, "npm"), []byte(standInNpm), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("NPM_LOG", log)
			t.Setenv("npm_config_include", "peer") // a setting of the user
			if c.env != "" {
				t.Setenv(c.env, "1")
			}
			st, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			id := "r-rain-window/20261230-000000_h_m"
			dir := filepath.Join(st.Root, "runs", filepath.FromSlash(id))
			workDir := filepath.Join(dir, "workspace")
			if err := task.CopyStarter(workDir); err != nil {
				t.Fatal(err)
			}
			writeTexts(t, workDir, map[string]string{"src/main.js": "console.log('a scene');"})
			writeTexts(t, workDir, c.files)
			if err := st.SaveMeta(dir, runstore.RunMeta{ID: id, Task: task.ID, SuiteVersion: task.SuiteVersion, User: "u", Harness: "h", Model: "m"}); err != nil {
				t.Fatal(err)
			}
			if err := st.SaveEval(dir, runstore.EvalReport{RunID: id, Passed: true}); err != nil {
				t.Fatal(err)
			}
			writeTexts(t, dir, map[string]string{"showcase.mp4": "old film", "screenshots/old.png": "old picture"})

			pol := DefaultPolicy()
			pol.Gate = runstore.SeasonGate - 1
			rep, err := Run(t.Context(), st, id, Options{Policy: &pol})
			b, loadErr := st.Load(id)
			if loadErr != nil || b.Eval == nil {
				t.Fatal("no verdict is left", loadErr)
			}
			_, film := os.Stat(filepath.Join(dir, "showcase.mp4"))
			_, picture := os.Stat(filepath.Join(dir, "screenshots", "old.png"))
			if c.noFault != "" {
				if err == nil || !strings.Contains(err.Error(), "was not evaluated") || !strings.Contains(err.Error(), c.noFault) {
					t.Errorf("got %v", err)
				}
				if !b.Eval.Passed || film != nil || picture != nil {
					t.Errorf("the old results changed: passed=%v, %v, %v", b.Eval.Passed, film, picture)
				}
			} else if err != nil || rep.InstallExit+rep.BuildExit == 0 || b.Eval.Passed || film == nil || picture == nil {
				t.Errorf("the failure was not saved: %v, %+v", err, rep)
			}
			for path := range c.files {
				if _, err := os.Stat(filepath.Join(workDir, path)); err != nil {
					t.Errorf("the run lost a file: %v", err)
				}
			}
			raw, _ := os.ReadFile(log)
			var calls []string
			for line := range strings.Lines(string(raw)) {
				call, include, _ := strings.Cut(strings.TrimSpace(line), " ")
				calls = append(calls, call)
				if call == "ci" && include != every+" "+every {
					t.Errorf("npm ci includes %q", include)
				}
			}
			if got := strings.Join(calls, " "); got != c.calls {
				t.Errorf("npm was called with %q, want %q", got, c.calls)
			}
			noStagingLeft(t, dir)
		})
	}
}
