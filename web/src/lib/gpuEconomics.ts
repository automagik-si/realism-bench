// Pure Fable-audited (claude-fable-5-2) GPU Rent-vs-Buy & Payback Economics Engine (v1.1).
// All monthly figures compare Cloud API, Cloud GPU Rental, and Local Hardware Buy on identical
// duty cycles (on-demand <-> sleep, 24/7 <-> always-on) and workload-attributed $/1M output tokens.

export interface GPUEconomicsDefaults {
  kwh_rate_usd: number;
  power_overhead: number;
  horizon_months: number;
  residual_pct: number;
  rent_idle_factor: number;
  rent_storage_usd_month: number;
  local_cache_miss_rate: number;
  min_stream_tps: number;
}

export interface GPUSpec {
  name: string;
  arch?: string;
  vram_gib_total: number;
  tdp_watts_total?: number;
  config_price_usd: number;
  host_rig_price_usd: number;
  rent_usd_per_hr: number;
  rent_floor_usd_per_hr?: number;
  rent_kind?: string;
  rent_sku_match?: string;
  price_as_of?: string;
  price_source?: string;
}

export interface GPUBenchReceipt {
  name: string;
  version?: string;
  scene?: string;
  passed?: boolean;
  score?: number | null;
  reference_score?: number | null;
  avg_fps?: number;
  wall_s: number;
  concurrency?: number;
  tokens?: {
    prefill?: number;
    cache_read?: number;
    output?: number;
  };
  energy_wh?: number;
  energy_scope?: "wall" | "gpu";
  live_suite_runs?: string[];
}

export interface GPUEconomicsEntry {
  recipe_id: string;
  gpu: string;
  engine?: string;
  engine_version?: string;
  weights_quant?: string;
  kv_quant?: string;
  fit: {
    context_tokens_per_slot: number;
    parallel_slots: number;
    vision: boolean;
  };
  measured: {
    prefill_tps: number;
    decode_tps: Record<string, number>;
    per_stream_decode_tps?: Record<string, number>;
    measured_at_context_tokens?: number;
    power_scope?: "wall" | "gpu";
    wall_watts: {
      idle: number;
      solo: number;
      saturated: number;
    };
  };
  bench?: GPUBenchReceipt | null;
}

export interface GPUEconomicsCatalog {
  schema_version: string;
  updated_at?: string;
  model?: string;
  catalog_url?: string;
  methodology_note?: string;
  defaults: GPUEconomicsDefaults;
  gpus: Record<string, GPUSpec>;
  entries: GPUEconomicsEntry[];
}

export interface WorthitWorkloadInput {
  period_days: number;
  spend_usd: number;
  /** True when spend_usd is already monthly (e.g. RFC 0008 subscription_usd or manual monthly edit). */
  spend_is_monthly?: boolean;
  spend_basis: "billed" | "list_equivalent";
  /** Optional RFC 0008 worthit workload export metadata (preserved for honest display). */
  subscription_usd?: number | null;
  list_equivalent_usd?: number | null;
  has_unpriced?: boolean;
  proof?: "measured" | "floor";
  days_with_logs?: number;
  machines?: { read: number; missing: number; left_out: number };
  tokens: {
    input_uncached: number;
    cache_read: number;
    cache_write: number;
    output_total: number;
    output_reasoning: number | null;
  };
  workload: {
    active_hours: number;
    p95_concurrency: number;
    p95_context_tokens: number;
    max_context_tokens: number;
    needs_vision: boolean;
  };
}

export interface CalculatorOptions {
  replaceable_share: number; // 0..1 (s)
  always_on: boolean; // false = on-demand rent <-> sleep local; true = 24/7 rent <-> always-on local
  need_host_rig: boolean; // include host_rig_price_usd in CAPEX
  kwh_rate_usd?: number;
  local_cache_miss_rate?: number;
  min_stream_tps?: number;
}

export type VerdictKind = "keep_api" | "rent" | "buy";

