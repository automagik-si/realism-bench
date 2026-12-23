package eval

import (
	"context"
	"fmt"
	"maps"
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
		{"after a pattern as the default", "src/main.js", `export default /import "foo"/;`, ""},
		{"a variable called of", "src/main.js", `const of = 10; const a = of / 2, b = "x / y", c = "import 'foo'";`, ""},
		{"a pattern after a label", "src/main.js", `label: { break label; } /import "foo"/.test('');`, ""},
		{"a local require", "src/main.js", "export function init(gl) { const require = (ext) => gl.getExtension(ext); require('OES_texture_float'); }", ""},
		{"a parameter called require", "src/main.js", "export function check(require) { return require('webgl2'); }", ""},
		{"text in JSX", "src/ui.jsx", `export const C = () => <p>We import 'foo' here</p>;`, ""},
		{"files that are no code", "src/main.js", "import a from './a.glsl?raw'; import b from './b.txt?url'; import W from './w.js?worker'; import './a.css';", ""},
		{"other patterns and addresses", "src/main.js", "import.meta.glob(['./shaders/*.glsl', '!../node_modules/**']); new URL('../node_modules/x', location); new URL('https://a/node_modules/x', import.meta.url);", ""},
		{"a shader in the page", "index.html", `<script type="x-shader/x-fragment">import "foo" 1. / 2.;</script>`, ""},
		{"paths for the editor", "tsconfig.json", `{ "compilerOptions": { "paths": { "three": ["./node_modules/@types/three"] } } }`, ""},
		{"parts of a path", "vite.config.js", "export default { resolve: { alias: { three: path.join(__dirname, 'node_modules', 'three') } } };", ""},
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
		{"glob over packages", "src/main.js", "import.meta.glob(['./a/*.js', '../node_modules/*/index.js'], { eager: true });", "path into node_modules (node_modules/*/index.js)"},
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
		{"after a pattern with a quote as the default", "src/main.js", `export default /'/; import x from '../node_modules/x/y.js'; // '`, "path into node_modules (x)"},
		{"string over two Windows lines", "src/main.js", "import x from \"../node_\\\r\nmodules/x/y.js\";", "path into node_modules (x)"},
		{"glob with a type", "src/a.ts", "import.meta.glob<{ a: string; b: number }>('../node_modules/x/*.js');", "path into node_modules (x)"},
		{"glob with a type of a function", "src/a.ts", "import.meta.glob<{ a: () => void }>('../node_modules/x/*.js');", "path into node_modules (x)"},
		{"glob from a folder", "src/main.js", "import.meta.glob('./*.js', { base: '../node_modules/x' });", "path into node_modules (x)"},
		{"after a variable called of", "src/main.js", "const of = 1; const x = of / 2; import y from '../node_modules/x/y.js'; // /", "path into node_modules (x)"},
		{"after a divided function", "src/main.js", "const x = function(){return 1}/2; import y from '../node_modules/x/y.js'; // /", "path into node_modules (x)"},
		{"address from the root", "src/main.js", "new URL('/node_modules/x/y.js', import.meta.url);", "path into node_modules (x)"},
		{"encoded address", "index.html", `<script type="module" src="./node%5Fmodules/x/y.js"></script>`, "path into node_modules (x)"},
		{"alias in brackets", "vite.config.js", "export default { resolve: { alias: { './fx.js': ('postprocessing') } } };", `alias to a disallowed import "postprocessing"`},
		{"alias to a banned addon in brackets", "vite.config.js", "export default { resolve: { alias: { './l.js': ('three/addons/loaders/GLTFLoader.js') } } };", `alias to a banned addon "three/addons/loaders/GLTFLoader.js"`},
		{"alias as a constant type", "vite.config.ts", "export default { resolve: { alias: { './fx.js': 'postprocessing' as const } } };", `alias to a disallowed import "postprocessing"`},
		{"alias with a computed name", "vite.config.js", "export default { resolve: { alias: { ['./fx.js']: 'postprocessing' } } };", `alias to a disallowed import "postprocessing"`},
		{"alias from a variable", "vite.config.js", "const a = { './fx.js': 'postprocessing' }; export default { resolve: { alias: a } };", `alias to a disallowed import "postprocessing"`},
		{"alias to the file of a package", "vite.config.js", "export default { resolve: { alias: { './fx.js': require.resolve('postprocessing') } } };", `alias to a disallowed import "postprocessing"`},
		{"style without a space", "src/a.css", `@import"../node_modules/x/y.css";`, "path into node_modules (x)"},
		{"script without a space", "index.html", `<script type="module"src="./node_modules/x/y.js"></script>`, "path into node_modules (x)"},
		{"script after a bracket", "index.html", `<script type="module" title="a>b" src="./node_modules/x/y.js"></script>`, "path into node_modules (x)"},
		{"minified", "src/main.js", `import{x}from"postprocessing";`, `disallowed import "postprocessing"`},
		{"escaped", "src/main.js", `import x from '../\u006eode_modules/x/y.js';`, "path into node_modules (x)"},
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

// What counts is the file that an import leads to. Folders with packages are often links.
func TestImportsThroughLinks(t *testing.T) {
	outside := t.TempDir()
	const (
		viteAlias = "export default { resolve: { alias: { './lib': './src/shared', './fx.js': './src/x.js' } } };"
		tsPaths   = `{ /* a comment */ "compilerOptions": { "paths": { "three": ["./node_modules/pp"], } } }`
	)
	module, elsewhere := "node_modules (pp)", "a file outside of the scene"
	for _, tc := range []struct {
		name  string
		files map[string]string // a text that begins with -> is a link
		leads map[string]string // the import, by the file that has it
		to    string
	}{
		{"nothing goes through them", map[string]string{".git": "->" + outside, "dist": "->" + outside, "docs": "->" + outside, "src/unused.js": "->" + outside + "/y.js",
			"src/same.js": "->own.js", "src/own.js": "", "src/main.js": "import './same.js'; import './own'; import './library.js'; import.meta.glob('./s*.js');"}, nil, ""},
		{"file", map[string]string{"src/x.js": "->../node_modules/pp/i.js", "src/main.js": "import './x.js';"}, map[string]string{"src/main.js": "./x.js"}, module},
		{"file without its ending", map[string]string{"src/x.js": "->../node_modules/pp/i.js", "src/main.js": "import './x';"}, map[string]string{"src/main.js": "./x"}, module},
		{"file outside", map[string]string{"src/out.js": "->" + outside + "/y.js", "src/main.js": "import '/src/out.js?raw';"}, map[string]string{"src/main.js": "/src/out.js?raw"}, elsewhere},
		{"folder", map[string]string{"src/lib": "->../node_modules/pp", "src/main.js": "import './a/../lib/i.js';"}, map[string]string{"src/main.js": "./a/../lib/i.js"}, module},
		{"index of a folder", map[string]string{"src/dir/index.js": "->../../node_modules/pp/i.js", "src/main.js": "import './dir';"}, map[string]string{"src/main.js": "./dir"}, module},
		{"link through a link", map[string]string{"src/self": "->.", "src/x.js": "->" + outside + "/y.js", "src/main.js": "import './self/x.js';"}, map[string]string{"src/main.js": "./self/x.js"}, elsewhere},
		{"TypeScript", map[string]string{"src/y.ts": "->../node_modules/pp/i.js", "src/main.ts": "import './y.js';"}, map[string]string{"src/main.ts": "./y.js"}, module},
		{"glob", map[string]string{"src/lib": "->../node_modules/pp", "src/main.js": "import.meta.glob('./l*/*.js');"}, map[string]string{"src/main.js": "./l*/*.js"}, module},
		{"address", map[string]string{"src/x.js": "->../node_modules/pp/i.js", "src/main.js": "new Worker(new URL('x.js', import.meta.url));"}, map[string]string{"src/main.js": "x.js"}, module},
		{"package as an address", map[string]string{"src/main.js": "new Worker(new URL('pp', import.meta.url));"}, map[string]string{"src/main.js": "pp"}, module},
		{"script of the page", map[string]string{"x.js": "->node_modules/pp/i.js", "index.html": "<script type=module src=x.js></script>"}, map[string]string{"index.html": "x.js"}, module},
		{"style", map[string]string{"src/x.css": "->../node_modules/pp/x.css", "src/a.css": "@import 'x.css';"}, map[string]string{"src/a.css": "x.css"}, module},
		{"package for browsers", map[string]string{"package.json": `{"browser":{"./src/fx.js":"pp"},"dependencies":{"three":"0.187.0"}}`, "src/fx.js": "", "src/main.js": "import './fx.js';"}, map[string]string{"src/main.js": "./fx.js"}, module},
		{"three for browsers", map[string]string{"package.json": `{"browser":{"three":"pp"},"dependencies":{"three":"0.187.0"}}`, "src/main.js": "import 'three';"}, map[string]string{"src/main.js": "three"}, module},
		{"alias of a file", map[string]string{"vite.config.js": viteAlias, "src/x.js": "->../node_modules/pp/i.js", "src/main.js": "import './fx.js';"},
			map[string]string{"vite.config.js": "./src/x.js"}, module},
		{"style by an alias", map[string]string{"vite.config.js": "export default { resolve: { alias: { '@': './src/lib' } } };", "src/lib/x.css": "->../../node_modules/pp/x.css", "src/a.css": "@import '@/x.css';"}, map[string]string{"src/a.css": "@/x.css"}, module},
		{"style by an alias of a package", map[string]string{"vite.config.js": "export default { resolve: { alias: { '@': path.resolve('node_modules/pp') } } };", "src/a.css": "@import '@/x.css';"}, map[string]string{"src/a.css": "@/x.css"}, module},
		{"address by an alias of a package", map[string]string{"vite.config.js": "export default { resolve: { alias: { '@': 'pp' } } };", "src/main.js": "new Worker(new URL('@/i.js', import.meta.url));"}, map[string]string{"src/main.js": "@/i.js"}, module},
		{"glob by an alias", map[string]string{"vite.config.js": "export default { resolve: { alias: { '@': './src/lib' } } };", "src/lib/x.js": "->../../node_modules/pp/i.js", "src/main.js": "import.meta.glob('@/*.js');"}, map[string]string{"src/main.js": "@/*.js"}, module},
		{"entry of the settings", map[string]string{"vite.config.js": "export default { build: { rollupOptions: { input: { a: 'index.html', b: 'pp' } } } };"}, map[string]string{"vite.config.js": "pp"}, module},
		{"another ending of the settings", map[string]string{"vite.config.js": "export default { resolve: { extensions: ['.zz.js', '.js'] } };", "src/fx.zz.js": "->../node_modules/pp/i.js", "src/main.js": "import './fx';"}, map[string]string{"src/main.js": "./fx"}, module},
		{"alias of a folder", map[string]string{"vite.config.js": viteAlias, "src/shared/z.js": "->../../node_modules/pp/i.js", "src/main.js": "import './lib/z.js';"}, map[string]string{"src/main.js": "./lib/z.js"}, module},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			files := map[string]string{"node_modules/pp/package.json": `{"main":"i.js"}`, "node_modules/pp/i.js": "", "node_modules/pp/x.css": "", "node_modules/three/package.json": `{"main":"t.js"}`, "node_modules/three/t.js": "", "package.json": "{}"}
			maps.Copy(files, tc.files)
			if err := os.WriteFile(filepath.Join(outside, "y.js"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			for name, text := range files {
				path := filepath.Join(dir, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if to, ok := strings.CutPrefix(text, "->"); ok {
					if err := os.Symlink(to, path); err != nil {
						t.Skip("no links here:", err)
					}
				} else if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			pol := DefaultPolicy()
			pol.Gate = runstore.SeasonGate
			var want []string
			for file, spec := range tc.leads {
				want = append(want, fmt.Sprintf("%s: import of %q leads to %s, through a link or a setting", file, spec, tc.to))
			}
			slices.Sort(want)
			if got := AuditScene(dir, pol).ImportViolations; !slices.Equal(got, want) {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
	t.Run("paths of TypeScript that Vite uses", func(t *testing.T) {
		dir := t.TempDir()
		for name, text := range map[string]string{"package.json": "{}", "tsconfig.json": tsPaths, "vite.config.js": "export default { resolve: { tsconfigPaths: true } };"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		pol := DefaultPolicy()
		pol.Gate = runstore.SeasonGate
		if got := AuditScene(dir, pol).ImportViolations; !slices.Equal(got, []string{"tsconfig.json: alias to a path into node_modules (pp)"}) {
			t.Errorf("got %q", got)
		}
	})
}

// Vite builds each of these scenes with the code of the package in it. The check has to follow it there.
func TestCodeThatIsEasyToMiss(t *testing.T) {
	const main, bare = "src/main.js", `disallowed import "pp"`
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"unusual ending", map[string]string{main: "import './fx.data';", "src/fx.data": "import 'pp';"}, "src/fx.data: " + bare},
		{"no ending", map[string]string{main: "import './fx';", "src/fx": "import 'pp';"}, "src/fx: " + bare},
		{"glob for an unusual ending", map[string]string{main: "import.meta.glob('./*.data');", "src/fx.data": "import 'pp';"}, "src/fx.data: " + bare},
		{"glob into a folder of tools", map[string]string{main: "import.meta.glob('../.lmark/*.js');", ".lmark/a.js": "import 'pp';"}, ".lmark/a.js: " + bare},
		{"import from a folder of tools", map[string]string{main: "import '../.lmark/a.js';", ".lmark/a.js": "import '../node_modules/pp/i.js';"}, ".lmark/a.js: path into node_modules (pp): import packages by their name"},
		{"page of another root", map[string]string{"vite.config.js": "export default { root: 'app' };", "app/index.html": "<script type=module>import 'pp';</script>"}, "app/index.html: " + bare},
		{"JSX of a package", map[string]string{"src/a.jsx": "/** @jsxImportSource pp */\nconsole.log(<a/>);"}, `src/a.jsx: disallowed import "pp/jsx-runtime"`},
		{"JSX by the settings", map[string]string{"src/a.jsx": "console.log(<a/>);", "vite.config.js": "export default { oxc: { jsx: { importSource: 'pp' } } };"}, `src/a.jsx: disallowed import "pp/jsx-runtime"`},
		{"JSX by tsconfig.json", map[string]string{"src/a.tsx": "console.log(<a/>);", "tsconfig.json": `{"compilerOptions":{"jsxImportSource":"pp"}}`}, `src/a.tsx: disallowed import "pp/jsx-runtime"`},
		{"code for every JSX file", map[string]string{"vite.config.js": "export default { oxc: { jsxInject: `import 'pp'` } };"}, "vite.config.js: " + bare},
		{"glob by an alias", map[string]string{main: "import.meta.glob('@/*.js');", "vite.config.js": "export default { resolve: { alias: { '@': path.resolve('node_modules/pp') } } };"}, "src/main.js: path into node_modules (pp): import packages by their name"},
		{"JSX without a package", map[string]string{"src/a.jsx": "console.log(<a/>);"}, ""},
		{"text and other data", map[string]string{main: "import a from './a.frag?raw'; import './n.txt'; import './b.frag'; import.meta.glob('./*.frag', { query: '?raw' });",
			"src/a.frag": "import 'pp'", "src/n.txt": "import 'pp'", "src/b.frag": "void main() { gl_FragColor = vec4(1.); }"}, ""},
		{"aliases inside the scene", map[string]string{"vite.config.js": "export default { resolve: { alias: { '@': path.resolve('src'), three: path.resolve('node_modules/three') } } };"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, text := range tc.files {
				path := filepath.Join(dir, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			pol := DefaultPolicy()
			pol.Gate = runstore.SeasonGate
			got := AuditScene(dir, pol)
			if strings.Join(got.ImportViolations, "|") != tc.want || len(got.Warnings) > 0 {
				t.Errorf("got %q and warnings %q, want %q", got.ImportViolations, got.Warnings, tc.want)
			}
		})
	}
}

// A file that cannot be parsed is no proof of anything. It gets a warning, and keeps the check by name.
func TestSourceThatCannotBeRead(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{"package.json": "{}", "piece.js": "  }\n});\n", "main.js": "import './piece.js';", "named.js": "}\nimport 'postprocessing';\n", "vite.config.js": "export default {"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pol := DefaultPolicy()
	pol.Gate = runstore.SeasonGate
	got := AuditScene(dir, pol)
	if !slices.Equal(got.ImportViolations, []string{`named.js: disallowed import "postprocessing"`}) {
		t.Errorf("violations %q", got.ImportViolations)
	}
	const why = ": the check for paths into node_modules could not read this file"
	if !slices.Equal(got.Warnings, []string{"named.js" + why, "piece.js" + why, "vite.config.js" + why}) {
		t.Errorf("warnings %q", got.Warnings)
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
