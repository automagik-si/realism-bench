// The voting feed: one vote per pair, a profile that does not see favourites in noise, and a memory
// that survives a browser without storage.
import test, { after, afterEach, before, beforeEach } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { createServer } from "vite";
import { LOOK_MS, startFeed } from "../src/feed.ts";
import { forget, keep, remember, streak, withRound, withVote } from "../src/memory.ts";
import { difference, gamesOf, modelsOf, ratioText, sameAsJudges } from "../src/models.ts";
import { againstJudges, baseModels, chancesToBeFirst, ENOUGH, fit, judgesStart, prefers, profile } from "../src/taste.ts";
import { cardLink, lively, readCard, siteAddress } from "../src/card.ts";
import { getVoterID, newVoterID } from "../src/voter.ts";

const realFetch = globalThis.fetch;
/** What a browser with working storage has. */
function storage() {
  const kept = new Map();
  return { getItem: (k) => kept.get(k) ?? null, setItem: (k, v) => void kept.set(k, String(v)), removeItem: (k) => void kept.delete(k) };
}
beforeEach(() => (globalThis.window = { localStorage: storage(), location: { origin: "https://site.test" } }));
afterEach(() => {
  globalThis.fetch = realFetch;
  delete globalThis.window;
});
const settle = () => new Promise((r) => setTimeout(r));

/* The round */

const pairs = (n) => Array.from({ length: n }, (_, i) => ({ pair_id: `p${i}`, task: "r-wet-lot", side_a: { video_url: `/v/p${i}/a` }, side_b: { video_url: `/v/p${i}/b` } }));
const reveal = (o = "A") => ({ recorded: true, outcome: o, reveal_a: { meta: { id: "x/1", model: "gpt-6-luna" } }, reveal_b: { meta: { id: "x/2", model: "gemini-4-neon" } } });

/** A feed whose server answers when the test says so. */
async function opened(n = 3, more = {}) {
  const asked = [];
  globalThis.fetch = (url, init) => new Promise((done, fail) => asked.push({ url, body: init?.body && JSON.parse(init.body), answer: (status, body = {}) => done(new Response(JSON.stringify(body), { status })), fail: () => fail(new TypeError("no connection")) }));
  const log = { states: [], saved: [], finished: 0, waits: [] };
  const feed = startFeed({
    voter: () => "v_test", layout: () => "stacked", show: (s) => log.states.push(s),
    saved: (...a) => log.saved.push(a), finished: () => log.finished++, wait: (ms) => (log.waits.push(ms), Promise.resolve()), ...more,
  });
  feed.begin("free");
  asked[0].answer(200, { kind: "free", done: 0, pairs: pairs(n) });
  await settle();
  return { feed, asked, log, now: () => log.states.at(-1), votes: () => asked.filter((a) => a.body) };
}

test("an early touch waits for two seconds of film and can be changed until then", async () => {
  const { feed, votes, now } = await opened();
  feed.pick("A");
  feed.look(LOOK_MS - 1);
  assert.equal(votes().length, 0);
  assert.equal(now().pick, "A");
  feed.pick("B");
  feed.look(1);
  assert.equal(votes().length, 1);
  const { vote_key, ...body } = votes()[0].body;
  assert.deepEqual(body, { pair_id: "p0", outcome: "B", voter: "v_test", layout: "stacked", watch_ms: LOOK_MS });
  assert.match(vote_key, /^[0-9a-f]{16}$/);
});

test("double taps and late touches send one vote", async () => {
  const { feed, votes, now, log } = await opened();
  feed.look(LOOK_MS);
  for (const o of ["A", "A", "B", "tie"]) feed.pick(o);
  feed.look(500);
  assert.equal(votes().length, 1);
  votes()[0].answer(200, reveal());
  await settle();
  feed.pick("B");
  feed.look(5000);
  assert.equal(votes().length, 1);
  assert.equal(now().phase, "names");
  assert.equal(log.saved.length, 1);
});

