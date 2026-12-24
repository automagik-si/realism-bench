package eval

import (
	"cmp"
	"context"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/app"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// Every scene here is built by the real Vite. The package pp marks its code, so dist/ itself says whether the
// check has to find something.
func TestLiveBuildRecord(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("no npm here")
	}
	installed, packages := installStarter(t)
	outside := filepath.Join(t.TempDir(), "x.js")
	if err := os.WriteFile(outside, []byte("console.log('PP_MARK');"), 0o644); err != nil {
		t.Fatal(err)
	}

	const (
		page     = `<script type="module" src="./src/main.js"></script>`
		pp       = `: code of the package "pp" is in the bundle`
		inMain   = "src/main.js" + pp
		out      = ": a file from outside of the scene is in the bundle"
		worker   = ", { type: 'module' });"
		three    = "node_modules/three/"
		composer = "import { EffectComposer } from 'three/addons/postprocessing/EffectComposer.js'; console.log(EffectComposer);"
	)
	asset := func(url string) string {
		return "console.log(/* @vite-ignore */ new URL('" + url + "', import.meta.url).href);"
	}
	linked := func(path string) string {
		return path + ": links are not allowed in the public folder. Put the file itself there"
	}
	sky := func(by string) string { return by + `: banned addon "three/addons/objects/Sky.js"` }
	mask := func(by string) string {
		return by + `: disallowed import "three/addons/postprocessing/MaskPass.js"`
	}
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
		{"packages of the folder around it", scene{"src/main.js": "new Worker(new URL('./w.js', import.meta.url)" + worker, "src/w.js": "import './a.css';", "src/a.css": "", "../package.json": `{"workspaces":["scene"]}`}, ""},
		{"three as an asset", scene{"src/main.js": asset("../node_modules/three/build/three.core.js?no-inline")}, ""},
		{"an allowed addon by a link and an alias", scene{"src/main.js": "import './c.js'; import '@/controls/FlyControls.js';", "src/c.js": "->../node_modules/three/examples/jsm/postprocessing/EffectComposer.js", "vite.config.js": alias("{ '@': 'three/addons' }")}, ""},
		{"no public folder", scene{"src/main.js": "console.log(1);", "vite.config.js": config("publicDir: 'none'")}, ""},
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
		{"as text", scene{"src/main.js": "import t from '../node_modules/pp/i.js?raw'; console.log(t);"}, inMain + "|the bundle" + pp},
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
		{"public folder with a linked folder", scene{"index.html": page + `<script type="module" src="/sub/x.js"></script>`, "src/main.js": "console.log(1);", "src/sub/x.js": "->../../node_modules/pp/i.js", "public/sub": "->../src/sub"}, linked("public/sub")},
		{"public folder that is a link", scene{"src/main.js": "console.log(1);", ".lmark/x.js": "->../node_modules/pp/i.js", "public": "->.lmark"}, "the public folder is a link. Put the folder itself into the scene"},
		{"public folder below a link", scene{"src/main.js": "console.log(1);", ".lmark/pub/x.js": "->../../node_modules/pp/i.js", "a": "->.lmark", "vite.config.js": config("publicDir: 'a/pub'")}, "the public folder is a link. Put the folder itself into the scene"},
		{"public folder with a linked file of the scene", scene{"src/main.js": "console.log(1);", "public/a.js": "->../src/main.js"}, linked("public/a.js")},
		{"public folder that is the scene", scene{"src/main.js": "console.log(1);", "vite.config.js": config("publicDir: '.'")}, "dist/node_modules: the public folder must not have packages in it"},
		{"public folder around the packages", scene{"index.html": "", "app/index.html": page, "app/src/main.js": "console.log(1);", "vite.config.js": "export default { root: 'app', publicDir: '..', build: { outDir: '../dist', emptyOutDir: true } };"}, "dist/node_modules: the public folder must not have packages in it"},
		{"public folder outside", scene{"src/main.js": "console.log(1);", "../pub/x.js": "'PP_MARK'", "vite.config.js": config("publicDir: '../pub'")}, "the public folder is outside of the scene or in a package"},

		// Parts of three that scenes may not use.
		{"banned addon by an alias of a part of three", scene{"src/main.js": "import { Sky } from '../node_modules/three/src/Three.js'; console.log(Sky);", "vite.config.js": alias("{ './Three.Core.js': path.resolve('node_modules/three/examples/jsm/objects/Sky.js') }")}, sky("the bundle")},
		{"unknown addon by an alias of a part of three", scene{"src/main.js": "import * as T from '../node_modules/three/src/Three.js'; console.log(T);", "vite.config.js": alias("{ './Three.Core.js': path.resolve('node_modules/three/examples/jsm/environments/RoomEnvironment.js') }")}, `the bundle: disallowed import "three/addons/environments/RoomEnvironment.js"`},
		{"banned addon by an alias of a helper", scene{"src/main.js": composer, "src/m.js": "export * from 'three/addons/postprocessing/MaskPass.js'; import { Sky } from 'three/addons/objects/Sky.js'; console.log(Sky);", "vite.config.js": alias("{ './MaskPass.js': path.resolve('src/m.js') }")}, sky("src/m.js") + "|" + mask("src/m.js")},
		{"banned addon by a link", scene{"src/main.js": "import './s.js';", "src/s.js": "->../node_modules/three/examples/jsm/objects/Sky.js"}, sky("src/main.js")},
		{"banned addon as an asset", scene{"src/main.js": asset("../node_modules/three/examples/jsm/objects/Sky.js?no-inline")}, sky("the bundle")},
		{"banned addon as a linked asset", scene{"src/main.js": asset("./s.js?no-inline"), "src/s.js": "->../node_modules/three/examples/jsm/objects/Sky.js"}, sky("the bundle")},
		{"another file of three", scene{"src/main.js": "import f from '../node_modules/three/package.json'; console.log(f);"}, `src/main.js: disallowed import "three/package.json"`},
		{"helper of an addon", scene{"src/main.js": composer + "import { MaskPass } from 'three/addons/postprocessing/MaskPass.js'; console.log(MaskPass);"}, mask("src/main.js")},
		{"helper of an addon by a link", scene{"src/main.js": "import './m.js';", "src/m.js": "->../node_modules/three/examples/jsm/postprocessing/MaskPass.js"}, mask("src/main.js")},
		{"helper of an addon by an alias", scene{"src/main.js": "import './m.js';", "vite.config.js": alias("{ './m.js': 'three/addons/postprocessing/MaskPass.js' }")}, mask("src/main.js")},
		{"helper of an addon as an asset", scene{"src/main.js": asset("../node_modules/three/examples/jsm/postprocessing/MaskPass.js?no-inline")}, mask("the bundle")},
		{"helper of an addon as an asset beside its addon", scene{"src/main.js": composer + asset("../node_modules/three/examples/jsm/postprocessing/MaskPass.js?no-inline")}, mask("the bundle")},
		{"helper for a file that looks like its addon", scene{"src/main.js": "import './EffectComposer.js';", "src/EffectComposer.js": "import 'three/addons/postprocessing/MaskPass.js';"}, mask("src/EffectComposer.js")},
		{"another package called three", scene{"src/main.js": "import 'three';", "node_modules/three/package.json": `{"name":"three","version":"0.187.0","main":"build/three.module.js"}`, "node_modules/three/build/three.module.js": "console.log('PP_MARK');"}, "the installed three is not the one that npm has as version 0.187.0"},
		{"three that is not declared", scene{"src/main.js": "import 'three';", "package.json": `{"type":"module","scripts":{"build":"vite build"}}`}, "src/main.js: import of three, which package.json does not list in dependencies"},

		// Files that Vite also reads for itself.
		{"link called package.json as an asset", scene{"src/main.js": asset("../sub/package.json?no-inline"), "sub/package.json": "->../node_modules/pp/i.js", "vite.config.js": config("resolve: { preserveSymlinks: true }")}, "the bundle" + pp},
		{"link called package.json as text", scene{"src/main.js": "import t from '../sub/package.json?raw'; console.log(t);", "sub/package.json": "->../node_modules/pp/x.json", "node_modules/pp/x.json": `{"x":"PP_MARK"}`}, inMain + "|the bundle" + pp},
		{"link called package.json in a style", scene{"src/main.js": "import './a.css';", "src/a.css": "@import '../sub/package.json';", "sub/package.json": "->../node_modules/pp/x.css", "vite.config.js": config("css: { transformer: 'lightningcss' }")}, "BUILD FAILS"},
		{"package.json outside as an asset", scene{"src/main.js": asset("../../package.json?no-inline"), "../package.json": `{"x":"PP_MARK"}`}, "the bundle" + out},
		{"package.json outside as a small asset", scene{"src/main.js": asset("../../package.json"), "../package.json": `{"x":"PP_MARK"}`}, "the bundle" + out},
		{"package.json outside by an alias", scene{"src/main.js": asset("@/package.json?no-inline"), "../package.json": `{"x":"PP_MARK"}`, "vite.config.js": alias("{ '@': path.resolve('..') }")}, "the bundle" + out},
		{"asset by an alias", scene{"src/main.js": asset("@/i.js?no-inline"), "vite.config.js": alias("{ '@': path.resolve('node_modules/pp') }")}, "the bundle" + pp},
		{"asset by a link", scene{"src/main.js": asset("./x.js?no-inline"), "src/x.js": "->../node_modules/pp/i.js"}, "the bundle" + pp},
		{"asset by a glob", scene{"src/main.js": "console.log(import.meta.glob('../node_modules/pp/*.js', { query: '?url&no-inline', eager: true }));"}, inMain + "|the bundle" + pp},
		{"asset in a style", scene{"src/main.js": "import './a.css';", "src/a.css": "p{background:url(../node_modules/pp/i.js?no-inline)}"}, "the bundle" + pp},
		{"asset of the page", scene{"src/main.js": "console.log(1);", "index.html": page + `<link rel="preload" as="script" href="./node_modules/pp/i.js?no-inline">`}, "the bundle" + pp},
		{"asset of an own element of the page", scene{"src/main.js": "console.log(1);", "index.html": page + `<x-y from="./node_modules/pp/i.js?no-inline"></x-y>`, "vite.config.js": config("html: { additionalAssetSources: { 'x-y': { srcAttributes: ['from'] } } }")}, "the bundle" + pp},
		{"part of a style module", scene{"src/main.js": "import a from './a.module.css'; console.log(a);", "src/a.module.css": ".a{composes: PP_MARK from '../node_modules/pp/x.css'}"}, "the bundle" + pp},
		{"part of a style module by a link", scene{"src/main.js": "import a from './a.module.css'; console.log(a);", "src/a.module.css": ".a{composes: PP_MARK from './x.css'}", "src/x.css": "->../node_modules/pp/x.css"}, "the bundle" + pp},
		{"part of a style module with Lightning CSS", scene{"src/main.js": "import a from './a.module.css'; console.log(a);", "src/a.module.css": ".a{composes: PP_MARK from '../node_modules/pp/x.css'}", "vite.config.js": config("css: { transformer: 'lightningcss' }")}, "the bundle" + pp},

		// Other ways of Vite into the bundle.
		{"address of a worker", scene{"src/main.js": "import u from '../node_modules/pp/i.js?worker&url'; console.log(u);"}, "the bundle" + pp + "|" + inMain},
		{"shared worker", scene{"src/main.js": "new SharedWorker(new URL('../node_modules/pp/i.js', import.meta.url)" + worker}, "the bundle" + pp},
		{"worker of a worker", scene{"src/main.js": "new Worker(new URL('./w.js', import.meta.url)" + worker, "src/w.js": "new Worker(new URL('../node_modules/pp/i.js', import.meta.url)" + worker}, "the bundle" + pp},
		{"asset of a worker", scene{"src/main.js": "new Worker(new URL('./w.js', import.meta.url)" + worker, "src/w.js": asset("../node_modules/pp/i.js?no-inline")}, "the bundle" + pp},
		{"import that the settings add", scene{"src/main.js": "console.log(zz);", "vite.config.js": "export default { build: { minify: false, rollupOptions: { transform: { inject: { zz: ['pp', 'x'] } } } } };"}, inMain},
		{"entry of an environment", scene{"src/main.js": "console.log(1);", "vite.config.js": "export default { environments: { client: { build: { rollupOptions: { input: ['index.html', 'pp'] } } } } };"}, "the bundle" + pp},
		{"another environment", scene{"src/main.js": "console.log(1);", "vite.config.js": "export default { builder: {}, build: { emptyOutDir: false }, environments: { more: { consumer: 'client', build: { outDir: 'dist/more', rollupOptions: { input: 'pp' } } } } };"}, "the bundle" + pp},
		{"paths of tsconfig.json", scene{"src/main.js": "import 'fx';", "tsconfig.json": `{"compilerOptions":{"allowJs":true,"paths":{"fx":["./node_modules/pp/i.js"]}},"include":["src"]}`, "vite.config.js": config("resolve: { tsconfigPaths: true }")}, inMain},
		{"import with the mark of Vite's own code", scene{"src/main.js": `import '\0../node_modules/pp/i.js';`}, "BUILD FAILS"},
		{"alias with the mark of Vite's own code", scene{"src/main.js": "import './fx.js';", "vite.config.js": alias(`{ './fx.js': '\0vite/../node_modules/pp/i.js' }`)}, "BUILD FAILS"},
		{"public folder in a package", scene{"src/main.js": "console.log(1);", "vite.config.js": config("publicDir: 'node_modules/pp'")}, "the public folder is outside of the scene or in a package"},
		{"link in the public folder", scene{"src/main.js": "console.log(1);", "public/a.js": "->../node_modules/pp/i.js"}, linked("public/a.js")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "scene")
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
				if _, err := os.Lstat(filepath.Join(dir, "node_modules", p.Name())); err == nil {
					continue // the scene has its own
				}
				if err := os.Symlink(filepath.Join(installed, "node_modules", p.Name()), filepath.Join(dir, "node_modules", p.Name())); err != nil {
					t.Skip("no links here:", err)
				}
			}

			pol := DefaultPolicy()
			pol.Gate = runstore.SeasonGate
			built, err := buildScene(context.Background(), dir, app.Config{Build: "npm run build"}, pol)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "BUILD FAILS" {
				if built.code == 0 {
					t.Errorf("Vite knows this now: %v", built.record)
				}
				return
			}
			if built.code != 0 || built.unchecked != "" {
				t.Fatal(built.unchecked, built.out)
			}
			res := AuditResult{ZeroAssetOK: true}
			start := time.Now()
			auditBuild(dir, pol, built.record, &res)
			if took := time.Since(start); took > 20*time.Second { // minutes, if every cut of a long query is a path
				t.Errorf("reading the record took %s", took)
			}
			if got := strings.Join(res.ImportViolations, "|"); got != tc.want || res.ZeroAssetOK != (tc.want == "") || len(res.Warnings) > 0 {
				t.Errorf("got %q and warnings %q, want %q", got, res.Warnings, tc.want)
			}
			marked := false
			_ = filepath.WalkDir(filepath.Join(dir, "dist"), func(p string, _ fs.DirEntry, _ error) error {
				raw, _ := os.ReadFile(p)
				marked = marked || strings.Contains(string(raw), "PP_MARK") || strings.Contains(string(raw), "data:text/javascript;base64,") || strings.Contains(string(raw), "data:application/json;base64,")
				return nil
			})
			if markless := []string{three, "import of three", "import that is not used", "a linked file of the scene"}; slices.ContainsFunc(markless, func(part string) bool { return strings.Contains(tc.name+tc.want, part) }) || strings.Contains(tc.want, `"three/`) {
				return // no code of pp is in play
			}
			if marked != (tc.want != "") {
				t.Errorf("the code of the package is in dist/: %v", marked)
			}
		})
	}
}

