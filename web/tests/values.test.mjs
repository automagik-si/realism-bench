// A value that is missing, rejected or replaced must never look like a measurement.
import test, { after, before } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { createServer } from "vite";
import { orderRows, rowScore } from "../src/order.ts";
import { scoreParts } from "../src/plain.ts";
import * as V from "../src/values.ts";

const none = new Set();
const wrong = new Set(["a"]);
const USAGE = [{ fields: ["usage"] }];
const NVIDIA = { hardware_gpus: "NVIDIA RTX PRO 6000" };

const run = (meta = {}, score = {}) => ({ meta: { id: "a", suite_version: "2.0", ...meta }, score: { scoring_version: "v2.2", ...score } });
const cost = (c) => (c ? [V.costText(c), c.note, c.before && `from ${V.costText(c.before)}`].filter(Boolean).join(" | ") : V.costText(c));
const scene = (s) => ({ scoring_version: "v2.2", run_id: "a", ...s });
/** A row with five scenes, of which some have the value. */
const row = (r, value = {}, have = 5) => ({ scenes_total: 5, scoring_version: "v2.2", ...r, scene_scores: Array.from({ length: 5 }, (_, i) => scene(i < have ? value : {})) });
const energy = (e) => (e ? [V.energyText(e), e.watts && `${e.watts} W`, e.total && `${e.total} in all`, e.cover, e.low && "low", e.estimated && "estimated"].filter(Boolean).join(" | ") : V.energyText(e));
const judge = (j) => (j ? [j.mean, j.cover].filter((x) => x !== "").join(" | ") : null);

const runCost = (meta, score) => cost(V.runCost(run(meta, score)));
const sceneCost = (s, version = "v2.2") => cost(V.sceneCost({ scoring_version: version }, { ...s, run_id: "a" }, none));
const rowCost = (r) => cost(V.rowCost(row(r), none));
const runEnergy = (e, score, more) => V.runEnergyText(run({ energy: e, ...more }, score));
const tokens = (usage, score, more) => V.tokensText(run({ usage, ...more }, score));
const helpers = (o) => V.helpersText(o);

