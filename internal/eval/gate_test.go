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

// Each scene passes the first gate. It also passes the season gate, or fails exactly one check of it.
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
		{name: "async renderer", code: `
api.seek = async (t, o) => { await new Promise((r) => setTimeout(r, 5)); await seek(t, o); };
api.setCamera = async (...pose) => { await new Promise((r) => setTimeout(r, 5)); await setCamera(...pose); };`},
		{name: "refuses calls while it is busy", code: `
let busy = false;
const alone = (draw) => async (...args) => {
  if (busy) throw new Error('concurrent call');
  busy = true;
  try { await draw(...args); } finally { busy = false; }
};
api.seek = alone(seek);
api.setCamera = alone(setCamera);`},
		{name: "draws on the next frame", code: `
const later = (draw) => (...args) => new Promise((done, failed) => requestAnimationFrame(() => draw(...args).then(done, failed)));
api.seek = later(seek);
api.setCamera = later(setCamera);`},
		{name: "temporal antialiasing with a reset", code: `
const flat = document.createElement('canvas'), pen = flat.getContext('2d', { willReadFrequently: true }); // shows the mean of 4 frames
flat.style.cssText = 'position:fixed;inset:0;width:100%;height:100%';
document.body.append(flat);
const mean = (draw) => async (...args) => {
  const [w, h] = [canvas.width, canvas.height];
  Object.assign(flat, { width: w, height: h });
  const sum = new Float32Array(w * h * 4);
  for (const [x, y] of [[-1, -3], [3, -1], [1, 3], [-3, 1]]) {
    camera.setViewOffset(w, h, x / 16, y / 16, w, h);
    const drawn = draw(...args);
    pen.drawImage(canvas, 0, 0);
    pen.getImageData(0, 0, w, h).data.forEach((v, i) => { sum[i] += v / 4; });
    await drawn;
  }
  pen.putImageData(new ImageData(Uint8ClampedArray.from(sum), w, h), 0, 0);
  camera.clearViewOffset();
};
api.seek = mean(seek);
api.setCamera = mean(setCamera);
const copy = () => { // the loop of the scene has drawn before in the same frame
  if (api.info().playing) { pen.drawImage(canvas, 0, 0); requestAnimationFrame(copy); }
};
api.play = (from) => { play(from); requestAnimationFrame(copy); };`},
		// It draws only the last call before a frame. So a check that does not wait for each call sees nothing.
		{"feedback on the next frame", `
let wanted, done, before = 0;
const last = (draw, light) => (...args) => {
  wanted = () => { renderer.toneMappingExposure = 1.05 + before; before = light(...args); return draw(...args); };
  return done ??= new Promise((ready) => requestAnimationFrame(() => { done = undefined; ready(wanted()); }));
};
const third = railData.duration_s / 3;
api.seek = last(seek, (t) => (Math.abs(t - 2 - third) < 1e-3 ? 0.5 : 0)); // a moment that the first gate never draws
api.setCamera = last(setCamera, () => 0);`, "determinism", "determinism failed: t=2.00 shows another picture drawn twice in a row: max tile MAE "},
		{"feedback of a free view", `
let free = false;
api.setCamera = (...pose) => { free = true; return setCamera(...pose); };
api.seek = (t, o) => { renderer.toneMappingExposure = free && t === 2 ? 1.6 : 1.05; free = false; return seek(t, o); };`,
			"determinism", "determinism failed: t=2.00 shows another picture after a frame from beside the path: max tile MAE "},
		{"play hangs", `api.play = (from) => { play(from); const end = performance.now() + 4000; while (performance.now() < end); };`,
			"parity", "live playback against seek(t) could not be measured: play(): cdp Runtime.evaluate timeout"},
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
			gates := []int{runstore.FirstGate, runstore.SeasonGate}
			if tc.fails == "" {
				gates = gates[1:] // the season gate has every check of the first
			}
			for _, gate := range gates {
				pol := DefaultPolicy()
				pol.Gate = gate
				if strings.HasPrefix(tc.name, "seek") && strings.HasSuffix(tc.name, "hangs") {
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
		{"aliases of a scene", "vite.config.mts", `import { defineConfig } from 'vite'; import path from 'node:path';
			export default defineConfig({ resolve: { alias: { '@': path.resolve(__dirname, 'src'), '/lib': '/src/lib', './x.js': './src/x.js',
			three: path.resolve(__dirname, 'node_modules/three'), 'three/addons': 'three/examples/jsm', './pass.js': 'three/addons/postprocessing/Pass.js' } } });`, ""},
		{"a list of aliases", "vite.config.ts", "export default { resolve: { alias: [{ find: '@', replacement: './src' }, { find: 'three', replacement: 'node_modules/three/build/three.module.js' }] } };", ""},
		// Nothing can import these by their name, see the import check.
		{"an alias that no import may use", "vite.config.js", "export default { resolve: { alias: { fx: 'node_modules/postprocessing' } } };", ""},
		{"a folder name in the settings", "vite.config.js", "export default { build: { rollupOptions: { output: { manualChunks: (id) => (id.includes('node_modules/vite') ? 'a' : 'b') } } } };", ""},
		{"shader with a comment", "src/main.js", "const frag = `\n// import noise from \"simplex\"\nvoid main() { float x = 1. / 2.; }\n`;", ""},
		{"text with an import", "src/main.js", `const a = "cannot import 'foo'", b = "we import values from 'rail.json'", c = "this effect will require('webgl2')", d = "see ../node_modules/x/y.js";`, ""},
		{"a method called require", "src/main.js", "const o = { require(k) { return k; }, import: 1 }; o.require('canvas'); o?.require('canvas'); class A { #import = 1; }", ""},
		{"a function called require", "src/main.js", "function require(k) { return k; }\nrequire('canvas');", ""},
		{"a pattern with a quote", "src/main.js", `const clean = (s) => s.replace(/['"]/g, '').replace(/import "x"/, ''); if (clean) /require('y')/.test('');`, ""},
		{"text of a page", "index.html", `<script type="module" src="./src/main.js">
			</script><script type="module">// see node_modules/three/build
			import './src/a.js';</script><p>node_modules/x and import "y"</p>`, ""},
		{"test page of the author", "tools/look.html", `<script type="module" src="../node_modules/three/build/three.module.js"></script>`, ""},
		{"style of a scene", "src/a.css", `/* @import "../node_modules/x/y.css" */ @import url(./b.css) layer(x); body { background: url("//a/b"); }`, ""},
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
		{"style after an address", "src/a.css", `@import url(http://a) layer(x); @import "../node_modules/x/y.css";`, "path into node_modules (x)"},
		{"style in the page", "index.html", `<style>@import url(node_modules/x/y.css);</style>`, "path into node_modules (x)"},
		{"glob over packages", "src/main.js", "import.meta.glob(['./a/*.js', '../node_modules/*/index.js'], { eager: true });", "path into node_modules (../node_modules/*/index.js)"},
		{"address of a file", "src/main.js", "new URL('../node_modules/x/y.js', import.meta.url);", "path into node_modules (x)"},
		{"after a shader", "src/main.js", "const f = `${`// '`} /* `; import x from '../node_modules/x/y.js';", "path into node_modules (x)"},
		{"after a pattern", "src/main.js", "const r = a / 2, q = /[/'\"`]/; import x from '../node_modules/x/y.js';", "path into node_modules (x)"},
		{"quoted name", "src/main.js", `import { "default" as pp } from "postprocessing";`, `disallowed import "postprocessing"`},
		{"quoted export", "src/main.js", `export { a as "b" } from "postprocessing";`, `disallowed import "postprocessing"`},
		{"require", "src/main.js", "const x = require('postprocessing'); { const require = 1; }", `disallowed import "postprocessing"`},
		{"alias for a path", "vite.config.js", "export default { resolve: { alias: { './fx.js': 'node_modules/postprocessing/build/index.js' } } };", "alias to a path into node_modules (postprocessing)"},
		{"alias by name", "vite.config.mts", "export default { resolve: { alias: { './fx.js': 'postprocessing' } } };", `alias to a disallowed import "postprocessing"`},
		{"alias of three", "vite.config.js", "const alias = { three: 'postprocessing' }; export default { resolve: { alias } };", `alias to a disallowed import "postprocessing"`},
		{"alias to a banned addon", "vite.config.js", "export default { resolve: { alias: { './l.js': 'three/addons/loaders/GLTFLoader.js' } } };", `alias to a banned addon "three/addons/loaders/GLTFLoader.js"`},
		{"alias to the file of a banned addon", "vite.config.js", "export default { resolve: { alias: [{ find: './l.js', replacement: path.resolve('node_modules/three/examples/jsm/loaders/GLTFLoader.js') }] } };", `alias to a banned addon "three/addons/loaders/GLTFLoader.js"`},
		{"alias to all addons", "vite.config.js", "export default { resolve: { alias: { './lib': 'three/examples/jsm' } } };", `alias to a disallowed import "three/addons"`},
		{"alias by a pattern", "vite.config.js", "export default { resolve: { alias: [{ find: /^x$/, replacement: 'node_modules/x' }] } };", "alias to a path into node_modules (x)"},
		{"CommonJS script of the page", "index.html", `<script type="module" src="./src/helper.cjs"></script>`, "import of a CommonJS file"},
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

// A link in the file system is a violation only if an import goes through it. Folders with packages are often links.
func TestImportsThroughLinks(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(outside, "x", "y.js"), "")
	write(filepath.Join(dir, "package.json"), "{}")
	write(filepath.Join(dir, "src", "own.js"), "")
	for link, target := range map[string]string{
		"node_modules": outside, ".git": outside, "dist": outside, "docs": outside, "src/unused.js": filepath.Join(outside, "x", "y.js"), "src/same.js": "own.js",
		"src/x.js": "../node_modules/x/y.js", "src/lib": "../node_modules/x", "src/out.js": filepath.Join(outside, "x", "y.js"),
	} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Skip("no links here:", err)
		}
	}
	pol := DefaultPolicy()
	pol.Gate = runstore.SeasonGate
	for _, tc := range []struct{ code, link string }{
		{"import './same.js'; import './own.js'; import './library.js';", ""},
		{"import './x.js';", "src/x.js"},
		{"import './x';", "src/x.js"},
		{"import '/src/out.js?raw';", "src/out.js"},
		{"import './a/../lib/y.js';", "src/lib"},
		{"import.meta.glob('./lib/*.js');", "src/lib"},
	} {
		write(filepath.Join(dir, "src", "main.js"), tc.code)
		var want []string
		if tc.link != "" {
			want = []string{"src/main.js: import through " + tc.link + ", a link to a file outside the source of the scene"}
		}
		if got := AuditScene(dir, pol).ImportViolations; !slices.Equal(got, want) {
			t.Errorf("%s: got %q, want %q", tc.code, got, want)
		}
	}
}

