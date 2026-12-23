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
let vite, Run, Ranking, Wall, About, Power;

before(async () => {
  vite = await createServer({ root: fileURLToPath(new URL("..", import.meta.url)), server: { middlewareMode: true, hmr: false, ws: false }, appType: "custom", logLevel: "error" });
  globalThis.window = { location: new URL("http://localhost/"), history: { state: null } }; // links read the address
  Run = await vite.ssrLoadModule("/src/pages/Run.tsx");
  Ranking = await vite.ssrLoadModule("/src/components/Ranking.tsx");
  About = await vite.ssrLoadModule("/src/pages/About.tsx");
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
  assert.match(page, /According to the log, the work was done under several model names: GPT-6\.3 Astra and GPT-6 Luna\. The log does not show that the model this run is named after did all of the work\. The score stays, but the model gets no rank and no award\./);
  assert.match(page, /AI models that answered GPT-6\.3 Astra, 188k tokens; GPT-6 Luna, 12k tokens/);
  assert.match(page, /Corrected on 20 December 2026: tokens and cost\. Reason: subagents were counted twice\. Source: session logs\./);
  assert.match(page, /200k in total, 4k written\. Corrected from 256k in total/);
  assert.match(page, /\$0\.091 API price, corrected from \$0\.11/);
  assert.match(page, /The picture score is the mean of 2 AI judges/);
  assert.match(page, /2 reports that do not count/);
  assert.match(page, /this judge is from the same company as the model/);
  assert.match(page, /Sandbox Yes/);
});

const RANK = "The score stays, but the model gets no rank and no award.";
const DOUBT = "The log does not show that the model this run is named after did";

/** The page of the mixed run with other names in its log. null: the answer has no such field, as in v2.2. */
function servedPage(models_served, mixed_models = true) {
  const { meta, score, ...rest } = v23.mixed_run;
  return text(Run.RunView, { run: { ...rest, meta: { ...meta, usage: { ...meta.usage, models_served: undefined } }, score: { ...score, corrections: [], mixed_models: mixed_models ?? undefined, usage: { ...score.usage, models_served } } } });
}

test("a mixed run names what its log names, and says no more than the log does", () => {
  const says = (page, words) => assert.ok(page.includes(words), `${words}\nis not in: ${page.match(/According to the log.*?award\.|AI models that answered.{0,200}/g)?.join("\n")}`);

  says(servedPage({ "gpt-6-luna": 200000 }), `According to the log, GPT-6 Luna did all of the work. ${DOUBT} any of the work. ${RANK}`);
  // Another model can have a name that reads like the run's own, or like a third one. The log tells them apart.
  says(servedPage({ "local/gpt-6.3-astra": 200000 }), "According to the log, local/gpt-6.3-astra did all of the work.");
  says(servedPage({ "gpt-6.3-astra": 100, "local/gpt-6.3-astra": 50 }), "names: gpt-6.3-astra and local/gpt-6.3-astra.");
  // Which names belong together is for the server to say.
  says(servedPage({ "deepseek-v4": 200000 }, false), "AI models that answered DeepSeek V4 (the name this run gives for its own model), 200k tokens");
  says(servedPage({ "gpt-6.3-astra": 150000, "deepseek-v4": 50000 }, false), "AI models that answered GPT-6.3 Astra, 150k tokens; DeepSeek V4 (the name this run gives");
  // v2.2 does not say whether a run is mixed, and in a mixed run nobody says whose name it is.
  says(servedPage({ "deepseek-v4": 200000 }, null), "AI models that answered DeepSeek V4, 200k tokens");
  says(servedPage({ "deepseek-v4": 200000 }, true), "AI models that answered DeepSeek V4, 200k tokens");
  // Nearly all of the tokens can be without a name.
  const part = servedPage({ "gpt-6-luna": 10, unknown: 100000 });
  says(part, `According to the log, GPT-6 Luna did the part of the work that has a model name. For 100k tokens the log gives no name. ${DOUBT} any of the work. ${RANK}`);
  says(part, "AI models that answered GPT-6 Luna, 10 tokens; name not recorded for 100k tokens");
  says(servedPage({ unknown: 200000 }, false), "AI models that answered Name not recorded for 200k tokens");
  // Only the first word of the list gets a capital letter, and no name from the log does.
  says(servedPage({ "local/gpt-6.3-astra": 1000, "hidden-anthropic": 500 }), "AI models that answered local/gpt-6.3-astra, 1k tokens; one or more Claude models (");
  says(servedPage({ "local/gpt-6.3-astra": 500, "hidden-anthropic": 1000 }), "AI models that answered One or more Claude models (names hidden because they could contain private details), 1k tokens; local/gpt");

  // The label can come without names. Without the label there is no note, whatever the names.
  says(servedPage(undefined), `${DOUBT} all of the work. ${RANK}`);
  for (const mixed of [false, null]) assert.doesNotMatch(servedPage({ "gpt-6-luna": 200000 }, mixed), /According to the log|The log does|no rank/);
});