test("a vote that gets lost is sent again with the same key, then the visitor decides", async () => {
  const { feed, votes, now, log } = await opened();
  feed.look(LOOK_MS);
  feed.pick("A");
  for (let i = 0; i < 4; i++) {
    assert.equal(votes().length, i + 1);
    if (i % 2) votes()[i].answer(502);
    else votes()[i].fail();
    await settle();
  }
  assert.equal(now().phase, "problem");
  assert.deepEqual(log.waits, [1000, 3000, 8000]);
  feed.retry();
  votes()[4].answer(200, reveal());
  await settle();
  assert.equal(new Set(votes().map((v) => JSON.stringify(v.body))).size, 1);
  assert.equal(log.saved.length, 1);
  assert.equal(now().phase, "names");
});

test("a round that the server has forgotten starts again", async () => {
  const { feed, votes, asked, now } = await opened();
  feed.look(LOOK_MS);
  feed.pick("A");
  votes()[0].answer(404);
  await settle();
  assert.match(asked.at(-1).url, /arena\/round\?kind=free/);
  asked.at(-1).answer(200, { kind: "free", done: 0, pairs: pairs(2) });
  await settle();
  assert.deepEqual([now().phase, now().renewed, now().pick], ["watch", true, null]);
});

test("nothing is known about a pair before its answer is stored", async () => {
  const { feed, votes, now } = await opened();
  feed.look(LOOK_MS);
  feed.pick("A");
  assert.equal(now().answer, null);
  assert.deepEqual(Object.keys(now().pair).sort(), ["pair_id", "side_a", "side_b", "task"]);
  votes()[0].answer(200, reveal());
  await settle();
  feed.next();
  assert.deepEqual([now().pair.pair_id, now().answer, now().pick, now().phase], ["p1", null, null, "watch"]);
});

test("a round ends once, and a round without a vote does not count", async () => {
  const { feed, votes, now, log } = await opened(2);
  feed.look(LOOK_MS);
  feed.pick("tie");
  votes()[0].answer(200, reveal("tie"));
  await settle();
  feed.next();
  feed.next(); // left out
  feed.next();
  assert.deepEqual([now().phase, now().marks, log.finished], ["end", ["voted", "skipped"], 1]);

  const idle = await opened(1);
  idle.feed.next();
  assert.deepEqual([idle.now().phase, idle.log.finished], ["end", 0]);
});

test("no pairs and no connection are said, and trying again asks again", async () => {
  const { feed, asked, now } = await opened(0);
  assert.equal(now().phase, "empty");
  feed.begin("close", "last-call");
  assert.match(asked.at(-1).url, /kind=close&voter=v_test&task=last-call/);
  asked.at(-1).fail();
  await settle();
  assert.equal(now().phase, "offline");
  feed.retry();
  assert.match(asked.at(-1).url, /kind=close&voter=v_test&task=last-call/);
});

/* The profile */

const six = ["a", "b", "c", "d", "e", "f"];
/** Random numbers that are the same in every run of the tests. */
function dice(seed) {
  let s = seed;
  return () => (s = (s * 48271) % 2147483647) / 2147483647;
}

test("version names lead to the base model, as on the server", () => {
  const want = JSON.parse(readFileSync(new URL("./fixtures/base-models.json", import.meta.url), "utf8"));
  assert.deepEqual(Object.fromEntries(baseModels(Object.keys(want))), want);
});