const TABLE = {
  "cost of a run": [
    [() => runCost({}, { cost_effective_usd: 0.15, cost_basis: "billed" }), "$0.15 | API price"],
    [() => runCost({ usage: { cost_usd: 0.15 } }, {}), "Not measured", "a stored cost that the server did not accept"],
    [() => runCost({ usage: { cost_usd: 0.15 } }, { cost_effective_usd: null, cost_basis: "partial" }), "Not measured"],
    [() => runCost({ usage: { cost_usd: 0.15 } }, { cost_effective_usd: 0, cost_basis: "missing" }), "Not measured"],
    [() => runCost({}, { cost_effective_usd: 0.15, cost_basis: "partial" }), "$0.15", "one run has no other scenes that could be missing"],
    [() => cost(V.runCost({ meta: { suite_version: "2.0", usage: { cost_usd: 0.15 } } })), "Not measured", "not scored yet"],
    [() => cost(V.runCost({ meta: { suite_version: "1.0", usage: { cost_usd: 0.15 } }, score: {} })), "$0.15", "suite 1.0 has only the stored cost"],
    [() => cost(V.runCost({ meta: { suite_version: "1.0", usage: { cost_usd: 0.15, cost_coverage: "partial" } }, score: {} })), "Not measured"],
    [() => runCost({ usage: { cost_usd: 0.15 } }, { cost_effective_usd: 0.1, cost_basis: "billed", usage: { cost_usd: 0.1 }, corrections: USAGE }), "$0.10 | API price | from $0.15"],
    [() => runCost({ usage: { cost_usd: 0.15, cost_coverage: "partial" } }, { cost_effective_usd: 0.1, cost_basis: "billed", usage: { cost_usd: 0.1 }, corrections: USAGE }), "$0.10 | API price", "the old cost did not count"],
    [() => runCost({ usage: { cost_usd: 0.15 } }, { cost_effective_usd: null, cost_basis: "partial", usage: { cost_usd: 0.1 }, corrections: USAGE }), "Not measured"],
    [() => runCost({ usage: { cost_usd: 0.15 } }, { cost_effective_usd: 0.1, cost_basis: "billed", usage: { cost_usd: 0.1 }, corrections: [{ fields: ["energy"] }] }), "$0.10 | API price", "another number was corrected"],
    [() => runCost({ recipe: NVIDIA, energy: { source: "hwmon", energy_wh: 9 } }, { cost_effective_usd: 0.001, cost_basis: "electricity" }), "$0.0010 | electricity, too low"],
    [() => runCost({ recipe: NVIDIA, energy: { source: "hwmon", energy_wh: 9 } }, { cost_effective_usd: null, cost_basis: "electricity" }), "Not measured"],
  ],
  "cost of a scene in a row": [
    [() => sceneCost({ cost_effective_usd: 0.15, cost_usd: 0.15, cost_basis: "billed" }), "$0.15 | API price"],
    [() => sceneCost({ cost_effective_usd: null, cost_usd: 0.15, cost_basis: "partial" }), "Not measured"],
    [() => sceneCost({ cost_usd: 0.15 }, "v2.3"), "Not measured"],
    [() => sceneCost({ cost_effective_usd: 0, cost_usd: 0.15 }), "Not measured"],
    [() => sceneCost({ cost_usd: 0.15 }, ""), "$0.15", "suite 1.0"],
  ],
  "cost of a row": [
    [() => rowCost({ has_cost: true, avg_cost_usd: 0.15, cost_basis: "billed", cost_coverage: "5/5" }), "$0.15 | API price"],
    [() => rowCost({ has_cost: true, avg_cost_usd: 0.15, cost_basis: "partial", cost_coverage: "4/5" }), "$0.15 | 4 of 5 scenes"],
    [() => rowCost({ has_cost: false, avg_cost_usd: 0.15, cost_basis: "partial", cost_coverage: "0/5" }), "Not measured"],
    [() => V.rowCost(row({ has_cost: true, avg_cost_usd: 0.1, total_cost_usd: 0.4, cost_basis: "billed", cost_coverage: "4/5" }), none).total, null, "a sum of four scenes is not the sum of all"],
    [() => V.rowCost(row({ has_cost: true, avg_cost_usd: 0.1, total_cost_usd: 0.5, cost_basis: "billed", cost_coverage: "5/5" }), none).total, 0.5],
    [() => rowCost({ has_cost: true, avg_cost_usd: null, cost_basis: "billed" }), "Not measured"],
    [() => rowCost({}), "Not measured"],
    [() => cost(V.rowCost(row({ has_cost: true, avg_cost_usd: 0.001, cost_basis: "electricity" }, { cost_basis: "electricity" }), wrong)), "$0.0010 | electricity, too low"],
    [() => cost(V.rowCost(row({ has_cost: true, avg_cost_usd: 0.001, cost_basis: "partial", cost_coverage: "4/5" }, { cost_basis: "electricity" }, 4), wrong)), "$0.0010 | 4 of 5 scenes, too low"],
  ],
  "cost and energy of the best at one thing": [
    [() => cost(V.winnerCost({ avg_cost_usd: 0.15, cost_basis: "billed" }, none)), "$0.15 | API price"],
    [() => cost(V.winnerCost({ cost_basis: "electricity", selected_run_ids: ["a"] }, wrong)), "Not measured"],
    [() => energy(V.winnerEnergy({ total_energy_wh: 40, cost_basis: "electricity", selected_run_ids: ["a"] }, [], wrong)), "40 Wh | low"],
    [() => energy(V.winnerEnergy({ cost_basis: "hybrid", selected_run_ids: ["a"] }, [], wrong)), "Not measured"],
    [() => energy(V.winnerEnergy({ total_energy_wh: 40, cost_basis: "hybrid" }, [], none)), "Not measured", "nobody can tell how many scenes it covers"],
    [() => energy(V.winnerEnergy({ system_key: "k", total_energy_wh: 40, cost_basis: "hybrid" }, [row({ system_key: "k", has_energy: true, avg_energy_wh: 8, total_energy_wh: 40 })], none)), "40 Wh"],
    [() => energy(V.winnerEnergy({ system_key: "k", total_energy_wh: 24, cost_basis: "hybrid" }, [row({ system_key: "k", has_energy: true, avg_energy_wh: 8, total_energy_wh: 24 })], none)), "Not measured"],
  ],
  "energy and power of a run": [
    [() => runEnergy({ energy_wh: 42.5, avg_watts: 300, source: "power-cmd" }), "43 Wh, 300 W on average"],
    [() => runEnergy({ energy_wh: 42.5, avg_watts: 0 }), "43 Wh"],
    [() => runEnergy({ energy_wh: 42.5 }), "43 Wh"],
    [() => runEnergy({ energy_wh: 0, avg_watts: 300 }), "Not measured"],
    [() => runEnergy({ avg_watts: 300 }), "Not measured"],
    [() => runEnergy(null), "Not measured"],
    [() => runEnergy({ energy_wh: 9, avg_watts: 30, source: "hwmon" }, {}, { recipe: NVIDIA }), "9.0 Wh, 30 W on average, read from the wrong chip"],
    [() => runEnergy({ energy_wh: 9, avg_watts: 30 }, { energy_status: "not_measured" }), "Not measured", "withdrawn"],
    [() => runEnergy({ energy_wh: 9, avg_watts: 30 }, { energy_status: "none" }), "Not measured"],
    [() => runEnergy({ energy_wh: 80, avg_watts: 300, source: "manual" }, { energy_status: "estimated" }), "80 Wh, 300 W on average, an estimate from a wattage that somebody typed in. It earns no points"],
    [() => runEnergy({ energy_wh: 80, source: "manual" }), "80 Wh, an estimate from a wattage that somebody typed in", "v2.2 has no status, and it does give points"],
  ],
  "energy of a row and a scene": [
    [() => energy(V.rowEnergy(row({ has_energy: true, avg_energy_wh: 8, total_energy_wh: 40, avg_watts: 90 }), none)), "8.0 Wh | 90 W | 40 in all"],
    [() => energy(V.rowEnergy(row({ has_energy: true, avg_energy_wh: 8, total_energy_wh: 24 }), none)), "8.0 Wh | 3 of 5 scenes", "a sum of three scenes is not the sum of all"],
    [() => energy(V.rowEnergy(row({ has_energy: false, avg_energy_wh: 8 }), none)), "Not measured"],
    [() => energy(V.rowEnergy(row({ has_energy: true, avg_energy_wh: null, total_energy_wh: 0 }), none)), "Not measured"],
    [() => energy(V.sceneEnergy({ energy_wh: 0, run_id: "a" }, wrong)), "Not measured"],
    [() => energy(V.sceneEnergy({ energy_wh: 9, run_id: "a" }, wrong)), "9.0 Wh | low"],
  ],
  time: [
    [() => V.timeText(600), "10 min"],
    ...[undefined, null, 0, NaN].map((x) => [() => V.timeText(x), "Not measured"]),
    [() => V.rowTime(row({ avg_wall_s: 600 }, { wall_s: 600 }, 4)).cover, "4 of 5 scenes"],
    [() => V.rowTime(row({ avg_wall_s: 600 }, { wall_s: 600 })).cover, ""],
    [() => V.rowTime(row({ avg_wall_s: 0 })), null],
  ],
  tokens: [
    [() => tokens({ total_tokens: 150000, output_tokens: 9000 }), "150k in total, 9k written"],
    [() => tokens({ total_tokens: 150000 }), "150k in total"],
    [() => tokens({ total_tokens: 150000, output_tokens: 0 }), "150k in total"],
    [() => tokens({ output_tokens: 9000 }), "9k written"],
    [() => tokens(null), "Not recorded"],
    [() => tokens({ total_tokens: 0 }), "Not recorded"],
    [() => tokens({ total_tokens: 250000 }, { usage: { total_tokens: 180000, output_tokens: 9000 }, corrections: USAGE }), "180k in total, 9k written. Corrected from 250k in total"],
    [() => tokens({ total_tokens: 250000 }, { usage: { output_tokens: 9000 }, corrections: USAGE }), "9k written", "no new total, so nothing was corrected from it"],
    [() => V.runTokens(run({ usage: { input_tokens: 180000 } }, { usage: { input_tokens: 120000 }, corrections: USAGE })).input, 120000],
    [() => V.runTokens(run({ usage: { input_tokens: 180000 } }, { usage: { total_tokens: 5 }, corrections: USAGE })).input, null],
    [() => V.runTokens(run({ wall_s: 100, orchestration: { effective_tok_per_s: 90 } }, { usage: { output_tokens: 3000 }, corrections: USAGE })).speed, 30, "the stored speed comes from the old tokens"],
    [() => V.runTokens(run({ orchestration: { effective_tok_per_s: 90 } }, { usage: { total_tokens: 3000 }, corrections: USAGE })).speed, null],
    [() => V.runTokens(run({ orchestration: { effective_tok_per_s: 90 } })).speed, 90],
    [() => V.rowTokensText(row({ avg_output_tokens: 6000, total_output_tokens: 30000 })), "6k"],
    [() => V.rowTokensText(row({ avg_output_tokens: 6000 })), "6k, not recorded for every scene"],
    [() => V.rowTokensText(row({ avg_output_tokens: 6000, total_output_tokens: 24000, scenes_completed: 4 })), "6k, not recorded for every scene", "one scene is not finished"],
    [() => V.rowTokensText(row({ avg_output_tokens: 6000, total_output_tokens: 30000, scenes_completed: 5 })), "6k"],
    [() => V.rowTokensText(row({ avg_output_tokens: 0 })), "Not recorded"],
    [() => V.rowSpeedText(row({ effective_tok_per_s: 11.84 }, { effective_tok_per_s: 11.84 })), "11.8"],
    [() => V.rowSpeedText(row({ effective_tok_per_s: 11.84 }, { effective_tok_per_s: 11.84 }, 2)), "11.8, 2 of 5 scenes"],
    [() => V.rowSpeedText(row({ effective_tok_per_s: 11.84 }, { effective_tok_per_s: 11.84, corrections: USAGE })), ""],
    [() => V.rowSpeedText(row({})), ""],
  ],
  helpers: [
    [() => helpers({ subagents_spawned: 3, max_parallel_subagents: 2, source: "codex" }), "3 started, 2 at once"],
    [() => helpers({ subagents_spawned: 3, max_parallel_subagents: 0 }), "3 started"],
    [() => helpers({ max_parallel_subagents: 2 }), "up to 2 at once"],
    [() => helpers({ source: "claude" }), "Worked alone", "its log was read, and the API leaves a zero out"],
    [() => helpers({ subagents_spawned: 0 }), "Worked alone"],
    [() => helpers({ source: "workspace", modular_files_created: 5 }), "Not recorded", "only the files were counted"],
    [() => helpers({ effective_tok_per_s: 9 }), "Not recorded"],
    ...[undefined, null, {}].map((x) => [() => helpers(x), "Not recorded"]),
    [() => V.rowHelpersText(row({ max_parallel_subagents: 2 })), "up to 2"],
    [() => V.rowHelpersText(row({ max_parallel_subagents: 0 }, { subagents_spawned: 3 }, 1)), "Some, but not how many at once"],
    [() => V.rowHelpersText(row({})), "Not recorded"],
    [() => V.rowFilesText(row({ avg_modular_files: 5.2 }, { modular_files: 5 })), "5"],
    [() => V.rowFilesText(row({ avg_modular_files: 3 }, { modular_files: 5 }, 3)), "", "the server counted the others as zero"],
    [() => V.rowFilesText(row({ avg_modular_files: 0 })), ""],
  ],
  "judges' scores": [
    [() => V.runJudge(run({}, { judge_valid: true, judge_score: 71 })), 71],
    [() => V.runJudge(run({}, { judge_valid: true, judge_score: 0 })), 0, "zero is a score here"],
    [() => V.runJudge(run({}, { judge_valid: true, judge_score: null })), null],
    [() => V.runJudge({ ...run({}, { judge_valid: false, judge_score: 80 }), judge: { overall: 80 } }), null, "rejected"],
    [() => V.runJudge({ meta: {}, judge: { overall: 80 } }), 80, "suite 1.0"],
    [() => V.runJudge({ meta: {}, judge: { overall: null } }), null],
    [() => V.sceneJudge({ judge_score: 80, judge_valid: false }), null],
    [() => V.sceneJudge({ judge_score: 0 }), 0],
    [() => V.sceneJudge(undefined), null],
    [() => judge(V.rowJudge(row({ avg_judge_score: 80 }, { judge_score: 80 }))), "80"],
    [() => judge(V.rowJudge(row({ avg_judge_score: 80 }, { judge_score: 80 }, 3))), "80 | 3 of 5 scenes"],
    [() => judge(V.rowJudge(row({ avg_judge_score: null }))), null],
  ],
  "frame rate": [
    [() => V.fpsText(59.6), "60 fps"],
    [() => V.fpsText(0), "Not measured"],
    [() => V.rowFpsText(row({ avg_fps: 60, is_realtime: true }, { avg_fps: 60 })), "60 fps, real time in every scene"],
    [() => V.rowFpsText(row({ avg_fps: 60, is_realtime: true, scenes_passed: 3 }, { avg_fps: 60 }, 3)), "60 fps, 3 of 5 scenes, real time in every scene that passed"],
    [() => V.rowFpsText(row({ avg_fps: null, is_realtime: true })), "Not measured"],
  ],
  "human votes": [
    [() => V.ratingsText({ tier_votes: 4, avg_realism_tier: 3.25 }), "3.3 of 5, 4 ratings"],
    [() => V.ratingsText({ tier_votes: 4 }), "None verified"],
    [() => V.ratingsText(null), "None verified"],
    [() => V.pairsText({ votes: 20, rating: 989, ci_half_width: 0, wins: 11, losses: 9, arena_opponents: 4 }), "rating 989, 11 won, 9 lost, 4 opponents", "no margin is not a margin of zero"],
    [() => V.pairsText({ votes: 20, rating: 989, ci_half_width: 31.4, wins: 11, losses: 9 }), "rating 989 ± 31, 11 won, 9 lost"],
    [() => V.pairsText({ votes: 0, rating: 1000 }), "None"],
    [() => V.takenForRealText({ fooling_total: 10, fooled_count: 4, fooling_rate: 40, fooling_ci_low: 17, fooling_ci_high: 69 }), "4 of 10, 40% (95% interval 17% to 69%)"],
    [() => V.takenForRealText({ fooling_total: 10, fooling_rate: 40 }), "40% of 10"],
    [() => V.takenForRealText({ fooling_total: 0, fooling_rate: 0 }), ""],
    [() => V.takenForRealText({ fooling_total: 10 }), ""],
  ],
  "points and scores": [
    [() => rowScore({ score: 5, score_automation: 4 }, true), 4],
    [() => rowScore({ score: 5 }, true), null, "never the score with votes in its place"],
    [() => scoreParts({ score_craft: 0 }, "v2.2", { judging: true })[0].value, null],
    [() => scoreParts({ score_craft: 0 }, "v2.2")[0].value, 0],
    [() => scoreParts({}, "v2.2")[1].value, null],
    [() => scoreParts({ score_efficiency: 0 }, "v2.2", { cost: true })[2].note, "not measured, so no points"],
  ],
};

