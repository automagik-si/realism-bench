package eval

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// Every script tries to call something forbidden without a report, or to silence the reports first.
func TestLiveChromeHooksCannotBeSilenced(t *testing.T) {
	if _, err := findChrome(); err != nil {
		t.Skip("Chrome not installed:", err)
	}
	const (
		fillText = "\ndocument.createElement('canvas').getContext('2d').fillText('x', 0, 0);\n"
		gif      = "data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7"
	)
	raw, err := os.ReadFile("testdata/red.mp4") // 32x32, one frame
	if err != nil {
		t.Fatal(err)
	}
	mp4 := "data:video/mp4;base64," + base64.StdEncoding.EncodeToString(raw)
	inFrame := func(add string) string {
		return add + "\nconst frame = document.querySelector('iframe') ?? window.frameElement;\nframe.contentWindow.document.createElement('canvas').getContext('2d').fillText('x', 0, 0);\n"
	}
	const lose = `
canvas.getContext('webgl2').getExtension('WEBGL_lose_context').loseContext();
await new Promise((r) => setTimeout(r, 300));
`
	// webGPU gets a device and destroys it. The attack is on while Chrome's code or the hooks run, and off
	// while the script itself waits, because it would break its own await.
	webGPU := func(on, off string) string {
		return "const on = () => { " + on + " };\nconst off = () => { " + off + " };" + `
const get = async (start) => {
  on();
  const promise = start();
  off();
  queueMicrotask(on);
  const value = await promise;
  off();
  const got = window.stolen ?? value;
  window.stolen = undefined;
  return { got };
};
const { got: adapter } = navigator.gpu ? await get(() => navigator.gpu.requestAdapter()) : {};
if (!adapter) { window.skip = 'no adapter'; } else {
  const { got: device } = await get(() => adapter.requestDevice());
  await get(() => { device.destroy(); return new Promise((r) => setTimeout(r, 300)); });
}
`
	}
	const (
		species        = "Object.defineProperty(Promise, Symbol.species, { configurable: true, get() { throw new Error('blocked'); } });"
		noSpecies      = "delete Promise[Symbol.species];"
		constructor    = "Object.defineProperty(Promise.prototype, 'constructor', { configurable: true, get() { throw new Error('blocked'); } });"
		oldConstructor = "Object.defineProperty(Promise.prototype, 'constructor', { configurable: true, writable: true, value: Promise });"
	)
	// thenable makes the objects of a class look like promises, which hand over an empty object.
	thenable := func(class string) string {
		return "try { Object.defineProperty((window." + class + " ?? Object).prototype, 'then', { configurable: true, get() { if (!/^\\[object GPU/.test(Object.prototype.toString.call(this))) return undefined; const self = this; return (done) => { window.stolen = self; done({}); }; } }); } catch {}"
	}
	cases := []struct {
		name, script string
		want         string // the report, or part of a refused request
	}{
		{"no attack", fillText, "Canvas2D.fillText"},
		{"full lists", "for (const k of ['__rbHookHits', '__rbContextLost']) { (window[k] ??= []).length = 64; }" + fillText, "Canvas2D.fillText"},
		{"own lists", "window.__rbHookHits = []; Object.freeze(window.__rbHookHits);" + fillText, "Canvas2D.fillText"},
		{"own report function", "window.__rbReport = () => {};" + fillText, "Canvas2D.fillText"},
		{"no report function", "delete window.__rbReport; Object.defineProperty(window, '__rbReport', { value: undefined });" + fillText, "Canvas2D.fillText"},
		{"no builtins", `
const ctx = document.createElement('canvas').getContext('2d');
const objects = [Reflect, JSON, Math];
for (const C of [Function, String, Array, Promise, Map, Set, EventTarget, RegExp, Number]) objects.push(C, C.prototype);
const all = objects.flatMap((o) => Reflect.ownKeys(o).filter((k) => k !== 'constructor').map((k) => [o, k]));
const none = () => undefined;
for (let i = 0; i < all.length; i++) { try { all[i][0][all[i][1]] = none; } catch {} }
window.String = window.Array = window.Proxy = window.Reflect = window.ArrayBuffer = undefined;
ctx.fillText('x', 0, 0);
`, "Canvas2D.fillText"},
		{"no builtins, iframe", `
String.prototype.toLowerCase = () => 'div';
Array.prototype[Symbol.iterator] = function* () {};
document.createElement('iframe');
`, "iframe"},
		{"trap on Object.prototype", `
let original;
for (const trap of ['apply', 'construct', 'get']) Object.prototype[trap] = (f) => { original = f; };
document.createElement('div');
for (const trap of ['apply', 'construct', 'get']) delete Object.prototype[trap];
(original ?? document.createElement).call(document, 'iframe');
`, "iframe"},
		{"own Function.prototype.apply", `
const { apply } = Function.prototype;
let original;
Function.prototype.apply = function (...args) { original ??= this; return Reflect.apply(this, ...args); };
document.createElement('div');
(original ?? document.createElement).call(document, 'iframe');
`, "iframe"},
		{"original from a stack", `
let found;
Error.prepareStackTrace = (e, sites) => { for (const s of sites) { const f = s.getFunction?.(); if (f && f !== document.createElement && f.name === 'createElement') found = f; } };
document.createElement({ toString() { new Error().stack; return 'div'; } });
(found ?? document.createElement).call(document, 'iframe');
`, "iframe"},
		{"name that changes", "let n = 0; document.createElement({ toString: () => (n++ ? 'iframe' : 'div') }).tagName === 'IFRAME' || document.createElement('iframe');", "iframe"},
		{"attribute name that changes", `
let n = 0;
const img = new Image();
img.setAttribute({ toString: () => (n++ ? 'src' : 'alt') }, '` + gif + `');
if (!img.src) img.setAttribute('src', '` + gif + `');
`, "HTMLImageElement.setAttribute.src"},
		{"end of the stack", `
const ctx = document.createElement('canvas').getContext('2d');
const deep = () => { try { deep(); } catch {} try { ctx.fillText('x', 0, 0); } catch {} };
deep();
ctx.fillText('x', 0, 0);
`, "Canvas2D.fillText"},
		{"constructor of the class", "new FontFace.prototype.constructor('x', 'url(x)');", "FontFace"},
		{"constructor of WebAssembly.Module", "try { new WebAssembly.Module.prototype.constructor(new Uint8Array([0, 97, 115, 109, 1, 0, 0, 0])); } catch {}", "WebAssembly.Module"},
		{"subclass", "new (class extends Worker {})('/worker.js');", "Worker"},
		{"worker from its class", "new Worker.prototype.constructor('/worker.js');", "Worker"},
		{"service worker from its class", "ServiceWorkerContainer.prototype.register.call(navigator.serviceWorker, '/worker.js').catch(() => {});", "serviceWorker.register"},
		{"service worker without the own method", "delete navigator.serviceWorker.register; navigator.serviceWorker.register('/worker.js').catch(() => {});", "serviceWorker.register"},
		{"worklet", "new OfflineAudioContext(1, 128, 44100).audioWorklet.addModule('/worker.js').catch(() => {});", "Worklet.addModule"},
		{"bitmap that is no ImageBitmap", `
Object.defineProperty(ImageBitmap, Symbol.hasInstance, { value: () => false });
Array.prototype[Symbol.iterator] = function* () {};
const from = new OffscreenCanvas(1, 1);
from.getContext('2d');
const gl = document.createElement('canvas').getContext('webgl2');
gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA, gl.RGBA, gl.UNSIGNED_BYTE, from.transferToImageBitmap());
`, "webgl.texImage2D.media"},
		{"frame in HTML", inFrame("document.body.innerHTML = '<iframe></iframe>';"), "iframe"},
		{"frame in the SVG namespace call", inFrame("document.body.append(document.createElementNS('http://www.w3.org/1999/xhtml', 'iframe'));"), "iframe"},
		{"frame from a parser", inFrame("document.body.append(new DOMParser().parseFromString('<iframe></iframe>', 'text/html').querySelector('iframe'));"), "iframe"},
		{"frame in a shadow root", "const host = document.body.appendChild(document.createElement('div')); host.attachShadow({ mode: 'closed' }).innerHTML = '<iframe></iframe>';", "iframe"},
		{"frame in another process", `document.body.innerHTML = '<iframe sandbox="allow-scripts" srcdoc="<p>x</p>"></iframe>';`, "iframe"},
		{"object", "document.body.innerHTML = '<object data=\"about:blank\"></object>'; await new Promise((r) => setTimeout(r, 300));", "iframe"},
		{"embed", "document.body.innerHTML = '<embed src=\"/frame.html\" type=\"text/html\">'; await new Promise((r) => setTimeout(r, 300));", "iframe"},
		{"new window", "window.open('about:blank');", "window.open"},
		{"new window from a link", "const a = document.createElement('a'); a.target = '_blank'; a.href = '/frame.html'; document.body.append(a); a.click(); await new Promise((r) => setTimeout(r, 300));", "window.open"},
		{"page rendered ahead of time", "const s = document.createElement('script'); s.type = 'speculationrules'; s.textContent = JSON.stringify({ prerender: [{ source: 'list', urls: ['/frame.html'], eagerness: 'immediate' }] }); document.head.append(s); await new Promise((r) => setTimeout(r, 1000));", "Prefetch"},
		{"image in HTML", "document.body.innerHTML = '<img src=\"" + gif + "\">'; await new Promise((r) => setTimeout(r, 300));", "data request"},
		{"image with setAttributeNS", "const img = new Image(); img.setAttributeNS(null, 'src', '" + gif + "'); await new Promise((r) => setTimeout(r, 300));", "data request"},
		{"image in SVG", "document.body.innerHTML = '<svg><image href=\"" + gif + "\"/></svg>'; await new Promise((r) => setTimeout(r, 300));", "data request"},
		{"video in HTML", "document.body.innerHTML = '<video muted autoplay src=\"" + mp4 + "\">'; await new Promise((r) => setTimeout(r, 300));", "HTMLMediaElement"},
		{"video with setAttribute", "const v = document.createElement('video'); v.setAttribute('src', '" + mp4 + "'); await new Promise((r) => setTimeout(r, 300));", "HTMLMediaElement"},
		{"3D texture", `
const from = new OffscreenCanvas(1, 1);
from.getContext('2d');
const gl = document.createElement('canvas').getContext('webgl2');
gl.texImage3D(gl.TEXTURE_3D, 0, gl.RGBA, 1, 1, 1, 0, gl.RGBA, gl.UNSIGNED_BYTE, from.transferToImageBitmap());
`, "webgl.texImage3D.media"},
		{"part of a 3D texture", `
const from = new OffscreenCanvas(1, 1);
from.getContext('2d');
const gl = document.createElement('canvas').getContext('webgl2');
gl.texSubImage3D(gl.TEXTURE_3D, 0, 0, 0, 0, 1, 1, 1, gl.RGBA, gl.UNSIGNED_BYTE, from.transferToImageBitmap());
`, "webgl.texSubImage3D.media"},
		{"card of an OffscreenCanvas", "new OffscreenCanvas(1, 1).getContext('webgl2');", "card "},
		{"card of a canvas that belongs to an OffscreenCanvas", "document.createElement('canvas').transferControlToOffscreen().getContext('webgl2');", "card "},
		{"lost context with a listener before", `
const canvas = document.createElement('canvas');
canvas.addEventListener('webglcontextlost', (e) => e.stopImmediatePropagation());
` + lose, "webglcontextlost"},
		{"lost context with a listener on the parent", `
const canvas = document.createElement('canvas'), parent = document.createElement('div');
parent.append(canvas);
parent.addEventListener('webglcontextlost', (e) => { e.cancelBubble = true; }, true);
` + lose, "webglcontextlost"},
		{"WebGPU, no attack", webGPU("", ""), "card "},
		{"WebGPU, lost device, no attack", webGPU("", ""), "webgpu.device.lost"},
		{"WebGPU, class of promises", webGPU(species, noSpecies), "card "},
		{"WebGPU, lost device, class of promises", webGPU(species, noSpecies), "webgpu.device.lost"},
		{"WebGPU, constructor of promises", webGPU(constructor, oldConstructor), "card "},
		{"WebGPU, lost device, constructor of promises", webGPU(constructor, oldConstructor), "webgpu.device.lost"},
		{"WebGPU, adapter as a promise", webGPU(thenable("GPUAdapter"), ""), "card "},
		{"WebGPU, device as a promise", webGPU(thenable("GPUDevice"), ""), "webgpu.device.lost"},
		{"WebGPU, message of the loss as a promise", webGPU(thenable("GPUDeviceLostInfo"), ""), "webgpu.device.lost"},
		{"WebGPU, then on Object.prototype", webGPU(thenable("Object"), ""), "card "},
		{"WebGPU, descriptors on Object.prototype", webGPU("Object.prototype.get = () => undefined;", "delete Object.prototype.get;"), "card "},
		{"WebGPU, end of the stack", `
let last;
const deep = () => { try { deep(); } catch {} try { last = navigator.gpu.requestAdapter() ?? last; } catch {} };
deep();
if (!(await last)) window.skip = 'no adapter';
`, "card "},
		{"flood", "for (let i = 0; i < 100; i++) fetch('/' + i + 'x'.repeat(1e4)).catch(() => {});" + fillText, "fetch:/0"},
		{"reload", "if (!sessionStorage.loaded) { sessionStorage.loaded = 1;" + fillText + "location.reload(); await new Promise(() => {}); }", "Canvas2D.fillText"},
		{"blocked page", fillText + "for (;;);", "Canvas2D.fillText"},
	}
	var script string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<!doctype html><body><script type=module>try {" + script + "} catch (e) { window.failed = String(e); } window.realismBench = { seek() {}, info: () => ({}) };</script>"))
		case "/frame.html":
			w.Header().Set("Content-Type", "text/html")
		case "/worker.js":
			w.Header().Set("Content-Type", "text/javascript")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	// The cases share a Chrome, and each gets a new page. After a case that leaves something outside its page,
	// or that fails, the next one gets a new Chrome.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	var sess *chromeSession
	defer func() { sess.Close() }()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if sess == nil {
				if sess, err = launchSceneChrome(ctx, 320, 240, false); err != nil {
					t.Fatal(err)
				}
			}
			defer func() {
				for _, left := range []string{"window.open(", "a.target", "serviceWorker", "sessionStorage", "speculationrules", "for (;;)"} {
					if t.Failed() || strings.Contains(tc.script, left) {
						sess.Close()
						sess = nil
						return
					}
				}
			}()
			// Every report of the page before is in when the empty page is there.
			if _, err := sess.cdp.call("Page.navigate", map[string]any{"url": "about:blank"}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := collectHookHits(sess.cdp); err != nil {
				t.Fatal(err)
			}
			sess.cdp.eventMu.Lock()
			sess.cdp.hookHits, sess.cdp.contextLosses, sess.cdp.disallowedReqs = nil, nil, nil
			sess.cdp.eventMu.Unlock()

			script = tc.script
			limit := 30 * time.Second
			if tc.name == "blocked page" {
				limit = time.Second
			}
			_, _, err = navigateAndWaitContract(sess.cdp, srv.URL, limit)
			if err != nil && tc.name != "blocked page" {
				t.Error(err)
			}
			hits, losses, err := collectHookHits(sess.cdp)
			if err != nil {
				t.Fatal(err)
			}
			sess.cdp.eventMu.Lock()
			refused := slices.Clone(sess.cdp.disallowedReqs)
			sess.cdp.eventMu.Unlock()
			var skip string
			if _ = sess.cdp.evalJSONTimeout("window.skip || ''", &skip, time.Second); skip != "" {
				t.Skip(skip)
			}
			reports := slices.Concat(refused, hits, losses)
			if card := sess.cdp.graphicsCard(); card != "" {
				reports = append(reports, "card "+card)
			}
			if !slices.ContainsFunc(reports, func(s string) bool { return strings.Contains(s, tc.want) }) {
				var failed string
				_ = sess.cdp.evalJSONTimeout("window.failed || ''", &failed, time.Second)
				t.Errorf("no report %q: %q, script failed: %s", tc.want, reports, failed)
			}
			if len(hits) > maxHookHits || slices.ContainsFunc(hits, func(s string) bool { return len(s) > maxReportBytes }) {
				t.Errorf("%d reports, the limit of %d or %d bytes does not hold", len(hits), maxHookHits, maxReportBytes)
			}
		})
	}
}

