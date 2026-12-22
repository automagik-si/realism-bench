import test from "node:test";
import assert from "node:assert/strict";
import { existsSync, readdirSync, readFileSync } from "node:fs";
import { DOT_RADIUS, overlaps, placeLabels } from "../src/chart.ts";
import { boardRequest, NO_FILTERS, pin } from "../src/board.ts";
import { orderRows } from "../src/order.ts";
import { EARNING, RULES } from "../src/rules.ts";
import { angleOf, frameAt, SCENES } from "../src/scenes.ts";
import { criterionName, criterionText, judgedByOthers, missingPicture, plainCost, plainTime, programText, rankText, reasonText, scoreParts, standingText, withoutReferences } from "../src/plain.ts";
import { costTooLow, energyTooLow, needsRuns, runCostTooLow, winnerTooLow } from "../src/power.ts";

test("the scenes on the site match the task files", () => {
  const tasks = new URL("../../tasks/", import.meta.url);
  const published = readdirSync(tasks)
    .map((dir) => new URL(`${dir}/task.json`, tasks))
    .filter((file) => existsSync(file))
    .map((file) => JSON.parse(readFileSync(file, "utf8")))
    .filter((t) => SCENES.some((s) => s.id === t.id));
  assert.equal(published.length, SCENES.length);
  for (const task of published) {
    const scene = SCENES.find((s) => s.id === task.id);
    assert.deepEqual(scene.stops, task.scene.checkpoints_s, task.id);
    assert.equal(scene.length, task.scene.duration_s, task.id);
  }
});

test("everything the judges are asked to score has a plain name", () => {
  const ids = SCENES.flatMap(({ id }) =>
    [...readFileSync(new URL(`../../tasks/${id}/rubric.md`, import.meta.url), "utf8").matchAll(/^\d+\. \*\*(\w+)\*\*/gm)].map((m) => m[1]),
  );
  assert.equal(ids.length, 20);
  for (const id of ids) assert.notEqual(criterionText(id), criterionName(id), id);
  assert.equal(criterionText("light_and_3d_depth"), "Light and 3D depth");
  assert.equal(criterionText("constructor"), "Constructor");
});

test("frameAt changes only the number of the frame", () => {
  assert.equal(frameAt("/media/a/cp_1.png/screenshots/cp_1.png", 2), "/media/a/cp_1.png/screenshots/cp_2.png");
  assert.equal(frameAt(undefined, 2), "");
  assert.equal(angleOf("/media/a/b/screenshots/cp_1.png", "left"), "/media/a/b/offrail/cp_1_left.png");
  assert.equal(angleOf("/elsewhere.png", "left"), "");
});

test("chart labels never cover each other or a dot, however crowded the chart is", () => {
  let seed = 7;
  const random = () => (seed = (seed * 16807) % 2147483647) / 2147483647;
  for (const width of [300, 620, 960]) {
    for (let round = 0; round < 60; round++) {
      const area = { x: 52, y: 14, w: width, h: 400 };
      const dots = Array.from({ length: 24 }, (_, i) => ({
        id: String(i),
        x: area.x + random() * width * (round % 2 ? 0.3 : 1),
        y: area.y + random() * area.h,
        labelWidth: 60 + random() * 140,
      }));
      const labels = placeLabels(dots, area);
      assert.ok(labels.length > 0);
      labels.forEach((a, i) => {
        assert.ok(a.x >= area.x && a.x + a.w <= area.x + area.w, "inside the chart");
        labels.slice(i + 1).forEach((b) => assert.ok(!overlaps(a, b), "labels overlap"));
        for (const d of dots) {
          const box = { x: d.x - DOT_RADIUS, y: d.y - DOT_RADIUS, w: 2 * DOT_RADIUS, h: 2 * DOT_RADIUS };
          assert.ok(!overlaps(a, box), "a label covers a dot");
        }
      });
    }
  }
});

