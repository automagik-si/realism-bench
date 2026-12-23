package eval

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/seasons"
)

// Each scene passes the first gate and fails exactly one check of the season gate.
func TestLiveChromeSeasonGate(t *testing.T) {
	const checks = "zero_asset motion determinism parity"
	for _, tc := range []struct{ name, code, fails, reason string }{
		{name: "good scene"},
		// Two published scenes also depend on the number of frames before. This one passes the first gate for
		// certain, because that never seeks to one other moment three times in a row.
		{"another picture after three other frames", `
let last = -1, others = 0;
api.seek = (t, o) => {
  others = t === last ? others + 1 : t === 2 ? others : 1; // seeks to one and the same other moment
  last = t === 2 ? -1 : t;
  renderer.toneMappingExposure = t === 2 && others >= 3 ? 1.6 : 1.05;
  return seek(t, o);
};`, "determinism", "determinism failed: t=2.00 shows another picture after one more drawn frame: max tile MAE "},
		{"play throws", `api.play = (from) => { play(from); throw new Error('no sound'); };`,
			"parity", "live playback against seek(t) could not be measured: play(): js exception: Error: no sound"},
		{"seek one frame further throws", `api.seek = async (t, o) => { if (Math.abs(t - 5 - 1 / 30) < 1e-4) throw new Error('no such frame'); return seek(t, o); };`,
			"motion", "motion could not be measured: one frame after t=5.00: seek(5.03): js exception: Error: no such frame"},
		{"seek one frame further hangs", `api.seek = async (t, o) => { if (Math.abs(t - 5 - 1 / 30) < 1e-4) await new Promise(() => {}); return seek(t, o); };`,
			"motion", "motion could not be measured one frame after t=5.00: seek(5.03): cdp Runtime.evaluate timeout"},
		{"path into node_modules", `import { clamp } from '../node_modules/three/src/math/MathUtils.js'; clamp(0, 0, 0);`,
			"zero_asset", "import policy violation: src/main.js: path into node_modules (three): import packages by their name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, workDir := lossyScene(t, tc.code)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			for _, gate := range []int{runstore.FirstGate, runstore.SeasonGate} {
				pol := DefaultPolicy()
				pol.Gate = gate
				if strings.Contains(tc.name, "hangs") {
					pol.SeekRandomTimeout = 3 * time.Second
				}
				rep, err := Check(ctx, workDir, CheckOptions{TaskID: task.ID, Width: 640, Height: 360, Policy: &pol})
				if err != nil {
					t.Fatal(err)
				}
				if rep.GateVersion != gate {
					t.Errorf("the report names gate %d, want %d", rep.GateVersion, gate)
				}
				if gate == runstore.FirstGate || tc.fails == "" {
					if !rep.Passed {
						t.Errorf("gate %d: failed: %s", gate, rep.FailureReason)
					}
					continue
				}
				if rep.Passed || !strings.HasPrefix(rep.FailureReason, tc.reason) {
					t.Errorf("gate %d: passed=%v reason=%q, want %q", gate, rep.Passed, rep.FailureReason, tc.reason)
				}
				for i, ok := range []*bool{rep.ZeroAssetOK, rep.MotionOK, rep.DeterminismOK, rep.ParityOK, rep.RailOK, rep.OffRailOK, rep.CounterfactualOK, rep.ReloadOK, rep.SeedSensitiveOK} {
					name := append(strings.Fields(checks), "rail", "offrail", "counterfactual", "reload", "seed")[i]
					ended := strings.Contains(tc.name, "hangs") && ok == nil // a timeout ends the checks
					if !ended && (ok == nil || *ok == (name == tc.fails)) {
						t.Errorf("gate %d: wrong result of %s", gate, name)
					}
				}
			}
		})
	}
}

