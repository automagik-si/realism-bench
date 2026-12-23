// Which model is recommended, which rows wait behind a button, and where the ranks end.
import test, { after, before } from "node:test";
import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { createServer } from "vite";
import { nearestStop, pickTiles } from "../src/wallFilms.ts";
import { isFastest, picks } from "../src/picks.ts";
import { foldVariants } from "../src/variants.ts";

let vite, Ranking, Wall, Choose, Run, Home, App, Frame, Board;
before(async () => {
  vite = await createServer({ root: fileURLToPath(new URL("..", import.meta.url)), server: { middlewareMode: true, hmr: false, ws: false }, appType: "custom", logLevel: "silent" });
  globalThis.window = { location: new URL("http://localhost/"), history: { state: null } };
  Ranking = await vite.ssrLoadModule("/src/components/Ranking.tsx");
  Wall = await vite.ssrLoadModule("/src/components/Wall.tsx");
  Choose = await vite.ssrLoadModule("/src/components/Choose.tsx");
  Run = await vite.ssrLoadModule("/src/pages/Run.tsx");
  Home = await vite.ssrLoadModule("/src/pages/Home.tsx");
  App = await vite.ssrLoadModule("/src/App.tsx");
  Frame = await vite.ssrLoadModule("/src/components/Frame.tsx");
  Board = await vite.ssrLoadModule("/src/board.ts");
});
after(() => vite.close());

