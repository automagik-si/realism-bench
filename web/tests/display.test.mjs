import test from "node:test";
import assert from "node:assert/strict";
import {
  craftSourceLabel,
  formatBadgeLabel,
  formatUSD,
  friendlyModelName,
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
