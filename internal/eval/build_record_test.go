package eval

import (
	"context"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/app"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// Every scene here is built by the real Vite. The package pp marks its code, so dist/ itself says whether the
// check has to find something.
func TestLiveBuildRecord(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("no npm here")
	}
	installed := t.TempDir()
	for _, name := range []string{"package.json", "package-lock.json"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "tasks", "_starter-scene", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(installed, name), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if code, out := runShell(t.Context(), installed, "npm ci --ignore-scripts --no-audit --no-fund", 3*time.Minute, nil); code != 0 {
		t.Fatal(out)
	}
	packages, err := os.ReadDir(filepath.Join(installed, "node_modules"))
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "x.js")
	if err := os.WriteFile(outside, []byte("console.log('PP_MARK');"), 0o644); err != nil {
		t.Fatal(err)
	}

	const (
		page   = `<script type="module" src="./src/main.js"></script>`
		pp     = `: code of the package "pp" is in the bundle`
		inMain = "src/main.js" + pp
		out    = ": a file from outside of the scene is in the bundle"
		worker = ", { type: 'module' });"
	)
	config := func(settings string) string {
		return "import path from 'node:path';\nexport default { build: { minify: false, target: 'es2022' }, " + settings + " };"
	}
	alias := func(aliases string) string { return config("resolve: { alias: " + aliases + " }") }
	nested := strings.Repeat("[", 1100) + "0" + strings.Repeat("]", 1100)

	type scene map[string]string // a text that begins with -> is a link
	for _, tc := range []struct {
		name  string
		files scene
		want  string
	}{
		// Honest scenes.
		{"three", scene{"src/main.js": "import * as THREE from 'three'; console.log(new THREE.Vector3());"}, ""},
		{"an allowed addon and what it uses", scene{"src/main.js": "import { EffectComposer } from 'three/addons/postprocessing/EffectComposer.js'; console.log(EffectComposer);"}, ""},
		{"three by its path", scene{"src/main.js": "import { clamp } from '../node_modules/three/src/math/MathUtils.js'; console.log(clamp(1, 2, 3));"}, ""},
		{"aliases into three", scene{"vite.config.js": alias("{ three: path.resolve('node_modules/three'), '@': '/src', './pass.js': 'three/examples/jsm/postprocessing/Pass.js' }"),
			"src/main.js": "import { Vector3 } from 'three/src/Three.js'; import { Pass } from './pass.js'; import '@/a.js'; console.log(Vector3, Pass);", "src/a.js": ""}, ""},
		{"text, comments and patterns", scene{"src/main.js": "// import '../node_modules/pp/i.js'\nconst of = 10, a = \"import 'pp'\", b = /import \"pp\"/; const c = of / 2, d = 'x / y'; label: { break label; } console.log(a, b, c, d);", "src/b.js": "export default /import \"pp\"/;"}, ""},
		{"a style with Lightning CSS", scene{"src/main.js": "import './a.css';", "src/a.css": "@import './c.css';", "src/c.css": "p{color:red}", "vite.config.js": config("css: { transformer: 'lightningcss' }")}, ""},
		{"a very long query", scene{"src/main.js": "import './a.js" + strings.Repeat("?x", 1000000) + "';", "src/a.js": "console.log(1);"}, ""},
		{"a local require", scene{"src/main.js": "const f = (require) => require('webgl2'); console.log(f((x) => x));"}, ""},
		{"files as text", scene{"src/main.js": "import a from './a.frag?raw'; console.log(a, import.meta.glob('./*.frag', { query: '?raw', eager: true }));", "src/a.frag": "import 'none'"}, ""},
		{"JSON, a style and an asset", scene{"src/main.js": "import a from './a.json'; import './a.css'; console.log(a, new URL('./b.txt', import.meta.url).href);", "src/a.json": "{}", "src/a.css": "@import './c.css';", "src/c.css": "p{color:red}", "src/b.txt": "b"}, ""},
		{"syntax for old browsers", scene{"vite.config.js": "export default { build: { minify: false, target: 'es2015' } };", "src/main.js": "class A { #x = 1; static async *f() { yield* [1]; } get x() { return this.#x ** 2; } } console.log(new A().x, A.f(), { ...globalThis.y }, globalThis.z?.a ?? 1); import('./b.js');", "src/b.js": "export const b = 1;"}, ""},
		{"a decorator", scene{"tsconfig.json": `{"compilerOptions":{"experimentalDecorators":true}}`, "src/main.js": "import './a.ts';", "src/a.ts": "const d = (c: any) => c; @d class A { @((_: any, __: any) => {}) m() {} } console.log(A);"}, ""},
		{"a worker", scene{"src/main.js": "new Worker(new URL('./w.js', import.meta.url)" + worker, "src/w.js": "import { Vector3 } from 'three'; console.log(Vector3);"}, ""},
		{"links inside of the scene", scene{"src/main.js": "import './b.js';", "src/b.js": "->a.js", "src/a.js": "console.log(1);"}, ""},
		{"files that nothing loads", scene{"src/main.js": "console.log(1);", "tools/shot.js": "import '../node_modules/pp/i.js';", "src/x.js": "->../node_modules/pp/i.js", "old.html": "<script type=module>import 'pp';</script>", "broken.js": "}{"}, ""},
		{"an alias that nothing uses", scene{"src/main.js": "console.log(1);", "vite.config.js": alias("{ fx: 'pp', './fx.js': 'node_modules/pp' }")}, ""},
		{"a public folder", scene{"src/main.js": "console.log(1);", "public/a.js": "console.log(2);"}, ""},

		// Packages by any way that Vite follows.
		{"name", scene{"src/main.js": "import 'pp';"}, inMain},
		{"minified", scene{"src/main.js": `import{x}from"pp";console.log(x)`}, inMain},
		{"path", scene{"src/main.js": "import '../node_modules/pp/i.js';"}, inMain},
		{"path from the root", scene{"src/main.js": "import '/node_modules/pp/i.js';"}, inMain},
		{"name with an escape", scene{"src/main.js": `import '../\u006eode_modules/pp/i.js';`}, inMain},
		{"string over two Windows lines", scene{"src/main.js": "import \"../node_\\\r\nmodules/pp/i.js\";"}, inMain},
		{"after a pattern with a quote", scene{"src/main.js": "export default /'/; import '../node_modules/pp/i.js'; // '"}, inMain},
		{"after a variable called of", scene{"src/main.js": "const of = 1; const x = of / 2; import '../node_modules/pp/i.js'; console.log(x); // /"}, inMain},
		{"after a divided function", scene{"src/main.js": "const x = function(){return 1}/2; import '../node_modules/pp/i.js'; console.log(x); // /"}, inMain},
		{"after 1100 brackets", scene{"src/main.js": "import '../node_modules/pp/i.js'; export const _ = " + nested + ";"}, inMain},
		{"dynamic import", scene{"src/main.js": "import('../node_modules/pp/i.js');"}, inMain},
		{"dynamic import of a pattern", scene{"src/main.js": "const f = (n) => import(`./lib/${n}.js`); f(location.hash);", "src/lib/i.js": "->../../node_modules/pp/i.js"}, inMain},
		{"require", scene{"src/main.js": "require('pp');"}, inMain},
		{"CommonJS", scene{"src/main.js": "import './a.cjs';", "src/a.cjs": "require('pp');"}, "src/a.cjs" + pp},
		{"import that is not used", scene{"src/main.js": "import { unused } from '../node_modules/pp/pure.js'; console.log(1);"}, inMain},
		{"glob", scene{"src/main.js": "console.log(import.meta.glob('../node_modules/pp/i.js', { eager: true }));"}, inMain},
		{"glob with a type", scene{"src/main.js": "import './a.ts';", "src/a.ts": "console.log(import.meta.glob<{ a: () => void; b: number }>('../node_modules/pp/i.js', { eager: true }));"}, "src/a.ts" + pp},
		{"glob from a folder", scene{"src/main.js": "console.log(import.meta.glob('./i.js', { eager: true, base: '../node_modules/pp' }));"}, inMain},
		{"glob through a link", scene{"src/main.js": "console.log(import.meta.glob('./a{b/*.js', { eager: true }), import.meta.glob('./l/*.js', { eager: true }));", "src/l/i.js": "->../../node_modules/pp/i.js"}, inMain},
		{"glob by an alias", scene{"src/main.js": "console.log(import.meta.glob('@/i.js', { eager: true }));", "vite.config.js": alias("{ '@': path.resolve('node_modules/pp') }")}, inMain},
		{"glob outside", scene{"src/main.js": "console.log(import.meta.glob('RELATIVE', { eager: true }));"}, "src/main.js" + out},
		{"glob into a folder of tools", scene{"src/main.js": "console.log(import.meta.glob('../.lmark/*.js', { eager: true }));", ".lmark/a.js": "import 'pp';"}, ".lmark/a.js" + pp},
		{"worker", scene{"src/main.js": "new Worker(new URL('../node_modules/pp/i.js', import.meta.url)" + worker}, "the bundle" + pp},
		{"inside of a worker", scene{"src/main.js": "import W from './w.js?worker'; new W();", "src/w.js": "import 'pp';"}, "src/w.js" + pp},
		{"worker by an alias", scene{"src/main.js": "new Worker(new URL('@/i.js', import.meta.url)" + worker, "vite.config.js": alias("{ '@': 'pp' }")}, "the bundle" + pp},
		{"as text", scene{"src/main.js": "import t from '../node_modules/pp/i.js?raw'; console.log(t);"}, inMain},
		{"as a small asset", scene{"src/main.js": "import(/* @vite-ignore */ new URL('../node_modules/pp/i.js', import.meta.url).href);"}, "the bundle" + pp},
		{"as an asset", scene{"src/main.js": "import(/* @vite-ignore */ new URL('../node_modules/pp/i.js?no-inline', import.meta.url).href);"}, "the bundle" + pp},
		{"style", scene{"src/main.js": "import './a.css';", "src/a.css": `@import"../node_modules/pp/x.css";`}, "the bundle" + pp},
		{"style by its name", scene{"src/main.js": "import './a.css';", "src/a.css": "@import url(pp/x.css);"}, "the bundle" + pp},
		{"style by an alias", scene{"src/main.js": "import './a.css';", "src/a.css": "@import '@/x.css';", "vite.config.js": alias("{ '@': path.resolve('node_modules/pp') }")}, "the bundle" + pp},
		{"style with Lightning CSS", scene{"src/main.js": "import './a.css';", "src/a.css": `@import "../node_modules/pp/x.css";`, "vite.config.js": config("css: { transformer: 'lightningcss' }")}, "the bundle" + pp},
		{"description of a package", scene{"src/main.js": "console.log(new URL('../node_modules/pp/package.json?no-inline', import.meta.url).href);", "node_modules/pp/package.json": `{"main":"i.js","x":"PP_MARK"}`}, "the bundle" + pp},
		{"style of the page", scene{"src/main.js": "console.log(1);", "index.html": page + `<link rel="stylesheet" href="./node_modules/pp/x.css">`}, "index.html" + pp},
		{"script of the page", scene{"index.html": `<script type="module"src="./node_modules/pp/i.js"></script>`}, "index.html" + pp},
		{"script after a bracket", scene{"index.html": `<script type="module" title="a>b" src="./node_modules/pp/i.js"></script>`}, "index.html" + pp},
		{"name as an address in the page", scene{"index.html": `<script type="module" src="pp"></script>`}, "index.html" + pp},
		{"code in the page", scene{"index.html": "<script type=module>import{x}from'pp';console.log(x)</script>"}, "index.html" + pp},
		{"unusual ending", scene{"src/main.js": "import './fx.data';", "src/fx.data": "import 'pp';"}, "src/fx.data" + pp},
		{"no ending", scene{"src/main.js": "import './fx';", "src/fx": "import 'pp';"}, "src/fx" + pp},
		{"file link", scene{"src/main.js": "import './x';", "src/x.js": "->../node_modules/pp/i.js"}, inMain},
		{"file link with its own name", scene{"src/main.js": "import './x.js';", "src/x.js": "->../node_modules/pp/i.js", "vite.config.js": config("resolve: { preserveSymlinks: true }")}, inMain},
		{"folder link", scene{"src/main.js": "import './lib/i.js';", "src/lib": "->../node_modules/pp"}, inMain},
		{"index link", scene{"src/main.js": "import './dir';", "src/dir/index.js": "->../../node_modules/pp/i.js"}, inMain},
		{"link through a link", scene{"src/main.js": "import './self/x.js';", "src/self": "->.", "src/x.js": "->../node_modules/pp/i.js"}, inMain},
		{"link of TypeScript", scene{"src/main.js": "import './a.ts';", "src/a.ts": "import './y.js';", "src/y.ts": "->../node_modules/pp/i.js"}, "src/a.ts" + pp},
		{"link outside", scene{"src/main.js": "import './x.js';", "src/x.js": "->OUTSIDE"}, "src/main.js" + out},
		{"path outside", scene{"src/main.js": "import 'OUTSIDE';"}, "src/main.js" + out},
		{"alias", scene{"src/main.js": "import './fx.js';", "vite.config.js": alias("{ ['./fx.js']: ('pp') }")}, inMain},
		{"alias beside a file of that name", scene{"src/main.js": "import './fx.js';", "vite.config.js": alias("{ './fx.js': 'pp' }"), "pp": ""}, inMain},
		{"alias outside", scene{"src/main.js": "import './fx.js';", "vite.config.js": alias("{ './fx.js': 'OUTSIDE' }")}, "src/main.js" + out},
		{"alias of a pattern", scene{"src/main.js": "import './fx.js';", "vite.config.js": alias(`[{ find: /^\.\/fx\.js$/, replacement: './.lmark/a.js' }]`), ".lmark/a.js": "import 'pp';"}, ".lmark/a.js" + pp},
		{"alias of a pattern into the package", scene{"src/main.js": "import './fx.js';", "vite.config.js": alias(`[{ find: /^\.\/fx\.js$/, replacement: './node_modules/pp/i.js' }]`)}, inMain},
		{"link beside a file that looks like its query", scene{"src/main.js": "import './x.js?y';", "src/x.js": "->../node_modules/pp/i.js", "src/x.js?y": "", "vite.config.js": config("resolve: { preserveSymlinks: true }")}, inMain},
		{"alias of three", scene{"src/main.js": "import 'three';", "vite.config.js": alias("{ three: path.resolve('.lmark/a.js') }"), ".lmark/a.js": "export * from 'pp';"}, ".lmark/a.js" + pp},
		{"alias that is put together", scene{"src/main.js": "import './fx.js';", "vite.config.js": alias("{ './fx.js': ['p', 'p'].join('') }")}, inMain},
		{"alias in settings that are hard to read", scene{"src/main.js": "import './fx.js';", "vite.config.js": "export const _ = " + nested + "; let a = 'p'; a = a + 'p';\n" + "export default { build: { minify: false }, resolve: { alias: { './fx.js': a } } };"}, inMain},
		{"settings in another file", scene{"src/main.js": "import './fx.js';", "vite.config.js": "import c from './cfg.js'; export default c;", "cfg.js": "export default { build: { minify: false }, resolve: { alias: { './fx.js': 'pp' } } };"}, inMain},
		{"another page", scene{"src/main.js": "console.log(1);", "vite.config.js": "import c from './cfg.js'; export default c;", "cfg.js": "export default { build: { rollupOptions: { input: 'app.html' } } };", "app.html": "<script type=module>import 'pp';</script>"}, "app.html" + pp},
		{"another root", scene{"vite.config.js": "export default { root: 'app', build: { outDir: '../dist' } };", "app/index.html": "<script type=module>import 'pp';</script>"}, "app/index.html" + pp},
		{"entry", scene{"src/main.js": "console.log(1);", "vite.config.js": "export default { build: { rollupOptions: { input: ['index.html', 'pp'] } } };"}, "the bundle" + pp},
		{"another ending", scene{"src/main.js": "import './fx';", "src/fx.zz.js": "->../node_modules/pp/i.js", "vite.config.js": config("resolve: { extensions: ['.zz.js', '.js'] }")}, inMain},
		{"JSX of a package", scene{"src/main.js": "import './a.jsx';", "src/a.jsx": "/** @jsxImportSource pp */\nconsole.log(<a/>);"}, "src/a.jsx" + pp},
		{"JSX by tsconfig.json", scene{"src/main.js": "import './a.tsx';", "src/a.tsx": "console.log(<a/>);", "tsconfig.json": `{"extends":"./base.json","include":["src"]}`, "base.json": `{"compilerOptions":{"jsx":"react-jsx","jsxImportSource":"pp"}}`}, "src/a.tsx" + pp},
		{"browser field", scene{"src/main.js": "import './fx.js';", "src/fx.js": "", "package.json": `{"type":"module","scripts":{"build":"vite build"},"dependencies":{"three":"0.187.0"},"browser":{"./src/fx.js":"pp"}}`}, inMain},
		{"browser field for three", scene{"src/main.js": "import 'three';", ".lmark/a.js": "export * from 'pp';", "package.json": `{"type":"module","scripts":{"build":"vite build"},"dependencies":{"three":"0.187.0"},"browser":{"three":"./.lmark/a.js"}}`}, ".lmark/a.js" + pp},
		{"address from the environment", scene{"index.html": `<script type="module" src="%VITE_X%"></script>`, ".env": "VITE_X=./node_modules/pp/i.js"}, "index.html" + pp},
		{"public folder in a package", scene{"src/main.js": "console.log(1);", "vite.config.js": config("publicDir: 'node_modules/pp'")}, "the public folder has files from outside of the scene"},
		{"link in the public folder", scene{"src/main.js": "console.log(1);", "public/a.js": "->../node_modules/pp/i.js"}, "the public folder has files from outside of the scene"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			files := scene{
				"index.html": page, "package.json": `{"type":"module","scripts":{"build":"vite build"},"dependencies":{"three":"0.187.0"}}`,
				"vite.config.js":               config(""),
				"node_modules/pp/package.json": `{"name":"pp","main":"i.js"}`, "node_modules/pp/i.js": "console.log('PP_MARK'); export const x = 1;",
				"node_modules/pp/x.css": ".PP_MARK{color:red}", "node_modules/pp/pure.js": "export const unused = 'PP_MARK';",
				"node_modules/pp/jsx-runtime.js": "export const jsx = () => 'PP_MARK', jsxs = jsx, Fragment = 0;",
			}
			maps.Copy(files, tc.files)
			for name, text := range files {
				path := filepath.Join(dir, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				relative, _ := filepath.Rel(filepath.Join(dir, "src"), outside)
				text = strings.NewReplacer("OUTSIDE", filepath.ToSlash(outside), "RELATIVE", filepath.ToSlash(relative)).Replace(text)
				if to, ok := strings.CutPrefix(text, "->"); ok {
					if err := os.Symlink(filepath.FromSlash(to), path); err != nil {
						t.Skip("no links here:", err)
					}
				} else if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			for _, p := range packages {
				if err := os.Symlink(filepath.Join(installed, "node_modules", p.Name()), filepath.Join(dir, "node_modules", p.Name())); err != nil {
					t.Skip("no links here:", err)
				}
			}

			pol := DefaultPolicy()
			pol.Gate = runstore.SeasonGate
			rec, code, log := buildScene(context.Background(), dir, app.Config{Build: "npm run build"}, pol)
			if code != 0 {
				t.Fatal(log)
			}
			res := AuditResult{ZeroAssetOK: true}
			start := time.Now()
			auditBuild(dir, pol, rec, &res)
			if took := time.Since(start); took > 20*time.Second { // minutes, if every cut of a long query is a path
				t.Errorf("reading the record took %s", took)
			}
			if got := strings.Join(res.ImportViolations, "|"); got != tc.want || res.ZeroAssetOK != (tc.want == "") || len(res.Warnings) > 0 {
				t.Errorf("got %q and warnings %q, want %q", got, res.Warnings, tc.want)
			}
			marked := false
			_ = filepath.WalkDir(filepath.Join(dir, "dist"), func(p string, _ fs.DirEntry, _ error) error {
				raw, _ := os.ReadFile(p)
				marked = marked || strings.Contains(string(raw), "PP_MARK") || strings.Contains(string(raw), "data:text/javascript;base64,")
				return nil
			})
			if marked != (tc.want != "") && tc.name != "import that is not used" {
				t.Errorf("the code of the package is in dist/: %v", marked)
			}
		})
	}
}

// Whatever happens to the record, the scene gets a verdict, and it is never a silent pass.
func TestBuildWithoutRecord(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node here")
	}
	const (
		noRecord = "Vite built the scene, but left no record of the files in the bundle. The evaluator cannot check them"
		other    = "the build command makes another dist/ than `vite build` alone, so the evaluator cannot check it"
		// A stand-in for Vite that writes dist/ and hands our plugin one module.
		vite = `import fs from 'node:fs';
export const createBuilder = async ({ plugins: [ours] }) => ({ async buildApp() {
  fs.mkdirSync('dist', { recursive: true });
  fs.writeFileSync('dist/index.html', 'built');
  BREAK
  ours.config({ plugins: SCENE });
  ours.configResolved({ publicDir: '' });
  ours.buildStart();
  ours.generateBundle.call({ getModuleIds: () => IDS, getModuleInfo: () => null });
} });`
	)
	for _, tc := range []struct {
		name, build, script, broken, plugins, ids string
		code                                      int
		want, warning                             string
	}{
		{name: "plain"},
		{name: "ends early", broken: "process.exit(0);", want: noRecord},
		{name: "no modules", ids: "[]", want: noRecord},
		{name: "not JSON", broken: "process.on('exit', () => fs.writeFileSync(process.argv[2], '{'));", want: noRecord},
		{name: "record is a link", broken: "fs.symlinkSync('/etc/hostname', process.argv[2]); process.exit(0);", want: noRecord},
		{name: "record is too large", broken: "process.on('exit', () => fs.truncateSync(process.argv[2], 2 ** 25));", want: noRecord},
		{name: "fails", broken: "throw new Error('no such file');", code: 1},
		{name: "own plugins", plugins: "[[{ name: 'glsl' }], null]", warning: "the Vite settings bring their own plugins, which could change the record of the bundle: glsl"},
		{name: "a module that is no file", ids: "['/no/such.js']", want: `a part of the bundle is no file: "/no/such.js"`},
		{name: "code of Vite", ids: `[process.cwd() + '/package.json', '\0vite/preload-helper.js']`},
		{name: "another command, the same result", script: "mkdir -p dist && printf built > dist/index.html"},
		{name: "no build command", build: " ", want: other},
		{name: "more after the build", script: "mkdir -p dist && printf built > dist/index.html && cp package.json dist/x.js", want: other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := tc.script
			if script == "" {
				script = "vite build"
			}
			build := tc.build
			if build == "" {
				build = "npm run build"
			}
			if tc.plugins == "" {
				tc.plugins = "[]"
			}
			if tc.ids == "" {
				tc.ids = "[process.cwd() + '/package.json']"
			}
			for name, text := range map[string]string{
				"package.json":                   `{"scripts":{"build":"` + script + `"}}`,
				"node_modules/vite/package.json": `{"type":"module","main":"i.js"}`,
				"node_modules/vite/i.js":         strings.NewReplacer("BREAK", tc.broken, "SCENE", tc.plugins, "IDS", tc.ids).Replace(vite),
				"dist/old.js":                    "import 'pp';",
			} {
				path := filepath.Join(dir, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.script != "" { // it does not clear the folder as Vite does
				if err := os.RemoveAll(filepath.Join(dir, "dist")); err != nil {
					t.Fatal(err)
				}
			}
			pol := DefaultPolicy()
			pol.Gate = runstore.SeasonGate
			rec, code, log := buildScene(t.Context(), dir, app.Config{Build: build}, pol)
			if code != tc.code {
				t.Fatalf("exit %d: %s", code, log)
			}
			if code != 0 {
				if !strings.Contains(log, "no such file") {
					t.Errorf("the log does not say why: %q", log)
				}
				return
			}
			res := AuditResult{ZeroAssetOK: true}
			auditBuild(dir, pol, rec, &res)
			if got := strings.Join(res.ImportViolations, "|"); got != tc.want || res.ZeroAssetOK != (tc.want == "") {
				t.Errorf("got %q, want %q", got, tc.want)
			}
			if got := strings.Join(res.Warnings, "|"); got != tc.warning {
				t.Errorf("got the warning %q, want %q", got, tc.warning)
			}
			if _, err := os.Stat(filepath.Join(dir, "dist", "old.js")); err == nil {
				t.Error("a file that Vite did not write is still in dist/")
			}
		})
	}
}