test("the note about a mixed run is true for every combination of names", () => {
  const WORDS = {
    "gpt-6.3-astra": "GPT-6.3 Astra", // the run's own
    "gpt-6-luna": "GPT-6 Luna",
    "claude-opus-5-6": "Claude Opus 5.6",
    "hidden-openai": "one or more OpenAI models",
    "hidden-anthropic": "one or more Claude models",
    "hidden-google": "one or more Google models",
    "hidden-name": "one or more models of unknown companies",
  };
  const all = Object.keys(WORDS);
  let checked = 0;
  for (let set = 1; set < 1 << all.length; set++) {
    const names = all.filter((_, i) => set & (1 << i));
    if (names.length === 1 && names[0] === "gpt-6.3-astra") continue; // not mixed
    for (const unnamed of [0, 5, 900000]) {
      const served = Object.fromEntries(names.map((name, i) => [name, 7000 - i]));
      const page = servedPage(unnamed ? { ...served, unknown: unnamed } : served);
      const note = page.match(/According to the log.*?no award\./)?.[0].replaceAll(" (names hidden because they could contain private details)", "");
      const words = names.map((name) => WORDS[name]);
      const list = words.length > 1 ? `${words.slice(0, -1).join(", ")} and ${words.at(-1)}` : words[0];
      const part = "the part of the work that has a model name";
      const want = [
        words.length > 1 ? `According to the log, ${unnamed ? part : "the work"} was done under several model names: ${list}.` : `According to the log, ${list} did ${unnamed ? part : "all of the work"}.`,
        ...(unnamed ? [`For ${unnamed === 5 ? "5" : "900k"} tokens the log gives no name.`] : []),
        `${DOUBT} ${words.length > 1 ? "all" : "any"} of the work. ${RANK}`,
      ].join(" ");
      assert.equal(note, want, JSON.stringify({ names, unnamed }));
      assert.doesNotMatch(page, /hidden-|Hidden|Unknown|Nobody can check/);
      checked++;
    }
  }
  assert.equal(checked, 126 * 3);
});

test("the mean of the judges mentions corrections only where there are some", () => {
  const page = (correction) => text(Run.RunView, { run: { ...v23.mixed_run, judges: v23.mixed_run.judges.map((j) => ({ ...j, correction: j.counted ? correction : 5 })) } });
  assert.match(page(3.4), /the mean of 2 AI judges, after the corrections below\. They were .*corrected by \+3\.4/);
  assert.match(page(0), /the mean of 2 AI judges\. They were/);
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
    eval: { task: run.meta.task, passed: false, failure_reason: "the page stayed black" },
    score: { ...run.score, judge_status: "pending", failure_category: "unclassified" },
  };
  const page = text(Run.RunView, { run: failed, counts: false });
  assert.match(page, /This attempt failed: the page stayed black\. Nobody has decided yet why it failed\./);
  assert.equal(page.match(/stayed black/g).length, 1);
  assert.doesNotMatch(page, /not been judged yet|Not finished|How it was checked/);
});

