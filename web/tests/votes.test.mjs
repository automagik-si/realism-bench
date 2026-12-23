// What the voting pages send, and what they say when something goes wrong.
import test, { afterEach } from "node:test";
import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { createServer } from "vite";
import { sendVote, startBallot, watchedEnough } from "../src/ballot.ts";

const real = globalThis.fetch;
afterEach(() => {
  globalThis.fetch = real;
});
const answer = (status, body = "{}") => () => Promise.resolve(new Response(body, { status }));

test("a vote is sent once, as JSON, and its answer comes back", async () => {
  const sent = [];
  globalThis.fetch = (url, init) => {
    sent.push([url, init.method, init.headers["Content-Type"], JSON.parse(init.body)]);
    return answer(200, '{"recorded":true,"outcome":"A"}')();
  };
  const body = { pair_id: "p", outcome: "A", fooled_a: false, fooled_b: true, voter: "v" };
  assert.deepEqual(await sendVote("/api/v1/arena/vote", body), { state: "saved", answer: { recorded: true, outcome: "A" } });
  assert.deepEqual(sent, [["/api/v1/arena/vote", "POST", "application/json", body]]);
});

test("only a vote that may not have arrived can be sent again", async () => {
  for (const [status, state] of [[409, "already"], [404, "gone"], [401, "signin"], [500, "failed"], [502, "failed"], [429, "failed"]]) {
    globalThis.fetch = answer(status);
    assert.deepEqual(await sendVote("/x", {}), { state }, String(status));
  }
  globalThis.fetch = () => Promise.reject(new TypeError("no connection"));
  assert.deepEqual(await sendVote("/x", {}), { state: "failed" });
  globalThis.fetch = answer(200, "<html>");
  assert.deepEqual(await sendVote("/x", {}), { state: "failed" });
});

test("voting opens after three seconds or 40% of a film", () => {
  assert.equal(watchedEnough(2.9, 10), false);
  assert.equal(watchedEnough(3, 10), true);
  assert.equal(watchedEnough(2, 5), true);
  assert.equal(watchedEnough(1.9, 5), false);
  assert.equal(watchedEnough(5, NaN), false);
});

/* The ballot */

/** A server that answers when the test says so. */
function server() {
  const asked = [];
  globalThis.fetch = (url, init) => new Promise((done, fail) => asked.push({ url, body: init.body && JSON.parse(init.body), answer: (status, body = {}) => done(new Response(JSON.stringify(body), { status })), fail }));
  return asked;
}
const settle = () => new Promise((r) => setTimeout(r));
async function opened(id = "p1") {
  const asked = server();
  const shown = [];
  const ballot = startBallot("/next?s", "/vote", (s) => shown.push(s));
  ballot.next();
  asked[0].answer(200, { available: true, id });
  await settle();
  return { asked, ballot, shown, now: () => shown.at(-1) };
}

test("a ballot goes from loading to open to saved, and takes one vote", async () => {
  const { asked, ballot, shown, now } = await opened();
  assert.deepEqual(shown.map((s) => s.phase), ["loading", "open"]);
  assert.equal(now().item.id, "p1");
  ballot.vote({ outcome: "A" });
  ballot.vote({ outcome: "B" });
  assert.equal(now().phase, "saving");
  assert.deepEqual(asked.slice(1).map((a) => a.body), [{ outcome: "A" }]);
  asked[1].answer(200, { outcome: "A" });
  await settle();
  assert.deepEqual([now().phase, now().answer], ["done", { outcome: "A" }]);
  ballot.vote({ outcome: "B" });
  ballot.retry();
  assert.equal(asked.length, 2, "a saved vote is not sent again");
  assert.equal(now().phase, "done");
});

