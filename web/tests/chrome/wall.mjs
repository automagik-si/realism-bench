// Measures in a real Chrome how the films on the wall of the home page play. Not part of `npm test`:
// it needs Chrome and a running server whose runs have tile films.
//
//   node tests/chrome/wall.mjs http://127.0.0.1:4173 [--size=390x844] [--dpr=3] [--rate=1200000] [--latency=60]
//        [--seconds=15] [--do=scroll|tour|all|scene|moment|pause|resume|open|close|slow|gone|refuse|broken|reduce|tap] [--shot=x.png] [--dark]
//
// tap is reduce and refuse together. broken: no film can be loaded, until play is pressed. For the loops, use --seconds=180.
// --rate is in bytes per second. --do is what the visitor does, or what goes wrong: see below. Browsers
// open few connections to an HTTP/1.1 server, so use a server with HTTP/2 to see what visitors see.
import { spawn } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const opt = Object.fromEntries(process.argv.slice(3).map((a) => a.replace(/^--/, "").split("=")));
const [width, height] = (opt.size ?? "1440x900").split("x").map(Number);
const seconds = Number(opt.seconds ?? 15);
const phone = width < 700;
const taps = opt.do === "refuse" || opt.do === "tap";
const wait = (ms) => new Promise((r) => setTimeout(r, ms));

const profile = mkdtempSync(join(tmpdir(), "wall-chrome-"));
const flags = ["--headless=new", "--remote-debugging-port=0", `--user-data-dir=${profile}`, "--no-first-run", "--mute-audio", "--hide-scrollbars", "--ignore-certificate-errors", `--window-size=${width},${height}`];
// Chrome leaves its temporary folders behind, so they go into the profile. "." because the path of its
// lock socket may have at most 107 characters.
const chrome = spawn(process.env.CHROME ?? "google-chrome", [...flags, ...(process.env.CHROME_FLAGS?.split(" ").filter(Boolean) ?? []), "about:blank"], { cwd: profile, env: { ...process.env, TMPDIR: "." }, stdio: ["ignore", "ignore", "pipe"] });
const address = await new Promise((done, fail) => {
  let text = "";
  chrome.stderr.on("data", (d) => {
    const m = (text += d).match(/ws:\/\/\S+/);
    if (m) done(m[0]);
  });
  chrome.on("exit", () => fail(new Error("Chrome did not start: " + text)));
});
const browser = new WebSocket(address);
await new Promise((r) => (browser.onopen = r));
let id = 0;
let sessionId;
const open = new Map();
let bytes = 0;
let total = 0;
const bad = []; // answers that were errors, and errors in the page
const films = new Set();
let slow = "";
let healed = false;
browser.onmessage = (m) => {
  const d = JSON.parse(m.data);
  if (d.id) return open.get(d.id)?.(d.error ? Promise.reject(new Error(d.error.message)) : d.result), void open.delete(d.id);
  if (d.method === "Network.requestWillBeSent" && d.params.type === "Media") films.add(d.params.requestId);
  if (d.method === "Network.responseReceived" && d.params.response.status >= 400) bad.push(`${d.params.response.status} ${new URL(d.params.response.url).pathname}`);
  if (d.method === "Runtime.exceptionThrown") bad.push(d.params.exceptionDetails.exception?.description ?? d.params.exceptionDetails.text);
  if (d.method === "Network.dataReceived") total += d.params.dataLength;
  if (d.method === "Network.dataReceived" && films.has(d.params.requestId)) bytes += d.params.dataLength;
  if (d.method === "Fetch.requestPaused") {
    slow ||= d.params.request.url;
    const { requestId } = d.params;
    if (opt.do === "broken" && !healed) send("Fetch.failRequest", { requestId, errorReason: "ConnectionReset" });
    else if (opt.do === "broken" || d.params.request.url !== slow) send("Fetch.continueRequest", { requestId });
    else if (opt.do === "gone") send("Fetch.failRequest", { requestId, errorReason: "ConnectionReset" });
    // slow: it is never answered
  }
};
const send = (method, params = {}) => new Promise((r) => (open.set(++id, r), browser.send(JSON.stringify({ id, method, params, sessionId }))));
/** The memory of all of Chrome's processes, in MB, where the system tells it (Linux). */
async function memory() {
  const session = sessionId;
  sessionId = undefined;
  const { processInfo } = await send("SystemInfo.getProcessInfo");
  sessionId = session;
  const of = ({ id: pid }) => Number(readFileSync(`/proc/${pid}/smaps_rollup`, "utf8").match(/^Pss:\s+(\d+)/m)[1]) / 1000;
  try {
    return Math.round(processInfo.reduce((n, p) => n + of(p), 0));
  } catch {
    return null;
  }
}
const run = async (expression) => (await send("Runtime.evaluate", { expression, returnByValue: true, awaitPromise: true })).result.value;