test("the page of a published failure says what failed and why, and shows no film, score or measurement", () => {
  // As the server answers for a record: an empty evaluation, and a score of zero.
  const record = {
    meta: {
      id: "r-wet-lot/failed_20261222-120000_codex_gpt-6.3-astra", task: "r-wet-lot", suite_version: "2.0", model: "gpt-6.3-astra", effort: "high", harness: "codex",
      started_at: "2026-12-18T03:00:00Z", wall_s: 486.5, usage: { total_tokens: 566764, cost_usd: 0.18872 },
      failure: { category: "unclassified", reason: "<b>the page stayed black</b>", received_at: "2026-12-22T20:40:57.1Z" },
    },
    eval: { task: "r-wet-lot", passed: false, failure_reason: "<b>the page stayed black</b>", http_status: 0, tests_passed: 0 },
    judge: null,
    judges: [],
    score: { scoring_version: "v2.3", failure_category: "unclassified", total: 0, human: 0, gate: 0, perf: 0, cost_effective_usd: 0.18872, cost_basis: "billed", judge_status: "none", corrections: [] },
  };
  const page = (meta = {}, score = {}, counts = false) => text(Run.FailedAttempt, { counts, run: { ...record, meta: { ...record.meta, ...meta }, score: { ...record.score, ...score } } });
  const now = page();
  assert.match(now, /Failed attempt: Wet parking lot by GPT-6\.3 Astra, high effort\. There is no film and no score\./);
  assert.match(now, /Reported reason &lt;b&gt;the page stayed black&lt;\/b&gt; Kind of failure Nobody has decided yet why it failed\./);
  assert.match(now, /Does it count\? Only as an attempt, not in the score\. Failures from before Season 1 do not change any score\. Later ones can\. Once Season 1 is open, such a failure can keep the model out of the ranking until somebody decides\. Started 18 December 2026 Published 22 December 2026/);
  assert.doesNotMatch(now, /10,000|\$|tokens|Helpers|How it was|Judg|undefined|NaN|\b0\b/);
  assert.match(page({}, { scoring_version: "v2.2", failure_category: undefined }), /Does it count\? No, scoring v2\.2 does not count attempts\. Failures from before Season 1/);

  // Only the list knows whether it counts as 0. Without the list the page does not guess.
  assert.match(page({}, {}, true), /There is no film\. .*Does it count\? Yes, as 0 for this scene\. Started/);
  assert.match(page({}, {}, null), /There is no film\. .*Does it count\? Yes, as an attempt\. The list of scores could not be loaded, so we do not know/);
  assert.match(page({}, { failure_category: "infrastructure" }, null), /Does it count\? No\. Started/);

  // A correction changes the kind, and says so. Other corrections have nothing to do with it.
  const corrected = page({}, { failure_category: "infrastructure", corrections: [
    { date: "2026-12-23", source: "session logs", reason: "no model answered", fields: ["failure"] },
    { date: "2026-12-24", source: "invoice", reason: "tokens counted twice", fields: ["usage"] },
  ] });
  assert.match(corrected, /Kind of failure The attempt never reached the model\. Does it count\? No\. /);
  assert.match(corrected, /Corrected on 23 December 2026: the kind of failure\. Reason: no model answered\. Source: session logs\./);
  assert.doesNotMatch(corrected, /counted twice/);

  // Nothing is made up for what a record lacks.
  record.eval = { task: "other", passed: false };
  const bare = page({ failure: { category: "new_kind" }, started_at: "0001-01-01T00:00:00Z", effort: "", task: "other" }, { failure_category: undefined });
  assert.match(bare, /Failed attempt: other by GPT-6\.3 Astra\. .* Reported reason Not recorded Kind of failure Not recorded/);
  assert.doesNotMatch(bare, /Started|Published|undefined|Invalid|0001/);
});