export interface EvaluatedGPUEntry {
  entry: GPUEconomicsEntry;
  gpu: GPUSpec;
  fits: boolean;
  fit_failures: string[];
  rigs_needed: number;
  max_c_at_sla: number;
  solo_decode_tps: number;
  saturated_decode_tps: number;
  saturated_concurrency: number;
  busy_hours_month: number;
  worst_case_wait_s: number;
  // Monthly USD (like-for-like duty cycle)
  monthly_rent_usd: number;
  monthly_buy_usd: number;
  monthly_power_usd: number;
  monthly_kwh: number;
  capex_usd: number;
  cash_payback_months: number | null; // null if never pays back (power >= savings)
  week_trial_rent_usd: number;
  // Workload-attributed $/1M output tokens & Wh/1M output tokens
  rent_usd_per_1m_out: number;
  buy_usd_per_1m_out: number;
  wh_per_1m_out: number;
  // Decode-only ceilings (transparent reference in details, never headline)
  ceiling_rent_usd_per_1m_solo: number;
  ceiling_rent_usd_per_1m_sat: number;
  ceiling_wh_per_1m_sat: number;
  // Bench run cost (if measured)
  bench_rent_usd: number | null;
  verdict: VerdictKind;
  verdict_if_toggled_duty: VerdictKind;
  duty_sensitive: boolean;
}

export interface EconomicsSummary {
  monthly_api_usd: number;
  monthly_list_equivalent_usd: number | null;
  replaceable_api_usd: number;
  api_usd_per_1m_out: number;
  monthly_output_tokens: number;
  monthly_prefill_tokens: number;
  monthly_active_hours: number;
  spend_basis: "billed" | "list_equivalent";
  verdict: VerdictKind;
  verdict_if_toggled_duty: VerdictKind;
  best_overall: EvaluatedGPUEntry | null;
  best_rent: EvaluatedGPUEntry | null;
  best_buy: EvaluatedGPUEntry | null;
  duty_sensitive: boolean;
  rows: EvaluatedGPUEntry[];
}

export const DEFAULT_ECONOMICS: GPUEconomicsDefaults = {
  kwh_rate_usd: 0.15,
  power_overhead: 1.1,
  horizon_months: 24,
  residual_pct: 0.3,
  rent_idle_factor: 1.3,
  rent_storage_usd_month: 5,
  local_cache_miss_rate: 0.05,
  min_stream_tps: 30,
};

// Host PC overhead added when measured power_scope === "gpu" (nvidia-smi only, excluding CPU/RAM/board)
const HOST_IDLE_WATTS_WHEN_GPU_ONLY = 65;
const HOST_LOAD_WATTS_WHEN_GPU_ONLY = 85;
// Minimum monthly savings required before recommending self-hosting/renting over cloud API (ops friction floor)
const MIN_MONTHLY_SAVINGS_USD = 15;

export const WORKLOAD_PRESETS: Record<string, { label: string; desc: string; input: WorthitWorkloadInput }> = {
  solo: {
    label: "Solo Dev ($120/mo)",
    desc: "1 coding agent, ~100h/mo active",
    input: {
      period_days: 30,
      spend_usd: 120,
      spend_basis: "billed",
      tokens: {
        input_uncached: 9_000_000,
        cache_read: 160_000_000,
        cache_write: 10_000_000,
        output_total: 4_500_000,
        output_reasoning: 1_500_000,
      },
      workload: {
        active_hours: 100,
        p95_concurrency: 1,
        p95_context_tokens: 48_000,
        max_context_tokens: 96_000,
        needs_vision: false,
      },
    },
  },
  power: {
    label: "Heavy Agent User ($300/mo)",
    desc: "2–4 parallel agents, ~160h/mo active",
    input: {
      period_days: 30,
      spend_usd: 300,
      spend_basis: "billed",
      tokens: {
        input_uncached: 22_000_000,
        cache_read: 420_000_000,
        cache_write: 26_000_000,
        output_total: 11_500_000,
        output_reasoning: 3_800_000,
      },
      workload: {
        active_hours: 160,
        p95_concurrency: 4,
        p95_context_tokens: 64_000,
        max_context_tokens: 110_000,
        needs_vision: false,
      },
    },
  },
  team: {
    label: "Small Team / Swarm ($1,400/mo)",
    desc: "8–16 parallel agents, ~320h/mo active",
    input: {
      period_days: 30,
      spend_usd: 1400,
      spend_basis: "billed",
      tokens: {
        input_uncached: 110_000_000,
        cache_read: 2_100_000_000,
        cache_write: 125_000_000,
        output_total: 52_000_000,
        output_reasoning: 16_000_000,
      },
      workload: {
        active_hours: 320,
        p95_concurrency: 12,
        p95_context_tokens: 64_000,
        max_context_tokens: 120_000,
        needs_vision: false,
      },
    },
  },
};

