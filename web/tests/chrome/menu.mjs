// Checks in a real Chrome that the films of /vote wait while the menu covers them, and that the menu
// and the Back button get along. It is not part of `npm test`: it needs Chrome and a running server
// with pairs. No vote reaches the server.
//
//   node tests/chrome/menu.mjs http://127.0.0.1:4173
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { existsSync, mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const base = process.argv[2];
const SLOW = { offline: false, downloadThroughput: 180_000, uploadThroughput: 84_375, latency: 562.5 };
const FAST = { offline: false, downloadThroughput: -1, uploadThroughput: -1, latency: 0 };
const wait = (ms) => new Promise((r) => setTimeout(r, ms));

const profile = mkdtempSync(join(tmpdir(), "menu-chrome-"));
// Chrome leaves its temporary folders behind, so they go into the profile. "." because the path of its
// lock socket may have at most 107 characters.
const chrome = spawn(process.env.CHROME ?? "google-chrome", ["--headless=new", "--remote-debugging-port=0", `--user-data-dir=${profile}`, "--no-first-run", "--mute-audio", "--window-size=390,844", "about:blank"], { cwd: profile, env: { ...process.env, TMPDIR: "." }, stdio: ["ignore", "ignore", "pipe"] });
const address = await new Promise((done, fail) => {
  let text = "";
  chrome.stderr.on("data", (d) => ((text += d), text.match(/ws:\/\/\S+/) && done(text.match(/ws:\/\/\S+/)[0])));
  chrome.on("exit", () => fail(new Error("Chrome did not start: " + text)));
});
const browser = new WebSocket(address);
await new Promise((r) => (browser.onopen = r));
let id = 0;
let sessionId;
const open = new Map();
browser.onmessage = (m) => {
  const d = JSON.parse(m.data);
  if (d.id) (open.get(d.id)?.(d.error ? Promise.reject(new Error(d.error.message)) : d.result), open.delete(d.id));
};
const send = (method, params = {}) => new Promise((r) => (open.set(++id, r), browser.send(JSON.stringify({ id, method, params, sessionId }))));
const run = async (expression) => {
  const { result, exceptionDetails } = await send("Runtime.evaluate", { expression, returnByValue: true, awaitPromise: true, userGesture: true });
  if (exceptionDetails) throw new Error(exceptionDetails.exception?.description ?? expression);
  return result.value;
};
async function until(expression, what, ms = 40_000) {
  for (const end = Date.now() + ms; Date.now() < end; await wait(50)) if (await run(`Boolean(${expression})`).catch(() => false)) return;
  assert.fail(`not within ${ms / 1000} seconds: ${what}`);
}

/** Runs in the page. It answers no vote, and notes every moment in which a film moves under the menu. */
function watch() {
  window.votes = [];
  window.under = 0;
  const real = window.fetch;
  window.fetch = (to, o) => (String(to).includes("/arena/vote") ? (window.votes.push(JSON.parse(o.body)), new Promise(() => {})) : real(to, o));
  let was = [];
  (function every() {
    const now = [...document.querySelectorAll("video")].map((v) => v.currentTime);
    if (window.menuSince && performance.now() - window.menuSince > 100) window.under += now.some((t, i) => t !== was[i]);
    window.menuSince = document.querySelector(".feed-menu[open]") ? (window.menuSince ?? performance.now()) : null;
    was = now;
    requestAnimationFrame(every);
  })();
}
const MENU = "Boolean(document.querySelector('.feed-menu[open]'))";
const FILMS = "[...document.querySelectorAll('video')]";
const PLAY = `${FILMS}.length === 2 && ${FILMS}.every((v) => !v.paused && v.currentTime > 0)`;
const LOADED = `${FILMS}.length === 2 && ${FILMS}.every((v) => v.readyState === 4)`;
const click = (selector) => run(`document.querySelector(${JSON.stringify(selector)}).click()`);
const button = (text, times = 1) => run(`{ const b = [...document.querySelectorAll('.feed-menu button, .feed-menu a')].find((x) => x.textContent === ${JSON.stringify(text)}); for (let i = 0; i < ${times}; i++) b.click(); }`);
const at = () => run("location.pathname");
async function start() {
  await send("Page.navigate", { url: `${base}/about` });
  await until("document.querySelector('main, #root')?.textContent.length > 100 && location.pathname === '/about'", "the page before");
  await run("localStorage.clear(); localStorage.setItem('automagik_privacy_notice_v1', '1')");
  await send("Page.navigate", { url: `${base}/vote` });
  await until("document.querySelector('.feed-eye')", "the feed");
}
/** Answers at once. The vote must wait until both films were seen for two seconds. */
async function votesOnlyAfterTwoSeconds() {
  const from = Date.now();
  await click(".feed-choice");
  await until("window.votes.length", "the vote");
  assert.ok(Date.now() - from > 1_500, `the vote was sent after ${Date.now() - from} ms`);
  assert.ok((await run("window.votes[0].watch_ms")) >= 2_000);
}

const checks = {
  async "reload with the menu open"() {
    await start();
    await until(PLAY, "the films play");
    await click(".feed-eye");
    await until(MENU, "the menu");
    await send("Page.reload");
    await wait(500);
    await until(PLAY, "the films play after the reload");
    assert.equal(await run(MENU), false);
    await votesOnlyAfterTwoSeconds();
  },
  async "the menu is opened while the films load on a slow line, and closed when they are there"() {
    await send("Network.emulateNetworkConditions", SLOW);
    await start();
    await until(`${FILMS}[0]?.getAttribute('src')`, "a pair");
    assert.equal(await run(LOADED), false, "the line is too fast for this check");
    await click(".feed-eye");
    await until(LOADED, "the films are loaded under the menu", 90_000);
    await wait(2_500);
    assert.deepEqual([await run(MENU), await run(`${FILMS}.map((v) => v.paused)`), await run("window.under")], [true, [true, true], 0]);
    await send("Network.emulateNetworkConditions", FAST);
    await click(".feed-menu [aria-label=Close]");
    await until(PLAY, "the films play", 5_000);
    await votesOnlyAfterTwoSeconds();
  },
  async "the menu is closed while the films still load"() {
    await send("Network.emulateNetworkConditions", SLOW);
    await start();
    await until(`${FILMS}[0]?.getAttribute('src')`, "a pair");
    await click(".feed-eye");
    await wait(300);
    await click(".feed-menu [aria-label=Close]");
    await send("Network.emulateNetworkConditions", FAST);
    await until(PLAY, "the films play");
  },
  async "a link in the menu, then Back"() {
    await start();
    await until(PLAY, "the films play");
    await click(".feed-eye");
    await until(MENU, "the menu");
    await button("Find your model");
    await until("location.pathname === '/your-model'", "the other page");
    await run("history.back()");
    await until(PLAY, "the films play again");
    assert.deepEqual([await at(), await run(MENU)], ["/vote", false]);
    await run("history.back()");
    await until("location.pathname === '/about'", "one more Back leaves");
  },
  async "a double tap on New round"() {
    await start();
    await until(PLAY, "the films play");
    await click(".feed-eye");
    await until(MENU, "the menu");
    await button("New round", 2);
    await wait(500);
    assert.deepEqual([await at(), await run(MENU)], ["/vote", false]);
    await until(PLAY, "the films play");
  },
};

let bad = 0;
try {
  const { targetId } = await send("Target.createTarget", { url: "about:blank" });
  ({ sessionId } = await send("Target.attachToTarget", { targetId, flatten: true }));
  await send("Page.enable");
  await send("Network.enable");
  await send("Page.addScriptToEvaluateOnNewDocument", { source: `(${watch})()` });
  for (const [name, check] of Object.entries(checks)) {
    await send("Network.emulateNetworkConditions", FAST);
    await send("Network.clearBrowserCache");
    const why = await check().then(() => "", (e) => e.message);
    if (why) bad++;
    console.log(why ? "FAIL" : "ok  ", name, why);
  }
} finally {
  browser.close();
  chrome.kill();
  await new Promise((r) => chrome.on("exit", r));
  // Its helpers write for a moment longer.
  for (let i = 0; i < 50 && existsSync(profile); i++) {
    await wait(100);
    try {
      rmSync(profile, { recursive: true, force: true });
    } catch {}
  }
}
process.exit(bad ? 1 : 0);