/** Runs in the page: what each film shows at every refresh of the screen, and when things jump. */
function watch() {
  const log = (window.__log = []);
  window.__shift = 0;
  new PerformanceObserver((l) => l.getEntries().forEach((e) => (window.__shift += e.value))).observe({ type: "layout-shift", buffered: true });
  (function every() {
    const films = [...document.querySelectorAll(".wall video")];
    log.push([performance.now(), document.querySelector(".playhead")?.style.left ?? "", films.map((v) => [v.closest("li").dataset.tile, v.classList.contains("on") && getComputedStyle(v).opacity > 0.5, v.currentTime, v.paused || v.seeking, v.getVideoPlaybackQuality().droppedVideoFrames, v.getVideoPlaybackQuality().totalVideoFrames, v.readyState])]);
    requestAnimationFrame(every);
  })();
}
/** Runs in the page: a phone in low-power mode, which starts no film without a tap. */
function refuse() {
  const { play } = HTMLMediaElement.prototype;
  const tapped = new WeakSet();
  HTMLMediaElement.prototype.play = function () {
    if (navigator.userActivation.isActive) tapped.add(this);
    return tapped.has(this) ? play.call(this) : Promise.reject(new DOMException("no", "NotAllowedError"));
  };
}
const acts = {
  // Shows all models and scrolls through the whole page.
  tour: "document.querySelector('.wall-more button')?.click(); setInterval(() => scrollBy({ top: innerHeight * 0.6, behavior: 'smooth' }), 1200)",
  scroll: "scrollTo({ top: document.querySelector('.wall').getBoundingClientRect().top + scrollY + 260, behavior: 'smooth' })",
  all: "document.querySelector('.wall-more button').click()",
  scene: "document.querySelectorAll('.scene-choice input')[3].click()",
  moment: "document.querySelectorAll('.stop input')[0].click()",
  pause: "document.querySelector('.play').click()",
  broken: "document.querySelector('.play').click()",
  resume: "document.querySelector('.play').click(); setTimeout(() => scrollBy(0, innerHeight), 500); setTimeout(() => document.querySelector('.play').click(), 2000)",
  open: "document.querySelector('.wall button').click()",
  close: "document.querySelector('.wall button').click(); setTimeout(() => (document.querySelectorAll('.screen .stop input')[0].click(), setTimeout(() => document.querySelector('.screen-top > button').click(), 1000)), 1000)",
};

