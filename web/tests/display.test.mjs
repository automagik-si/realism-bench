import test from "node:test";
import assert from "node:assert/strict";
import {
  craftSourceLabel,
  formatBadgeLabel,
  formatDetailRealityFooling,
  formatUSD,
  friendlyModelName,
  localHardwareComparePerSceneUSD,
  resolveEffectiveVoteCutoff,
  resolveEngineFilter,
  rowChartLabel,
  shortModelLabel,
} from "../src/types.ts";

test("resolveEngineFilter aligns case-insensitively to exact available option", () => {
  const engines = ["SGLang", "vllm", "llama.cpp"];
  assert.equal(resolveEngineFilter("vLLM", engines), "vllm");
  assert.equal(resolveEngineFilter(" sglang ", engines), "SGLang");
  assert.equal(resolveEngineFilter("Ollama", engines), "");
  assert.equal(resolveEngineFilter("", engines), "");
});

test("friendlyModelName and shortModelLabel preserve recipe-declared effort and arch suffixes", () => {
  const codexBase = friendlyModelName("openai/gpt-5.1-codex", "max", "openai/gpt-5.1-codex");
  const codexMax = friendlyModelName("openai/gpt-5.1-codex-max", "max", "openai/gpt-5.1-codex-max");
  assert.equal(codexBase, "GPT-5.1 Codex (max)");
  assert.equal(codexMax, "GPT-5.1 Codex Max (max)");
  assert.notEqual(codexBase, codexMax);

  assert.equal(
    shortModelLabel("openai/gpt-5.1-codex-max", "max", "openai/gpt-5.1-codex-max"),
    "GPT-5.1 Codex Max (max)",
  );

  const qwenBase = friendlyModelName("Qwen/Qwen4-35B", undefined, "Qwen/Qwen4-35B");
  const qwenA3B = friendlyModelName("Qwen/Qwen4-35B-A3B", undefined, "Qwen/Qwen4-35B-A3B");
  assert.equal(qwenBase, "Qwen4 35B");
  assert.equal(qwenA3B, "Qwen4 35B A3B");
  assert.notEqual(qwenBase, qwenA3B);

  // Redundant trailing effort is still stripped when no recipe.model declares it
  assert.equal(friendlyModelName("openai/gpt-5.4-high", "high"), "GPT-5.4 (high)");
});

test("rowChartLabel never collides on compact recipe labels", () => {
  const baseRow = {
    model: "Qwen/Qwen4-35B",
    recipe: { id: "r1", engine: "Strata", model: "Qwen/Qwen4-35B" },
  };
  const a3bRow = {
    model: "Qwen/Qwen4-35B-A3B",
    recipe: { id: "r2", engine: "Strata", model: "Qwen/Qwen4-35B-A3B" },
  };
  const codexRow = {
    model: "openai/gpt-5.1-codex",
    effort: "max",
    recipe: { id: "r3", engine: "vLLM", model: "openai/gpt-5.1-codex" },
  };
  const codexMaxRow = {
    model: "openai/gpt-5.1-codex-max",
    effort: "max",
    recipe: { id: "r4", engine: "vLLM", model: "openai/gpt-5.1-codex-max" },
  };

  assert.equal(rowChartLabel(baseRow, true), "Qwen4 35B · Strata");
  assert.equal(rowChartLabel(a3bRow, true), "Qwen4 35B A3B · Strata");
  assert.notEqual(rowChartLabel(baseRow, true), rowChartLabel(a3bRow, true));

  assert.equal(rowChartLabel(codexRow, true), "GPT-5.1 Codex · vLLM");
  assert.equal(rowChartLabel(codexMaxRow, true), "GPT-5.1 Codex Max · vLLM");
  assert.notEqual(rowChartLabel(codexRow, true), rowChartLabel(codexMaxRow, true));
});

test("formatUSD preserves sub-millidollar precision and standard currency formatting", () => {
  assert.equal(formatUSD(undefined), "—");
  assert.equal(formatUSD(0), "—");
  assert.equal(formatUSD(0.0001), "$0.0001");
  assert.equal(formatUSD(0.000867), "$0.000867");
  assert.equal(formatUSD(0.002), "$0.002");
  assert.equal(formatUSD(0.002004), "$0.002004");
  assert.equal(formatUSD(0.135), "$0.135");
  assert.equal(formatUSD(0.14), "$0.14");
  assert.equal(formatUSD(1.59), "$1.59");
});