func TestPackagePaths(t *testing.T) {
	const three = `{"dependencies":{"three":"0.187.0"},"devDependencies":{"vite":"8.4.1"}}`
	for _, tc := range []struct{ name, file, code, broken string }{
		{"by name", "src/main.js", "import * as THREE from 'three';\nimport { Pass } from 'three/addons/postprocessing/Pass.js';\nimport { a } from './a.js?x#y';", ""},
		{"minified by name", "src/main.js", `import*as T from"three";import{a}from"./a.js";`, ""},
		{"in a comment", "src/main.js", "// see node_modules/three/build\n/* import '../node_modules/x/y.js' */", ""},
		{"in an HTML comment", "index.html", "<!-- node_modules/x --><script type=module src=./src/main.js></script>", ""},
		{"tool of the author", "tools/look.cjs", "const fs = require('fs');", ""},
		{"alias to the allowed package", "vite.config.js", "export default { resolve: { alias: { lights: 'node_modules/three/examples/jsm/lights' } } };", ""},
		{"build tools", "vite.config.js", "import { defineConfig } from 'vite'; import path from 'node:path';", ""},

		{"relative path", "src/a/b.js", "import { x } from '../../node_modules/postprocessing/build/index.js';", "path into node_modules (postprocessing)"},
		{"path from the root", "src/main.js", "import x from '/node_modules/@scope/pkg/index.js';", "path into node_modules (@scope/pkg)"},
		{"path to three", "src/main.js", "export * from '../node_modules/three/build/three.module.js';", "path into node_modules (three)"},
		{"dynamic import", "src/main.js", "await import('../node_modules/x/y.js');", "path into node_modules (x)"},
		{"glob import", "src/main.js", "const m = import.meta.glob('../node_modules/x/*.js');", "path into node_modules (x)"},
		{"typed module", "src/x.mts", "import '../node_modules/x/y.js';", "path into node_modules (x)"},
		{"script of the page", "index.html", `<script type="module" src="./node_modules/x/y.js"></script>`, "path into node_modules (x)"},
		{"code in the page", "index.html", `<script type="module">import { x } from "postprocessing";</script>`, `disallowed import "postprocessing"`},
		{"style", "src/a.css", `@import "../node_modules/x/y.css";`, "path into node_modules (x)"},
		{"alias", "vite.config.js", "export default { resolve: { alias: { fx: 'node_modules/postprocessing' } } };", "path into node_modules (postprocessing)"},
		{"minified", "src/main.js", `import{x}from"postprocessing";`, `disallowed import "postprocessing"`},
		{"escaped", "src/main.js", `import x from '../\u006eode_modules/x/y.js';`, "import with an escaped name"},
		{"CommonJS file", "src/main.js", "import x from './x.cjs';", "import of a CommonJS file"},
		{"not declared", "src/main.js", "import * as THREE from 'three';", "import of three, which package.json does not list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			pkg := three
			if tc.name == "not declared" {
				pkg = "{}"
			}
			for file, text := range map[string]string{"package.json": pkg, tc.file: tc.code} {
				path := filepath.Join(dir, filepath.FromSlash(file))
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			pol := DefaultPolicy()
			pol.Gate = runstore.SeasonGate
			got := AuditScene(dir, pol).ImportViolations
			if tc.broken == "" {
				if len(got) > 0 {
					t.Errorf("refused: %q", got)
				}
			} else if len(got) != 1 || !strings.HasPrefix(got[0], tc.file+": "+tc.broken) {
				t.Errorf("got %q, want only %q", got, tc.broken)
			}
			pol.Gate = runstore.FirstGate
			if old := AuditScene(dir, pol).ImportViolations; len(old) > 0 {
				t.Errorf("the first gate changed: %q", old)
			}
		})
	}
}

func TestLinksIntoNodeModules(t *testing.T) {
	dir := t.TempDir()
	write := func(name string) {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"package.json", "node_modules/x/y.js", "src/own.js"} {
		write(name)
	}
	for link, target := range map[string]string{"src/x.js": "../node_modules/x/y.js", "src/lib": "../node_modules/x", "src/out.js": filepath.Join(t.TempDir()), "src/same.js": "own.js"} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Skip("no links here:", err)
		}
	}
	pol := DefaultPolicy()
	pol.Gate = runstore.SeasonGate
	got := AuditScene(dir, pol).ImportViolations
	slices.Sort(got)
	const why = ": link to a file outside the source of the scene"
	if want := []string{"src/lib" + why, "src/out.js" + why, "src/x.js" + why}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// The start of a run decides its gate, whenever it is evaluated. Without an opening nothing changes.
func TestRunKeepsTheGateOfItsStart(t *testing.T) {
	old := seasons.Current
	t.Cleanup(func() { seasons.Current = old })
	opens := time.Now().Add(-time.Hour).UTC()
	for _, tc := range []struct {
		name, suite string
		open        bool
		start       time.Time
		gate        int
	}{
		{"no opening", "2.0", false, opens.Add(time.Minute), runstore.FirstGate},
		{"started before it", "2.0", true, opens.Add(-time.Second), runstore.FirstGate},
		{"started at it", "2.0", true, opens, runstore.SeasonGate},
		{"no start time", "2.0", true, time.Time{}, runstore.FirstGate},
		{"suite 1.0", "1.0", true, opens.Add(time.Minute), runstore.FirstGate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seasons.Current.OpensAt = nil
			if tc.open {
				seasons.Current.OpensAt = &opens
			}
			st, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			id := "r-rain-window/20261223-000000_h_m"
			dir := filepath.Join(st.Root, "runs", filepath.FromSlash(id))
			if err := os.MkdirAll(filepath.Join(dir, "workspace"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := st.SaveMeta(dir, runstore.RunMeta{ID: id, Task: "r-rain-window", SuiteVersion: tc.suite, StartedAt: tc.start, User: "u", Harness: "h", Model: "m"}); err != nil {
				t.Fatal(err)
			}
			// The settings file is broken, so the evaluation ends at once.
			if err := os.WriteFile(filepath.Join(dir, "workspace", "realism.json"), []byte("{"), 0o644); err != nil {
				t.Fatal(err)
			}
			rep, err := Run(context.Background(), st, id, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if rep.GateVersion != tc.gate {
				t.Errorf("gate %d, want %d (%s)", rep.GateVersion, tc.gate, rep.FailureReason)
			}
		})
	}
}
