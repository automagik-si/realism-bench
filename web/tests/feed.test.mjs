// The voting feed: one vote per pair, a profile that does not see favourites in noise, and a memory
// that survives a browser without storage.
import test, { after, afterEach, before, beforeEach } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { createServer } from "vite";
import { LOOK_MS, startFeed } from "../src/feed.ts";
import { streak, withRound, withVote } from "../src/memory.ts";
import { choices, difference, gamesOf, modelsOf, named, ratioText, sameAsJudges, tasteOf } from "../src/models.ts";
import { againstJudges, baseModels, chancesToBeFirst, ENOUGH, fit, leaders, needed, prefers, profile } from "../src/taste.ts";
import { cardLink, lively, readCard, siteAddress } from "../src/card.ts";

const realFetch = globalThis.fetch;
/** What a browser with working storage has. */
function storage() {
  const kept = new Map();
  return { getItem: (k) => kept.get(k) ?? null, setItem: (k, v) => void kept.set(k, String(v)), removeItem: (k) => void kept.delete(k) };
}
let vite;
let page;
before(async () => {
  vite = await createServer({ root: fileURLToPath(new URL("..", import.meta.url)), server: { middlewareMode: true, hmr: false, ws: false }, appType: "custom", logLevel: "error" });
  page = await vite.ssrLoadModule("/src/pages/Vote.tsx");
});
after(() => vite.close());

/** What one tab has of the memory: its own copy of the modules, on the storage that all tabs share. */
async function newTab() {
  vite.moduleGraph.invalidateAll();
  return { ...(await vite.ssrLoadModule("/src/memory.ts")), ...(await vite.ssrLoadModule("/src/voter.ts")) };
}
/** A browser, with one tab open. */
let forget, isKept, onChange, remember, update, getVoterID, newVoterID;
async function openBrowser(localStorage = storage(), host = "bench.example") {
  globalThis.window = Object.assign(new EventTarget(), { localStorage, location: { host } });
  ({ forget, isKept, onChange, remember, update, getVoterID, newVoterID } = await newTab());
}
beforeEach(() => openBrowser());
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
  feed.pick(now().pair.pair_id, "A");
  feed.look(LOOK_MS - 1);
  assert.equal(votes().length, 0);
  assert.equal(now().pick, "A");
  feed.pick(now().pair.pair_id, "B");
  feed.look(1);
  assert.equal(votes().length, 1);
  const { vote_key, ...body } = votes()[0].body;
  assert.deepEqual(body, { pair_id: "p0", outcome: "B", voter: "v_test", layout: "stacked", watch_ms: LOOK_MS });
  assert.match(vote_key, /^[0-9a-f]{16}$/);
});

test("double taps and late touches send one vote", async () => {
  const { feed, votes, now, log } = await opened();
  feed.look(LOOK_MS);
  for (const o of ["A", "A", "B", "tie"]) feed.pick("p0", o);
  feed.look(500);
  assert.equal(votes().length, 1);
  votes()[0].answer(200, reveal());
  await settle();
  feed.pick(now().pair.pair_id, "B");
  feed.look(5000);
  assert.equal(votes().length, 1);
  assert.equal(now().phase, "names");
  assert.equal(log.saved.length, 1);
});

test("a vote that gets lost is sent again with the same key, then the visitor decides", async () => {
  const { feed, votes, now, log } = await opened();
  feed.look(LOOK_MS);
  feed.pick(now().pair.pair_id, "A");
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
  feed.pick(now().pair.pair_id, "A");
  votes()[0].answer(404);
  await settle();
  assert.match(asked.at(-1).url, /arena\/round\?kind=free/);
  asked.at(-1).answer(200, { kind: "free", done: 0, pairs: pairs(2) });
  await settle();
  assert.deepEqual([now().phase, now().note, now().pick], ["watch", "renewed", null]);
});