test("a rank is shown only when the server gives one", () => {
  assert.equal(rankText({ rank: 0 }), "");
  assert.equal(rankText({ rank: 3, rank_best: 3, rank_worst: 3 }), "3");
  assert.equal(rankText({ rank: 2, rank_best: 2, rank_worst: 4 }), "=2");
});

test("the provisional notice follows the server", () => {
  const mixed = { provisional: true, judge_models: ["a", "b"], rows: [{ rank: 0 }] };
  assert.match(standingText(mixed).body, /not all scored by the same AI judge.*no rank numbers/);
  // From v2.3 on, several judges are a panel and no reason to doubt the comparison.
  assert.match(standingText({ ...mixed, judge_panel: "panel-1" }).body, /not finished/);
  // One failure that nobody has decided on is not unfinished judging.
  const open = (...reasons) => ({ provisional: true, judge_panel: "panel-1", rows: [{ rank: 1 }, { rank: 0, exclusion_reasons: reasons }] });
  assert.match(standingText(open("unclassified_failure")).body, /^Nobody has decided yet why some attempts failed\. Ranks can still change\.$/);
  assert.match(standingText(open("unclassified_failure", "incomplete_passes")).body, /^Nobody has decided/);
  assert.match(standingText(open("unclassified_failure", "incomplete_judging")).body, /judging is not finished/);
  assert.match(standingText({ ...open(), provisional_reason: "A configuration with an unclassified failure is not ranked until someone classifies it." }).body, /^Nobody has decided/);
  assert.equal(reasonText("unclassified_failure"), "nobody has decided yet why one of its attempts failed");
  assert.equal(standingText({ provisional: false, judge_models: ["a"], rows: [{ rank: 1 }] }), null);
});

test("the score order is the server's order, and missing values come last in the others", () => {
  const rows = [
    { system_key: "a", score: 5, rating: 0, avg_wall_s: 0 },
    { system_key: "b", score: 9, rating: 0, avg_wall_s: 50 },
    { system_key: "c", score: 7, rating: 0, avg_wall_s: 20 },
    { system_key: "d", score: 6, rating: 0 },
  ];
  const keys = (key) => orderRows(rows, key, false).map((r) => r.system_key).join("");
  assert.equal(keys("score"), "abcd");
  assert.equal(keys("speed"), "cbda");
});

test("the parts of a Suite 2.0 score add up to 10,000, in v2.2 and v2.3", () => {
  for (const version of ["v2.2", "v2.3"]) {
    assert.equal(scoreParts({}, version).reduce((sum, p) => sum + p.max, 0), 10000);
  }
});

test("a missing picture is called a failure only when the server says that the scene failed", () => {
  assert.equal(missingPicture(undefined), "Not finished");
  assert.equal(missingPicture({ completed: true, evaluated: true, passed: true }), "No picture");
  assert.equal(missingPicture({ completed: true, evaluated: false, passed: false }), "No picture");
  assert.equal(missingPicture({ completed: true, evaluated: true, passed: false }), "Failed the checks");
});

test("time, cost and program names in plain words", () => {
  assert.equal(plainTime(0), "Not measured");
  assert.equal(plainTime(5040), "1 h 24 min");
  assert.equal(plainCost(0), "Not measured");
  assert.equal(plainCost(0.001424), "$0.0014");
  assert.equal(plainCost(0.00744), "$0.0074");
  assert.equal(plainCost(0.0102), "$0.010");
  assert.equal(plainCost(0.0999), "$0.10");
  assert.equal(plainCost(0.135426), "$0.14");
  assert.equal(plainCost(1.586), "$1.59");
  assert.equal(programText("codex", "codex-cli 0.177.3"), "codex-cli 0.177.3");
  assert.equal(programText("alex", "0.5.0"), "alex 0.5.0");
});

test("file references are left out of a judge's text, other brackets stay", () => {
  assert.equal(withoutReferences("Good rain (src/rain.js, lines 4-9). It glows (a bit)."), "Good rain. It glows (a bit).");
});

