//go:build unix

package eval

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// Stand-ins. A scene builds if it has no src/broken.js and its packages contain three, which npm ci installs only
// if the scene asks for it. The Node is too old in a folder with a .node-version, as with some version managers.
const (
	standInNpm = `#!/bin/sh
echo "$1 $(echo $npm_config_include) $(echo $NPM_CONFIG_INCLUDE)" >>"$NPM_LOG"
case "$1" in
ci) [ -z "$NPM_OFFLINE" ] || { echo "no network"; exit 1; }
	mkdir -p node_modules; ! grep -q '"three"' package.json || touch node_modules/three ;;
run) [ ! -e src/broken.js ] && [ -e node_modules/three ] || { echo "no build"; exit 1; } ;;
esac
`
	standInNode = `#!/bin/sh
[ "$NODE_IS" != none ] || { echo "node: not found"; exit 127; }
[ ! -e .node-version ] || NODE_IS=v18.20.8
echo "$NODE_IS"
`
)

// Only a Node that is missing or too old for every scene leaves a run without a verdict, and its old results where
// they are. A scene that does not install or build has failed, whatever it did to its packages.
func TestOnlyTheNodeOfTheMachineIsNoVerdict(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	const every, noThree = "prod dev optional peer", `{"private":true,"devDependencies":{"vite":"8.4.1"}}`
	for name, c := range map[string]struct {
		node    string // v22.12.0 if empty
		offline bool
		files   map[string]string
		noFault string // what the error says, or "" if the run gets a verdict
		calls   string
	}{
		"no Node":                     {node: "none", noFault: "Node does not start"},
		"Node 18":                     {node: "v18.20.8", noFault: "this computer has Node v18.20.8"},
		"Node 20.18":                  {node: "v20.18.3", noFault: "this computer has Node v20.18.3"},
		"Node 21":                     {node: "v21.7.3", noFault: "this computer has Node v21.7.3"},
		"Node 22.11":                  {node: "v22.11.0", noFault: "this computer has Node v22.11.0"},
		"Node 18 and a broken scene":  {node: "v18.20.8", files: map[string]string{"src/broken.js": ""}, noFault: "this computer has Node v18.20.8"},
		"Node 20.19":                  {node: "v20.19.0", files: map[string]string{"src/broken.js": ""}, calls: "ci run"},
		"Node 24":                     {node: "v24.0.0", files: map[string]string{"src/broken.js": ""}, calls: "ci run"},
		"an unknown Node":             {node: "something", files: map[string]string{"src/broken.js": ""}, calls: "ci run"},
		"the scene asks for Node 18":  {files: map[string]string{"src/broken.js": "", ".node-version": "18"}, calls: "ci run"},
		"no network":                  {offline: true, calls: "ci"},
		"a broken scene":              {files: map[string]string{"src/broken.js": ""}, calls: "ci run"},
		"a broken scene, installed":   {files: map[string]string{"src/broken.js": "", "node_modules/three": ""}, calls: "run"},
		"it dropped three":            {files: map[string]string{"package.json": noThree}, calls: "ci run"},
		"it dropped three, installed": {files: map[string]string{"package.json": noThree, "node_modules/vite": ""}, calls: "run"},
		"incomplete packages":         {files: map[string]string{"node_modules/vite": ""}, calls: "run"},
		"its own install command":     {files: map[string]string{"realism.json": `{"install":"exit 99","build":"npm run build","serve":"node serve.mjs","entry":"/"}`}},
	} {
		for _, older := range []bool{true, false} { // a run with an older pass, and a new one
			t.Run(fmt.Sprintf("%s, older=%v", name, older), func(t *testing.T) {
				bin, log := t.TempDir(), filepath.Join(t.TempDir(), "log")
				for tool, script := range map[string]string{"npm": standInNpm, "node": standInNode} {
					if err := os.WriteFile(filepath.Join(bin, tool), []byte(script), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
				t.Setenv("NPM_LOG", log)
				t.Setenv("npm_config_include", "peer") // a setting of the user
				t.Setenv("NODE_IS", cmp.Or(c.node, "v22.12.0"))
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
				if c.noFault != "" {
					if err == nil || !strings.Contains(err.Error(), "was not evaluated") || !strings.Contains(err.Error(), c.noFault) {
						t.Errorf("got %v", err)
					}
					if (b.Eval != nil) != older || older && (!b.Eval.Passed || film != nil || picture != nil) {
						t.Errorf("the old results changed: %+v, %v, %v", b.Eval, film, picture)
					}
				} else if err != nil || rep.InstallExit+rep.BuildExit == 0 || b.Eval == nil || b.Eval.Passed || film == nil || picture == nil {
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
