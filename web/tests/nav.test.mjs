// What covers a page and the Back button, with a history that moves later than it is told to, as in a browser.
import test, { after, before, beforeEach } from "node:test";
import assert from "node:assert/strict";
import { createServer } from "vite";

let vite, nav, list, at;
before(async () => {
  vite = await createServer({ server: { middlewareMode: true }, appType: "custom", logLevel: "error" });
  nav = await vite.ssrLoadModule("/src/nav.tsx");
});
after(() => vite.close());

const later = () => new Promise((r) => setTimeout(r));
function go(by) {
  setTimeout(() => {
    if (!list[at + by]) return;
    at += by;
    window.dispatchEvent(new Event("popstate"));
  });
}
beforeEach(() => {
  [list, at] = [[{ url: "/", state: {} }, { url: "/vote", state: {} }], 1];
  globalThis.window = Object.assign(new EventTarget(), {
    history: {
      get state() {
        return list[at].state;
      },
      pushState: (state, _, url = list[at].url) => void (list = [...list.slice(0, ++at), { url, state: structuredClone(state) }]),
      replaceState: (state, _, url = list[at].url) => void (list[at] = { url, state: structuredClone(state) }),
      back: () => go(-1),
    },
  });
});
after(() => void delete globalThis.window);

/** /vote with its menu, as useOver starts it. */
function vote() {
  const page = { on: false };
  const menu = nav.overPage("menu", (on) => (page.on = on));
  const stop = menu.start();
  return Object.assign(page, menu, { stop });
}
const url = () => list[at].url;

test("Back closes the menu and stays on the page, and the next one leaves", async () => {
  const p = vote();
  p.open();
  assert.deepEqual([p.on, list.length], [true, 3]);
  go(-1);
  await later();
  assert.deepEqual([p.on, url()], [false, "/vote"]);
  go(-1);
  await later();
  assert.equal(url(), "/");
});

test("Close, Escape and a double tap on a round go back once", async () => {
  const p = vote();
  for (const times of [1, 2, 3]) {
    p.open();
    for (let i = 0; i < times; i++) p.close();
    assert.equal(p.on, false, "at once");
    p.open(); // the history has not moved yet
    await later();
    assert.deepEqual([p.on, url(), at], [false, "/vote", 1], `${times} times`);
  }
  p.close(); // "Forget everything" in another tab closes a menu that is not open
  await later();
  assert.equal(at, 1);
  p.open();
  assert.ok(p.on, "it opens again");
});

test("a page load never starts with the menu open", async () => {
  vote().open();
  const p = vote(); // the same history after a reload
  assert.deepEqual([p.on, list[at].state], [false, { over: undefined }]);
  p.open();
  assert.ok(p.on);
  p.close();
  await later();
  assert.deepEqual([p.on, url()], [false, "/vote"]);
});

test("a link inside the menu takes its place, and Back returns to the page without it", async () => {
  const p = vote();
  p.open();
  nav.navigate("/your-model");
  p.stop();
  assert.deepEqual(list.map((e) => e.url), ["/", "/vote", "/your-model"]);
  go(-1);
  await later();
  const again = vote();
  assert.deepEqual([again.on, url()], [false, "/vote"]);
  go(-1);
  await later();
  assert.equal(url(), "/");
  nav.navigate("/rate");
  assert.equal(at, 1, "without a menu a link is an entry of its own");
});
