import test from "node:test";
import assert from "node:assert/strict";
import {
  formatDetailRealityFooling,
  friendlyModelName,
  localHardwareComparePerSceneUSD,
  resolveEngineFilter,
} from "../src/types.ts";

test("resolveEngineFilter aligns case-insensitively to exact available option", () => {
  const engines = ["SGLang", "vllm", "llama.cpp"];
  assert.equal(resolveEngineFilter("vLLM", engines), "vllm");
  assert.equal(resolveEngineFilter(" sglang ", engines), "SGLang");
  assert.equal(resolveEngineFilter("Ollama", engines), "");
  assert.equal(resolveEngineFilter("", engines), "");
});

test("friendlyModelName preserves recipe-declared effort and arch suffixes", () => {
  const codexBase = friendlyModelName("openai/gpt-5.1-codex", "max", "openai/gpt-5.1-codex");
  const codexMax = friendlyModelName("openai/gpt-5.1-codex-max", "max", "openai/gpt-5.1-codex-max");
  assert.equal(codexBase, "GPT-5.1 Codex (max)");
  assert.equal(codexMax, "GPT-5.1 Codex Max (max)");
  assert.notEqual(codexBase, codexMax);

  const qwenBase = friendlyModelName("Qwen/Qwen4-35B", undefined, "Qwen/Qwen4-35B");
  const qwenA3B = friendlyModelName("Qwen/Qwen4-35B-A3B", undefined, "Qwen/Qwen4-35B-A3B");
  assert.equal(qwenBase, "Qwen4 35B");
  assert.equal(qwenA3B, "Qwen4 35B A3B");
  assert.notEqual(qwenBase, qwenA3B);

  // Redundant trailing effort is still stripped when no recipe.model declares it
  assert.equal(friendlyModelName("openai/gpt-5.4-high", "high"), "GPT-5.4 (high)");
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