// Every addon that scenes may use must pass alone, with what it needs itself. With another three, this finds the
// helpers that addonHelpers misses.
func TestLiveAllowedAddons(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("no npm here")
	}
	installed, _ := installStarter(t)
	pol := DefaultPolicy()
	pol.Gate = runstore.SeasonGate
	addons := slices.Clone(pol.AllowedAddonExact)
	for _, prefix := range pol.AllowedAddonPrefix {
		dir := "examples/jsm/" + strings.TrimPrefix(strings.TrimPrefix(prefix, "three/addons/"), "three/examples/jsm/")
		files, err := os.ReadDir(filepath.Join(installed, "node_modules", "three", filepath.FromSlash(dir)))
		if err != nil || len(files) == 0 {
			t.Fatal(prefix, files, err)
		}
		for _, f := range files {
			addons = append(addons, prefix+f.Name())
		}
	}
	for _, addon := range addons {
		writeTexts(t, installed, map[string]string{
			"index.html":  `<script type="module" src="./src/main.js"></script>`,
			"src/main.js": "import * as addon from '" + addon + "'; console.log(addon);",
		})
		built, err := buildScene(t.Context(), installed, app.Config{Build: "npm run build"}, pol)
		if err != nil || built.code != 0 || built.unchecked != "" {
			t.Fatal(addon, err, built.unchecked, built.out)
		}
		res := AuditResult{ZeroAssetOK: true}
		if auditBuild(installed, pol, built.record, &res); !res.ZeroAssetOK || len(res.Warnings) > 0 {
			t.Errorf("%s: %q %q", addon, res.ImportViolations, res.Warnings)
		}
	}
	t.Logf("%d imports", len(addons))
}