test("\"Send again\" sends the same vote once, however often it is pressed", async () => {
  const { asked, ballot, now } = await opened();
  ballot.retry();
  assert.equal(asked.length, 1, "nothing to send yet");
  ballot.vote({ outcome: "A" });
  asked[1].answer(500);
  await settle();
  assert.deepEqual([now().phase, now().problem], ["problem", "failed"]);
  ballot.retry();
  ballot.retry();
  assert.deepEqual(asked.slice(1).map((a) => a.body), [{ outcome: "A" }, { outcome: "A" }]);
  assert.deepEqual([now().phase, now().problem], ["saving", null]);
  asked[2].answer(200, { outcome: "A" });
  await settle();
  ballot.retry();
  await settle();
  assert.deepEqual([asked.length, now().phase, now().answer], [3, "done", { outcome: "A" }]);
  // It can fail more than once.
  const again = await opened();
  again.ballot.vote({ outcome: "B" });
  for (const n of [1, 2]) {
    again.asked[n].fail(new TypeError("no connection"));
    await settle();
    again.ballot.retry();
  }
  assert.equal(again.asked.length, 4);
});

test("a vote that the server refused for good is not sent again", async () => {
  for (const [status, problem] of [[409, "already"], [404, "gone"], [401, "signin"]]) {
    const { asked, ballot, now } = await opened();
    ballot.vote({ outcome: "A" });
    asked[1].answer(status);
    await settle();
    ballot.retry();
    assert.deepEqual([asked.length, now().phase, now().problem], [2, "problem", problem]);
  }
});

test("what belongs to an earlier pair, scene or page changes nothing", async () => {
  // The next pair while a vote is on its way.
  const { asked, ballot, now } = await opened();
  ballot.vote({ outcome: "A" });
  ballot.next();
  asked[1].answer(500);
  await settle();
  assert.equal(now().phase, "loading");
  ballot.retry();
  ballot.vote({ outcome: "A" });
  assert.equal(asked.length, 3, "there is nothing to send for a pair that is still loading");
  // Two requests for a pair: the later one counts, whichever arrives first.
  ballot.next(true);
  assert.equal(asked[3].url, "/next?s&allow_repeats=1");
  asked[3].answer(200, { available: true, id: "new" });
  await settle();
  asked[2].answer(200, { available: true, id: "old" });
  await settle();
  assert.deepEqual([now().phase, now().item.id], ["open", "new"]);
  // Another scene or another page: the old ballot is stopped.
  const left = await opened();
  left.ballot.vote({ outcome: "A" });
  const before = left.shown.length;
  left.ballot.stop();
  left.asked[1].answer(500);
  await settle();
  left.ballot.retry();
  left.ballot.vote({ outcome: "B" });
  assert.deepEqual([left.shown.length, left.asked.length], [before, 2]);
});

test("no connection and nothing left are told apart", async () => {
  for (const [end, phase] of [[(a) => a.fail(new TypeError("x")), "offline"], [(a) => a.answer(503), "offline"], [(a) => a.answer(200, { available: false, all_done: true }), "none"]]) {
    const asked = server();
    let now;
    const ballot = startBallot("/next?s", "/vote", (s) => (now = s));
    ballot.next();
    end(asked[0]);
    await settle();
    assert.equal(now.phase, phase);
    ballot.vote({});
    assert.equal(asked.length, 1);
  }
});

/* The pages, in each state of a ballot */

