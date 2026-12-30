//go:build unix

package eval

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// A stand-in for npm. A scene builds if it has no src/broken.js and its packages contain three, which npm ci
// installs only if the scene asks for it.
const standInNpm = `#!/bin/sh
echo "$1 $(echo $npm_config_include) $(echo $NPM_CONFIG_INCLUDE)" >>"$NPM_LOG"
case "$1" in
ci) [ -z "$NPM_OFFLINE" ] || { echo "no network"; exit 1; }
	mkdir -p node_modules; ! grep -q '"three"' package.json || touch node_modules/three ;;
run) [ ! -e src/broken.js ] && [ -e node_modules/three ] || { echo "no build"; exit 1; } ;;
esac
`

// A scene that does not install or build has failed, whatever the reason seems to be: anything else that decides
// about it here could be answered by the scene, also by a Node that it brings along.
func TestNoBuildIsAlwaysAFailure(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	const every, noThree = "prod dev optional peer", `{"private":true,"devDependencies":{"vite":"8.4.1"}}`
	for name, c := range map[string]struct {
		offline bool
		files   map[string]string
		calls   string
	}{
		"no network":                  {offline: true, calls: "ci"},
		"a broken scene":              {files: map[string]string{"src/broken.js": ""}, calls: "ci run"},
		"a broken scene, installed":   {files: map[string]string{"src/broken.js": "", "node_modules/three": ""}, calls: "run"},
		"it dropped three":            {files: map[string]string{"package.json": noThree}, calls: "ci run"},
		"it dropped three, installed": {files: map[string]string{"package.json": noThree, "node_modules/vite": ""}, calls: "run"},
		"it brings an old Node":       {files: map[string]string{"src/broken.js": "", ".node-version": "18", "node_modules/.bin/node": "#!/bin/sh\necho v18.20.8\n"}, calls: "run"},
		"incomplete packages":         {files: map[string]string{"node_modules/vite": ""}, calls: "run"},
		"its own install command":     {files: map[string]string{"realism.json": `{"install":"exit 99","build":"npm run build","serve":"node serve.mjs","entry":"/"}`}},
	} {
		for _, older := range []bool{true, false} { // a run with an older pass, and a new one
			t.Run(fmt.Sprintf("%s, older=%v", name, older), func(t *testing.T) {
				bin, log := t.TempDir(), filepath.Join(t.TempDir(), "log")
				if err := os.WriteFile(filepath.Join(bin, "npm"), []byte(standInNpm), 0o755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("NPM_LOG", log)
				t.Setenv("npm_config_include", "peer") // a setting of the user
				if c.offline {
					t.Setenv("NPM_OFFLINE", "1")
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
				// As npm exec does it in the folder of the scene: its own tools come first.
				own := filepath.Join(workDir, "node_modules", ".bin")
				if _, ok := c.files["node_modules/.bin/node"]; ok {
					if err := os.Chmod(filepath.Join(own, "node"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("PATH", strings.Join([]string{own, bin, os.Getenv("PATH")}, string(os.PathListSeparator)))
				if err := st.SaveMeta(dir, runstore.RunMeta{ID: id, Task: task.ID, SuiteVersion: task.SuiteVersion, User: "u", Harness: "h", Model: "m"}); err != nil {
					t.Fatal(err)
				}
				if older {
					if err := st.SaveEval(dir, runstore.EvalReport{RunID: id, Passed: true}); err != nil {
						t.Fatal(err)
					}
					writeTexts(t, dir, map[string]string{"showcase.mp4": "old film", "screenshots/old.png": "old picture"})
				}

				pol := DefaultPolicy()
				pol.Gate = runstore.SeasonGate - 1
				rep, err := Run(t.Context(), st, id, Options{Policy: &pol})
				b, loadErr := st.Load(id)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				_, film := os.Stat(filepath.Join(dir, "showcase.mp4"))
				_, picture := os.Stat(filepath.Join(dir, "screenshots", "old.png"))
				if err != nil || rep.InstallExit+rep.BuildExit == 0 || b.Eval == nil || b.Eval.Passed || film == nil || picture == nil {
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
}