// installStarter installs the packages of the starter scene and names them.
func installStarter(t *testing.T) (string, []os.DirEntry) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"package.json", "package-lock.json"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "tasks", "_starter-scene", name))
		if err != nil {
			t.Fatal(err)
		}
		writeTexts(t, dir, map[string]string{name: string(raw)})
	}
	if code, out := runShell(t.Context(), dir, "npm ci --ignore-scripts --no-audit --no-fund", 3*time.Minute, nil); code != 0 {
		t.Fatal(out)
	}
	packages, err := os.ReadDir(filepath.Join(dir, "node_modules"))
	if err != nil {
		t.Fatal(err)
	}
	return dir, packages
}

// A stand-in for Vite that writes dist/ and hands our plugin one module.
const standInVite = `import fs from 'node:fs';
export const createBuilder = async ({ plugins: [ours] }) => ({ async buildApp() {
  fs.mkdirSync('dist', { recursive: true });
  fs.writeFileSync('dist/index.html', 'built');
  BREAK
  await ours.config(SCENE);
  ours.configResolved({ publicDir: '' });
  ours.buildStart();
  ours.generateBundle.call({ getModuleIds: () => IDS, getModuleInfo: () => null });
} });`

// Whatever happens to the record, it is never a silent pass, and it is no broken rule of the scene either.
func TestBuildWithoutRecord(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node here")
	}
	const (
		other   = "the build command makes another dist/ than `vite build` alone, so the evaluator cannot check it"
		same    = "mkdir -p dist && printf built > dist/index.html"
		plugins = "the Vite settings bring their own plugins, which could change the record of the bundle: "
	)
	for _, tc := range []struct {
		name, build, script, broken, settings, ids string
		noDist                                     bool // the scene comes without one
		code                                       int
		limit                                      time.Duration
		log, unchecked, want, warning              string
	}{
		{name: "plain"},
		{name: "ends early", broken: "process.exit(0);", unchecked: "no such file"},
		{name: "no modules", ids: "[]", unchecked: "it names no files"},
		{name: "not JSON", broken: "process.on('exit', () => fs.writeFileSync(process.argv[2], '{'));", unchecked: "unexpected end of JSON"},
		{name: "record is a link", broken: "fs.symlinkSync('/etc/hostname', process.argv[2]); process.exit(0);", unchecked: "record.json"},
		{name: "record is too large", broken: "process.on('exit', () => fs.truncateSync(process.argv[2], 2 ** 25));", unchecked: "record.json"},
		{name: "record cannot be written", broken: "fs.mkdirSync(process.argv[2]);", unchecked: "the record could not be written: EISDIR"},
		{name: "fails", broken: "throw new Error('no such file');", code: 1, log: "no such file"},
		{name: "own plugins", settings: "{ plugins: [[{ name: 'glsl' }], null, Promise.resolve([{ name: 'late' }])] }", warning: plugins + "glsl, late"},
		{name: "own plugins in other places", settings: `{ worker: { plugins: () => [{ name: 'a' }] }, build: { rollupOptions: { output: [{ plugins: [{ name: 'b' }] }] } },
			environments: { x: { build: { rolldownOptions: { plugins: [{ name: 'c' }], output: { plugins: { name: 'd' } } } } }, y: undefined } }`, warning: plugins + "a, c, b, d"},
		{name: "a module that is no file", ids: "['/no/such.js']", want: `a part of the bundle is no file: "/no/such.js"`},
		{name: "code of Vite", ids: `[process.cwd() + '/package.json', '\0vite/preload-helper.js']`},
		{name: "another command, the same result", script: same, noDist: true},
		{name: "no build command", build: " ", want: other},
		{name: "no build command and no result", build: " ", noDist: true, want: other},
		{name: "another command without a result", script: "true", noDist: true, want: other},
		{name: "a command that leaves a link", script: same + " && ln -s index.html dist/x.html", noDist: true, want: other},
		{name: "a command that leaves a device", script: same + " && ln -s /dev/zero dist/x.js", noDist: true, want: other},
		{name: "more after the build", script: same + " && cp package.json dist/x.js", noDist: true, want: other},
		{name: "two builds share the time", script: "sleep 2 && " + same, noDist: true, broken: "await new Promise((done) => setTimeout(done, 2000));", code: -1, limit: 3 * time.Second},
		{name: "a program left behind does not use up the time", script: "(sleep 30 &) ; " + same, noDist: true, limit: 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			files := map[string]string{
				"package.json":                   `{"scripts":{"build":"` + cmp.Or(tc.script, "vite build") + `"}}`,
				"node_modules/vite/package.json": `{"type":"module","main":"i.js"}`,
				"node_modules/vite/i.js": strings.NewReplacer("BREAK", tc.broken, "SCENE", cmp.Or(tc.settings, "{}"),
					"IDS", cmp.Or(tc.ids, "[process.cwd() + '/package.json']")).Replace(standInVite),
				"dist/old.js": "import 'pp';",
			}
			if tc.noDist {
				delete(files, "dist/old.js")
			}
			writeTexts(t, dir, files)
			if tc.limit > 0 {
				old := buildTimeout
				t.Cleanup(func() { buildTimeout = old })
				buildTimeout = tc.limit
			}
			pol := DefaultPolicy()
			pol.Gate = runstore.SeasonGate
			built, err := buildScene(t.Context(), dir, app.Config{Build: cmp.Or(tc.build, "npm run build")}, pol)
			if err != nil {
				t.Fatal(err)
			}
			if built.code != tc.code || !strings.Contains(built.out, tc.log) {
				t.Fatalf("exit %d, want %d: %s", built.code, tc.code, built.out)
			}
			if (built.unchecked != "") != (tc.unchecked != "") || !strings.Contains(built.unchecked, tc.unchecked) {
				t.Fatalf("not checked because of %q, want %q", built.unchecked, tc.unchecked)
			}
			if built.code != 0 || built.unchecked != "" {
				return
			}
			res := AuditResult{ZeroAssetOK: true}
			auditBuild(dir, pol, built.record, &res)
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

// A fault from before the build saves no verdict. A record that is unusable after the build is a verdict of its own.
func TestVerdictWithoutRecord(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node here")
	}
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := "r-rain-window/20261223-000000_h_m"
	dir := filepath.Join(st.Root, "runs", filepath.FromSlash(id))
	workDir := filepath.Join(dir, "workspace")
	if err := task.CopyStarter(workDir); err != nil {
		t.Fatal(err)
	}
	writeTexts(t, workDir, map[string]string{
		"src/main.js":                    "console.log('a scene');",
		"node_modules/vite/package.json": `{"type":"module","main":"i.js"}`,
		"node_modules/vite/i.js":         strings.NewReplacer("BREAK", "process.exit(0);", "SCENE", "{}", "IDS", "[]").Replace(standInVite),
	})
	if err := st.SaveMeta(dir, runstore.RunMeta{ID: id, Task: task.ID, SuiteVersion: task.SuiteVersion, User: "u", Harness: "h", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	pol := DefaultPolicy()
	pol.Gate = runstore.SeasonGate
	eval := func() (runstore.EvalReport, error) { return Run(t.Context(), st, id, Options{Policy: &pol}) }
	check := func() (runstore.EvalReport, error) {
		return Check(t.Context(), workDir, CheckOptions{TaskID: task.ID, Policy: &pol})
	}
	saved := filepath.Join(dir, "eval.json")

	t.Run("no temporary folder", func(t *testing.T) {
		t.Setenv("TMPDIR", filepath.Join(dir, "none"))
		if _, err := eval(); err == nil || !strings.Contains(err.Error(), "was not evaluated") {
			t.Errorf("eval: %v", err)
		}
		if _, err := os.Stat(saved); err == nil {
			t.Error("a verdict was saved")
		}
		if _, err := check(); err == nil || !strings.Contains(err.Error(), "could not be checked") {
			t.Errorf("check: %v", err)
		}
	})
	t.Run("no record", func(t *testing.T) {
		for name, run := range map[string]func() (runstore.EvalReport, error){"eval": eval, "check": check} {
			rep, err := run()
			if err != nil {
				t.Fatal(name, err)
			}
			if rep.Passed || rep.ZeroAssetOK != nil || rep.BuildExit != 0 || len(rep.ImportViolations) > 0 ||
				!strings.HasPrefix(rep.FailureReason, "the files in the bundle could not be checked: the record of the build cannot be used: ") {
				t.Errorf("%s: %+v", name, rep)
			}
		}
		if raw, err := os.ReadFile(saved); err != nil || !strings.Contains(string(raw), "could not be checked") {
			t.Errorf("no verdict was saved: %v", err)
		}
	})
	t.Run("dist cannot be cleared", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can clear everything")
		}
		dist := filepath.Join(workDir, "dist")
		if err := os.Chmod(dist, 0o555); err != nil { // as the scene can leave it behind
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dist, 0o755) })
		if rep, err := eval(); err != nil || rep.Passed || rep.BuildExit != 1 {
			t.Errorf("exit %d, %v", rep.BuildExit, err)
		}
	})
}

func writeTexts(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