test("a pair that was judged before is no dead end", async () => {
  const { feed, votes, now, log } = await opened(2);
  feed.look(LOOK_MS);
  feed.pick("p0", "A");
  votes()[0].answer(409);
  await settle();
  assert.deepEqual([now().phase, now().pair.pair_id, now().note, now().marks, log.saved.length], ["watch", "p1", "already", ["skipped", ""], 0]);
  feed.look(LOOK_MS);
  feed.pick("p1", "A");
  votes()[1].answer(409);
  await settle();
  assert.equal(now().phase, "end");
});

test("whatever began with one pair does nothing to the next one", async () => {
  const { feed, votes, now } = await opened();
  feed.look(LOOK_MS);
  feed.pick("p0", "A");
  votes()[0].answer(200, reveal());
  await settle();
  feed.next("p0");
  feed.next("p0"); // a second press, or a timer that comes late
  assert.deepEqual([now().pair.pair_id, now().marks], ["p1", ["voted", "", ""]]);
  feed.look(LOOK_MS);
  feed.pick("p0", "B");
  assert.deepEqual([now().pick, votes().length], [null, 1]);
});

test("an answer that arrives after forgetting everything is worth nothing", async () => {
  const saved = [];
  const { feed, votes, asked } = await opened(3, { voter: getVoterID, saved: (...a) => saved.push(a) });
  feed.look(LOOK_MS);
  feed.pick("p0", "A");
  forget();
  feed.begin("free");
  votes()[0].answer(200, reveal());
  await settle();
  assert.equal(saved.length, 0);
  assert.notEqual(new URLSearchParams(asked.at(-1).url.split("?")[1]).get("voter"), votes()[0].body.voter);
});

test("nothing is known about a pair before its answer is stored", async () => {
  const { feed, votes, now } = await opened();
  feed.look(LOOK_MS);
  feed.pick(now().pair.pair_id, "A");
  assert.equal(now().answer, null);
  assert.deepEqual(Object.keys(now().pair).sort(), ["pair_id", "side_a", "side_b", "task"]);
  votes()[0].answer(200, reveal());
  await settle();
  feed.next(now().pair.pair_id);
  assert.deepEqual([now().pair.pair_id, now().answer, now().pick, now().phase], ["p1", null, null, "watch"]);
});