const text = (type, props) => renderToStaticMarkup(createElement(type, props)).replace(/<[^>]+>/g, " ").replace(/&#x27;/g, "'").replace(/\s+/g, " ");

const api = { is_local: false, cost_basis: "billed" };
const local = { is_local: true, cost_basis: "electricity", hardware_gpu: "1× RTX" };
let made = 0;
function row(model, rank, judged, cost, more) {
  const has_cost = cost !== null;
  return {
    system_key: `k${made++}`, model, rank, score: Math.round(judged * 62 + 2000), avg_judge_score: judged, avg_cost_usd: cost, has_cost, avg_wall_s: 600 + made,
    scenes_total: 5, scenes_passed: 5, scenes_completed: 5, scene_scores: [], exclusion_reasons: rank ? [] : ["incomplete_cost"], judge_panel: "panel-2", scoring_version: "v2.3",
    ...more, cost_basis: has_cost ? more.cost_basis : "missing",
  };
}
const LIST = () => [
  row("gpt-6.3-astra", 1, 73, 4.28, api),
  row("gemini-4-neon-high", 2, 54, 7.19, api),
  row("Qwen/Qwen4-35B-A3B-FP8", 3, 34, 0.011, local),
  row("local/Swift-Qwen4-35B-A3B-FP8", 4, 30, 0.009, local),
  row("gpt-6-luna", 5, 19, 0.07, api),
  row("Qwen/Qwen4-35B-A3B", 0, 34.1, null, local),
  row("local/Qwen4-35B-A3B-NVFP4", 0, 29, null, local),
  row("local/Inkling-2-Mini-Prime", 0, 23, null, local),
  row("local/Inkling-2-Mini-Uncensored", 0, 22, null, local),
];
const none = new Set();
const chosen = (rows, wrong = none) => Object.fromEntries(picks(rows, wrong).map((p) => [p.key, p.row.model]));

test("each answer is the best ranked model by the rule that stands beside it", () => {
  assert.deepEqual(chosen(LIST()), { picture: "gpt-6.3-astra", price: "gpt-6-luna", local: "Qwen/Qwen4-35B-A3B-FP8" });
  // A better picture without a rank is no answer, and neither is one that costs a dollar or more.
  const rows = LIST();
  rows.push(row("gpt-7", 0, 99, 0.1, api), row("qwen-9", 0, 98, null, local));
  rows[1].avg_cost_usd = 1;
  assert.deepEqual(chosen(rows), { picture: "gpt-6.3-astra", price: "gpt-6-luna", local: "Qwen/Qwen4-35B-A3B-FP8" });
  rows[1].avg_cost_usd = 0.99;
  assert.equal(chosen(rows).price, "gemini-4-neon-high");
  // Between equals the server's order decides.
  assert.equal(chosen([row("b", 1, 50, 2, api), row("a", 1, 50, 2, api)]).picture, "b");
  assert.deepEqual(picks(LIST().map((r) => ({ ...r, rank: 0 })), none), [], "no ranks, no answers");
  assert.match(picks(LIST(), none)[0].why, /all 5 ranked models/);
});

test("a cost whose source is not a bill does not make a model cheap", () => {
  const rows = LIST().map((r) => (r.model === "gpt-6-luna" ? { ...r, cost_basis: "provisional_proxy" } : r));
  assert.equal(chosen(rows).price, undefined);
});

test("only the one model that was fastest is called the fastest", () => {
  const rows = LIST();
  assert.equal(isFastest(rows[0], rows), true);
  assert.equal(isFastest(rows[1], rows), false);
  rows[4].avg_wall_s = rows[0].avg_wall_s;
  assert.equal(isFastest(rows[0], rows), false, "a tie");
  rows[7].avg_wall_s = 1;
  rows[4].avg_wall_s = 9999;
  assert.equal(isFastest(rows[0], rows), true, "faster ones without a rank do not count, and the page says so");
});

test("the answers show their numbers, and are called provisional only when the scores are", async () => {
  const { SCENES } = await vite.ssrLoadModule("/src/scenes.ts");
  const page = (provisional) => text(Choose.Choose, { data: { rows: LIST(), provisional, scoring_version: "v2.3" }, shown: { scene: SCENES[0], stop: 0 }, cutoff: "", failed: false, onRetry() {} });
  assert.match(page(true), /They are as provisional as the scores/);
  assert.doesNotMatch(page(false), /provisional/);
  assert.match(page(true), /GPT-6\.3 Astra 73 of 100, AI judges Cost of a scene \$4\.28 API price/);
  assert.match(page(true), /Qwen4 35B A3B FP8 34 of 100, AI judges Cost of a scene \$0\.011 electricity only .* It ran on 1× RTX/);
});

test("only a local variant without a rank waits, and only below a better one of the same model", () => {
  const rows = LIST();
  const { hidden, bases } = foldVariants(rows);
  assert.deepEqual(rows.filter((r) => hidden.has(r.system_key)).map((r) => r.model), ["Qwen/Qwen4-35B-A3B", "local/Qwen4-35B-A3B-NVFP4"]);
  assert.deepEqual(bases.map((r) => r.model), ["Qwen/Qwen4-35B-A3B"]);
  // Through an API a longer name is another model.
  const apis = [row("gpt-6", 1, 50, 1, api), row("gpt-6-luna", 0, 20, null, api)];
  assert.equal(foldVariants(apis).hidden.size, 0);
  // Part of a word is not a name.
  assert.equal(foldVariants([row("x/Qwen4-3", 1, 50, 1, local), row("x/Qwen4-35B", 0, 20, null, local)]).hidden.size, 0);
  assert.equal(foldVariants([]).hidden.size, 0);
});

const ranking = (rows, more) => text(Ranking.Ranking, { rows, official: true, withoutVotes: false, hardwareRate: 0, cutoff: "", ...more });
const names = (rows, more) => [...renderToStaticMarkup(createElement(Ranking.Ranking, { rows, official: true, withoutVotes: false, hardwareRate: 0, cutoff: "", ...more })).matchAll(/row-name"><h3>(.*?)</g)].map((m) => m[1]);

test("the list says where the ranks end and why, and keeps the server's order", () => {
  const all = ranking(LIST());
  assert.match(all, /4 models and variants without a rank Why: cost is missing for some scenes\. Some of them stand below a ranked model with a lower score\./);
  assert.ok(all.indexOf("GPT-6 Luna") < all.indexOf("without a rank") && all.indexOf("without a rank") < all.indexOf("Inkling 2 Mini Prime"));
  assert.doesNotMatch(all, /more variant/);
  const folded = ranking(LIST(), { fold: true });
  assert.match(folded, /Show 2 more variants of Qwen4 35B A3B/);
  assert.match(folded, /4 models and variants without a rank/, "the count includes those that wait");
  assert.doesNotMatch(folded, /Qwen4 35B A3B NVFP4/);
  const order = names(LIST());
  assert.equal(order.length, 9);
  assert.deepEqual(order.slice(4, 7), ["GPT-6 Luna", "Qwen4 35B A3B", "Qwen4 35B A3B NVFP4"]);
  assert.deepEqual(names(LIST(), { fold: true }), order.filter((_, i) => i !== 5 && i !== 6));
});

test("reasons that differ are counted, and nothing is said about ranks where there are none", () => {
  const rows = LIST();
  rows[8].exclusion_reasons = ["incomplete_wall"];
  assert.match(ranking(rows), /Why: cost is missing for some scenes \(3\); build time is missing for some scenes \(1\)\. .*Open a model to see its own reason/);
  const ranked = rows.slice(0, 5);
  assert.doesNotMatch(ranking(ranked), /without a rank/);
  assert.doesNotMatch(ranking(rows, { official: false }), /without a rank/, "another order has no ranks");
  // Every model without a rank can be a variant that waits. The line stays.
  assert.match(ranking(rows.slice(0, 7), { fold: true }), /2 models and variants without a rank .*Show 2 more variants/);
  assert.doesNotMatch(ranking([rows[0], rows[8]]), /lower score/);
});

test("the wall shows the variants on request", async () => {
  const { SCENES } = await vite.ssrLoadModule("/src/scenes.ts");
  const rows = LIST();
  const wall = (all) => text(Wall.Wall, { rows, folded: foldVariants(rows).hidden, shown: { scene: SCENES[0], stop: 0 }, all, onAll() {}, onOpen() {} });
  assert.match(wall(false), /Show all 9 models and variants/);
  assert.doesNotMatch(wall(false), /NVFP4/);
  assert.match(wall(true), /NVFP4/);
  assert.doesNotMatch(wall(true), /Show all/);
});

test("while films play, the nearest moment only looks different, and the chosen one stays chosen", async () => {
  const { MomentPicker } = await vite.ssrLoadModule("/src/components/MomentPicker.tsx");
  const { SCENES } = await vite.ssrLoadModule("/src/scenes.ts");
  const moment = { scene: SCENES[0], stop: 0 };
  const html = (more) => renderToStaticMarkup(createElement(MomentPicker, { moment, shown: moment, onChange() {}, playing: true, onPlaying() {}, films: { busy: false, waiting: false, playhead: null }, ...more }));
  const stops = (more) => [...html(more).matchAll(/class="(stop(?: near)?)".*?<input(.*?)>/g)].map((m) => [m[1], m[2].includes("checked")]);
  assert.deepEqual(stops({ near: 2 }), [["stop", true], ["stop", false], ["stop near", false]]);
  assert.deepEqual(stops({})[0], ["stop near", true]);
  // Until the list is there, the button says neither films nor stills.
  assert.match(html({ unknown: true, films: undefined, playing: false }), /<button[^>]*disabled=""[^>]*aria-label="Play"/);
});

test("the judges stand on one scale with their corrected scores, and the distance is that of those", () => {
  const judge = (judge_model, overall, correction, counted = true) => ({ judge_model, overall, correction, counted, criteria: [], summary: "" });
  const meta = { id: "r-wet-lot/x", task: "r-wet-lot", model: "gpt-6.3-astra", suite_version: "2.0", usage: {}, hardware: {} };
  const page = (judges, judge_score, valid = true) => text(Run.RunView, { run: { meta, eval: { passed: true }, judges, score: { total: 1, scoring_version: "v2.3", judge_valid: valid, judge_score, judge_panel: "panel-2" } } });
  const two = page([judge("a", 76.5, -0.9), judge("b", 61.5, 3.4), judge("c", 99, 0, false)], 70.3);
  assert.match(two, /After correction, the two scores are 10\.7 points apart\. Judges use the scale differently, so each has a fixed correction\. A gave 76\.5, corrected by -0\.9 75\.6 of 100 B gave 61\.5, corrected by \+3\.4 64\.9 of 100 Mean, the picture score 70\.3 of 100/);
  assert.match(page([judge("a", 50, 0), judge("b", 50, 0)], 50), / The two scores are the same\. A 50\.0/);
  assert.match(page([judge("a", 50, 0), judge("b", 51, 0)], 50.5), /are 1 point apart/);
  assert.match(page([judge("a", 50, 0), judge("b", 60, 0), judge("d", 70, 0)], 60), /The highest and the lowest score are 20 points apart/);
  // One of two has finished: its score, no distance and no mean.
  const half = page([judge("a", 50, 0)], undefined, false);
  assert.match(half, /A 50\.0 of 100/);
  assert.doesNotMatch(half, /apart|Mean/);
});

const judged = (reports, judge_score) => {
  const judges = reports.map(([overall, correction], i) => ({ judge_model: "abc"[i], overall, correction, counted: true, criteria: [], summary: "" }));
  const meta = { id: "r-wet-lot/x", task: "r-wet-lot", model: "gpt-6.3-astra", suite_version: "2.0", usage: {}, hardware: {} };
  return text(Run.RunView, { run: { meta, eval: { passed: true }, judges, score: { total: 1, scoring_version: "v2.3", judge_valid: true, judge_score, judge_panel: "panel-2" } } });
};

test("no judge's score leaves the scale, and the page says how the mean was made", () => {
  // The three reports of a published run. The score adds up -0.9, 1.5 and 5.4.
  const low = judged([[0, -0.9], [4, -2.5], [2, 3.4]], 2);
  assert.match(low, /A gave 0\.0, corrected by -0\.9 0\.0 of 100/);
  assert.match(low, /After correction, the highest and the lowest score are 5\.4 points apart\./, "the distance of the numbers on the page: 0.0 and 5.4");
  assert.match(low, /at least 0 and at most 100\. The mean counts the correction in full\./);
  assert.doesNotMatch(low, /-0\.9 of 100/);
  const high = judged([[98, 3.4], [90, 0]], 95.7);
  assert.match(high, /A gave 98\.0, corrected by \+3\.4 100\.0 of 100/);
  assert.doesNotMatch(high, /101/);
  assert.doesNotMatch(judged([[70, 1], [60, 0]], 65.5), /at least 0/);
});

test("the distance between the judges agrees with the numbers under it", () => {
  const rounded = judged([[70.04, 0], [69.96, 0]], 70);
  assert.match(rounded, /The two scores are the same\. A 70\.0 of 100 B 70\.0 of 100/);
  // The judges gave 70.9 and 66.6. Only the corrected scores are the same.
  const same = judged([[70.9, -0.9], [66.6, 3.4]], 70);
  assert.match(same, /After correction, the two scores are the same\./);
  assert.doesNotMatch(same, /gave the same/);
  assert.match(judged([[50, 0], [50, 0], [50, 0]], 50), /All scores are the same\./);
});

test("a higher score below the ranks is mentioned only where the list shows one", () => {
  // As on the live list: all variants with a higher score wait behind the button.
  const rows = LIST();
  rows[7].score = rows[8].score = rows[4].score - 100;
  assert.doesNotMatch(ranking(rows, { fold: true }), /lower score/);
  assert.match(ranking(rows), /Some of them stand below a ranked model with a lower score/);
  rows[6].score = rows[4].score - 1;
  assert.match(ranking(rows), /One of them stands below a ranked model/);
  assert.match(ranking([rows[4], rows[5]]), /1 model or variant without a rank .* It stands below a ranked model with a lower score/);
});

test("the line where the ranks end is no entry of a list", () => {
  const html = (more) => renderToStaticMarkup(createElement(Ranking.Ranking, { rows: LIST(), official: true, withoutVotes: false, hardwareRate: 0, cutoff: "", ...more }));
  const entries = (h) => [...h.matchAll(/<ol>(.*?)<\/ol>/g)].map((m) => m[1].split('<li class="row').length - 1);
  assert.deepEqual(entries(html()), [5, 4]);
  assert.deepEqual(entries(html({ fold: true })), [5, 2]);
  assert.deepEqual(entries(html({ rows: LIST().slice(0, 7), fold: true })), [5], "all others wait");
  assert.deepEqual(entries(html({ official: false })), [9]);
  assert.doesNotMatch(html(), /<li class="unranked/);
});

test("the answers never contradict the numbers beside them", async () => {
  const { SCENES } = await vite.ssrLoadModule("/src/scenes.ts");
  const page = (rows, more) => text(Choose.Choose, { data: { rows, scoring_version: "v2.3" }, shown: { scene: SCENES[0], stop: 0 }, cutoff: "", failed: false, onRetry() {}, ...more });
  // $0.996 is shown as $1.00, and that is not under $1.
  const almost = LIST();
  almost[1].avg_cost_usd = 0.996;
  assert.equal(chosen(almost).price, "gpt-6-luna");
  almost[1].avg_cost_usd = 0.994;
  assert.equal(chosen(almost).price, "gemini-4-neon-high");
  // One judge is not called several.
  const one = page(LIST().map((r) => ({ ...r, judge_panel: undefined, scoring_version: "v2.2" })));
  assert.match(one, /73 of 100, AI judge .*The highest mean score from the AI judge of all 5 ranked models/);
  assert.doesNotMatch(one, /AI judges/);
  // One ranked model is compared with nobody.
  const alone = page(LIST().filter((_, i) => i === 0 || i > 4));
  assert.match(alone, /The only ranked model with a picture score\./);
  assert.doesNotMatch(alone, /all 1|fastest/);
  // A ranked model without a picture score is not counted as beaten.
  const unjudged = LIST();
  unjudged[1].avg_judge_score = null;
  unjudged[1].judge_valid = false;
  unjudged[1].scene_scores = [{ id: "r-wet-lot", judge_valid: false }];
  const text4 = picks(unjudged, none)[0].why;
  assert.match(text4, /all 4 ranked models with a picture score/);
  // A failed request ends the wait.
  const failed = page([], { data: null, failed: true });
  assert.match(failed, /The answers could not be loaded\. Try again/);
  const waiting = renderToStaticMarkup(createElement(Choose.Choose, { data: null, shown: { scene: SCENES[0], stop: 0 }, cutoff: "", failed: false, onRetry() {} }));
  assert.match(waiting, /aria-busy="true"/);
  assert.match(waiting, /class="waiting">They are as provisional/, "keeps the place of the sentence");
});

test("nobody is the fastest while another build time is unknown", () => {
  const rows = LIST();
  assert.equal(isFastest(rows[0], rows), true);
  rows[2].avg_wall_s = null;
  assert.equal(isFastest(rows[0], rows), false);
  assert.equal(isFastest(rows[0], [rows[0], rows[8]]), false, "no other ranked model");
});

test("a list without ranks hides nothing, on the wall as in the ranking", () => {
  assert.equal(foldVariants(LIST().map((r) => ({ ...r, rank: 0 }))).hidden.size, 0);
});

const board = async (filters, rows, more) => {
  const { key, url } = Board.boardRequest({ ...Board.NO_FILTERS, ...filters }, "");
  const before = globalThis.fetch;
  globalThis.fetch = async () => ({ ok: true, json: async () => ({ rows, scoring_version: "v2.3", judge_panel: "panel-2", ...more }) });
  try {
    await Board.load(key, url);
  } finally {
    globalThis.fetch = before;
  }
};

test("the home page shows a film's play button only where it has films", async () => {
  const film = (r) => ({ ...r, scene_scores: [{ id: "r-wet-lot", tile_film_url: "/media/r-wet-lot/x/web/tile.mp4" }] });
  const html = async (rows, { reduce = false, saveData = false } = {}) => {
    await board({}, rows, { provisional: true });
    const old = Object.getOwnPropertyDescriptor(globalThis, "navigator");
    Object.defineProperty(globalThis, "navigator", { value: { connection: { saveData } }, configurable: true });
    window.matchMedia = (q) => ({ matches: reduce && q.includes("reduce") });
    try {
      return renderToStaticMarkup(createElement(Home.Home, {}));
    } finally {
      delete window.matchMedia;
      Object.defineProperty(globalThis, "navigator", old);
    }
  };
  const stills = await html(LIST());
  assert.match(stills, /aria-label="Step through the stills"/);
  assert.doesNotMatch(stills, /playhead|M4\.5 2\.5v11l9-5\.5z/, "no clock, and no triangle of a player");
  const films = await html(LIST().map(film));
  assert.match(films, /aria-label="Pause the films"/, "they start by themselves");
  for (const wish of [{ reduce: true }, { saveData: true }]) assert.match(await html(LIST().map(film), wish), /play call" aria-label="Play the films"/);
  assert.match(films, /playhead/);
  // Films come only in a browser, once the stills are there. Without one, or before, the stills stay.
  assert.doesNotMatch(films, /<video/);
});

test("films go to the pictures in view, the middle ones first, and stay for a small scroll", () => {
  // Two columns of rows 150 high, as on a phone.
  const tiles = (scroll) => Array.from({ length: 12 }, (_, i) => ({ key: `t${i}`, top: (i >> 1) * 150 - scroll, bottom: (i >> 1) * 150 + 140 - scroll }));
  assert.deepEqual(pickTiles(tiles(0), 0, 320, 6), ["t0", "t1", "t2", "t3"], "a row that only looks in gets none");
  assert.deepEqual(pickTiles(tiles(0), 0, 900, 6), ["t4", "t5", "t6", "t7", "t8", "t9"], "no more than the limit");
  const has = pickTiles(tiles(0), 0, 750, 6);
  assert.deepEqual(has, ["t2", "t3", "t4", "t5", "t6", "t7"]);
  assert.deepEqual(pickTiles(tiles(60), 0, 750, 6, has), has);
  assert.deepEqual(pickTiles(tiles(300), 0, 750, 6, has).at(-1), "t11");
  assert.deepEqual(pickTiles(tiles(5000), 0, 750, 6), []);
  assert.deepEqual(pickTiles([{ key: "folded", top: 0, bottom: 0 }], 0, 750, 6), [], "a hidden tile has no height");
  assert.deepEqual([0, 3.4, 3.6, 6.4, 6.6, 9.9].map((t) => nearestStop([2, 5, 8], t)), [0, 0, 1, 1, 2, 2]);
});

test("the tabs of a run know the scenes of a setup that is not in the ranking", async () => {
  const scenes = (name, ids) => ids.map((id) => ({ id, run_id: `${id}/${name}`, completed: true, score: 1 }));
  const five = ["r-wet-lot", "r-glass-counter", "r-rain-window", "dusk-regatta", "last-call"];
  const best = row("gpt-6.3-astra", 1, 73, 4, { ...api, scene_scores: scenes("best", five) });
  await board({}, [best]);
  const other = row("gpt-6.3-astra", 2, 60, 4, { ...api, scene_scores: scenes("other", five) });
  const part = row("claude-opus-5-5", 0, 70, 4, { ...api, scenes_passed: 4, scene_scores: scenes("part", five.slice(0, 4)) });
  await board({ allSetups: true, unfinished: true }, [best, other, part]);
  const page = (name, model) => {
    const run = { meta: { id: `r-wet-lot/${name}`, task: "r-wet-lot", model, suite_version: "2.0", usage: {}, hardware: {} }, eval: { passed: true }, score: { total: 1, scoring_version: "v2.3" } };
    const html = renderToStaticMarkup(createElement(Run.RunView, { run }));
    return { tabs: html.split("scene-choice off").length - 1, text: html.replace(/<[^>]+>/g, " ").replace(/\s+/g, " "), ghost: /run-overall" aria-hidden/.test(html) };
  };
  const ranked = page("best", "gpt-6.3-astra");
  assert.deepEqual([ranked.tabs, ranked.ghost], [0, false]);
  assert.match(ranked.text, /GPT-6\.3 Astra, all five scenes 6,526 rank 1/);
  const second = page("other", "gpt-6.3-astra");
  assert.equal(second.tabs, 0, "all five tabs lead somewhere");
  assert.match(second.text, /all five scenes, in this setup 5,720 not in the ranking/);
  assert.doesNotMatch(second.text, /rank 2/, "the long list counts ranks in another way");
  const unfinished = page("part", "claude-opus-5-5");
  assert.equal(unfinished.tabs, 1);
  assert.match(unfinished.text, /4 of five scenes passed 6,340 not in the ranking/);
  assert.equal(page("nowhere", "x").ghost, false);
});

test("the notice is read where it is seen", () => {
  const page = (path) => {
    globalThis.window = { location: new URL(`http://localhost${path}`), history: { state: null }, matchMedia: () => ({ matches: false }), localStorage: { getItem: () => null } };
    const html = renderToStaticMarkup(createElement(App.App));
    return ['<aside class="privacy', "<header", "</footer>"].map((x) => html.indexOf(x));
  };
  const [notice, , footer] = page("/");
  assert.ok(notice > footer, "at the bottom edge: after the footer");
  const [top, header] = page("/compare");
  assert.ok(top >= 0 && top < header, "at the top: before the header");
  globalThis.window = { location: new URL("http://localhost/"), history: { state: null } };
});

test("a picture that is not ready is asked for again, a few times and not by everybody at once", () => {
  assert.deepEqual([1, 2, 3, 4].map((n) => Frame.retryDelay(n, 0)), [1500, 4000, 9000, null]);
  assert.equal(Frame.retryDelay(1, 1), 2250);
});