function num(v: unknown, fallback = 0): number {
  const n = typeof v === "number" ? v : Number(v);
  return Number.isFinite(n) ? n : fallback;
}

function optNum(v: unknown): number | null {
  if (v === null || v === undefined || v === "") return null;
  const n = typeof v === "number" ? v : Number(v);
  return Number.isFinite(n) ? n : null;
}

/**
 * Parses a pasted JSON payload emitted by `npx worthit workload` (RFC 0008 v1.1, with
 * backward-compatible fallbacks for draft spend_usd / p95_concurrency shapes).
 * Never mutates or uploads anything; runs 100% locally in the browser.
 */
export function parseWorthitExport(
  raw: string
): { ok: true; data: WorthitWorkloadInput; warnings: string[] } | { ok: false; error: string } {
  const trimmed = raw.trim();
  if (!trimmed) return { ok: false, error: "Paste JSON output from `npx worthit workload`." };
  let parsed: Record<string, unknown>;
  try {
    parsed = JSON.parse(trimmed);
  } catch {
    return { ok: false, error: "Invalid JSON. Copy the full JSON object from `npx worthit workload`." };
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    return { ok: false, error: "Expected a JSON object." };
  }

  const tokens = (parsed.tokens || {}) as Record<string, unknown>;
  const workload = (parsed.workload || {}) as Record<string, unknown>;
  const warnings: string[] = [];

  const periodDays = Math.max(1, num(parsed.period_days, 30));

  // RFC 0008 fields: subscription_usd (always monthly, nullable), list_equivalent_usd (window subtotal),
  // has_unpriced, proof ("floor" | "measured"), days_with_logs, machines.
  const hasRFC0008Spend = "subscription_usd" in parsed || "list_equivalent_usd" in parsed;
  const subUSD = optNum(parsed.subscription_usd);
  const listEqUSD = optNum(parsed.list_equivalent_usd);

  let spendUSD = 0;
  let spendIsMonthly = false;
  let spendBasis: "billed" | "list_equivalent" = "billed";

  if (hasRFC0008Spend) {
    if (subUSD !== null && subUSD > 0) {
      spendUSD = subUSD;
      spendIsMonthly = true;
      spendBasis = "billed";
    } else if (listEqUSD !== null && listEqUSD > 0) {
      spendUSD = listEqUSD;
      spendIsMonthly = false;
      spendBasis = "list_equivalent";
      if (subUSD === null) {
        warnings.push("Declared monthly subscription price was unknown (null); using API list-equivalent — adjust to your real monthly bill.");
      }
    } else if (subUSD === 0) {
      spendUSD = 0;
      spendIsMonthly = true;
      spendBasis = "billed";
    }
  } else {
    spendUSD = Math.max(0, num(parsed.spend_usd ?? parsed.monthly_spend_usd, 0));
    spendIsMonthly = parsed.monthly_spend_usd !== undefined;
    const basisRaw = String(parsed.spend_basis || "billed").toLowerCase();
    spendBasis =
      basisRaw === "list_equivalent" || basisRaw === "subscription" || basisRaw === "estimated"
        ? "list_equivalent"
        : "billed";
  }

  const inputUncached = Math.max(0, num(tokens.input_uncached ?? tokens.input, 0));
  const cacheRead = Math.max(0, num(tokens.cache_read ?? tokens.cached_input, 0));
  const cacheWrite = Math.max(0, num(tokens.cache_write, 0));
  const outputTotal = Math.max(0, num(tokens.output_total ?? tokens.output, 0));
  const reasoningOpt = optNum(tokens.output_reasoning ?? tokens.reasoning);
  const outputReasoning = reasoningOpt === null ? null : Math.max(0, Math.min(reasoningOpt, outputTotal));

  if (outputTotal <= 0 && spendUSD <= 0 && (listEqUSD ?? 0) <= 0) {
    return { ok: false, error: "JSON must include positive `tokens.output_total`, `subscription_usd`, or `list_equivalent_usd`." };
  }

  const activeHours = Math.max(1, num(workload.active_hours ?? workload.active_hours_per_month, Math.min(200, periodDays * 4)));
  const rawSessions = optNum(workload.p95_sessions_per_hour ?? workload.p95_concurrency ?? workload.peak_concurrency);
  const p95Conc = rawSessions === null ? 1 : Math.max(1, Math.round(rawSessions));
  if (rawSessions === null && "p95_sessions_per_hour" in workload) {
    warnings.push("No hourly session peak recorded (null); defaulted parallel sessions to 1.");
  }

  const rawP95Ctx = optNum(workload.p95_context_tokens);
  const rawMaxCtx = optNum(workload.max_context_tokens);
  if (rawP95Ctx === null && rawMaxCtx === null && ("p95_context_tokens" in workload || "max_context_tokens" in workload)) {
    warnings.push("Context histogram was empty (null); defaulted context window to 32K.");
  }
  const p95Ctx = Math.max(1024, Math.round(rawP95Ctx ?? rawMaxCtx ?? 32768));
  const maxCtx = Math.max(p95Ctx, Math.round(rawMaxCtx ?? rawP95Ctx ?? 32768));
  const needsVision = Boolean(workload.needs_vision);

  const proofRaw = typeof parsed.proof === "string" ? parsed.proof.toLowerCase() : undefined;
  const proof: "measured" | "floor" | undefined =
    proofRaw === "measured" || proofRaw === "floor" ? proofRaw : undefined;
  const daysWithLogs = optNum(parsed.days_with_logs) ?? undefined;
  const hasUnpriced = Boolean(parsed.has_unpriced);
  const rawMachines = parsed.machines as Record<string, unknown> | undefined;
  const machines =
    rawMachines && typeof rawMachines === "object"
      ? {
          read: Math.max(0, Math.round(num(rawMachines.read, 0))),
          missing: Math.max(0, Math.round(num(rawMachines.missing, 0))),
          left_out: Math.max(0, Math.round(num(rawMachines.left_out, 0))),
        }
      : undefined;

  return {
    ok: true,
    warnings,
    data: {
      period_days: periodDays,
      spend_usd: spendUSD,
      spend_is_monthly: spendIsMonthly,
      spend_basis: spendBasis,
      subscription_usd: hasRFC0008Spend ? subUSD : undefined,
      list_equivalent_usd: hasRFC0008Spend ? listEqUSD : undefined,
      has_unpriced: hasUnpriced,
      proof,
      days_with_logs: daysWithLogs,
      machines,
      tokens: {
        input_uncached: inputUncached,
        cache_read: cacheRead,
        cache_write: cacheWrite,
        output_total: outputTotal,
        output_reasoning: outputReasoning,
      },
      workload: {
        active_hours: activeHours,
        p95_concurrency: p95Conc,
        p95_context_tokens: p95Ctx,
        max_context_tokens: maxCtx,
        needs_vision: needsVision,
      },
    },
  };
}

