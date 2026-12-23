// Films that are loaded whole, and ahead of time.
import test, { afterEach, beforeEach, mock } from "node:test";
import assert from "node:assert/strict";
import { dropFilm, loadFilm, preloadFilms } from "../src/filmLoads.ts";

const real = globalThis.fetch;
let page, asked, held;
beforeEach(() => {
  mock.timers.enable({ apis: ["setInterval", "setTimeout", "Date"] });
  page = globalThis.document = Object.assign(new EventTarget(), { hidden: false });
  asked = [];
  held = new Set();
  mock.method(URL, "createObjectURL", () => {
    const u = `blob:${asked.length}`;
    held.add(u);
    return u;
  });
  mock.method(URL, "revokeObjectURL", (u) => held.delete(u));
  globalThis.fetch = (url, { signal }) =>
    new Promise((done, fail) => {
      const lost = () => fail(Object.assign(new Error("gone"), { name: "AbortError" }));
      signal.addEventListener("abort", lost);
      asked.push({
        url,
        aborted: () => signal.aborted,
        lose: () => fail(new TypeError("Failed to fetch")),
        answer: (status = 200) => done(new Response("film", { status })),
      });
    });
});
afterEach(() => {
  dropFilm("/film");
  globalThis.fetch = real;
  delete globalThis.document;
  mock.timers.reset();
  mock.restoreAll();
});
const flush = async () => {
  for (let i = 0; i < 30; i++) await Promise.resolve();
};
async function pass(ms) {
  for (let t = 0; t < ms; t += 500) {
    mock.timers.tick(500);
    await flush();
  }
}
function setHidden(yes) {
  page.hidden = yes;
  page.dispatchEvent(new Event("visibilitychange"));
}
/** What becomes of a film: "loading", "failed" or its address. */
function fate(load) {
  const f = { now: "loading" };
  load.src.then((u) => (f.now = u), () => (f.now = "failed"));
  return f;
}

test("a film is loaded once, however often it is asked for", async () => {
  preloadFilms(["/film"]);
  const f = fate(loadFilm("/film"));
  asked[0].answer();
  await flush();
  assert.deepEqual([asked.length, f.now], [1, "blob:1"]);
  assert.equal(loadFilm("/film"), loadFilm("/film"));
  dropFilm("/film");
  assert.equal(held.size, 0);
});

test("a failed load ahead is forgotten, so the film is asked for again when it is needed", async () => {
  for (const fail of [(a) => a.answer(503), (a) => a.lose(), () => pass(16_000)]) {
    asked.length = 0;
    preloadFilms(["/film"]);
    await fail(asked[0]);
    await flush();
    const f = fate(loadFilm("/film"));
    assert.equal(asked.length, 2, "a new request");
    asked[1].answer();
    await flush();
    assert.equal(f.now, "blob:2");
    dropFilm("/film");
  }
});

test("a late failure does not touch the load that took its place", async () => {
  preloadFilms(["/film"]);
  dropFilm("/film");
  const f = fate(loadFilm("/film"));
  await flush(); // the first one is told that it was dropped
  assert.equal(loadFilm("/film"), loadFilm("/film"));
  assert.equal(asked.length, 2);
  asked[1].answer();
  await flush();
  assert.equal(f.now, "blob:2");
});

test("only time in front of the visitor counts as a connection that hangs", async () => {
  const f = fate(loadFilm("/film"));
  await pass(10_000);
  setHidden(true);
  await pass(60_000);
  assert.equal(f.now, "loading");
  setHidden(false);
  await pass(14_000);
  assert.equal(f.now, "loading", "a fresh quarter of a minute after the return");
  await pass(2000);
  assert.deepEqual([f.now, asked[0].aborted()], ["failed", true]);
});

test("a locked phone, whose timers stand still, is not a connection that hangs", async () => {
  const f = fate(loadFilm("/film"));
  await pass(10_000);
  setHidden(true); // from here to the return nothing runs
  setHidden(false);
  await pass(10_000);
  assert.equal(f.now, "loading");
});

test("a download that the browser ends in a hidden tab starts again on the return", async () => {
  for (const hears of ["while hidden", "after the return"]) {
    asked.length = 0;
    const f = fate(loadFilm("/film"));
    setHidden(true);
    if (hears === "while hidden") asked[0].lose();
    await flush();
    assert.deepEqual([f.now, asked.length], ["loading", 1], "nothing is asked for in a hidden tab");
    setHidden(false);
    if (hears !== "while hidden") asked[0].lose();
    await flush();
    assert.deepEqual([f.now, asked.length], ["loading", 2], hears);
    asked[1].answer();
    await flush();
    assert.equal(f.now, "blob:2");
    dropFilm("/film");
  }
  // In front of the visitor it is a failure, and so is a refusal of the server.
  const f = fate(loadFilm("/film"));
  asked.at(-1).lose();
  await flush();
  assert.equal(f.now, "failed");
  const g = fate(loadFilm("/film"));
  setHidden(true);
  asked.at(-1).answer(404);
  await flush();
  assert.equal(g.now, "failed");
  // Dropped while it waits for the return: it does not start again.
  setHidden(false);
  const h = fate(loadFilm("/film"));
  const before = asked.length;
  setHidden(true);
  asked.at(-1).lose();
  await flush();
  dropFilm("/film");
  setHidden(false);
  await flush();
  assert.deepEqual([h.now, asked.length], ["failed", before]);
});

test("a film that is dropped in a hidden tab leaves nothing behind", async () => {
  let listeners = 0;
  const [add, remove] = [page.addEventListener, page.removeEventListener];
  page.addEventListener = (...a) => (listeners++, add.apply(page, a));
  page.removeEventListener = (...a) => (listeners--, remove.apply(page, a));
  const f = fate(loadFilm("/film"));
  setHidden(true);
  asked.at(-1).lose();
  await flush();
  assert.deepEqual([f.now, listeners], ["loading", 1]);
  dropFilm("/film");
  await flush();
  assert.deepEqual([f.now, listeners], ["failed", 0], "while the tab is still hidden");
});