test("a round ends once, and a round without a vote does not count", async () => {
  const { feed, votes, now, log } = await opened(2);
  feed.look(LOOK_MS);
  feed.pick(now().pair?.pair_id, "tie");
  votes()[0].answer(200, reveal("tie"));
  await settle();
  feed.next(now().pair?.pair_id);
  feed.next(now().pair?.pair_id); // left out
  feed.next(now().pair?.pair_id);
  assert.deepEqual([now().phase, now().marks, log.finished], ["end", ["voted", "skipped"], 1]);

  const idle = await opened(1);
  idle.feed.next("p0");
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

test("the page may ask for another round when one has no pairs", async () => {
  let more = false;
  const one = await opened(0, { empty: (round) => more && one.feed.begin("free", round.kind) });
  assert.equal(one.now().phase, "empty");
  more = true;
  one.feed.begin("daily");
  one.asked.at(-1).answer(200, { kind: "daily", day: "2026-12-23", done: 10, pairs: [] });
  await settle();
  assert.match(one.asked.at(-1).url, /kind=free&voter=v_test&task=daily/);
  assert.equal(one.now().phase, "loading"); // no "nothing left" in between
  assert.equal(one.log.states.filter((s) => s.phase === "empty").length, 1);
});

test("whoever forgets everything has not played the round that was open", async () => {
  const { feed, votes, now, log } = await opened(1, { voter: () => getVoterID() });
  feed.look(LOOK_MS);
  feed.pick("p0", "A");
  votes()[0].answer(200, reveal());
  await settle();
  forget();
  feed.next("p0");
  assert.deepEqual([now().phase, log.finished], ["end", 0]);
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

/** One more answer by coin toss about two of the models. */
function toss(ids, roll) {
  const i = Math.floor(roll() * ids.length);
  return { a: ids[i], b: ids[(i + 1 + Math.floor(roll() * (ids.length - 1))) % ids.length], won: roll() < 0.5 ? 1 : 0 };
}

/** The pair that teaches most about these votes, as internal/server/taste.go chooses it. */
function telling(ids, t, roll) {
  const like = t.mean.map((m) => 1 / (1 + Math.exp(-m)));
  let best = null;
  let most = -1;
  for (let a = 0; a < ids.length; a++) {
    for (let b = 0; b < a; b++) {
      const p = 1 / (1 + Math.exp(t.mean[b] - t.mean[a]));
      const worth = p * (1 - p) * (t.cov[a][a] + t.cov[b][b] - 2 * t.cov[a][b]) * (0.5 + like[a] + like[b]) * (0.8 + 0.4 * roll());
      if (worth > most) [most, best] = [worth, { a: ids[a], b: ids[b] }];
    }
  }
  return { ...best, won: roll() < 0.5 ? 1 : 0 };
}

for (const chosen of [false, true]) {
  test(`of the visitors who answer by coin toss, at most one in twenty is ever told of a favourite, or that the AI judges say the opposite (${chosen ? "pairs as the server chooses them" : "random pairs"})`, () => {
    for (let n = 2; n <= 12; n++) {
      const roll = dice(20261223 + n);
      const ids = Array.from({ length: n }, (_, i) => `m${i}`);
      const judges = Object.fromEntries(ids.map((id, i) => [id, 20 + 5 * i]));
      const visitors = 200;
      let named = 0;
      let against = 0;
      for (let v = 0; v < visitors; v++) {
        const games = [];
        let t = fit(ids, games);
        let [favourite, opposite] = [false, false];
        // The page looks after every vote. A favourite needs the first place with this chance, and
        // then no other model is likelier to be liked better. That is quick to see, so most looks
        // end there.
        const hopeless = () => {
          const first = t.mean.indexOf(Math.max(...t.mean));
          return ids.some((_, i) => i !== first && prefers(t, first, i) < needed(n) - 0.02);
        };
        while (games.length < 100) {
          games.push(chosen ? telling(ids, t, roll) : toss(ids, roll));
          t = fit(ids, games);
          if (games.length < ENOUGH) continue;
          favourite ||= !hopeless() && !!profile(ids, games).favourite;
          opposite ||= !!againstJudges(t, judges);
        }
        named += favourite;
        against += opposite;
      }
      assert.ok(named / visitors <= 0.05, `${n} models: ${named} of ${visitors} have a favourite`);
      assert.ok(against / visitors <= 0.05, `${n} models: ${against} of ${visitors} against the judges`);
    }
  });
}

test("a clear taste for one of two models is found, but not at once", () => {
  const wins = (n) => profile(["a", "b"], Array.from({ length: n }, () => ({ a: "a", b: "b", won: 1 })));
  assert.equal(wins(ENOUGH).favourite, null);
  assert.deepEqual(wins(ENOUGH).running, ["a", "b"]);
  assert.equal(wins(40).favourite?.model, "a");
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
  assert.deepEqual([leaders(p), p.running.length, p.favourite, p.focus], [[], 6, null, 0]);
  assert.equal(profile([], []).favourite, null);
});

test("one vote rules nobody out, whatever the number of models", () => {
  for (const n of [2, 6, 11, 12, 15]) {
    const many = Array.from({ length: n }, (_, i) => `m${i}`);
    assert.equal(profile(many, []).running.length, n);
    assert.equal(profile(many, [{ a: "m0", b: "m1", won: 1 }]).running.length, n);
  }
});

test("the first place, the favourite and the models in the running never contradict each other", () => {
  for (const n of [2, 3, 6, 11]) {
    const roll = dice(n);
    const ids = Array.from({ length: n }, (_, i) => `m${i}`);
    const games = [];
    while (games.length < 60) {
      games.push(roll() < 0.6 ? { a: "m0", b: ids[1 + Math.floor(roll() * (n - 1))], won: 1 } : toss(ids, roll));
      const p = profile(ids, games);
      assert.equal(p.running.length === 1, p.favourite !== null);
      if (p.favourite) assert.deepEqual([p.favourite.model, p.running[0]], [p.places[0].model, p.places[0].model]);
    }
  }
});

test("a difference from the AI judges needs clear votes", () => {
  const judges = { a: 20, b: 80, c: 82 };
  const wins = (n) => fit(["a", "b", "c"], Array.from({ length: n }, () => ({ a: "a", b: "b", won: 1 })));
  assert.equal(againstJudges(wins(15), judges), null);
  const found = againstJudges(wins(40), judges);
  assert.deepEqual([found.liked, found.judged], ["a", "b"]);
  assert.equal(againstJudges(wins(40), { a: 78, b: 80, c: 82 }), null);
});

test("without votes the order is that of the AI judges, and models without a score come last", () => {
  const order = (games) => profile(six, games, { a: 40, b: 90, c: 0, e: 60 }).places.map((p) => p.model);
  assert.deepEqual(order([]), ["b", "e", "a", "c", "d", "f"]);
  // They also decide among the models that the visitor has not seen.
  assert.deepEqual(order([{ a: "d", b: "b", won: 1 }]), ["d", "e", "a", "c", "f", "b"]);
});

test("nobody has a favourite before they have seen every model", () => {
  const games = ["b", "c", "d", "e"].flatMap((b) => Array.from({ length: 40 }, () => ({ a: "a", b, won: 1 })));
  const p = profile(six, games);
  assert.ok(p.places[0].first >= needed(6), String(p.places[0].first));
  assert.equal(p.favourite, null);
  assert.ok(p.running.length > 1);
  assert.deepEqual(leaders(p).map((m) => m.model), ["a"]);
  assert.equal(profile(six, [...games, { a: "a", b: "f", won: 1 }]).favourite?.model, "a");
});

/* The models */

const row = (model, scene, run, judge, cost, wall, more = {}) => ({
  model, system_key: model, avg_judge_score: judge, scoring_version: "v2.3", ...more,
  scene_scores: [{ id: scene, run_id: run, film: true, judge_score: judge, judge_valid: true, cost_effective_usd: cost, cost_basis: "billed", scoring_version: "v2.3", wall_s: wall }],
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

const nothing = { votes: [], rounds: 0, days: [], daily: "" };
const stored = () => window.localStorage.getItem("rb_feed");
const add = (tab, a, b) => tab.update((m) => withVote(m, vote(a, b, "A")));

test("the profile stays on the device, and forgetting also changes the voter ID", async () => {
  const id = getVoterID();
  assert.equal(getVoterID(), id);
  update((m) => withRound(withVote(m, vote("s/1", "s/2", "A")), "2026-12-22", "2026-12-22"));
  assert.equal(isKept(), true);
  assert.equal(remember(), remember());
  assert.deepEqual((await newTab()).remember(), remember());
  forget();
  assert.deepEqual(remember(), nothing);
  assert.equal(stored(), null);
  const later = await newTab();
  assert.deepEqual(later.remember(), nothing);
  assert.notEqual(getVoterID(), id);
  assert.equal(later.getVoterID(), getVoterID());
});

test("blocked or full storage loses nothing during the visit", async () => {
  const no = () => {
    throw new DOMException("no", "QuotaExceededError");
  };
  const old = storage();
  old.setItem("realism_bench_voter_id", "v_old_111122223333");
  old.setItem("rb_feed", JSON.stringify(withVote(nothing, vote("s/1", "s/2", "A"))));
  const blocked = { getItem: no, setItem: no, removeItem: no };
  const full = { ...old, setItem: no };
  for (const [name, broken, before] of [["blocked", blocked, 0], ["full", full, 1]]) {
    await openBrowser(broken);
    assert.equal(remember().votes.length, before, name);
    assert.equal(isKept(), false, name);
    const id = getVoterID();
    add({ update }, "s/1", "s/3");
    // Another page of the same visit asks again.
    assert.equal(remember().votes.length, before + 1, name);
    assert.equal(getVoterID(), id, name);

    forget();
    assert.equal(remember().votes.length, 0, name);
    assert.notEqual(getVoterID(), id, name);
    assert.equal(getVoterID(), getVoterID(), name);
    // The next visit finds nothing of the old one either.
    const later = await newTab();
    assert.equal(later.remember().votes.length, 0, name);
    assert.notEqual(later.getVoterID(), id, name);
  }
});

test("forgetting everything counts in every open tab, whatever page it shows", async () => {
  const other = await newTab(); // it shows no page that listens
  add({ update }, "s/1", "s/2");
  assert.equal(other.remember().votes.length, 1);
  assert.equal(other.getVoterID(), getVoterID());
  const id = getVoterID();

  forget();
  assert.deepEqual(other.remember(), nothing);
  assert.notEqual(other.getVoterID(), id);
  assert.equal(other.getVoterID(), getVoterID());
  // The next vote there brings nothing back.
  add(other, "s/1", "s/3");
  assert.deepEqual(remember().votes.map((v) => v.b), ["s/3"]);
  assert.equal(JSON.parse(stored()).votes.length, 1);

  // Also when the browser itself has deleted the data of the site.
  window.localStorage.removeItem("rb_feed");
  window.localStorage.removeItem("realism_bench_voter_id");
  add(other, "s/1", "s/2");
  assert.equal(remember().votes.length, 1);
});

test("a tab that could not store its votes forgets them, too", async () => {
  add({ update }, "s/1", "s/2");
  const other = await newTab();
  const { setItem } = window.localStorage;
  window.localStorage.setItem = () => {
    throw new DOMException("full", "QuotaExceededError");
  };
  add(other, "s/1", "s/3");
  assert.deepEqual([other.remember().votes.length, other.isKept()], [2, false]);
  window.localStorage.setItem = setItem;
  forget();
  assert.deepEqual(other.remember(), nothing);
});

test("pages hear of votes and of forgetting, here and in other tabs", async () => {
  const other = await newTab();
  const heard = [];
  const stop = other.onChange(() => heard.push([other.remember().votes.length, other.getVoterID() === getVoterID()]));
  add(other, "s/1", "s/2");
  add({ update }, "s/1", "s/3");
  window.dispatchEvent(new Event("storage"));
  forget();
  window.dispatchEvent(new Event("pageshow"));
  assert.deepEqual(heard, [[1, true], [2, true], [0, true]]);
  stop();
  window.dispatchEvent(new Event("storage"));
  assert.equal(heard.length, 3);
});

test("damaged memory counts as nothing", async () => {
  for (const bad of ["{", "null", "[]", '{"votes":7,"rounds":-1,"days":"x"}', '{"votes":[null,{"a":1}],"days":["today"]}']) {
    window.localStorage.setItem("rb_feed", bad);
    assert.deepEqual((await newTab()).remember(), nothing, bad);
  }
});

test("one day off does not end the days in a row, two do", () => {
  assert.equal(streak([], "2026-12-22"), 0);
  assert.equal(streak(["2026-12-18", "2026-12-20", "2026-12-21"], "2026-12-22"), 3);
  assert.equal(streak(["2026-12-17", "2026-12-20", "2026-12-21"], "2026-12-22"), 2);
  assert.equal(streak(["2026-12-19"], "2026-12-22"), 0);
  assert.equal(streak(["2026-12-31", "2027-01-01"], "2027-01-02"), 2);
  assert.deepEqual(withRound(withRound(nothing, "2026-12-22"), "2026-12-22").days, ["2026-12-22"]);
});

/* The card */

test("a shared link carries only models of this site", () => {
  const link = cardLink(["gpt-6.3-astra", "qwen4-35b-a3b", "x", "y"]);
  assert.equal(link, "https://bench.example/vote#top=gpt-6.3-astra,qwen4-35b-a3b,x");
  assert.deepEqual(readCard(new URL(link).hash, ["gpt-6.3-astra", "qwen4-35b-a3b"]), ["gpt-6.3-astra", "qwen4-35b-a3b"]);
  assert.deepEqual(readCard("#top=Buy%20now,%E0%A4%A,gpt-6.3-astra,gpt-6.3-astra", ["gpt-6.3-astra"]), ["gpt-6.3-astra"]);
  assert.deepEqual(readCard(`${new URL(link).hash}&utm_source=x`, ["x"]), ["x"]);
  assert.deepEqual(readCard("#other", ["gpt-6.3-astra"]), []);
});

test("the picture takes a still with something to see, and names the public address", async () => {
  const still = (pixel) => Array.from({ length: 64 * 36 }, (_, i) => [...pixel(i % 64, Math.floor(i / 64)), 255]).flat();
  const grey = (l) => [l, l, l];
  const night = lively(still((x, y) => grey(x === 30 && y === 20 ? 255 : 6)), 64);
  const boat = lively(still((x, y) => grey((x >> 2) + (y >> 2) & 1 ? 150 : 70)), 64);
  const white = lively(still(() => grey(255)), 64);
  assert.ok(boat > white && white > night, `${boat} ${white} ${night}`);
  assert.deepEqual(["bench.example", "bench.example:8443"].map((h) => siteAddress(h)), ["bench.example", "bench.example:8443"]);
  // An address inside a network means nothing to others, and is nobody's business.
  for (const host of ["127.0.0.1:8080", "localhost:5173", "[::1]:80", "[fd00::1]", "10.0.0.7", "192.168.1.5:3000", "box", "box.tail1234.ts.net", "bench.internal", "nas.local", "x.home.arpa"]) {
    assert.equal(siteAddress(host), "realism.automagik.si", host);
    await openBrowser(undefined, host);
    assert.equal(cardLink(["x"]), "https://realism.automagik.si/vote#top=x", host);
  }
});

/* The page and its answer moment */

test("only a finger or a mouse makes the next pair come by itself", () => {
  const touch = { pointerType: "touch", width: 23, height: 23, pressure: 1 };
  assert.equal(page.isHand(touch), true);
  assert.equal(page.isHand({ pointerType: "mouse", width: 1, height: 1, pressure: 0.5 }), true);
  // What screen readers send for a double tap on a button.
  for (const e of [{ pointerType: "mouse", width: 1, height: 1, pressure: 0 }, { pointerType: "", width: 0, height: 0, pressure: 0 }, { pointerType: "touch", width: 0, height: 0, pressure: 0 }]) assert.equal(page.isHand(e), false);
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
  const { fits, howSure } = await vite.ssrLoadModule("/src/pages/YourModel.tsx");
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
  const all = (games) => choices(profile(m.ids, games, m.judges), m, () => true);
  const list = all([]);
  assert.equal(list[0].id, "gpt-6.3-astra");
  assert.ok(Math.abs(list.reduce((s, c) => s + c.first, 0) - 1) < 1e-9);
  assert.equal(howSure([], list, m).word, "Not your votes yet");
  const sure = (n) => {
    const games = Array.from({ length: n }, () => ({ a: list[0].id, b: list[1].id, won: 1 }));
    return howSure(games, all(games), m).word;
  };
  assert.deepEqual([1, 9, 10, 40].map(sure), ["Leading for you so far", "Leading for you so far", "Likely", "Quite sure"]);
});

test("a rejected model never stands before one that the visitor has not seen, and only votes on the list count", async () => {
  const { howSure } = await vite.ssrLoadModule("/src/pages/YourModel.tsx");
  const local = (model, run, judge) => row(model, "s", run, judge, 0.01, 480, { is_local: true });
  const m = modelsOf({ rows: [row("api-one", "s", "s/1", 80, 4, 480), row("api-two", "s", "s/2", 70, 4, 480), local("bad-local", "s/3", 60), local("good-local", "s/4", 20)] });
  const see = (games) => {
    const list = choices(profile(m.ids, games, m.judges), m, (r) => r.is_local);
    return [list.map((c) => c.id), howSure(games, list, m)];
  };
  const times = (n, g) => Array.from({ length: n }, () => g);
  const lost = times(10, { a: "bad-local", b: "api-one", won: 0 });
  const other = times(10, { a: "api-one", b: "api-two", won: 1 });

  const [order, said] = see(lost);
  assert.deepEqual(order, ["good-local", "bad-local"]);
  assert.equal(said.word, "Not judged by you yet");
  assert.match(said.text, /^You have not seen Good Local in a blind pair\. It stands first because/);

  // Ten votes on two models that are not in the list say nothing about these two.
  assert.deepEqual(see(other), [["bad-local", "good-local"], { word: "Not judged by you yet", text: "You have not seen these models in a blind pair. This is the order of the AI judges." }]);
  assert.match(see([...other, { a: "good-local", b: "bad-local", won: 1 }])[1].text, /^Only 1 vote on these models so far/);

  // A model that the visitor liked stands before one that they have not seen, without a claim about the two.
  const [liked, early] = see(times(12, { a: "bad-local", b: "api-one", won: 1 }));
  assert.deepEqual([liked[0], early.word], ["bad-local", "Too early"]);
  assert.match(early.text, /you have not seen Good Local/);
});

test("the page speaks of the AI judges' order only when they have scored a model that fits", async () => {
  const { howSure } = await vite.ssrLoadModule("/src/pages/YourModel.tsx");
  const say = (judge) => {
    const m = modelsOf({ rows: [row("one-x", "s", "s/1", judge, 1, 480), row("two-x", "s", "s/2", null, 1, 480), row("three-x", "s", "s/3", 50, 1, 480), row("four-x", "s", "s/4", 40, 1, 480)] });
    const texts = (games) => howSure(games, choices(profile(m.ids, games, m.judges), m, (r) => /one|two/.test(r.model)), m).text;
    return [texts([]), texts([{ a: "three-x", b: "four-x", won: 1 }])];
  };
  for (const text of say(60)) assert.match(text, /This is the order of the AI judges\./);
  for (const text of say(null)) assert.match(text, /There is no score by the AI judges yet\./);
});

test("a model without a film that the feed can show does not stand in the way of a favourite", () => {
  const names = ["a-x", "b-x", "c-x"];
  const votes = Array.from({ length: 30 }, (_, i) => ({ ...vote("s/1", "s/2", "A"), a: "s/a-x", b: `s/${names[1 + (i % 2)]}`, ma: "a-x", mb: names[1 + (i % 2)] }));
  const with_ = (...more) => modelsOf({ rows: [...names.map((n) => row(n, "s", `s/${n}`, 50, 1, 480)), ...more] }, votes);
  const film = row("d-x", "s", "s/d-x", 50, 1, 480);
  assert.equal(tasteOf(votes, with_(film)).favourite, null, "the visitor can still meet it");

  const failed = structuredClone(film);
  delete failed.scene_scores[0].film;
  const alone = row("e-x", "other", "other/e-x", 50, 1, 480); // no other model has a film of this scene
  const m = with_(failed, alone, row("local/E-X-FP8", "other", "other/e2", 50, 1, 480));
  assert.deepEqual(m.ids, names);
  assert.equal(tasteOf(votes, m).favourite?.model, "a-x");
  // Two versions of one model are no meeting. A model that was met stays, also when its film is gone.
  assert.deepEqual(modelsOf({ rows: [failed, alone] }, [{ ...votes[0], ma: "e-x", mb: "E-X-FP8" }, votes[1]]).ids, ["a-x", "c-x"]);
});

test("the page is not sure about models that the visitor has not seen, and says which", async () => {
  const { howSure } = await vite.ssrLoadModule("/src/pages/YourModel.tsx");
  const locals = [1, 2, 3, 4, 5].map((n) => row(`l${n}-x`, "s", `s/l${n}`, 60 - n, 0.01, 480, { is_local: true }));
  const m = modelsOf({ rows: [...locals, ...[1, 2, 3, 4, 5, 6, 7, 8].map((n) => row(`api${n}-x`, "s", `s/a${n}`, 70 - n, 4, 480))] });
  const say = (games) => {
    const list = choices(profile(m.ids, games, m.judges), m, (r) => r.is_local);
    return [list[0], howSure(games, list, m)];
  };
  const games = [1, 2, 3, 4, 5, 6, 7, 8].flatMap((n) => Array.from({ length: 10 }, () => ({ a: "l1-x", b: `api${n}-x`, won: 1 })));
  const [best, sure] = say(games);
  assert.ok(best.id === "l1-x" && best.first >= needed(5), `${best.id} ${best.first}`);
  assert.deepEqual(sure, { word: "Too early", text: "It leads after your 80 votes on these models, but you have not seen L2 X, L3 X and 2 more in a blind pair yet." });
  assert.equal(profile(m.ids, games, m.judges).favourite, null);
  assert.equal(say([...games, ...[2, 3, 4, 5].map((n) => ({ a: "l1-x", b: `l${n}-x`, won: 1 }))])[1].word, "Quite sure");
  assert.deepEqual([[], ["A"], ["A", "B"], ["A", "B", "C"], ["A", "B", "C", "D"]].map(named), ["", "A", "A and B", "A, B and C", "A, B and 2 more"]);
});

test("the card names the same models as the page, for any votes", async () => {
  const { RoundCard, bestOf } = await vite.ssrLoadModule("/src/components/RoundCard.tsx");
  const { fits } = await vite.ssrLoadModule("/src/pages/YourModel.tsx");
  const none = new Set();
  const cheap = { cost_basis: "billed", has_cost: true, avg_cost_usd: 0.4 };
  const local = { is_local: true, cost_basis: "electricity", has_cost: true, avg_cost_usd: 0.01 };
  const rows = [["one-api", 80, cheap], ["two-api", 70, cheap], ["three-api", 60, { ...cheap, avg_cost_usd: 4 }], ["four-api", 50, cheap], ["one-local", 45, local], ["two-local", null, local], ["three-local", 20, local]];
  const m = modelsOf({ rows: rows.map(([name, judge, more]) => row(name, "s", `s/${name}`, judge, 1, 480, more)) });
  const text = (type, props) => renderToStaticMarkup(createElement(type, props)).replace(/<[^>]+>/g, "|");
  const roll = dice(7);
  let rejected = 0;
  for (let n = 1; n <= 300; n++) {
    // Some visitors have seen only a few of the models.
    const met = m.ids.filter(() => roll() < 0.6);
    if (met.length < 2) continue;
    const votes = Array.from({ length: 1 + (n % 25) }, () => {
      const { a, b, won } = toss(met, roll);
      return { ...vote("s/1", "s/2", won ? "A" : "B"), a: `s/${a}`, b: `s/${b}`, ma: a, mb: b };
    });
    const p = tasteOf(votes, m);
    const card = text(RoundCard, { profile: p, before: p, models: m, wrong: none, memory: { ...nothing, votes, rounds: 2 }, kind: "free", votes, streak: 0, dailyOpen: false, kept: true, onPlay() {} });
    const first = (need) => choices(p, m, (r) => fits(r, { need, time: "" }, none))[0];
    assert.match(card, new RegExp(`Leading for you so far\\|+${m.name(first("").id)}\\|`), `visitor ${n}`);
    for (const [need, term] of [["price", "Best under \\$1 a scene by API"], ["local", "Best on your own computer"]]) {
      const best = first(need);
      assert.match(card, new RegExp(`${term}\\|+${m.name(best.id)}\\|`), `visitor ${n}, ${need}`);
      if (!best.met && choices(p, m, (r) => fits(r, { need, time: "" }, none)).some((c) => c.met)) rejected++;
    }
  }
  assert.ok(rejected > 20, `only ${rejected} visitors had rejected all they knew of a kind`);
  const lost = tasteOf(Array.from({ length: 10 }, () => ({ ...vote("s/1", "s/2", "B"), a: "s/one-local", b: "s/one-api", ma: "one-local", mb: "one-api" })), m);
  assert.deepEqual(bestOf(lost, m, (r) => r.is_local), { id: "three-local", note: "You have not seen it yet. The ones you have seen did not win you over." });
  assert.deepEqual(bestOf(lost, m, (r) => !r.is_local), { id: "one-api", note: "Number 1 of the 2 models you have judged." });
  assert.equal(bestOf(lost, m, () => false), null);
});

test("an API bill is never compared with electricity", () => {
  const cheap = { rows: [board.rows[0], row("local/x", "s", "s/9", 30, 0.01, 480, { is_local: true })] };
  cheap.rows[1].scene_scores[0].cost_basis = "electricity";
  const m = modelsOf(cheap);
  assert.deepEqual(difference(m.film("s/9"), m.film("s/1")), { ratio: null, words: "about the same time" });
});