test("the strengths are the most likely ones", () => {
  // One game: the slope of the prior, -x, meets the slope of the game, 1 / (1 + e^(2x)), at 0.3374.
  const t = fit(["a", "b"], [{ a: "a", b: "b", won: 1 }]);
  assert.ok(Math.abs(t.mean[0] - 0.3374) < 1e-3, String(t.mean[0]));
  assert.ok(Math.abs(t.mean[0] + t.mean[1]) < 1e-9);
  // The covariance is the inverse of the curvature.
  const p = 1 / (1 + Math.exp(t.mean[1] - t.mean[0]));
  const w = p * (1 - p);
  assert.ok(Math.abs(t.cov[0][0] - (1 + w) / (1 + 2 * w)) < 1e-9);
  assert.ok(Math.abs(t.cov[0][1] - w / (1 + 2 * w)) < 1e-9);
  // "About the same" pulls two models together, whichever stood first.
  const even = fit(["a", "b"], [{ a: "a", b: "b", won: 0.5 }, { a: "b", b: "a", won: 0.5 }]);
  assert.deepEqual(even.mean, [0, 0]);
  assert.ok(Math.abs(prefers(even, 0, 1) - 0.5) < 1e-6);
});

test("the chances to be first add up, follow the votes and do not change by themselves", () => {
  const t = fit(six, [{ a: "a", b: "b", won: 1 }, { a: "a", b: "c", won: 1 }, { a: "d", b: "a", won: 0 }]);
  const first = chancesToBeFirst(t, [0, 1, 2, 3, 4, 5]);
  assert.ok(Math.abs(first.reduce((x, y) => x + y) - 1) < 1e-9);
  assert.equal(Math.max(...first), first[0]);
  assert.deepEqual(first, chancesToBeFirst(t, [0, 1, 2, 3, 4, 5]));
});

test("somebody who answers by coin toss gets no favourite", () => {
  const roll = dice(20261222);
  for (const n of [ENOUGH, 20, 40, 80]) {
    let named = 0;
    const visitors = 200;
    for (let v = 0; v < visitors; v++) {
      const games = Array.from({ length: n }, () => {
        const i = Math.floor(roll() * 6);
        const j = (i + 1 + Math.floor(roll() * 5)) % 6;
        return { a: six[i], b: six[j], won: roll() < 0.5 ? 1 : 0 };
      });
      if (profile(six, games).favourite) named++;
    }
    assert.ok(named / visitors <= 0.05, `${named} of ${visitors} after ${n} votes`);
  }
});

test("a clear taste is found, and not before ten votes", () => {
  const round = six.slice(1).map((b) => ({ a: "a", b, won: 1 }));
  const early = profile(six, round);
  assert.equal(early.favourite, null);
  assert.equal(early.places[0].model, "a");
  const late = profile(six, [...round, ...round, ...round, ...round, ...round, ...round]);
  assert.equal(late.favourite?.model, "a");
  assert.deepEqual(late.running, ["a"]);
  assert.ok(late.focus > early.focus && early.focus > 0 && late.focus < 1);
});

test("before the first vote every model is in the running", () => {
  const p = profile(six, []);
  assert.deepEqual([p.places, p.running.length, p.favourite, p.focus], [[], 6, null, 0]);
  assert.equal(profile([], []).favourite, null);
});

test("one vote rules nobody out, whatever the number of models", () => {
  for (const n of [2, 6, 11, 12, 15]) {
    const many = Array.from({ length: n }, (_, i) => `m${i}`);
    assert.equal(profile(many, []).running.length, n);
    if (n > 2) assert.equal(profile(many, [{ a: "m0", b: "m1", won: 1 }]).running.length, n);
  }
});

test("a difference from the AI judges needs clear votes", () => {
  const judges = { a: 20, b: 80, c: 82 };
  const some = Array.from({ length: 5 }, () => ({ a: "a", b: "b", won: 1 }));
  assert.equal(againstJudges(fit(["a", "b", "c"], some), judges), null);
  const found = againstJudges(fit(["a", "b", "c"], [...some, ...some, ...some]), judges);
  assert.deepEqual([found.liked, found.judged], ["a", "b"]);
  assert.equal(againstJudges(fit(["a", "b", "c"], [...some, ...some, ...some]), { a: 78, b: 80, c: 82 }), null);
});