test("each state of a ballot has its own page", async (t) => {
  const vite = await createServer({ root: fileURLToPath(new URL("..", import.meta.url)), server: { middlewareMode: true, hmr: false, ws: false }, appType: "custom", logLevel: "error" });
  t.after(() => vite.close());
  globalThis.window = { location: new URL("http://localhost/"), history: { state: null }, matchMedia: () => ({ matches: false }) };
  t.after(() => delete globalThis.window);
  const { CompareView } = await vite.ssrLoadModule("/src/pages/Compare.tsx");
  const { RateView } = await vite.ssrLoadModule("/src/pages/Rate.tsx");
  const html = (view, state) => renderToStaticMarkup(createElement(view, { ballot: { phase: "open", item: null, answer: null, problem: null, next() {}, vote() {}, retry() {}, ...state }, voter: "v", task: "", setTask() {} }));
  const text = (...args) => html(...args).replace(/<[^>]+>/g, " ").replace(/&#x27;/g, "'").replace(/&quot;/g, '"').replace(/\s+/g, " ");

  const pair = { available: true, pair_id: "p", task: "r-wet-lot", side_a: { video_url: "/a" }, side_b: { video_url: "/b" }, judged_by_voter: 2, total_pairs: 9 };
  const clip = { available: true, challenge_id: "c", task: "r-wet-lot", video_url: "/c", judged_by_voter: 2, total_clips: 9 };
  const run = (model) => ({ meta: { id: "r/x", model, harness: "codex", task: "r-wet-lot" } });
  const pages = [
    [CompareView, pair, { outcome: "A", is_real_a: false, is_real_b: false, reveal_a: run("gpt-6.3-astra"), reveal_b: run("gpt-6-luna") }, "Loading two films", "Watch the start of both films to answer", /You chose film A\. Your answer is saved\. Next pair/],
    [RateView, clip, { is_real: false, correct: true, realism_tier: 2, run: run("gpt-6.3-astra") }, "Loading a film", "Watch the start of the film to answer", /You gave it 2 of 5, "video game"\. An AI model coded it\. Your answer is saved\./],
  ];
  for (const [view, item, answer, loading, watch, result] of pages) {
    const locked = (state) => /<fieldset[^>]* disabled=""/.test(html(view, state));
    assert.match(text(view, { phase: "loading" }), new RegExp(loading));
    const open = text(view, { item });
    assert.match(open, new RegExp(watch));
    assert.doesNotMatch(open, /three seconds|Astra|Luna|real camera\.|AI model coded/, "nothing says who made it");
    assert.ok(locked({ item }), "nobody has watched the films yet");
    assert.ok(locked({ item, phase: "saving" }));
    assert.match(text(view, { item, phase: "saving" }), /Saving your answer/);

    const done = text(view, { item, phase: "done", answer });
    assert.match(done, result);
    assert.match(done, /GPT-6\.3 Astra/);
    assert.match(done, /3 of 9/);
    assert.doesNotMatch(html(view, { item, phase: "done", answer }), /<fieldset/);

    for (const [problem, words, again] of [["failed", /was not saved\. Check your connection/, true], ["already", /already saved, so it is not counted twice/, false], ["gone", /open for too long/, false], ["signin", /only from people who are signed in/, false]]) {
      const page = text(view, { item, phase: "problem", problem });
      assert.match(page, words);
      assert.equal(page.includes("Send again"), again, problem);
      assert.match(page, /Show (another film|other films)/);
      assert.doesNotMatch(page, /Astra|Luna/);
    }
    assert.match(text(view, { phase: "offline" }), /could not be loaded .*Try again/);
    assert.match(text(view, { phase: "none", item: { available: false, all_done: true } }), /You have (compared every pair|rated every film).*(Compare|Rate) again/);
    assert.doesNotMatch(text(view, { phase: "none", item: { available: false } }), /You have|again/);
  }
});

/* The next item, loaded ahead */

const AHEAD = { id: (i) => i.id, films: (i) => i.films ?? [] };
/** A server for items and films, and the films that are in memory. */
function filmServer(t) {
  const asked = [];
  const held = new Set();
  t.mock.method(URL, "createObjectURL", () => {
    const u = `blob:${Math.random()}`;
    held.add(u);
    return u;
  });
  t.mock.method(URL, "revokeObjectURL", (u) => held.delete(u));
  globalThis.fetch = (url, init) =>
    url.startsWith("/film")
      ? (asked.push({ url }), Promise.resolve(new Response("film")))
      : new Promise((done) => asked.push({ url, answer: (body, status = 200) => done(new Response(JSON.stringify(body), { status })), init }));
  return { asked, held, urls: () => asked.map((a) => a.url) };
}

test("the next item is asked for once, its films load, and it is shown without another request", async (t) => {
  const { asked, held, urls } = filmServer(t);
  let now;
  const ballot = startBallot("/next?s", "/vote", (s) => (now = s), AHEAD);
  ballot.prepare();
  assert.equal(asked.length, 0, "nothing is open yet");
  ballot.next();
  asked[0].answer({ available: true, id: "p1", judged_by_voter: 4 });
  await settle();
  ballot.prepare();
  ballot.prepare();
  assert.deepEqual(urls(), ["/next?s", "/next?s&after=p1"]);
  asked[1].answer({ available: true, id: "p2", films: ["/film/a", "/film/b"], judged_by_voter: 4 });
  await settle();
  await settle();
  assert.deepEqual(urls().slice(2), ["/film/a", "/film/b"]);
  assert.deepEqual([held.size, now.item.id], [2, "p1"]);
  ballot.vote({ outcome: "A" });
  asked[4].answer({ outcome: "A" });
  await settle();
  ballot.next();
  await settle();
  assert.deepEqual([now.phase, now.item.id, now.item.judged_by_voter, asked.length], ["open", "p2", 5, 5]);
  assert.equal(held.size, 2, "its films are still there");
  // Skipped: no vote is added to the count, and what was prepared is used all the same.
  ballot.prepare();
  asked[5].answer({ available: true, id: "p3", judged_by_voter: 5 });
  await settle();
  ballot.next();
  await settle();
  assert.deepEqual([now.item.id, now.item.judged_by_voter], ["p3", 5]);
  // Left: the films that were loaded ahead are dropped, also when their answer comes late.
  ballot.prepare();
  asked[6].answer({ available: true, id: "p4", films: ["/film/c"] });
  await settle();
  await settle();
  const before = held.size;
  ballot.stop();
  await settle();
  assert.equal(held.size, before - 1);
});

test("a prepared item that cannot be used is asked for again", async (t) => {
  for (const [body, status] of [[{ available: false, all_done: true }, 200], [{}, 500]]) {
    const { asked, urls } = filmServer(t);
    let now;
    const ballot = startBallot("/next?s", "/vote", (s) => (now = s), AHEAD);
    ballot.next();
    asked[0].answer({ available: true, id: "p1" });
    await settle();
    ballot.prepare();
    ballot.next(); // pressed before the answer is there
    assert.equal(now.phase, "loading");
    asked[1].answer(body, status);
    await settle();
    assert.equal(urls()[2], "/next?s", "asked afresh, without the pair that is no longer open");
    asked[2].answer({ available: true, id: "p1b" });
    await settle();
    assert.deepEqual([now.phase, now.item.id], ["open", "p1b"]);
  }
  // Two hours later the server has forgotten it.
  t.mock.timers.enable({ apis: ["Date"], now: 0 });
  const { asked, urls } = filmServer(t);
  const ballot = startBallot("/next?s", "/vote", () => {}, AHEAD);
  ballot.next();
  asked[0].answer({ available: true, id: "p1" });
  await settle();
  ballot.prepare();
  asked[1].answer({ available: true, id: "p2" });
  await settle();
  t.mock.timers.setTime(2 * 3_600_000);
  ballot.next();
  await settle();
  assert.deepEqual(urls().slice(2), ["/next?s"]);
});

test("what is loaded ahead is let go when the visitor leaves while waiting for it", async (t) => {
  for (const leave of ["stop", "next"]) {
    const { asked, held, urls } = filmServer(t);
    const ballot = startBallot("/next?s", "/vote", () => {}, AHEAD);
    ballot.next();
    asked[0].answer({ available: true, id: "p1" });
    await settle();
    ballot.prepare();
    ballot.next(); // waits for the answer to prepare()
    ballot[leave]();
    asked[1].answer({ available: true, id: "p2", films: [`/film/${leave}/a`, `/film/${leave}/b`] });
    await settle();
    await settle();
    assert.equal(held.size, 0, `${leave}: ${urls()}`);
    assert.ok(!urls().some((u) => u.startsWith("/film")), "films that nobody will see are not asked for");
    ballot.stop();
  }
  // The same when the films are there already.
  const { asked, held } = filmServer(t);
  const ballot = startBallot("/next?s", "/vote", () => {}, AHEAD);
  ballot.next();
  asked[0].answer({ available: true, id: "p1" });
  await settle();
  ballot.prepare();
  asked[1].answer({ available: true, id: "p2", films: ["/film/there/a", "/film/there/b"] });
  await settle();
  await settle();
  assert.equal(held.size, 2);
  ballot.next();
  ballot.stop();
  await settle();
  assert.equal(held.size, 0);
});