test("the numbers on How it works are those of the scoring and the checks", () => {
  const go = (file) => readFileSync(new URL(`../../internal/${file}`, import.meta.url), "utf8");
  const scoring = go("server/scoring_v22.go");
  const policy = go("eval/policy.go");
  const constant = (name) => Number(scoring.match(new RegExp(`^\\s*${name}\\s*=\\s*([\\d.]+)`, "m"))[1]);
  const limit = (name) => policy.match(new RegExp(`^\\s*${name}:\\s*"?([\\d.]+)`, "m"))[1];
  assert.deepEqual(
    scoreParts({}, "v2.2").map((p) => p.max),
    ["Craft", "Gate", "Efficiency", "Speed", "Perf", "Turing"].map((n) => constant(`v22Max${n}`)),
  );
  assert.equal(scoreParts({}, "v2.2").reduce((n, p) => n + p.max, 0), 10000);
  assert.deepEqual([RULES.speedFullS, RULES.speedNoneS, RULES.costFullUSD, RULES.costNoneUSD], ["v22SpeedMinS", "v22SpeedMaxS", "v22CostMin", "v22CostMax"].map(constant));
  assert.deepEqual([RULES.frameRatePoints, RULES.realTimePoints, RULES.electricityUSDPerKWh], ["v22MaxPerfFPS", "v22MaxPerfRT", "referenceKWhRateUSD"].map(constant));
  assert.ok(scoring.includes(`clip01(b.Eval.AvgFPS/${RULES.fullFrameRate}.0)`));
  assert.ok(scoring.includes(`(${RULES.judgeWeight}.0*jVal + sumH) / (${RULES.judgeWeight}.0 + float64(n))`));
  assert.ok(scoring.includes("clip01(2.0*f/(m+8.0))"), "all points when half of the raters and four more take it for real");
  assert.equal(limit("PinnedThreeVersion"), RULES.three);
  assert.equal(RULES.pathTolerance, `${limit("RailPosTolM") * 1000} mm and ${limit("RailDirTolDeg")} degrees`);
  assert.deepEqual(
    [RULES.filmQuality, RULES.tilePx, RULES.realTimeFPS, RULES.realTimeSlowMs, RULES.stallMs, RULES.stalls],
    ["FFmpegCRF", "TileSizePx", "RealtimeMinAvgFPS", "RealtimeMaxP95Ms", "StallThresholdMs", "MaxWindowStalls"].map((n) => Number(limit(n))),
  );
  // The words quote the same numbers.
  assert.match(EARNING.efficiency.full, new RegExp(`\\$${RULES.costFullUSD} `));
  assert.match(EARNING.efficiency.between, / 160 points/);
  assert.match(EARNING.speed.full, new RegExp(`^${RULES.speedFullS / 60} minutes`));
  assert.match(EARNING.speed.none, new RegExp(`^${RULES.speedNoneS / 3600} hours`));
  assert.match(EARNING.speed.between, / 113 points/);
  assert.match(EARNING.perf.full, new RegExp(`${RULES.fullFrameRate} frames a second \\(${RULES.frameRatePoints} points\\).*\\(${RULES.realTimePoints} points\\)`));
});