test("without votes the order is that of the AI judges", () => {
  assert.equal(profile(six, [], judgesStart({ a: 80, b: 40, c: 30, d: 20, e: 20, f: 20 })).running[0], "a");
});

/* The models */

const row = (model, scene, run, judge, cost, wall, more = {}) => ({
  model, system_key: model, avg_judge_score: judge, scoring_version: "v2.3", ...more,
  scene_scores: [{ id: scene, run_id: run, judge_score: judge, judge_valid: true, cost_effective_usd: cost, cost_basis: "billed", scoring_version: "v2.3", wall_s: wall }],
});
const board = { rows: [row("gpt-6.3-astra", "s", "s/1", 80, 4, 480), row("Qwen/Qwen4-35B-A3B", "s", "s/2", 30, null, 2400), row("local/Swift-Qwen4-35B-A3B-FP8", "s", "s/3", 40, 0.01, 2400)] };
const vote = (a, b, o, more = {}) => ({ t: 1, kind: "free", scene: "s", a, b, ma: { "s/1": "gpt-6.3-astra", "s/2": "Qwen/Qwen4-35B-A3B", "s/3": "local/Swift-Qwen4-35B-A3B-FP8" }[a], mb: { "s/1": "gpt-6.3-astra", "s/2": "Qwen/Qwen4-35B-A3B", "s/3": "local/Swift-Qwen4-35B-A3B-FP8" }[b], o, ...more });

test("two versions of a model are one choice, and say nothing about a taste", () => {
  const m = modelsOf(board);
  assert.deepEqual(m.ids, ["gpt-6.3-astra", "qwen4-35b-a3b"]);
  assert.equal(m.name("qwen4-35b-a3b"), "Qwen4 35B A3B");
  assert.equal(m.judges["qwen4-35b-a3b"], 35);
  assert.deepEqual(gamesOf([vote("s/1", "s/3", "B"), vote("s/2", "s/3", "A"), vote("s/2", "s/1", "tie")], m), [
    { a: "gpt-6.3-astra", b: "qwen4-35b-a3b", won: 0 },
    { a: "qwen4-35b-a3b", b: "gpt-6.3-astra", won: 0.5 },
  ]);
  assert.deepEqual(sameAsJudges([vote("s/1", "s/2", "A"), vote("s/3", "s/1", "A"), vote("s/1", "s/2", "tie")], m), { same: 1, of: 2 });
});

test("the difference is told in the same way for both films, and only when it was measured", () => {
  const m = modelsOf(board);
  const [astra, qwen, swift] = ["s/1", "s/2", "s/3"].map(m.film);
  assert.deepEqual(difference(swift, astra), { ratio: 400, words: "cheaper" });
  assert.deepEqual(difference(astra, swift), { ratio: 400, words: "more expensive" });
  assert.deepEqual(difference(astra, qwen), { ratio: 5, words: "faster" });
  assert.deepEqual(difference(qwen, astra), { ratio: 5, words: "slower" });
  assert.equal(difference(null, astra), null);
  assert.deepEqual([ratioText(1.64), ratioText(9.94), ratioText(9.96), ratioText(1234)], ["1.6", "9.9", "10", "1,200"]);
});

/* The memory */

test("the profile stays on the device, and forgetting also changes the voter ID", () => {
  const id = getVoterID();
  assert.equal(getVoterID(), id);
  const m = withRound(withVote(remember(), vote("s/1", "s/2", "A")), "2026-12-22", "2026-12-22");
  assert.equal(keep(m), true);
  assert.deepEqual(remember(), m);
  assert.deepEqual(forget(), { votes: [], rounds: 0, days: [], daily: "" });
  assert.deepEqual(remember().votes, []);
  assert.notEqual(getVoterID(), id);
});

test("blocked or full storage loses nothing during the visit", () => {
  const no = () => {
    throw new DOMException("no", "QuotaExceededError");
  };
  window.localStorage = { getItem: no, setItem: no, removeItem: no };
  assert.equal(keep(remember()), false);
  const id = newVoterID();
  assert.equal(getVoterID(), id); // not one ID that all such visitors share
  assert.match(id, /^v_[0-9a-f]{16}$/);
  forget();
  assert.notEqual(getVoterID(), id);
});