try {
  const { targetId } = await send("Target.createTarget", { url: "about:blank" });
  ({ sessionId } = await send("Target.attachToTarget", { targetId, flatten: true }));
  await send("Page.enable");
  await send("Network.enable");
  await send("Runtime.enable");
  await send("Emulation.setDeviceMetricsOverride", { width, height, deviceScaleFactor: Number(opt.dpr ?? (phone ? 3 : 1)), mobile: phone });
  const features = [{ name: "prefers-color-scheme", value: "dark" in opt ? "dark" : "light" }];
  if (opt.do === "reduce" || opt.do === "tap") features.push({ name: "prefers-reduced-motion", value: "reduce" });
  await send("Emulation.setEmulatedMedia", { features });
  if (opt.rate || opt.latency) await send("Network.emulateNetworkConditions", { offline: false, latency: Number(opt.latency ?? 0), downloadThroughput: Number(opt.rate ?? -1), uploadThroughput: -1 });
  if (["slow", "gone", "broken"].includes(opt.do)) await send("Fetch.enable", { patterns: [{ urlPattern: "*tile.mp4" }] });
  await send("Page.addScriptToEvaluateOnNewDocument", { source: `(${watch})()` });
  if (taps) await send("Page.addScriptToEvaluateOnNewDocument", { source: `(${refuse})()` });
  await send("Page.navigate", { url: process.argv[2] });
  await wait((seconds * 1000) / 2);
  const half = await run("performance.now()");
  healed = true;
  if (acts[opt.do]) await run(acts[opt.do]);
  if (taps) {
    const at = JSON.parse(await run("(() => { const b = document.querySelector('.play').getBoundingClientRect(); return JSON.stringify({ x: b.x + b.width / 2, y: b.y + b.height / 2 }) })()"));
    if (opt.shot) writeFileSync(opt.shot, Buffer.from((await send("Page.captureScreenshot")).data, "base64"));
    for (const type of ["mousePressed", "mouseReleased"]) await send("Input.dispatchMouseEvent", { type, ...at, button: "left", clickCount: 1 });
  }
  await wait((seconds * 1000) / 2);
  if (opt.shot && !taps) writeFileSync(opt.shot, Buffer.from((await send("Page.captureScreenshot")).data, "base64"));
  const log = await run("window.__log");
  if (opt.log) writeFileSync(opt.log, JSON.stringify(log));

  const standstill = (rows) => (tile) => {
    let most = 0;
    let since = null;
    let at = -1;
    for (const [time, , films] of rows) {
      const f = films.find((x) => x[0] === tile && x[1]);
      if (!f) since = null;
      else if (since === null || f[2] !== at) (since = time), (at = f[2]);
      else most = Math.max(most, time - since);
    }
    return most;
  };
  const part = (from, to) => {
    const rows = log.filter((r) => r[0] >= from && r[0] < to);
    const moving = rows.filter((r) => r[2].some((f) => f[1] && !f[3]));
    const last = rows.at(-1)?.[2] ?? [];
    // The speed of a film: how far it came in the time, without the jumps back at the loop.
    const speeds = [];
    const apart = [];
    const known = new Map();
    for (const r of rows) {
      const on = r[2].filter((f) => f[1] && !f[3]);
      if (on.length > 1) apart.push(Math.max(...on.map((f) => f[2])) - Math.min(...on.map((f) => f[2])));
      for (const f of on) {
        const k = known.get(f[0]) ?? known.set(f[0], { t: 0, s: 0 }).get(f[0]);
        if (k.at !== undefined && f[2] >= k.at && f[2] - k.at < 0.3) (k.t += r[0] - k.time), (k.s += f[2] - k.at);
        (k.at = f[2]), (k.time = r[0]);
      }
      for (const [name, k] of known) if (!on.some((f) => f[0] === name)) k.at = undefined;
    }
    for (const k of known.values()) if (k.t > 1000) speeds.push((k.s * 1000) / k.t);
    apart.sort((a, b) => a - b);
    return {
      first_motion_ms: moving.length ? Math.round(moving[0][0] - (from || 0)) : null,
      all_moving_ms: Math.round((rows.find((r) => r[2].length && r[2].every((f) => f[1] && !f[3]))?.[0] ?? NaN) - from) || null,
      films_at_once_most: Math.max(0, ...rows.map((r) => r[2].length)),
      // The longest time that a film that had run showed the same picture, and the films that ran in the last 2 seconds.
      longest_still_ms: Math.round(Math.max(0, ...[...new Set(rows.flatMap((r) => r[2].filter((f) => f[1]).map((f) => f[0])))].map(standstill(rows)))),
      films_in_the_last_2_s: new Set(rows.filter((r) => r[0] > rows.at(-1)[0] - 2000).flatMap((r) => r[2].filter((f) => f[1] && !f[3]).map((f) => f[0]))).size,
      films_moving_at_the_end: last.filter((f) => f[1] && !f[3]).length,
      share_of_time_moving: +(moving.length / rows.filter((r) => r[0] >= (moving[0]?.[0] ?? 0)).length).toFixed(3),
      speed: speeds.length ? [Math.min(...speeds), Math.max(...speeds)].map((x) => +x.toFixed(3)) : null,
      apart_ms: apart.length ? { median: Math.round(apart[apart.length >> 1] * 1000), p99: Math.round(apart[Math.floor(apart.length * 0.99)] * 1000) } : null,
      frames: last.reduce((n, f) => n + f[5], 0),
      dropped: last.reduce((n, f) => n + f[4], 0),
    };
  };
  const paint = await run("performance.getEntriesByName('first-contentful-paint')[0]?.startTime");
  console.log(JSON.stringify({ size: opt.size ?? "1440x900", do: opt.do, first_paint_ms: Math.round(paint), before: part(0, half), after: acts[opt.do] || taps ? part(half, Infinity) : undefined, whole: acts[opt.do] ? undefined : part(0, Infinity), film_megabytes: +(bytes / 1e6).toFixed(2), page_megabytes: +(total / 1e6).toFixed(2), film_requests: films.size, errors: bad, memory_mb: await memory(), page_end: await run("Math.round(scrollY + innerHeight) + ' of ' + document.documentElement.scrollHeight"), layout_shift: +(await run("window.__shift")).toFixed(4), button: await run("document.querySelector('.play')?.getAttribute('aria-label')"), address: await run("location.search") }, null, 1));
} finally {
  browser.close();
  chrome.kill();
  await new Promise((r) => (chrome.exitCode !== null || chrome.signalCode ? r() : chrome.on("exit", r)));
  for (let i = 0; i < 20; i++) {
    try {
      rmSync(profile, { recursive: true, force: true });
      break;
    } catch {
      await wait(200);
    }
  }
}
process.exit(0);