function sortedDecodePoints(map: Record<string, number>): Array<{ c: number; tps: number }> {
  return Object.entries(map || {})
    .map(([k, v]) => ({ c: Number(k), tps: Number(v) }))
    .filter((p) => Number.isFinite(p.c) && p.c >= 1 && Number.isFinite(p.tps) && p.tps > 0)
    .sort((a, b) => a.c - b.c);
}

function interpolateTps(points: Array<{ c: number; tps: number }>, targetC: number): number {
  if (points.length === 0) return 0;
  if (targetC <= points[0].c) return points[0].tps;
  const last = points[points.length - 1];
  if (targetC >= last.c) return last.tps;
  for (let i = 0; i < points.length - 1; i++) {
    const a = points[i];
    const b = points[i + 1];
    if (targetC >= a.c && targetC <= b.c) {
      const t = (targetC - a.c) / (b.c - a.c);
      return a.tps + t * (b.tps - a.tps);
    }
  }
  return last.tps;
}

function perStreamTpsAt(entry: GPUEconomicsEntry, c: number): number {
  const direct = sortedDecodePoints(entry.measured.per_stream_decode_tps || {});
  if (direct.length > 0) {
    return interpolateTps(direct, c);
  }
  const agg = sortedDecodePoints(entry.measured.decode_tps || {});
  if (agg.length === 0) return 0;
  return interpolateTps(agg, c) / Math.max(1, c);
}