test("damaged memory counts as nothing", () => {
  for (const bad of ["{", "null", "[]", '{"votes":7,"rounds":-1,"days":"x"}', '{"votes":[null,{"a":1}],"days":["today"]}']) {
    window.localStorage.setItem("rb_feed", bad);
    assert.deepEqual(remember(), { votes: [], rounds: 0, days: [], daily: "" }, bad);
  }
});

test("one day off does not end the days in a row, two do", () => {
  assert.equal(streak([], "2026-12-22"), 0);
  assert.equal(streak(["2026-12-18", "2026-12-20", "2026-12-21"], "2026-12-22"), 3);
  assert.equal(streak(["2026-12-17", "2026-12-20", "2026-12-21"], "2026-12-22"), 2);
  assert.equal(streak(["2026-12-19"], "2026-12-22"), 0);
  assert.equal(streak(["2026-12-31", "2027-01-01"], "2027-01-02"), 2);
  assert.deepEqual(withRound(withRound(remember(), "2026-12-22"), "2026-12-22").days, ["2026-12-22"]);
});

/* The card */

test("a shared link carries only models of this site", () => {
  const link = cardLink(["gpt-6.3-astra", "qwen4-35b-a3b", "x", "y"]);
  assert.equal(link, "https://site.test/vote#top=gpt-6.3-astra,qwen4-35b-a3b,x");
  assert.deepEqual(readCard(new URL(link).hash, ["gpt-6.3-astra", "qwen4-35b-a3b"]), ["gpt-6.3-astra", "qwen4-35b-a3b"]);
  assert.deepEqual(readCard("#top=Buy%20now,%E0%A4%A,gpt-6.3-astra,gpt-6.3-astra", ["gpt-6.3-astra"]), ["gpt-6.3-astra"]);
  assert.deepEqual(readCard("#other", ["gpt-6.3-astra"]), []);
});

test("the picture takes a still with something to see, and names the public address", () => {
  const still = (pixel) => Array.from({ length: 64 * 36 }, (_, i) => [...pixel(i % 64, Math.floor(i / 64)), 255]).flat();
  const grey = (l) => [l, l, l];
  const night = lively(still((x, y) => grey(x === 30 && y === 20 ? 255 : 6)), 64);
  const boat = lively(still((x, y) => grey((x >> 2) + (y >> 2) & 1 ? 150 : 70)), 64);
  const white = lively(still(() => grey(255)), 64);
  assert.ok(boat > white && white > night, `${boat} ${white} ${night}`);
  assert.deepEqual(["127.0.0.1:8080", "localhost:5173", "bench.example"].map(siteAddress), ["realism.automagik.si", "realism.automagik.si", "bench.example"]);
});

/* The page and its answer moment */

let vite;
let page;
before(async () => {
  vite = await createServer({ root: fileURLToPath(new URL("..", import.meta.url)), server: { middlewareMode: true, hmr: false, ws: false }, appType: "custom", logLevel: "error" });
  page = await vite.ssrLoadModule("/src/pages/Vote.tsx");
});
after(() => vite.close());

test("only a finger or a mouse makes the next pair come by itself", () => {
  const touch = { pointerType: "touch", width: 23, height: 23, pressure: 1 };
  assert.equal(page.byHand(touch), true);
  assert.equal(page.byHand({ pointerType: "mouse", width: 1, height: 1, pressure: 0.5 }), true);
  // What screen readers send for a double tap on a button.
  for (const e of [{ pointerType: "mouse", width: 1, height: 1, pressure: 0 }, { pointerType: "", width: 0, height: 0, pressure: 0 }, { pointerType: "touch", width: 0, height: 0, pressure: 0 }]) assert.equal(page.byHand(e), false);
});