test("craftSourceLabel and formatBadgeLabel cover all RFC v2.2 labels", () => {
  assert.equal(craftSourceLabel("judge"), "judge prior");
  assert.equal(craftSourceLabel("blended"), "blended");
  assert.equal(craftSourceLabel("human_lower_bound"), "human lower bound");
  assert.equal(craftSourceLabel("pending"), "pending judge");
  assert.equal(craftSourceLabel("mixed"), "mixed");
  assert.equal(craftSourceLabel("missing"), "missing");
  assert.equal(formatBadgeLabel("overall"), "Overall");
  assert.equal(formatBadgeLabel("value_55"), "Value ≥55");
  assert.equal(formatBadgeLabel("lowest_spend_hybrid"), "Lowest Hybrid");
  assert.equal(formatBadgeLabel("fastest_suite"), "Fastest Suite");
  assert.equal(formatBadgeLabel("pareto_frontier"), "Pareto");
});

test("localHardwareComparePerSceneUSD charges verified batch W/5 (amortized_s) instead of mean scene wall", () => {
  // Shared batch device: 5 scenes running in parallel took 600s batch wall (120s amortized), 500s mean scene wall
  const sharedEst = localHardwareComparePerSceneUSD(true, 3.6, 0.003, 500, true, 600, 120);
  // Expected: 0.003 + (120 / 3600) * 3.6 = 0.003 + 0.12 = 0.123 (NOT 0.003 + 0.50 = 0.503!)
  assert.ok(Math.abs(sharedEst - 0.123) < 1e-9, `got ${sharedEst}, want 0.123`);

  // Shared batch device with suite_wall_s only (amortized_s omitted) falls back to suite_wall_s / 5
  const sharedFallback = localHardwareComparePerSceneUSD(true, 3.6, 0.003, 500, true, 600, undefined);
  assert.ok(Math.abs(sharedFallback - 0.123) < 1e-9, `got ${sharedFallback}, want 0.123`);

  // Unverified sequential local run charges avg_wall_s
  const seqEst = localHardwareComparePerSceneUSD(true, 3.6, 0.003, 500, false, 600, 120);
  assert.ok(Math.abs(seqEst - 0.503) < 1e-9, `got ${seqEst}, want 0.503`);

  // Cloud / remote run returns 0
  assert.equal(localHardwareComparePerSceneUSD(false, 3.6, 0.25, 500, true, 600, 120), 0);
});

test("resolveEffectiveVoteCutoff pins first published cutoff across filter toggles until cleared", () => {
  const t1 = "2026-12-14T12:00:00.123456789Z";
  const tProp = "2026-12-14T11:00:00Z";
  const tURL = "2026-12-14T10:00:00Z";
  assert.equal(resolveEffectiveVoteCutoff("", "", ""), "");
  assert.equal(resolveEffectiveVoteCutoff("", "", t1), t1);
  assert.equal(resolveEffectiveVoteCutoff(tProp, `?vote_cutoff=${tURL}`, t1), tProp);
  assert.equal(resolveEffectiveVoteCutoff("", `?vote_cutoff=${tURL}`, t1), tURL);
});

test("formatDetailRealityFooling omits numerator when fooled_count is absent (Suite 1.0) and shows ratio when present (Suite 2.0)", () => {
  const legacyScore = {
    fooling_rate: 100,
    fooling_ci_low: 21,
    fooling_ci_high: 100,
    reality_votes: 1,
  };
  assert.equal(formatDetailRealityFooling(legacyScore, "human_rating"), "100% fooled [21–100%] (1 checks)");
  assert.equal(formatDetailRealityFooling(legacyScore, "real_camera"), "100% [21–100%] (1 checks)");
  assert.ok(!formatDetailRealityFooling(legacyScore, "human_rating").includes("0/1"));
  assert.ok(!formatDetailRealityFooling(legacyScore, "real_camera").includes("0/1"));

  const v2Score = { ...legacyScore, fooled_count: 1, fooling_total: 1 };
  assert.equal(formatDetailRealityFooling(v2Score, "human_rating"), "1/1 fooled (100% [21–100%])");
  assert.equal(formatDetailRealityFooling(v2Score, "real_camera"), "1/1 · 100% [21–100%] (1 checks)");

  const v2ZeroFooled = {
    fooled_count: 0,
    fooling_total: 1,
    fooling_rate: 0,
    fooling_ci_low: 0,
    fooling_ci_high: 79,
    reality_votes: 1,
  };
  assert.equal(formatDetailRealityFooling(v2ZeroFooled, "human_rating"), "0/1 fooled (0% [0–79%])");
});