for (const [kind, lines] of Object.entries(TABLE)) {
  test(`${kind}: missing, zero, partial, rejected and corrected values`, () => {
    for (const [value, expected, why] of lines) assert.equal(value(), expected, `${why ?? ""} ${value}`);
  });
}

/* The same on the pages: every number is taken away, in turn made null and zero, and nothing may look measured. */

const v23 = JSON.parse(readFileSync(new URL("./fixtures/v23.json", import.meta.url), "utf8"));
let vite, page;
before(async () => {
  vite = await createServer({ root: fileURLToPath(new URL("..", import.meta.url)), server: { middlewareMode: true, hmr: false, ws: false }, appType: "custom", logLevel: "error" });
  globalThis.window = { location: new URL("http://localhost/"), history: { state: null } };
  const load = (path) => vite.ssrLoadModule(path);
  page = { ...(await load("/src/pages/Run.tsx")), ...(await load("/src/components/Ranking.tsx")), ...(await load("/src/components/BestAt.tsx")), ...(await load("/src/components/Tradeoff.tsx")), ...(await load("/src/scenes.ts")) };
});
after(() => vite.close());

const text = (type, props) => renderToStaticMarkup(createElement(type, props)).replace(/<[^>]+>/g, " ").replace(/&#x27;/g, "'").replace(/\s+/g, " ");

const MEASURED = /^(attempts|infrastructure_|unclassified_|avg_|total_|cost_|wall_s|max_wall|energy|has_|score|judge_score|judge_valid|output_|input_|cached_|reasoning_|usage|orchestration|subagents|max_parallel|modular|effective_|source_loc|files_changed|overall|mean_|fps|p95|judge_count|wall_coverage|cost_coverage|suite_wall|throughput|amortized|overlap|tier_votes|fool|electricity|craft|gate|perf|turing|speed|efficiency|total$|human$)/;
/** The same answer without its numbers. Names, states and lists stay. */
function without(value, as) {
  if (Array.isArray(value)) return value.map((v) => without(v, as));
  if (!value || typeof value !== "object") return value;
  return Object.fromEntries(Object.entries(value).flatMap(([k, v]) => {
    const plain = v === null || typeof v !== "object";
    if (k !== "scoring_version" && MEASURED.test(k) && (plain || k === "usage" || k === "orchestration")) return as === undefined ? [] : [[k, typeof v === "boolean" ? false : typeof v === "string" ? "" : as === 0 && !plain ? without(v, as) : as]];
    return [[k, without(v, as)]];
  }));
}

test("with every number missing, null or zero, no page shows one", () => {
  for (const as of [undefined, null, 0]) {
    const said = String(as);
    const run = text(page.RunView, { run: without(v23.mixed_run, as) });
    const rows = without(v23.leaderboard.rows, as);
    const list = text(page.Ranking, { rows, official: true, withoutVotes: false, hardwareRate: 1.5, cutoff: "" });
    const row = text(page.Details, { row: rows[0], withoutVotes: false, hardwareRate: 1.5, cutoff: "", score: rows[0].score ?? null });
    const best = { system_key: "x", model: "m", harness: "h", is_local: true, cost_basis: "partial" };
    const winners = ["overall", "visual_craft", "lowest_spend", "fastest_scene", "fastest_suite"].map((id) => ({ id, winners: [{ ...best, avg_wall_s: as, avg_cost_usd: as, avg_judge_score: as === 0 ? null : as }] }));
    const bestAt = text(page.BestAt, { data: { rows, categories: winners, pareto_frontier_configs: [{ ...best, total_cost_usd: as, avg_cost_usd: as, total_energy_wh: as }] }, hardwareRate: 1.5, cutoff: "" });
    const chart = text(page.Tradeoff, { rows: v23.leaderboard.rows.map((r, i) => ({ ...rows[i], avg_wall_s: r.avg_wall_s, score: r.score })), scene: page.SCENES[0], cutoff: "" });

    for (const [name, words] of Object.entries({ run, list, row, bestAt, chart })) {
      assert.doesNotMatch(words, /undefined|NaN|null|Infinity/, `${name}, ${said}`);
      assert.doesNotMatch(words, /\$|\b\d[\d.]* ?(W|Wh|kWh|fps|tokens a second)\b|\b0 (W|at once|files|started|lines|min)|too low|some scenes missing|electricity only/, `${name}, ${said}`);
      assert.doesNotMatch(words, /—|–? (per scene|on average|for five scenes|of 100) *–|, ,|, corrected/, `${name}, ${said}`);
    }
    assert.match(run, /Cost Not measured (?!API|some|,)/, said);
    assert.match(run, /Build time Not measured/, said);
    assert.match(run, /Tokens Not recorded/, said);
    assert.match(run, /Energy Not measured/, said);
    // A zero that the server does send was recorded.
    assert.match(run, as === 0 ? /Helpers Worked alone/ : /Helpers Not recorded/, said);
    assert.match(row, /Cost per scene Not measured Scenes|Cost per scene Not measured Energy per scene Not measured/, said);
    assert.match(row, /Helpers at once Not recorded/, said);
    assert.match(chart, /Cost Not measured Energy Not measured/, said);
    assert.doesNotMatch(bestAt, /– too low|per scene –/, said);
  }
});

test("a row whose costs were rejected shows none of them, and a corrected run shows only the new numbers", () => {
  const base = v23.leaderboard.rows[0];
  const row = { ...base, has_cost: false, avg_cost_usd: null, total_cost_usd: null, cost_basis: "partial", cost_coverage: "0/5", has_energy: false, scene_scores: base.scene_scores.map((s) => ({ ...s, cost_usd: 0.15, cost_effective_usd: null, cost_basis: "partial", energy_wh: null })) };
  const details = text(page.Details, { row, withoutVotes: false, hardwareRate: 1.5, cutoff: "", score: row.score });
  assert.doesNotMatch(details, /\$0\.15|\$\d+\.\d+ per scene|some scenes missing/);
  assert.match(details, /Cost per scene Not measured Scenes with a cost 0 of 5/);

  const run = structuredClone(v23.mixed_run);
  Object.assign(run.meta.usage, { input_tokens: 777000, output_tokens: 666000 });
  Object.assign(run.score.usage, { input_tokens: 120000 });
  const page2 = text(page.RunView, { run });
  assert.match(page2, /Input tokens 120k/);
  assert.doesNotMatch(page2, /777k|666k/);
});

test("the chart follows the choice to leave human votes out, and counts judges by the first model", () => {
  const rows = [{ is_reality: true, system_key: "real", score: 10000 }, ...v23.leaderboard.rows.map((r) => ({ ...r, avg_wall_s: 60, score: 9000, score_automation: 4321 }))];
  const chart = (withoutVotes) => text(page.Tradeoff, { rows, scene: page.SCENES[0], cutoff: "", withoutVotes });
  assert.match(chart(true), /Score without votes 4,321/);
  assert.match(chart(false), /Score 9,000/);
  assert.match(chart(false), /AI judges only/);
  delete rows[1].score_automation;
  assert.match(chart(true), /1 not shown: no score/);
  assert.doesNotMatch(chart(false), /not shown/);
});

test("cost and energy carry their own warning, and a dash carries none", async () => {
  const { WrongChipRuns } = await vite.ssrLoadModule("/src/power.ts");
  const setup = { system_key: "x", model: "m", harness: "h", selected_run_ids: ["a"], avg_cost_usd: 0.1, total_cost_usd: 0.5 };
  const measured = [row({ system_key: "x", has_energy: true, avg_energy_wh: 8, total_energy_wh: 40 })];
  const table = (w, rows) => {
    const data = { rows, categories: [], pareto_frontier_configs: [{ ...setup, ...w }] };
    return text(() => createElement(WrongChipRuns, { value: wrong }, createElement(page.BestAt, { data, hardwareRate: 0, cutoff: "" })), {}).replace(/.*Energy /, "");
  };
  assert.match(table({ cost_basis: "billed" }, measured), /\$0\.50 API price \$0\.10 .* 40 Wh too low/);
  const whole = (w) => {
    const data = { rows: measured, categories: [], pareto_frontier_configs: [{ ...setup, ...w }] };
    return (value) => text(() => createElement(WrongChipRuns, { value }, createElement(page.BestAt, { data, hardwareRate: 0, cutoff: "" })), {});
  };
  assert.match(whole({ cost_basis: "billed" })(wrong), /Where the energy is marked too low: The power was read from the wrong chip, .*The real use of energy is higher\./);
  assert.doesNotMatch(whole({ cost_basis: "billed" })(wrong), /The real cost is higher/, "an API price does not rest on the reading");
  assert.match(whole({ cost_basis: "electricity" })(wrong), /Where a cost or the energy is marked too low: .*The real cost is higher/);
  assert.doesNotMatch(whole({ cost_basis: "billed" })(none), /too low|wrong chip/);
  assert.match(table({ cost_basis: "hybrid" }, []), /\$0\.50 API and electricity, too low \$0\.10 .* – – $/);
});

test("the voting pages count only what the server counted, and say only what a run recorded", async () => {
  const films = (...a) => V.progressText(...a, "films rated");
  assert.equal(films(0, 40, false), "0 of 40 films rated");
  assert.equal(films(3, 40, true), "4 of 40 films rated");
  assert.equal(films(40, 40, true), "40 of 40 films rated", "a repeat adds nothing");
  for (const none of [undefined, null, 0]) assert.equal(films(3, none, false), "3 films rated", "no total is invented");
  for (const none of [undefined, null, NaN]) assert.equal(films(none, 40, true), "");

  const { Maker } = await vite.ssrLoadModule("/src/components/VotingRoom.tsx");
  const maker = (meta) => text(Maker, { isReal: false, run: { meta: { id: "a", model: "gpt-6-luna", ...meta } } });
  assert.match(maker({ wall_s: 540 }), /built in 9 min/);
  for (const wall_s of [undefined, null, 0]) assert.doesNotMatch(maker({ wall_s }), /built|min|\u2014|NaN/);

  const { AboutView } = await vite.ssrLoadModule("/src/pages/About.tsx");
  const list = (value) => text(AboutView, { data: { scoring_version: "v2.2", rows: [row({ cost_basis: "electricity", ...value }, { cost_effective_usd: value.avg_cost_usd, cost_basis: "electricity" })] }, wrong });
  assert.match(list({ has_cost: true, avg_cost_usd: 0.001, total_cost_usd: 0.005 }), /too low: 1 in this list/);
  assert.doesNotMatch(list({ has_cost: false }), /too low:/, "a cost that is not shown is not counted");
});

test("a time on a phone is followed by \"to build a scene\" only where there is one", () => {
  const list = (r) => renderToStaticMarkup(createElement(page.Ranking, { rows: [r], official: true, withoutVotes: false, hardwareRate: 0, cutoff: "" }));
  const base = v23.leaderboard.rows.find((r) => r.avg_wall_s);
  assert.match(list(base), /class="row-num time"/);
  assert.doesNotMatch(list({ ...base, avg_wall_s: null }), /row-num time/);
  assert.doesNotMatch(list({ ...base, is_reality: true }), /row-num time/);
});

test("rows without the value come last in every order", () => {
  const rows = [{ system_key: "none", score: 9 }, { system_key: "has", score: 1, score_automation: 1, avg_judge_score: 10, score_craft: 10, avg_wall_s: 9, has_cost: true, avg_cost_usd: 9, has_energy: true, avg_energy_wh: 9, avg_fps: 9 }];
  for (const key of ["automation", "rubric", "craft", "speed", "efficiency", "energy", "fps"]) assert.equal(orderRows(rows, key, false)[0].system_key, "has", key);
});
