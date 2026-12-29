// Measures in a real Chrome how well the two films of /compare play together. It is not part of
// `npm test`: it needs Chrome and a running server with at least one pair.
//
//   node tests/chrome/together.mjs http://127.0.0.1:4173 [--stall=4] [--net=fast4g|slow4g] [--seconds=20] [--path=/compare] [--size=390x844] [--stream] [--shot=x.png] [--task=r-wet-lot --length=10]
//
// Chrome talks to the server through a small proxy. With --stall it stops the second film after
// four seconds' worth of data and for that many seconds, as a bad connection does.
// "apart" is the distance between the two pictures on the screen, measured at every screen refresh
// with requestVideoFrameCallback.
import { spawn } from "node:child_process";
import { once } from "node:events";
import { createServer, request } from "node:http";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const server = new URL(process.argv[2]);
const opt = Object.fromEntries(process.argv.slice(3).map((a) => a.replace(/^--/, "").split("=")));
const seconds = Number(opt.seconds ?? 20);
const stall = Number(opt.stall ?? 0);
const [width, height] = (opt.size ?? "1440x900").split("x").map(Number);
// The numbers of Chrome's own presets.
const NETS = { fast4g: { downloadThroughput: 1_012_500, uploadThroughput: 168_750, latency: 165 }, slow4g: { downloadThroughput: 180_000, uploadThroughput: 84_375, latency: 562.5 } };

let bytes = 0;
let requests = 0;
let stalledAt = 0;
const length = Number(opt.length ?? 10);
const wait = (ms) => new Promise((r) => setTimeout(r, ms));
const proxy = createServer((req, res) => {
  const up = request({ host: server.hostname, port: server.port, path: req.url.includes("/pair?") && opt.task ? `${req.url}&task=${opt.task}` : req.url, method: req.method, headers: { ...req.headers, host: server.host } }, async (from) => {
    res.writeHead(from.statusCode, from.headers);
    const film = req.url.includes("/video/");
    const gone = once(res, "close");
    const all = Number(from.headers["content-range"]?.split("/")[1] ?? from.headers["content-length"] ?? 0);
    requests += film && req.method === "GET";
    let at = Number(from.headers["content-range"]?.match(/bytes (\d+)/)?.[1] ?? 0);
    const hole = film && stall && req.url.endsWith("/b") ? Math.round((all * 4) / length) : Infinity;
    try {
      for await (let chunk of from) {
        // As if the page did not know that the clips are light: it streams them. Same number of bytes.
        if ("stream" in opt && !film) chunk = Buffer.from(chunk.toString("latin1").replace('"light":true', '"light":null'), "latin1");
        if (film) bytes += chunk.length;
        if (at < hole && at + chunk.length >= hole && !stalledAt) {
          stalledAt = Date.now();
          res.write(chunk.subarray(0, hole - at));
          await wait(stall * 1000);
          res.write(chunk.subarray(hole - at));
        } else {
          while (stalledAt && at >= hole && Date.now() - stalledAt < stall * 1000) await wait(20);
          if (!res.write(chunk)) await Promise.race([once(res, "drain"), gone]);
        }
        at += chunk.length;
      }
      res.end();
    } catch {
      res.destroy();
    }
  });
  up.on("error", () => res.destroy());
  res.on("close", () => up.destroy());
  req.pipe(up);
});
await new Promise((r) => proxy.listen(0, "127.0.0.1", r));
const base = `http://127.0.0.1:${proxy.address().port}`;

const profile = mkdtempSync(join(tmpdir(), "together-chrome-"));
// Chrome leaves its temporary folders behind, so they go into the profile. "." because the path of its
// lock socket may have at most 107 characters.
const chrome = spawn(process.env.CHROME ?? "google-chrome", ["--headless=new", "--remote-debugging-port=0", `--user-data-dir=${profile}`, "--no-first-run", "--mute-audio", "--hide-scrollbars", ...(process.env.CHROME_FLAGS?.split(" ").filter(Boolean) ?? []), `--window-size=${width},${height}`, "about:blank"], { cwd: profile, env: { ...process.env, TMPDIR: "." }, stdio: ["ignore", "ignore", "pipe"] });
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
const open = new Map();
browser.onmessage = (m) => {
  const d = JSON.parse(m.data);
  if (d.id) (open.get(d.id)?.(d.error ? Promise.reject(new Error(d.error.message)) : d.result), open.delete(d.id));
};
let sessionId;
const send = (method, params = {}) => new Promise((r) => (open.set(++id, r), browser.send(JSON.stringify({ id, method, params, sessionId }))));
const run = async (expression) => (await send("Runtime.evaluate", { expression, returnByValue: true, awaitPromise: true })).result.value;

/** Runs in the page: what the two films show at every screen refresh. */
function watch() {
  const log = (window.__log = []);
  const frames = (window.__frames = [[], []]);
  const seen = new WeakMap();
  const look = (v) =>
    v.requestVideoFrameCallback((_, m) => {
      seen.set(v, m.mediaTime);
      frames[[...document.querySelectorAll("video")].indexOf(v)]?.push([m.expectedDisplayTime, m.mediaTime]);
      look(v);
    });
  (function every() {
    const v = [...document.querySelectorAll("video")];
    v.forEach((x) => seen.has(x) || (seen.set(x, null), look(x)));
    log.push([performance.now(), ...v.map((x) => [seen.get(x), x.paused || x.seeking ? 0 : 1, x.playbackRate, x.currentTime, x.getVideoPlaybackQuality().droppedVideoFrames])]);
    requestAnimationFrame(every);
  })();
}