test("a cost is marked too low only where the run's own data shows the wrong chip", () => {
  const card = { hardware_gpus: "1x NVIDIA RTX PRO 6000 Blackwell 96GB" };
  const run = (source, recipe = card, score = { cost_basis: "electricity" }) => ({ meta: { id: "a", energy: { source, energy_wh: 9 }, recipe }, score });
  assert.equal(runCostTooLow(run("hwmon")), true);
  assert.equal(runCostTooLow(run("rapl")), true);
  for (const source of ["power-cmd", "nvidia-smi", "manual", "", undefined]) assert.equal(runCostTooLow(run(source)), false, String(source));
  assert.equal(runCostTooLow(run("hwmon", null)), false, "nobody knows which card did the work");
  assert.equal(runCostTooLow(run("hwmon", { hardware_gpus: "AMD Radeon 890M" })), false, "hwmon can read this one");
  assert.equal(runCostTooLow(run("hwmon", card, { cost_basis: "billed" })), false, "an API price does not rest on the reading");
  // v2.3 withdraws the reading itself; a reading it accepts is still checked.
  assert.equal(runCostTooLow(run("hwmon", card, { cost_basis: "electricity", energy_status: "not_measured" })), false);
  assert.equal(runCostTooLow(run("hwmon", card, { cost_basis: "electricity", energy_status: "measured" })), true);

  const wrong = new Set(["a"]);
  const scenes = (...list) => ({ scene_scores: list.map(([run_id, cost_basis, energy_wh]) => ({ run_id, cost_basis, energy_wh })) });
  assert.equal(costTooLow(scenes(["b", "electricity"], ["a", "electricity"]), wrong), true);
  assert.equal(costTooLow(scenes(["b", "electricity"], ["a", "missing", 9]), wrong), false, "the scene with the wrong reading has no cost");
  assert.equal(energyTooLow(scenes(["b", "electricity"], ["a", "missing", 9]), wrong), true);
  assert.equal(energyTooLow(scenes(["a", "missing"]), wrong), false, "a withdrawn reading is not shown");
  assert.equal(winnerTooLow({ cost_basis: "hybrid", selected_run_ids: ["a"] }, wrong), true);
  assert.equal(winnerTooLow({ cost_basis: "electricity", selected_run_ids: ["b"] }, wrong), false);
});

test("the site says that judges scored only other companies' models only when the list shows it", () => {
  const row = (provider, ...judge_models) => ({ provider, judge_models });
  assert.equal(judgedByOthers([row("Alibaba", "claude-sonnet-5-5", "gemini-4-neon-medium"), row("OpenAI", "gemini-4-neon-medium"), { is_reality: true }]), true);
  assert.equal(judgedByOthers([row("Google", "gpt-6.3-astra"), row("OpenAI", "openai/gpt-6.3-astra")]), false, "the same company");
  assert.equal(judgedByOthers([row("Google", "some-new-judge")]), false, "a judge nobody knows here");
  assert.equal(judgedByOthers([row("", "gpt-6.3-astra")]), false, "a model without a company");
  assert.equal(judgedByOthers([row("Google")]), false, "not judged");
  assert.equal(judgedByOthers([]), false);
});

test("the large list of runs is asked for only when a v2.2 list has costs that rest on power", () => {
  const list = (scoring_version, cost_basis, categories) => ({ scoring_version, rows: [{ is_local: true, scene_scores: [{ run_id: "a", cost_basis }] }], categories });
  assert.equal(needsRuns(list("v2.2", "electricity")), true);
  assert.equal(needsRuns(list("v2.3", "electricity")), false, "the server has withdrawn the wrong readings");
  assert.equal(needsRuns(list("v2.2", "billed")), false);
  assert.equal(needsRuns(list("v2.2", "missing", [{ winners: [{ cost_basis: "electricity" }] }])), true, "a winner that the list leaves out");
  assert.equal(needsRuns({ scoring_version: "v2.2", rows: [{ scene_scores: [{ run_id: "a", cost_basis: "billed", energy_wh: 9 }] }] }), true, "a reading beside an API bill can be wrong too");
  assert.equal(needsRuns(null), false);
});

test("an address with vote_cutoff keeps its votes only for as long as it is open", () => {
  const cutoffOf = (request) => new URL(request.url, "http://x").searchParams.get("vote_cutoff");
  const old = "2026-12-10T00:00:00Z";
  assert.equal(cutoffOf(boardRequest(NO_FILTERS, old)), old);
  pin(old, { vote_cutoff_at: old });
  assert.equal(cutoffOf(boardRequest(NO_FILTERS, "")), null, "back at the start page, the results are the current ones");
  pin("", { vote_cutoff_at: "2026-12-22T10:00:00Z" });
  assert.equal(cutoffOf(boardRequest({ ...NO_FILTERS, batch: true }, "")), "2026-12-22T10:00:00Z", "a filter does not change the votes");
  assert.notEqual(boardRequest(NO_FILTERS, "").key, boardRequest(NO_FILTERS, old).key);
});