test("the answer moment uses the same words for either film", () => {
  const m = modelsOf(board);
  const films = { A: m.film("s/1"), B: m.film("s/3") };
  const words = { A: "Top", B: "Bottom" };
  assert.deepEqual(page.factOf("A", films, words), { who: "Your pick:", ratio: 400, words: "more expensive" });
  assert.deepEqual(page.factOf("B", films, words), { who: "Your pick:", ratio: 400, words: "cheaper" });
  assert.deepEqual(page.factOf("tie", films, words), { who: "Bottom one:", ratio: 400, words: "cheaper" });
  assert.deepEqual(page.factOf("tie", { A: films.B, B: films.A }, words), { who: "Top one:", ratio: 400, words: "cheaper" });
  assert.equal(page.factOf("A", { A: null, B: null }, words), null);

  assert.equal(page.othersText({ others: { people: 0 } }, "A"), "first vote on this pair");
  assert.equal(page.othersText({ others: { people: 9 } }, "A"), "one of the first votes");
  const many = { others: { people: 12, a: 3, b: 7, same: 2 } };
  assert.deepEqual(["A", "B", "tie"].map((o) => page.othersText(many, o)), ["3 of 12 others said so too", "7 of 12 others said so too", "2 of 12 others said so too"]);
  assert.equal(page.leftText(profile(six, [])), "Your favourite: 6 left");
});

/* The page that names a model */

test("the needs follow the rules of the start page, and few votes say that they are few", async () => {
  const { fits, choices, howSure, yours } = await vite.ssrLoadModule("/src/pages/YourModel.tsx");
  const none = new Set();
  const any = { need: "", time: "" };
  const priced = { model: "a", cost_basis: "billed", has_cost: true, avg_cost_usd: 0.4, avg_wall_s: 600, scene_scores: [] };
  const local = { ...priced, is_local: true, cost_basis: "electricity", avg_cost_usd: 0.01 };
  assert.equal(fits(priced, { ...any, need: "price" }, none), true);
  assert.equal(fits({ ...priced, avg_cost_usd: 1 }, { ...any, need: "price" }, none), false);
  assert.equal(fits({ ...priced, has_cost: false, avg_cost_usd: undefined }, { ...any, need: "price" }, none), false);
  // Electricity is not an API price, however low it is.
  assert.equal(fits(local, { ...any, need: "price" }, none), false);
  assert.deepEqual([fits(local, { ...any, need: "local" }, none), fits(priced, { ...any, need: "local" }, none)], [true, false]);

  const m = modelsOf(board);
  const list = choices(yours(m, []), m, any, none);
  assert.equal(list[0].id, "gpt-6.3-astra");
  assert.ok(Math.abs(list.reduce((s, c) => s + c.first, 0) - 1) < 1e-9);
  assert.equal(howSure(0, list, m.name).word, "Not your votes yet");
  assert.equal(howSure(9, list, m.name).word, "Leading for you so far");
  assert.notEqual(howSure(10, list, m.name).word, "Leading for you so far");

  // From the first vote on, the page names the same model as the card, whatever the judges say.
  const [first, last] = [list[0].id, list.at(-1).id];
  for (const votes of [1, 4, 12]) {
    const games = Array.from({ length: votes }, () => ({ a: last, b: first, won: 1 }));
    const page = choices(yours(m, games), m, any, none);
    assert.equal(page[0].id, last);
    assert.equal(page[0].id, profile(m.ids, games).places[0].model);
  }
});

test("an API bill is never compared with electricity", () => {
  const cheap = { rows: [board.rows[0], row("local/x", "s", "s/9", 30, 0.01, 480, { is_local: true })] };
  cheap.rows[1].scene_scores[0].cost_basis = "electricity";
  const m = modelsOf(cheap);
  assert.deepEqual(difference(m.film("s/9"), m.film("s/1")), { ratio: null, words: "about the same time" });
});