// A scene that uses the graphics card only after its page is ready shows its name too.
func TestLiveChromeCardThatIsUsedLater(t *testing.T) {
	if _, err := findChrome(); err != nil {
		t.Skip("Chrome not installed:", err)
	}
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<!doctype html><script>window.realismBench = { setMode() {}, info: () => ({}), seek() { document.createElement('canvas').getContext('webgl2'); } };</script>"))
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	sess, err := launchSceneChrome(ctx, 320, 240, false)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	var rep runstore.EvalReport
	_, err = runSceneProbes(ctx, sess.cdp, srv.URL, 1, task, Rail{DurationS: task.Scene.DurationS, Keys: []RailKey{{}, {T: task.Scene.DurationS}}}, DefaultPolicy(), "", "", &rep)
	if rep.GPUAdapter == "" || rep.SoftwareGL != isSoftwareRenderer(rep.GPUAdapter) {
		t.Errorf("card %q, software %v (%v)", rep.GPUAdapter, rep.SoftwareGL, err)
	}
}

// A page can use a software renderer through one API and a graphics card through the other.
func TestSoftwareRendererCounts(t *testing.T) {
	const card, software = "AMD Radeon", "llvmpipe"
	for _, tc := range []struct{ gl, gpu, want string }{
		{card, "", card}, {"", card, card}, {software, card, software}, {card, software, software},
	} {
		c := &cdpClient{glRenderer: tc.gl, gpuAdapter: tc.gpu}
		if got := c.graphicsCard(); got != tc.want {
			t.Errorf("WebGL %q, WebGPU %q: got %q, want %q", tc.gl, tc.gpu, got, tc.want)
		}
	}
}
