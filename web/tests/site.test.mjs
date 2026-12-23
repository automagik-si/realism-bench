import test from "node:test";
import assert from "node:assert/strict";
import { existsSync, readdirSync, readFileSync } from "node:fs";
import { DOT_RADIUS, overlaps, placeLabels } from "../src/chart.ts";
import { boardRequest, NO_FILTERS, pin } from "../src/board.ts";
import { orderRows } from "../src/order.ts";
import { EARNING, RULES } from "../src/rules.ts";
import { CHECKS, angleOf, frameAt, SCENES } from "../src/scenes.ts";
import { criterionName, criterionText, exclusions, missingPicture, plainCost, plainTime, programText, rankText, reasonText, scoreParts, standingText, withoutReferences } from "../src/plain.ts";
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
  // The check that switches off a letter needs a sign. "How it works" says how many scenes have one.
  const signs = published.filter((t) => t.scene.counterfactual).length;
  const only = CHECKS.find(([key]) => key === "counterfactual_ok")[2];
  assert.equal(signs, 4);
  assert.match(only, /^In the four scenes with a neon sign/);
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

test("How it works speaks of corrections for the judges, and the season has them", () => {
  const season = JSON.parse(readFileSync(new URL("../../internal/seasons/season.json", import.meta.url), "utf8"));
  assert.ok(season.panel.seats.every((s) => s.correction !== 0));
});

test("a rank is shown only when the server gives one", () => {
  assert.equal(rankText({ rank: 0 }), "");
  assert.equal(rankText({ rank: 3, rank_best: 3, rank_worst: 3 }), "3");
  assert.equal(rankText({ rank: 2, rank_best: 2, rank_worst: 4 }), "=2");
});

test("the provisional notice gives the reasons that the list shows, and no others", () => {
  const row = (rank, reasons, more) => ({ rank, exclusion_reasons: reasons, scenes_passed: 5, scenes_total: 5, judge_models: ["a"], ...more });
  const body = (rows, more) => standingText({ provisional: true, judge_panel: "panel-1", rows, ...more }).body;
  const one = (...reasons) => body([row(1), row(0, reasons)]);
  const only = (text) => `${text} Ranks can still change.`;

  // Each reason that the server can give, alone.
  for (const [code, text] of Object.entries({
    unclassified_failure: "Nobody has decided yet why some attempts failed.",
    mixed_models: "For some models, the log does not show that they did all of the work.",
    incomplete_judging: "Some scenes have no valid result from the judges yet.",
    incomplete_wall: "The build time of some scenes is missing.",
    incomplete_cost: "The cost of some scenes is missing, or its source is not known.",
    unverified_cost_provenance: "The cost of some scenes is missing, or its source is not known.",
    missing_started_at: "The start time of some attempts is missing.",
  })) assert.equal(one(code), only(text), code);
  assert.equal(one("unclassified_failure", "incomplete_cost"), only("Nobody has decided yet why some attempts failed. The cost of some scenes is missing, or its source is not known."));
  assert.equal(body([row(1), row(0, [], { cost_basis: "provisional_proxy" })]), only("The cost of some scenes is missing, or its source is not known."), "this one comes without a reason");

  // A reason that is not known here, or that belongs to a setup outside the list.
  assert.equal(one("some_new_reason"), "Ranks can still change.");
  assert.equal(body([row(1)], { provisional_reason: "Some configurations have pending evaluation, partial judging, or incomplete telemetry." }), "Ranks can still change.");
  assert.equal(body([row(1)], { provisional_reason: "A configuration with an unclassified failure is not ranked until someone classifies it." }), only("Nobody has decided yet why some attempts failed."));
  assert.equal(body([{ ...row(0, ["incomplete_wall"]), is_reality: true }, row(0, ["mixed_models"])]), "For some models, the log does not show that they did all of the work. There are no rank numbers yet.");

  // The server calls a scene that did not pass also unjudged, without a time and without a cost.
  const failed = ["incomplete_passes", "incomplete_judging", "incomplete_wall", "incomplete_cost"];
  assert.equal(body([row(1), row(0, failed, { scenes_passed: 4 })]), only("Some models did not pass every scene."));
  assert.equal(body([row(1), row(0, ["pending_eval", ...failed], { scenes_passed: 4 })]), only("Some scenes have not been checked yet. Some models did not pass every scene."));
  // In a list of one scene it calls every row incomplete.
  const single = row(0, ["incomplete_passes", "incomplete_cost"], { scenes_passed: 1, scenes_total: 1 });
  assert.equal(body([single]), "A rank needs all five scenes, and this list does not have them all. The cost of some scenes is missing, or its source is not known. There are no rank numbers yet.");
  assert.deepEqual(exclusions(single).map(reasonText), ["a rank needs all five scenes", "cost is missing for some scenes"]);
  assert.equal(reasonText("unclassified_failure"), "nobody has decided yet why one of its attempts failed");

  // In v2.2 the judges can differ. The server also counts those of setups that the list leaves out.
  const v22 = { judge_panel: undefined, judge_models: ["a", "b"] };
  assert.equal(body([row(0), row(0, [], { judge_models: ["b"] })], v22), "Not every scene was scored by the same AI judge, so a small gap between two scores may mean nothing. There are no rank numbers yet.");
  assert.equal(body([row(0), row(0)], v22), "There are no rank numbers yet.");
  // From v2.3 on, several judges are a panel and no reason to doubt the comparison.
  assert.equal(body([row(0), row(0, [], { judge_models: ["b"] })]), "There are no rank numbers yet.");
  assert.equal(standingText({ provisional: false, judge_models: ["a"], rows: [{ rank: 1 }] }), null);
});

test("every reason for no rank that the server can give is put in plain words", () => {
  const server = readFileSync(new URL("../../internal/server/server.go", import.meta.url), "utf8");
  const codes = [...server.matchAll(/(?:reasons|exclusionReasons) = append\((?:reasons|exclusionReasons), "(\w+)"\)/g)].map((m) => m[1]);
  assert.ok(new Set(codes).size >= 11);
  for (const code of [...codes, "mixed_models"]) assert.notEqual(reasonText(code), code.replace(/_/g, " "), code);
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
  assert.equal(withoutReferences("Rings in src/a/rain.js:27-51 look chalky."), "Rings look chalky.");
  assert.equal(withoutReferences("Broken in rain.js:3-5,9 and src/b.glsl, too."), "Broken, too.");
  // What follows a colon is the start of a sentence, and a name that does something is its subject.
  for (const kept of ["No light: in src/rain.js:2, r is 1.", "Bug: rain.js:4 divides by zero.", "Blooms in Three.js. Nice.", "It fades. In src/rain.js:2 it stops."]) assert.equal(withoutReferences(kept), kept);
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