function computeForDuty(
  entry: GPUEconomicsEntry,
  gpu: GPUSpec,
  defs: GPUEconomicsDefaults,
  opts: CalculatorOptions,
  rigsNeeded: number,
  busyHoursMonth: number,
  activeHoursMonth: number,
  replaceableAPI: number,
  fits: boolean,
  alwaysOn: boolean
): {
  rentUSD: number;
  buyUSD: number;
  powerUSD: number;
  kwh: number;
  capexUSD: number;
  paybackMonths: number | null;
  weekTrialUSD: number;
  verdict: VerdictKind;
} {
  const kwhRate = opts.kwh_rate_usd ?? defs.kwh_rate_usd;
  const rentH = alwaysOn
    ? 730
    : Math.min(730, Math.max(defs.rent_idle_factor * activeHoursMonth, busyHoursMonth / rigsNeeded));
  const rentUSD = rigsNeeded * (rentH * gpu.rent_usd_per_hr + defs.rent_storage_usd_month);
  const weekTrialUSD = rigsNeeded * ((rentH / 4.35) * gpu.rent_usd_per_hr + defs.rent_storage_usd_month / 4.35);

  const isGPUOnly = entry.measured.power_scope === "gpu";
  const wIdle = entry.measured.wall_watts.idle + (isGPUOnly ? HOST_IDLE_WATTS_WHEN_GPU_ONLY : 0);
  const wSat = entry.measured.wall_watts.saturated + (isGPUOnly ? HOST_LOAD_WATTS_WHEN_GPU_ONLY : 0);

  const onH = alwaysOn ? 730 : Math.max(activeHoursMonth, busyHoursMonth / rigsNeeded);
  const idleH = Math.max(0, rigsNeeded * onH - busyHoursMonth);
  const kwh = ((busyHoursMonth * wSat + idleH * wIdle) / 1000) * defs.power_overhead;
  const powerUSD = kwh * kwhRate;

  const capexUSD = rigsNeeded * (gpu.config_price_usd + (opts.need_host_rig ? gpu.host_rig_price_usd : 0));
  const buyUSD = (capexUSD * (1 - defs.residual_pct)) / defs.horizon_months + powerUSD;

  const monthlyNetSavings = replaceableAPI - powerUSD;
  const paybackMonths = monthlyNetSavings > 0 ? capexUSD / monthlyNetSavings : null;

  let verdict: VerdictKind = "keep_api";
  if (!fits || replaceableAPI <= 0) {
    verdict = "keep_api";
  } else if (
    buyUSD <= 0.8 * replaceableAPI &&
    replaceableAPI - buyUSD >= MIN_MONTHLY_SAVINGS_USD &&
    paybackMonths !== null &&
    paybackMonths <= 12 &&
    buyUSD <= 0.8 * rentUSD &&
    rigsNeeded <= 2
  ) {
    verdict = "buy";
  } else if (
    rentUSD <= 0.8 * replaceableAPI &&
    replaceableAPI - rentUSD >= MIN_MONTHLY_SAVINGS_USD
  ) {
    verdict = "rent";
  }

  return { rentUSD, buyUSD, powerUSD, kwh, capexUSD, paybackMonths, weekTrialUSD, verdict };
}

function pickSummaryVerdict(
  bestBuy: { buyUSD: number; paybackMonths: number | null; rigsNeeded: number } | null,
  bestRent: { rentUSD: number } | null,
  replaceableAPI: number
): VerdictKind {
  if (replaceableAPI <= 0) return "keep_api";
  const cheapestRent = bestRent ? bestRent.rentUSD : Infinity;
  if (
    bestBuy &&
    bestBuy.buyUSD <= 0.8 * replaceableAPI &&
    replaceableAPI - bestBuy.buyUSD >= MIN_MONTHLY_SAVINGS_USD &&
    bestBuy.paybackMonths !== null &&
    bestBuy.paybackMonths <= 12 &&
    bestBuy.buyUSD <= 0.8 * cheapestRent &&
    bestBuy.rigsNeeded <= 2
  ) {
    return "buy";
  }
  if (
    bestRent &&
    bestRent.rentUSD <= 0.8 * replaceableAPI &&
    replaceableAPI - bestRent.rentUSD >= MIN_MONTHLY_SAVINGS_USD
  ) {
    return "rent";
  }
  return "keep_api";
}