func TestJSTokens(t *testing.T) {
	for src, want := range map[string]string{
		"a = 1 / 2 / b; // c":                          "a = 1 / 2 / b ;",
		"x = /a'[/]b/gi.test(y)":                       "x = R . test ( y )",
		"f(x) / 2; if (x) /'/.test(y)":                 "f ( x ) / 2 ; if ( x ) R . test ( y )",
		"a[0] / 2 + i++ / 3 / 4":                       "a [ 0 ] / 2 + i ++ / 3 / 4",
		"({}) / 2; x = {} / 2 / 3; { } /'/.exec(s)":    "( { } ) / 2 ; x = { } / 2 / 3 ; { } R . exec ( s )",
		"a.return / 2 / 3; return /'/":                 "a . return / 2 / 3 ; return R",
		"`a${b + `c${d}`}e${{f: 1}}g` / 2":             "T b + T d t , { f : 1 } t / 2",
		"`\\`${'}'}`; '\\'' + \"a//b\" /* ' */ + '//'": "T S t ; S + S + S",
		"<p>don't</p>\nimport 'x'":                     "< p > don ' t < / p > import S",
		"1..toFixed() / 0xE+1; 1e-5 / .5":              "1..toFixed ( ) / 0xE + 1 ; 1e-5 / .5",
		"#!/usr/bin/env node '\nx":                     "x",
	} {
		var got []string
		for _, token := range jsTokens(src) {
			switch token.kind {
			case jsString:
				token.text = "S"
			case jsTemplate, jsTemplateHead:
				token.text = "T"
			case jsTemplateEnd:
				token.text = "t"
			case jsRegex:
				token.text = "R"
			}
			got = append(got, token.text)
		}
		if got := strings.Join(got, " "); got != want {
			t.Errorf("%s\n got %s\nwant %s", src, got, want)
		}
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