test("a row says how many known attempts passed only when the server counts them", () => {
  const { attempts_passed, attempts, infrastructure_failures, unclassified_failures, ...base } = row("gpt-6.3-astra");
  const both = (counts) => {
    const r = { ...base, ...counts };
    return details(r) + text(Ranking.Ranking, { rows: [r], official: true, withoutVotes: false, hardwareRate: 0, cutoff: "" });
  };
  for (const none of [{}, { attempts: null, attempts_passed: null }, { attempts: 7 }, { attempts_passed: 5 }, { attempts: 0, attempts_passed: 0, infrastructure_failures: 0, unclassified_failures: 0 }]) {
    assert.doesNotMatch(both(none), /attempts passed|Attempts|failure is|failures are|Season/, JSON.stringify(none));
  }
  const all = both({ attempts: 5, attempts_passed: 5, infrastructure_failures: 0, unclassified_failures: 0 });
  assert.equal(all.match(/5 of 5 known attempts passed/g).length, 1, "only in the details");
  assert.doesNotMatch(all, /100%|0 failures|Season/);
  const some = both({ attempts: 7, attempts_passed: 5, infrastructure_failures: 1, unclassified_failures: 2 });
  assert.match(some, /Attempts 5 of 7 known attempts passed, 1 more never reached the model and does not count, 2 failures are not classified yet Failures and scores Failures from before Season 1 do not change any score\. Later ones can\./);
  assert.equal(some.match(/5 of 7 known attempts passed/g).length, 2, "in the list and in the details");
  assert.match(both({ attempts: 2, attempts_passed: 0 }), /0 of 2 known attempts passed/);
  const open = both({ attempts: 6, attempts_passed: 5, unevaluated_attempts: 1 });
  assert.match(open, /Attempts 5 of 6 known attempts passed, 1 not checked yet/);
  assert.equal(open.match(/5 of 6 known attempts passed, 1 not checked yet/g).length, 2, "in the list and in the details");
  assert.doesNotMatch(open, /Failures and scores/, "nothing has failed");
  assert.match(both({ attempts: 0, attempts_passed: 0, infrastructure_failures: 2 }), /Attempts 2 attempts never reached the model and do not count/);
  assert.match(both({ attempts: 0, attempts_passed: 0, infrastructure_failures: 1 }), /Attempts 1 attempt never reached the model and does not count/);
});

test("a list of two versions of the checks marks every row of the older one", () => {
  const { gate_versions, ...base } = row("gpt-6.3-astra");
  const list = (...gates) => text(Ranking.Ranking, { rows: gates.map((g, i) => ({ ...base, system_key: `s${i}`, gate_versions: g })), official: true, withoutVotes: false, hardwareRate: 0, cutoff: "" });
  assert.doesNotMatch(list(undefined, undefined) + list([2], [2]), /older checks/, "one version needs no mark");
  assert.equal(list(undefined, [2]).match(/Passed only the older checks/g).length, 1);
  assert.equal(list([1, 2], [2]).match(/Some scenes passed only the older checks/g).length, 1);
  const scenes = (newest) => text(Ranking.Details, {
    row: { ...base, scene_scores: base.scene_scores.slice(0, 3).map((s, i) => ({ ...s, completed: true, evaluated: true, passed: i < 2, gate_version: i === 0 ? 2 : undefined })) },
    newest, withoutVotes: false, hardwareRate: 0, cutoff: "", score: 900,
  });
  assert.equal(scenes(2).match(/Passed only the older checks/g).length, 1, "the scene that passed the older checks");
  assert.doesNotMatch(scenes(1), /older checks/);
});