export function evaluateGPUEconomics(
  catalog: GPUEconomicsCatalog,
  workload: WorthitWorkloadInput,
  opts: CalculatorOptions
): EconomicsSummary {
  const defs: GPUEconomicsDefaults = { ...DEFAULT_ECONOMICS, ...(catalog.defaults || {}) };
  const missRate = opts.local_cache_miss_rate ?? defs.local_cache_miss_rate;
  const minStreamTps = opts.min_stream_tps ?? defs.min_stream_tps;
  const share = Math.max(0, Math.min(1, opts.replaceable_share));

  const scale = 30.42 / Math.max(1, workload.period_days);
  const outTok = Math.max(0, workload.tokens.output_total * scale);
  const prefillTok = Math.max(
    0,
    (workload.tokens.input_uncached + workload.tokens.cache_write + missRate * workload.tokens.cache_read) * scale
  );
  const activeH = Math.max(1, workload.workload.active_hours * scale);
  const monthlyAPI = workload.spend_is_monthly
    ? Math.max(0, workload.spend_usd)
    : Math.max(0, workload.spend_usd * scale);
  const monthlyListEq =
    workload.list_equivalent_usd !== null && workload.list_equivalent_usd !== undefined
      ? Math.max(0, workload.list_equivalent_usd * scale)
      : null;
  const replaceableAPI = share * monthlyAPI;
  const outMillions = outTok / 1e6;

  const rows: EvaluatedGPUEntry[] = [];
  const altFitting: Array<{ rentUSD: number; buyUSD: number; paybackMonths: number | null; rigsNeeded: number }> = [];

  for (const entry of catalog.entries || []) {
    const gpu = catalog.gpus?.[entry.gpu];
    if (!gpu) continue;

    const decPts = sortedDecodePoints(entry.measured.decode_tps || {});
    const soloTps = decPts.length > 0 ? decPts[0].tps : 0;
    const satPt = decPts.length > 0 ? decPts[decPts.length - 1] : { c: 1, tps: 0 };
    const prefillTps = Math.max(1, entry.measured.prefill_tps || 1);

    const fitFailures: string[] = [];
    if (workload.workload.max_context_tokens > entry.fit.context_tokens_per_slot) {
      fitFailures.push(
        `Context ${Math.round(workload.workload.max_context_tokens / 1024)}K exceeds ${Math.round(entry.fit.context_tokens_per_slot / 1024)}K slot`
      );
    }
    if (workload.workload.needs_vision && !entry.fit.vision) {
      fitFailures.push("No native vision");
    }

    // Largest concurrency c <= parallel_slots maintaining per-stream >= minStreamTps
    let maxCAtSLA = 0;
    const maxSlots = Math.max(1, entry.fit.parallel_slots || 1);
    for (let c = 1; c <= maxSlots; c++) {
      if (perStreamTpsAt(entry, c) >= minStreamTps) {
        maxCAtSLA = c;
      } else {
        break;
      }
    }
    if (maxCAtSLA < 1) {
      fitFailures.push(`Below ${minStreamTps} tok/s stream SLA`);
    }

    const fits = fitFailures.length === 0;
    const busyH = (prefillTok / prefillTps + (soloTps > 0 ? outTok / soloTps : 0)) / 3600;
    const effC = Math.max(1, maxCAtSLA);
    const rigsNeeded = Math.max(
      1,
      Math.ceil(workload.workload.p95_concurrency / effC),
      Math.ceil(busyH / (0.7 * activeH))
    );

    const cur = computeForDuty(entry, gpu, defs, opts, rigsNeeded, busyH, activeH, replaceableAPI, fits, opts.always_on);
    const alt = computeForDuty(entry, gpu, defs, opts, rigsNeeded, busyH, activeH, replaceableAPI, fits, !opts.always_on);
    if (fits) {
      altFitting.push({
        rentUSD: alt.rentUSD,
        buyUSD: alt.buyUSD,
        paybackMonths: alt.paybackMonths,
        rigsNeeded,
      });
    }

    const isGPUOnly = entry.measured.power_scope === "gpu";
    const wSatWall = (entry.measured.wall_watts.saturated + (isGPUOnly ? HOST_LOAD_WATTS_WHEN_GPU_ONLY : 0)) * defs.power_overhead;

    const ceilingRentSolo = soloTps > 0 ? (gpu.rent_usd_per_hr / (soloTps * 3600)) * 1e6 : 0;
    const ceilingRentSat = satPt.tps > 0 ? (gpu.rent_usd_per_hr / (satPt.tps * 3600)) * 1e6 : 0;
    const ceilingWhSat = satPt.tps > 0 ? (wSatWall / (satPt.tps * 3600)) * 1e6 : 0;

    let benchRentUSD: number | null = null;
    if (entry.bench && entry.bench.wall_s > 0) {
      benchRentUSD = (entry.bench.wall_s / 3600) * gpu.rent_usd_per_hr;
    }

    rows.push({
      entry,
      gpu,
      fits,
      fit_failures: fitFailures,
      rigs_needed: rigsNeeded,
      max_c_at_sla: maxCAtSLA,
      solo_decode_tps: soloTps,
      saturated_decode_tps: satPt.tps,
      saturated_concurrency: satPt.c,
      busy_hours_month: busyH,
      worst_case_wait_s: workload.workload.max_context_tokens / prefillTps,
      monthly_rent_usd: cur.rentUSD,
      monthly_buy_usd: cur.buyUSD,
      monthly_power_usd: cur.powerUSD,
      monthly_kwh: cur.kwh,
      capex_usd: cur.capexUSD,
      cash_payback_months: cur.paybackMonths,
      week_trial_rent_usd: cur.weekTrialUSD,
      rent_usd_per_1m_out: outMillions > 0 ? cur.rentUSD / outMillions : 0,
      buy_usd_per_1m_out: outMillions > 0 ? cur.buyUSD / outMillions : 0,
      wh_per_1m_out: outMillions > 0 ? (cur.kwh * 1000) / outMillions : 0,
      ceiling_rent_usd_per_1m_solo: ceilingRentSolo,
      ceiling_rent_usd_per_1m_sat: ceilingRentSat,
      ceiling_wh_per_1m_sat: ceilingWhSat,
      bench_rent_usd: benchRentUSD,
      verdict: cur.verdict,
      verdict_if_toggled_duty: alt.verdict,
      duty_sensitive: fits && cur.verdict !== alt.verdict,
    });
  }

  // Sort: fitting GPUs first by best monthly cost min(rent, buy), then non-fitting by rent cost
  rows.sort((a, b) => {
    if (a.fits !== b.fits) return a.fits ? -1 : 1;
    return Math.min(a.monthly_rent_usd, a.monthly_buy_usd) - Math.min(b.monthly_rent_usd, b.monthly_buy_usd);
  });

  const fitting = rows.filter((r) => r.fits);
  const bestRent = fitting.length > 0 ? [...fitting].sort((a, b) => a.monthly_rent_usd - b.monthly_rent_usd)[0] : null;
  const bestBuy = fitting.length > 0 ? [...fitting].sort((a, b) => a.monthly_buy_usd - b.monthly_buy_usd)[0] : null;
  const bestOverall = fitting.length > 0 ? fitting[0] : null;

  const verdict = pickSummaryVerdict(
    bestBuy
      ? { buyUSD: bestBuy.monthly_buy_usd, paybackMonths: bestBuy.cash_payback_months, rigsNeeded: bestBuy.rigs_needed }
      : null,
    bestRent ? { rentUSD: bestRent.monthly_rent_usd } : null,
    replaceableAPI
  );

  const altBestRent = altFitting.length > 0 ? [...altFitting].sort((a, b) => a.rentUSD - b.rentUSD)[0] : null;
  const altBestBuy = altFitting.length > 0 ? [...altFitting].sort((a, b) => a.buyUSD - b.buyUSD)[0] : null;
  const altVerdict = pickSummaryVerdict(altBestBuy, altBestRent, replaceableAPI);

  const chosen = verdict === "buy" ? bestBuy : verdict === "rent" ? bestRent : bestOverall;

  return {
    monthly_api_usd: monthlyAPI,
    monthly_list_equivalent_usd: monthlyListEq,
    replaceable_api_usd: replaceableAPI,
    api_usd_per_1m_out: outMillions > 0 ? monthlyAPI / outMillions : 0,
    monthly_output_tokens: outTok,
    monthly_prefill_tokens: prefillTok,
    monthly_active_hours: activeH,
    spend_basis: workload.spend_basis,
    verdict,
    verdict_if_toggled_duty: altVerdict,
    best_overall: chosen,
    best_rent: bestRent,
    best_buy: bestBuy,
    duty_sensitive: verdict !== altVerdict,
    rows,
  };
}