try {
  const { targetId } = await send("Target.createTarget", { url: "about:blank" });
  ({ sessionId } = await send("Target.attachToTarget", { targetId, flatten: true }));
  await send("Page.enable");
  await send("Network.enable");
  await send("Emulation.setDeviceMetricsOverride", { width, height, deviceScaleFactor: 1, mobile: width < 700 });
  if (opt.net) await send("Network.emulateNetworkConditions", { offline: false, ...NETS[opt.net] });
  await send("Page.addScriptToEvaluateOnNewDocument", { source: `(${watch})()` });
  await send("Page.navigate", { url: base + (opt.path ?? "/compare") });
  await wait(seconds * 1000);
  if (opt.shot) writeFileSync(opt.shot, Buffer.from((await send("Page.captureScreenshot", {})).data, "base64"));
  const log = await run("window.__log");
  const frames = await run("window.__frames");
  const origin = await run("performance.timeOrigin");

  const both = log.filter((r) => r.length === 3 && r[1][0] !== null && r[2][0] !== null);
  const first = both.find((r) => r[1][0] > 0.05 && r[2][0] > 0.05);
  // Films that loop on their own are compared around the seam. A film without a new picture yet does not count.
  const apart = both.filter((r) => (r[1][1] || r[2][1]) && r[1][0] + r[2][0] > 0.1).map((r) => ({ t: r[0], s: Math.min(Math.abs(r[1][0] - r[2][0]), length - Math.abs(r[1][0] - r[2][0])) }));
  const sorted = apart.map((a) => a.s).sort((a, b) => a - b);
  // Which picture does the other film show at the moment when this one gets a new picture?
  const shown = [];
  for (const [mine, other] of [frames, [...frames].reverse()]) {
    let k = -1;
    for (const [at, time] of mine) {
      while (other[k + 1]?.[0] <= at + 1) k++;
      const from = other[k];
      if (!from || time < 0.1 || time > length - 0.1 || from[1] < 0.05) continue; // not at the seam of the loop
      const d = Math.abs(time - from[1]);
      shown.push([at, Math.min(d, length - d)]);
    }
  }
  const sizes = shown.map((x) => x[1]).sort((a, b) => a - b);
  const clocks = both.filter((r) => r[1][1] && r[2][1]).map((r) => Math.abs(r[1][3] - r[2][3])).map((d) => Math.min(d, length - d)).sort((a, b) => a - b);
  const ms = (x) => Math.round(x * 1000);
  const again = (from) => {
    const i = both.findIndex((r, i) => r[0] > from && r[1][1] && r[2][1] && Math.abs(r[1][0] - r[2][0]) < 0.034 && both[i - 1]?.[1][0] !== r[1][0]);
    return i < 0 ? null : Math.round(both[i][0] - from);
  };
  const over = apart.filter((a) => a.s > 0.05);
  console.log(JSON.stringify({
    page: opt.path ?? "/compare", net: opt.net ?? "local", stall,
    both_play_after_ms: first ? Math.round(first[0]) : null,
    film_megabytes: +(bytes / 1e6).toFixed(1), film_requests: requests,
    apart_ms: { median: ms(sorted[sorted.length >> 1]), p99: ms(sorted[Math.floor(sorted.length * 0.99)]), max: ms(sorted.at(-1)), at_the_end: ms(apart.at(-1)?.s) },
    // From the end of the stall to the first moment at which both films run and show the same or the next picture.
    together_again_after_ms: stalledAt ? again(stalledAt + stall * 1000 - origin) : undefined,
    share_over_50ms: +(over.length / apart.length).toFixed(3),
    // The same, by the moment at which each picture is due on the screen. A late callback does not count as a distance here.
    pictures_apart_ms: sizes.length ? { median: ms(sizes[sizes.length >> 1]), p99: ms(sizes[Math.floor(sizes.length * 0.99)]), max: ms(sizes.at(-1)), over_one_frame: +(sizes.filter((x) => x > 0.043).length / sizes.length).toFixed(4) } : null,
    // The same for the clocks of the films, which do not depend on how busy this machine is.
    clocks_apart_ms: clocks.length ? { median: ms(clocks[clocks.length >> 1]), p99: ms(clocks[Math.floor(clocks.length * 0.99)]), max: ms(clocks.at(-1)) } : null,
    refreshes_per_second: Math.round(log.length / seconds),
    dropped_frames: both.at(-1)?.slice(1, 3).map((f) => f[4]),
  }));
  if (opt.log) writeFileSync(opt.log, JSON.stringify(log));
} finally {
  browser.close();
  chrome.kill();
  await new Promise((r) => chrome.on("exit", r));
  proxy.close();
  proxy.closeAllConnections();
  // Its helpers write for a moment longer.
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
