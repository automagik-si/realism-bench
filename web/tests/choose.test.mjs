// Which model is recommended, which rows wait behind a button, and where the ranks end.
import test, { after, before } from "node:test";
import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { createServer } from "vite";
import { isFastest, picks } from "../src/picks.ts";
import { foldVariants } from "../src/variants.ts";

let vite, Ranking, Wall, Choose, Run;
before(async () => {
  vite = await createServer({ root: fileURLToPath(new URL("..", import.meta.url)), server: { middlewareMode: true, hmr: false, ws: false }, appType: "custom", logLevel: "silent" });
  globalThis.window = { location: new URL("http://localhost/"), history: { state: null } };
  Ranking = await vite.ssrLoadModule("/src/components/Ranking.tsx");
  Wall = await vite.ssrLoadModule("/src/components/Wall.tsx");
  Choose = await vite.ssrLoadModule("/src/components/Choose.tsx");
  Run = await vite.ssrLoadModule("/src/pages/Run.tsx");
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
  const page = (provisional) => text(Choose.Choose, { data: { rows: LIST(), provisional, scoring_version: "v2.3" }, shown: { scene: SCENES[0], stop: 0 }, cutoff: "" });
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
  assert.match(all, /4 models and variants without a rank Why: cost is missing for some scenes\. They stand below even with a higher score\./);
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
  assert.doesNotMatch(ranking([rows[0], rows[8]]), /even with a higher score/);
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

test("the judges stand on one scale with their corrected scores, and the distance is that of those", () => {
  const judge = (judge_model, overall, correction, counted = true) => ({ judge_model, overall, correction, counted, criteria: [], summary: "" });
  const meta = { id: "r-wet-lot/x", task: "r-wet-lot", model: "gpt-6.3-astra", suite_version: "2.0", usage: {}, hardware: {} };
  const page = (judges, judge_score, valid = true) => text(Run.RunView, { run: { meta, eval: { passed: true }, judges, score: { total: 1, scoring_version: "v2.3", judge_valid: valid, judge_score, judge_panel: "panel-2" } } });
  const two = page([judge("a", 76.5, -0.9), judge("b", 61.5, 3.4), judge("c", 99, 0, false)], 70.3);
  assert.match(two, /The two scores are 10\.7 points apart\. Judges use the scale differently, so each has a fixed correction\. A gave 76\.5, corrected by -0\.9 75\.6 of 100 B gave 61\.5, corrected by \+3\.4 64\.9 of 100 Mean, the picture score 70\.3 of 100/);
  assert.match(page([judge("a", 50, 0), judge("b", 50, 0)], 50), /The judges gave the same score\. A 50\.0/);
  assert.match(page([judge("a", 50, 0), judge("b", 51, 0)], 50.5), /are 1 point apart/);
  assert.match(page([judge("a", 50, 0), judge("b", 60, 0), judge("d", 70, 0)], 60), /The highest and the lowest score are 20 points apart/);
  // One of two has finished: its score, no distance and no mean.
  const half = page([judge("a", 50, 0)], undefined, false);
  assert.match(half, /A 50\.0 of 100/);
  assert.doesNotMatch(half, /apart|Mean/);
});