test("the page of a run says when it passed other checks than its start time asks for", () => {
  const { score } = v23.mixed_run;
  const page = (reasons) => text(Run.RunView, { run: { ...v23.mixed_run, score: { ...score, exclusion_reasons: reasons } } });
  assert.match(page(["wrong_gate"]), /No rank: the start time of this run asks for other checks/);
  assert.doesNotMatch(page([]), /asks for other checks/);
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
      assert.equal(/can keep the model out of the ranking until somebody decides/.test(page), corrected === "unclassified", `${stored} to ${corrected}`);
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
  for (const broken of [null, undefined, {}, { rows: null }]) assert.equal(failureCounts(run.meta.id, broken), null, "an answer without a list says nothing");

  const page = (counts) => text(Run.RunView, { run, counts });
  assert.match(page(true), /Score for this scene 0 of 10,000 .*It counts as 0 for this scene\./);
  assert.match(page(false), /Score for this scene No score .*It has no score, and it does not change the score of the model\./);
  assert.match(page(null), /Score for this scene Not known /);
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

test("the large picture view links to a failed attempt as an attempt", async () => {
  const { Screen } = await vite.ssrLoadModule("/src/components/Screen.tsx");
  const { SCENES } = await vite.ssrLoadModule("/src/scenes.ts");
  const base = row("gpt-6.3-astra");
  const moment = { scene: SCENES[0], stop: 0 };
  const screen = (more) => {
    const scene_scores = base.scene_scores.map((s) => (s.id === SCENES[0].id ? { ...s, run_id: "r-wet-lot/x", completed: true, evaluated: true, ...more } : s));
    return text(Screen, { rows: [{ ...base, scene_scores }], index: 0, moment, shown: moment, cutoff: "", onMoment() {}, onIndex() {}, onClose() {} });
  };
  assert.match(screen({ passed: true }), /Watch the film/);
  const failed = screen({ passed: false, screenshot_url: undefined });
  assert.match(failed, /Failed the checks/);
  assert.match(failed, /See the failed attempt/);
  assert.doesNotMatch(failed, /Watch the film|No picture/);
});

test("a v2.3 row shows mixed models, corrections and unreadable reports", () => {
  const list = text(Ranking.Ranking, { rows: v23.leaderboard.rows, official: true, withoutVotes: false, hardwareRate: 0, cutoff: "" });
  assert.match(list, /No rank: the log does not show that this model did all of the work/);
  assert.doesNotMatch(list, /[Mm]ore than one AI model/);
  assert.match(list, /The judges' reports cannot be read/);

  const mixed = details(row("gpt-6.3-astra"));
  assert.match(mixed, /Whiskey glass .{0,60}Corrected: tokens and cost \(subagents were counted twice\)/);
  assert.match(mixed, /Whiskey glass The log does not show that this model did all of the work/);
  assert.match(mixed, /Why it has no rank .*the log does not show that this model did all of the work/);
  assert.equal(mixed.match(/this model did all of the work/g).length, 2, "one scene, and the reason for no rank");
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

test("the judge program is the one of the reports that count", () => {
  const program = (judges) => text(Run.RunView, { run: { ...v23.mixed_run, judge: { judge_harness: "old-single-judge", judge_model: "x", criteria: [] }, judges } }).match(/Judge program (.*?) (Cost, not rounded|Sandbox program)/)?.[1];
  const report = (judge_harness, counted, i) => ({ ...v23.mixed_run.judges[0], judge_model: `judge-${i}`, judge_harness, counted });
  const panel = (...reports) => program(reports.map(([harness, counted], i) => report(harness, counted, i)));
  assert.equal(panel(["agy", true], ["codex", true], ["agy", true]), "agy and codex");
  assert.equal(panel(["agy", true], ["codex", false]), "agy", "a report that does not count");
  assert.equal(panel([undefined, true], ["claude", true]), "claude");
  for (const none of [panel(), panel([undefined, true]), panel(["codex", false])]) assert.equal(none, undefined, "no line");
  assert.equal(program(undefined), "old-single-judge", "v2.2 has no panel");
});

test("How it works says only what is true for the version that is served", () => {
  const panelOnly = /judge of the model's own company|fixed panel|not told who made/;
  const singleOnly = /One judge for each scene|to be hidden from it/;
  const { judge_panel, season, ...board } = v23.leaderboard;
  const v22 = { ...board, scoring_version: "v2.2", judge_models: ["gemini-4-neon-medium", "gpt-6.3-astra"], provisional: true, verified_reality_votes: 0 };
  v22.rows = v22.rows.map((r) => ({ ...r, is_reality: false, judge_models: ["gpt-6.3-astra"], scene_scores: r.scene_scores.map((s) => ({ ...s, cost_basis: "electricity" })) }));
  const none = new Set();

  v22.rows[1].judge_models = ["gemini-4-neon-medium"];
  const now = text(About.AboutView, { data: v22, wrong: new Set([v22.rows[0].scene_scores[0].run_id]) });
  assert.match(now, singleOnly);
  assert.doesNotMatch(now, panelOnly);
  assert.match(now, /Not every scene had the same one\. In this list, the judges are Gemini 4 Neon Medium and GPT-6\.3 Astra\./);
  assert.match(now, /too low: 1 in this list\. The power was read from the wrong chip/);
  assert.match(now, /These scores are provisional\. Not every scene was scored by the same AI judge/);
  // The sentences come from the data. They go away with it, whatever the version.
  const same = { ...v22, rows: v22.rows.map((r) => ({ ...r, judge_models: ["gpt-6.3-astra"] })) };
  const plain = text(About.AboutView, { data: same, wrong: none });
  assert.match(plain, /One judge for each scene\. In this list, the judge is GPT-6\.3 Astra\./);
  assert.doesNotMatch(plain, /Not every scene|wrong chip/);
  // Nobody can tell the maker of every model from its name, so nothing is claimed about it.
  assert.doesNotMatch(now + plain, /own company/);
  assert.match(text(About.AboutView, { data: { ...v22, scoring_version: "v2.3" }, wrong: new Set([v22.rows[0].scene_scores[0].run_id]) }), /wrong chip/);
  assert.match(now, /There are none yet, so today the picture score comes only from AI/);

  const later = text(About.AboutView, { data: v23.leaderboard, wrong: none });
  assert.match(later, /A score from a judge of the model's own company does not count either/);
  assert.match(later, /fixed panel\. The judging result is the mean of their scores, after a fixed correction for how strict each judge is\. If a report is missing, there is no result yet\. In this list, the judges are Claude Opus 5\.6, Gemini 4 Neon and GPT-6\.3 Astra\./);
  // A list without the runs of one judge does not make the panel smaller.
  const few = text(About.AboutView, { data: { ...v23.leaderboard, rows: [row("gpt-6.3-astra")] }, wrong: none });
  assert.match(few, /In this list, the judges are Claude Opus 5\.6 and Gemini 4 Neon\./);
  assert.doesNotMatch(few + later, /made up of/);
  // The reasons are those of the list on the home page.
  assert.match(few, /These scores are provisional\. For some models, the log does not show that they did all of the work\./);
  assert.doesNotMatch(few, /judging is not finished|valid result/);
  assert.match(later, /These scores are provisional\. For some models, the log .* Some scenes have no valid result from the judges yet\. Ranks can still change\./);
  // Pictures get the name of a model only where nothing says that another one helped.
  assert.match(later, /These pictures were coded by Qwen4/);
  assert.doesNotMatch(few, /pictures were coded by/);
  assert.doesNotMatch(later, singleOnly);

  const offline = text(About.AboutView, { data: null, wrong: none });
  assert.doesNotMatch(offline, panelOnly);
  assert.doesNotMatch(offline, singleOnly);
  for (const page of [now, later, offline]) {
    assert.match(page, /That is an opinion, not a measurement/);
    assert.match(page, /up to 10,000 points/);
    assert.match(page, /A published failure from before Season 1 does not change a score\. From the opening of Season 1 on, a first attempt that fails counts as 0 for its scene, with a few exceptions/);
    assert.match(page, /In the four scenes with a neon sign, the picture changes/);
    assert.match(page, /Then AI scores the film/);
    assert.doesNotMatch(page, /100% fair|undefined|NaN|each setup has its own row|Once Season 1/);
  }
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
