// Renders the real components with stored API answers.
import test, { after, before } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { createServer } from "vite";
import { failureCounts } from "../src/values.ts";

const v23 = JSON.parse(readFileSync(new URL("./fixtures/v23.json", import.meta.url), "utf8"));
let vite, Run, Ranking, Wall, Power;

before(async () => {
  vite = await createServer({ root: fileURLToPath(new URL("..", import.meta.url)), server: { middlewareMode: true, hmr: false, ws: false }, appType: "custom", logLevel: "error" });
  globalThis.window = { location: new URL("http://localhost/"), history: { state: null } }; // links read the address
  Run = await vite.ssrLoadModule("/src/pages/Run.tsx");
  Ranking = await vite.ssrLoadModule("/src/components/Ranking.tsx");
  Power = await vite.ssrLoadModule("/src/power.ts");
  Wall = await vite.ssrLoadModule("/src/components/Wall.tsx");
});
after(() => vite.close());

/** The text a reader sees, without tags. */
function text(type, props) {
  return renderToStaticMarkup(createElement(type, props))
    .replace(/<[^>]+>/g, " ")
    .replace(/&#x27;/g, "'")
    .replace(/&amp;/g, "&")
    .replace(/\s+/g, " ");
}

const row = (model) => v23.leaderboard.rows.find((r) => r.model === model);
const details = (r) => text(Ranking.Details, { row: r, withoutVotes: false, hardwareRate: 0, cutoff: "", score: r.score });

test("a v2.3 run page names every model that answered and says what that means", () => {
  const page = text(Run.RunView, { run: v23.mixed_run });
  assert.match(page, /More than one AI model worked on this scene\. The score stays, but the model gets no rank/);
  assert.match(page, /AI models that answered GPT-6\.3 Astra, 188k tokens; GPT-6 Luna, 12k tokens/);
  assert.match(page, /Corrected on 20 December 2026: tokens and cost\. Reason: subagents were counted twice\. Source: session logs\./);
  assert.match(page, /200k in total, 4k written\. Corrected from 256k in total/);
  assert.match(page, /\$0\.091 API price, corrected from \$0\.11/);
  assert.match(page, /The picture score is the mean of 2 AI judges/);
  assert.match(page, /2 reports that do not count/);
  assert.match(page, /this judge is from the same company as the model/);
  assert.match(page, /Sandbox Yes/);
});

test("a typed-in wattage is an estimate, and an unchanged number is not called corrected", () => {
  const { meta, score, ...rest } = v23.mixed_run;
  const run = { ...rest, meta: { ...meta, energy: { source: "manual", energy_wh: 80, avg_watts: 300 } }, score: { ...score, energy_status: "estimated", usage: meta.usage, corrections: [{ date: "2026-12-20", source: "sensor list", reason: "the sensor belongs to another machine.", fields: ["energy"] }] } };
  const page = text(Run.RunView, { run });
  assert.match(page, /80 Wh, 300 W on average, an estimate from a wattage that somebody typed in\. It earns no points/);
  assert.match(page, /Corrected on 20 December 2026: energy\. Reason: the sensor belongs to another machine\. Source/);
  assert.doesNotMatch(page, /[Cc]orrected from/);
  const same = { ...run.score, corrections: [{ ...run.score.corrections[0], fields: ["usage"] }] };
  assert.doesNotMatch(text(Run.RunView, { run: { ...run, score: same } }), /[Cc]orrected from/);
});

test("a v2.3 run page says when the judges' reports cannot be read", () => {
  const page = text(Run.RunView, { run: v23.unreadable_run });
  assert.match(page, /AI judges No score/);
  assert.match(page, /The stored reports of the judges cannot be read/);
  assert.match(page, /of 10,000, still without the picture score/);
  assert.doesNotMatch(page, /has not been judged yet/);
});

test("a failed attempt says so once, and is not called unjudged", () => {
  const { judges, ...run } = v23.unreadable_run;
  const failed = {
    ...run,
    judges: [],
    meta: { ...run.meta, failure: { category: "unclassified", reason: "the page stayed black" } },
    eval: { task: run.meta.task, passed: false, failure_reason: "the page stayed black" },
    score: { ...run.score, judge_status: "pending" },
  };
  const page = text(Run.RunView, { run: failed, counts: false });
  assert.match(page, /This attempt failed: the page stayed black\. Nobody has decided yet why it failed\./);
  assert.equal(page.match(/stayed black/g).length, 1);
  assert.doesNotMatch(page, /not been judged yet|Not finished|How it was checked/);
});

/** A published failure as the server answers for it, with a total of 0 whatever the kind. */
function failedRun(stored, { version = "v2.3", corrected = stored } = {}) {
  return {
    meta: { ...v23.mixed_run.meta, id: "r-wet-lot/failed_1", task: "r-wet-lot", failure: stored && { category: stored, reason: "the page stayed black", received_at: "2026-12-22T20:40:57Z" } },
    eval: { task: "r-wet-lot", passed: false, failure_reason: "the page stayed black" },
    judge: null,
    ...(version === "v2.3" && { judges: [] }),
    score: {
      ...v23.mixed_run.score, scoring_version: version, total: 0, score_automation: 0, judge_status: "none", judge_score: null, mixed_models: false,
      failure_category: version === "v2.3" ? corrected : undefined,
      corrections: corrected === stored ? [] : [{ date: "2026-12-21", source: "server logs", reason: "seen in the logs", fields: ["failure"] }],
    },
  };
}

test("a corrected failure is explained by its new kind, in every direction", () => {
  const kinds = {
    infrastructure: /never reached the model/, model_failure: /broke a rule or did not work/,
    leftover_files: /Only files that the agent left behind/, unclassified: /Nobody has decided yet/,
  };
  for (const stored of [undefined, ...Object.keys(kinds)]) {
    for (const corrected of Object.keys(kinds)) {
      const page = text(Run.RunView, { run: failedRun(stored, { corrected }), counts: false });
      for (const [kind, words] of Object.entries(kinds)) assert.equal(words.test(page), kind === corrected, `${stored} to ${corrected}: ${kind}`);
      assert.equal(/It does not count\./.test(page), corrected === "infrastructure", `${stored} to ${corrected}`);
      if (stored !== corrected) assert.match(page, /Corrected on 21 December 2026: the kind of failure\. Reason: seen in the logs/);
    }
  }
  // v2.2 sends no category in effect. A run that only failed the checks has none at all.
  assert.match(text(Run.RunView, { run: failedRun("infrastructure", { version: "v2.2" }), counts: false }), /never reached the model\. It does not count\./);
  assert.match(text(Run.RunView, { run: failedRun(undefined, { version: "v2.2" }), counts: true }), /This attempt failed the checks: the page stayed black\. It counts as 0 for this scene\./);
  assert.doesNotMatch(text(Run.RunView, { run: v23.mixed_run }), /attempt failed|no film/);
});

test("a failure shows 0 points only where the server's list counts it", () => {
  const list = (id) => ({ rows: [{ scene_scores: [{ id: "r-wet-lot", run_id: "r-wet-lot/passed" }, { id: "last-call", run_id: id }] }, { is_reality: true }] });
  const run = failedRun("model_failure");
  assert.equal(failureCounts(run.meta.id, list(run.meta.id)), true);
  assert.equal(failureCounts(run.meta.id, list("other")), false);
  assert.equal(failureCounts(run.meta.id, null), null);

  const page = (counts) => text(Run.RunView, { run, counts });
  assert.match(page(true), /Score 0 of 10,000 .*It counts as 0 for this scene\./);
  assert.match(page(false), /Score No score .*It has no score, and it does not change the score of the model\./);
  assert.match(page(null), /Score Not known /);
  for (const counts of [false, null]) assert.doesNotMatch(page(counts), /\b0 of|counts as 0|Score without human votes/);
  assert.match(text(Run.RunView, { run: v23.mixed_run }), /of 10,000/, "a run that passed keeps its score");
});

test("the chart does not call a failed attempt a film", async () => {
  const { Tradeoff } = await vite.ssrLoadModule("/src/components/Tradeoff.tsx");
  const { SCENES } = await vite.ssrLoadModule("/src/scenes.ts");
  const base = row("gpt-6.3-astra");
  const chart = (more) => {
    const scene_scores = base.scene_scores.map((s) => (s.id === SCENES[0].id ? { ...s, run_id: "r-wet-lot/x", completed: true, evaluated: true, ...more } : s));
    return text(Tradeoff, { rows: [{ ...base, avg_wall_s: 60, scene_scores }], scene: SCENES[0], withoutVotes: false, cutoff: "" });
  };
  assert.match(chart({ passed: true }), /Watch the film/);
  const failed = chart({ passed: false, screenshot_url: undefined });
  assert.match(failed, /Failed the checks/);
  assert.match(failed, /See the failed attempt/);
  assert.doesNotMatch(failed, /film|No picture/);
  assert.match(chart({ passed: false, evaluated: false, screenshot_url: undefined }), /See the attempt/);
});

test("a v2.3 row shows mixed models, corrections and unreadable reports", () => {
  const list = text(Ranking.Ranking, { rows: v23.leaderboard.rows, official: true, withoutVotes: false, hardwareRate: 0, cutoff: "" });
  assert.match(list, /More than one AI model worked on it/);
  assert.match(list, /The judges' reports cannot be read/);

  const mixed = details(row("gpt-6.3-astra"));
  assert.match(mixed, /Whiskey glass .{0,60}Corrected: tokens and cost \(subagents were counted twice\)/);
  assert.match(mixed, /Whiskey glass More than one AI model worked on it/);
  assert.equal(mixed.match(/worked on it/g).length, 2, "one scene, and the reason for no rank");
  assert.match(details(row("gemini-4-neon-high")), /Wet parking lot The judges' reports cannot be read/);
});

test("the number under a picture is the judging of the scene that is shown", async () => {
  const { SCENES } = await vite.ssrLoadModule("/src/scenes.ts");
  const rows = v23.leaderboard.rows;
  const at = (scene) => text(Wall.Wall, { rows, shown: { scene, stop: 0 }, all: false, onAll() {}, onOpen() {} });
  const astra = row("gpt-6.3-astra");
  for (const scene of SCENES) {
    const own = astra.scene_scores.find((s) => s.id === scene.id).judge_score;
    assert.match(at(scene), new RegExp(`GPT-6\\.3 Astra AI judges: ${Math.round(own)} `), scene.id);
  }
  assert.match(at(SCENES[0]), /Gemini 4 Neon High AI judges: Not judged/);
  // This answer has two ranked rows before one with a higher score.
  assert.match(at(SCENES[0]), /Ranked models first, then the others, each by overall score\. The number is the AI judges' mean score/);
});

test("where one judge scored, the page speaks of one judge", async () => {
  const { SCENES } = await vite.ssrLoadModule("/src/scenes.ts");
  const strip = ({ judge_panel, ...r }) => ({ ...r, judge_models: ["gemini-4-neon-medium"], scoring_version: "v2.2", scene_scores: r.scene_scores.map(({ judge_panel: _, ...s }) => s) });
  const rows = [strip(row("gpt-6.3-astra"))];
  const wall = text(Wall.Wall, { rows, shown: { scene: SCENES[0], stop: 0 }, all: false, onAll() {}, onOpen() {} });
  assert.match(wall, /In order of overall score\. The number is an AI judge's score for this scene, out of 100\./);
  const { judges, ...single } = v23.mixed_run;
  const run = { ...single, judge: { overall: 80, judge_model: "gemini-4-neon-medium", criteria: [] }, score: { ...single.score, scoring_version: "v2.2", judge_panel: undefined, judge_models: ["gemini-4-neon-medium"] } };
  for (const page of [wall, details(rows[0]), text(Run.RunView, { run })]) assert.doesNotMatch(page, /judges/i);
});

test("a panel's criteria stand once, with the score of every judge that counts", () => {
  const run = v23.mixed_run;
  const counted = run.judges.filter((j) => j.counted);
  assert.equal(counted.length, 2);
  const page = text(Run.RunView, { run });
  const names = { "gemini-4-neon": "Gemini 4 Neon", "claude-opus-5-6": "Claude Opus 5\\.6" };
  for (const [i, label] of ["Glass, whiskey and ice", "The steel counter", "Steam and napkin", "Solid from every side"].entries()) {
    const marks = counted.map((j) => `${names[j.judge_model]} ${j.criteria[i].score.toFixed(1)} of 10`);
    assert.match(page, new RegExp(`${label} ${marks.join(" ")}`));
  }
  assert.match(page, /The judge was asked about: Glass liquid ice optics/);
  assert.ok(page.indexOf("The steel counter") < page.indexOf("What works"), "scores come first");
  for (const j of counted) assert.ok(page.includes(j.summary.replace(/\s+/g, " ")), "the full text is there, word for word");

  // The server sends null when a judge gave no criteria.
  const older = { ...run, judges: run.judges.map((j) => (j.judge_model === "claude-opus-5-6" ? { ...j, criteria: null } : j)) };
  assert.match(text(Run.RunView, { run: older }), /The steel counter Gemini 4 Neon \d+\.\d of 10 Steam/);
});

test("a cost from the wrong chip says so, on the run page and in the list, and never beside \"Not measured\"", () => {
  const { meta, score, ...rest } = v23.mixed_run;
  const run = {
    ...rest,
    meta: { ...meta, energy: { source: "hwmon", energy_wh: 9.5, avg_watts: 32 }, recipe: { ...meta.recipe, hardware_gpus: "1x NVIDIA RTX PRO 6000 Blackwell 96GB" } },
    score: { ...score, cost_basis: "electricity", cost_effective_usd: 0.0014, energy_status: undefined },
  };
  const page = text(Run.RunView, { run });
  assert.match(page, /\$0\.0014 electricity, too low The power was read from the wrong chip/);
  assert.match(page, /32 W on average, read from the wrong chip/);
  const withdrawn = text(Run.RunView, { run: { ...run, score: { ...run.score, cost_basis: "missing", cost_effective_usd: 0, energy_status: "not_measured" } } });
  assert.match(withdrawn, /Energy Not measured/);
  assert.doesNotMatch(withdrawn, /too low|wrong chip/);

  const row = { ...v23.leaderboard.rows[0], cost_basis: "electricity", has_cost: true, avg_cost_usd: 0.0014, has_energy: true, avg_energy_wh: 9.5, avg_watts: 32, scene_scores: v23.leaderboard.rows[0].scene_scores.map((s) => ({ ...s, cost_basis: "electricity", energy_wh: 9.5 })) };
  const list = (ids) => {
    const Page = () => createElement(Power.WrongChipRuns, { value: new Set(ids) }, createElement(Ranking.Details, { row, withoutVotes: false, hardwareRate: 0, cutoff: "", score: row.score }));
    return text(Page, {});
  };
  assert.match(list([row.scene_scores[0].run_id]), /Kind of cost electricity, too low Why it is too low The power was read/);
  assert.match(list([]), /Kind of cost electricity only/);
  assert.doesNotMatch(list([]), /too low/);
});
