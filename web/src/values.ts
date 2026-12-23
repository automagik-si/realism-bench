// Which number counts, and whether there is one. The API leaves out what nobody measured, or sends
// null or zero for it, and it may send a stored number that it does not accept. Every page reads
// costs, energy, times, tokens, helpers and judges' scores from here, so that none of those ever
// looks like a measurement. null means: there is nothing to show.
import { costKind, isSuite2Scoring, plainCost, plainTime, points } from "./plain.ts";
import { costTooLow, energyTooLow, runCostTooLow, winnerTooLow, winnerWrongChip, wrongChip } from "./power.ts";
import type { LeaderboardResponse, LeaderboardRow, OrchestrationInfo, OutlierCategoryWinner, RunBundle, SceneScore, UsageInfo } from "./types.ts";
import { formatTokens, formatWh } from "./types.ts";

type Maybe = number | null | undefined;
type Runs = ReadonlySet<string>;

export const NOT_MEASURED = "Not measured";
export const NOT_RECORDED = "Not recorded";

/** For amounts that cannot be zero: a cost, a time, tokens, watts. */
export function amount(n: Maybe): number | null {
  return typeof n === "number" && Number.isFinite(n) && n > 0 ? n : null;
}

/** For marks, where zero is a result. */
export function mark(n: Maybe): number | null {
  return typeof n === "number" && Number.isFinite(n) ? n : null;
}

/** The parts of a sentence that are known. */
export const join = (...parts: (string | false | null | undefined | 0)[]) => parts.filter(Boolean).join(", ");

/** "4 of 5 scenes" when some are missing, else nothing. */
function some(have: number, all: number): string {
  return have > 0 && have < all ? `${have} of ${all} scenes` : "";
}

function having(row: LeaderboardRow, value: (s: SceneScore) => number | null): number {
  return (row.scene_scores ?? []).filter((s) => value(s) !== null).length;
}

/* Failures */

export interface Failure {
  /** Empty when nobody recorded it, as in v2.2 for a run that only failed the checks. */
  category: string;
  reason: string;
}

/** The category that a correction gave comes before the stored one. null: the attempt did not fail. */
export function runFailure({ meta, score, eval: ev }: RunBundle): Failure | null {
  const category = score?.failure_category || meta.failure?.category || "";
  if (!score?.failure_category && ev?.passed !== false && (ev || !meta.failure)) return null;
  return { category, reason: meta.failure?.reason || ev?.failure_reason || "" };
}

/**
 * Whether a failure counts as 0 for its scene. The server gives every failure a total of 0, so only
 * its list tells: there, a scene names the attempt that counts. null: the list could not be read.
 */
export function failureCounts(id: string, list: Pick<LeaderboardResponse, "rows"> | null): boolean | null {
  return Array.isArray(list?.rows) ? list.rows.some((r) => r.scene_scores?.some((s) => s.run_id === id)) : null;
}

/* Cost */

export interface Cost {
  usd: number;
  /** The kind of cost, the scenes it covers and a warning. Never shown without the cost. */
  note: string;
  low: boolean;
  /** Empty when every scene has a cost. */
  scenes: string;
  total: number | null;
  before: number | null;
}

/** Suite 2.0 has one cost that counts. A stored cost that the server did not accept is no cost. */
function counts(version: string | undefined, effective: Maybe, stored: Maybe): number | null {
  return amount(isSuite2Scoring(version) ? effective : stored);
}

function cost(usd: Maybe, basis: string | undefined, low: boolean, more: { cover?: string; total?: Maybe; before?: Maybe } = {}): Cost | null {
  const value = amount(usd);
  if (value === null) return null;
  const kind = basis === "partial" ? (more.cover ? "" : "some scenes missing") : costKind(basis);
  return {
    usd: value,
    note: join(low && basis === "electricity" ? "electricity" : kind, more.cover, low && "too low"),
    low,
    scenes: basis === "partial" ? more.cover || kind : more.cover ?? "",
    total: amount(more.total),
    before: amount(more.before),
  };
}

const wholeBill = (u?: UsageInfo | null) => !u?.cost_coverage || u.cost_coverage === "complete";

export function runCost(run: RunBundle): Cost | null {
  const { meta, score } = run;
  const suite2 = meta.suite_version === "2.0" || isSuite2Scoring(score?.scoring_version);
  if (!suite2) return cost(wholeBill(meta.usage) ? meta.usage?.cost_usd : null, score?.cost_basis, false);
  // Electricity is worked out from the energy, so a corrected bill says nothing about it.
  const billed = score?.cost_basis === "billed" || score?.cost_basis === "hybrid";
  const old = billed && wholeBill(meta.usage) ? before(run, "cost_usd") : null;
  return cost(score?.cost_effective_usd, score?.cost_basis === "partial" ? "" : score?.cost_basis, runCostTooLow(run), { before: old });
}

export function sceneCost(row: LeaderboardRow, s: SceneScore, wrong: Runs): Cost | null {
  return cost(counts(s.scoring_version ?? row.scoring_version, s.cost_effective_usd, s.cost_usd), s.cost_basis, costTooLow({ scene_scores: [s] }, wrong));
}

export function rowCost(row: LeaderboardRow, wrong: Runs): Cost | null {
  const [have, all] = (row.cost_coverage ?? "").split("/").map(Number);
  return cost(row.has_cost ? row.avg_cost_usd : null, row.cost_basis, costTooLow(row, wrong), { cover: some(have, all), total: have < all ? null : row.total_cost_usd });
}

export function winnerCost(w: OutlierCategoryWinner, wrong: Runs): Cost | null {
  return cost(w.avg_cost_usd, w.cost_basis, winnerTooLow(w, wrong), { total: w.total_cost_usd });
}

export function costText(c: { usd: number } | number | null, none = NOT_MEASURED): string {
  return c === null ? none : plainCost(typeof c === "number" ? c : c.usd);
}

/* Time */

export function timeText(seconds: Maybe, none = NOT_MEASURED): string {
  const s = amount(seconds);
  return s === null ? none : plainTime(s);
}

export function rowTime(row: LeaderboardRow): { s: number; have: number; cover: string } | null {
  const s = amount(row.avg_wall_s);
  const have = having(row, (x) => amount(x.wall_s));
  return s === null ? null : { s, have, cover: some(have, row.scenes_total) };
}

/* Energy and power */

export interface Energy {
  wh: number;
  watts: number | null;
  low: boolean;
  estimated: boolean;
  /** Of all scenes, only when every one of them was measured. */
  total: number | null;
  cover: string;
}

export function runEnergy({ meta, score }: RunBundle): Energy | null {
  const typedIn = meta.energy?.source?.trim() === "manual";
  // From v2.3 on the server says whether it accepts the stored reading.
  const status = score?.energy_status || (typedIn ? "estimated" : "measured");
  const wh = amount(meta.energy?.energy_wh);
  if (wh === null || !["measured", "estimated"].includes(status)) return null;
  return { wh, watts: amount(meta.energy?.avg_watts), low: wrongChip(meta), estimated: status === "estimated", total: null, cover: "" };
}

export function runEnergyText(run: RunBundle): string {
  const e = runEnergy(run);
  if (!e) return NOT_MEASURED;
  const noPoints = run.score?.energy_status ? ". It earns no points" : "";
  return join(
    formatWh(e.wh),
    e.watts && `${Math.round(e.watts)} W on average`,
    e.estimated ? `an estimate from a wattage that somebody typed in${noPoints}` : e.low && "read from the wrong chip",
  );
}

export function sceneEnergy(s: SceneScore, wrong: Runs): { wh: number; low: boolean } | null {
  const wh = amount(s.energy_wh);
  return wh === null ? null : { wh, low: energyTooLow({ scene_scores: [s] }, wrong) };
}

export function rowEnergy(row: LeaderboardRow, wrong: Runs): Energy | null {
  const wh = row.has_energy ? amount(row.avg_energy_wh) : null;
  if (wh === null) return null;
  // The sum covers only the scenes that were measured. Sum and mean together say how many.
  const total = amount(row.total_energy_wh);
  const have = total === null ? 0 : Math.round(total / wh);
  const complete = have >= row.scenes_total;
  return { wh, watts: amount(row.avg_watts), low: energyTooLow(row, wrong), estimated: false, total: complete ? total : null, cover: some(have, row.scenes_total) };
}

/**
 * The best at one thing come with a sum that may leave scenes out. It is whole when the cost is
 * electricity, which needs a reading for each scene, or when the row in the list says so.
 */
export function winnerEnergy(w: OutlierCategoryWinner, rows: LeaderboardRow[], wrong: Runs): { wh: number; low: boolean } | null {
  const row = rows.find((r) => r.system_key === w.system_key);
  const wh = amount(row ? rowEnergy(row, wrong)?.total : w.cost_basis === "electricity" ? w.total_energy_wh : null);
  return wh === null ? null : { wh, low: winnerWrongChip(w, wrong) };
}

export function energyText(e: { wh: number } | number | null, none = NOT_MEASURED): string {
  return e === null ? none : formatWh(typeof e === "number" ? e : e.wh);
}

/* Tokens */

const usageOf = ({ meta, score }: RunBundle) => score?.usage ?? meta.usage;
const usageCorrected = (corrections?: { fields?: string[] }[]) => Boolean(corrections?.some((c) => c.fields?.includes("usage")));

/** The stored number, where a correction replaced it with another one. */
function before(run: RunBundle, name: "total_tokens" | "cost_usd"): number | null {
  const old = amount(run.meta.usage?.[name]);
  const now = amount(usageOf(run)?.[name]);
  return usageCorrected(run.score?.corrections) && now !== null && old !== now ? old : null;
}

export function runTokens(run: RunBundle) {
  const usage = usageOf(run);
  const written = amount(usage?.output_tokens);
  const seconds = amount(run.meta.wall_s);
  // The stored speed was worked out from the stored tokens.
  const speed = usageCorrected(run.score?.corrections) ? (written && seconds ? written / seconds : null) : amount(run.meta.orchestration?.effective_tok_per_s);
  return { total: amount(usage?.total_tokens), written, input: amount(usage?.input_tokens), before: before(run, "total_tokens"), speed };
}

export function tokensText(run: RunBundle): string {
  const t = runTokens(run);
  const text = join(t.total && `${formatTokens(t.total)} in total`, t.written && `${formatTokens(t.written)} written`);
  return text ? `${text}${t.before ? `. Corrected from ${formatTokens(t.before)} in total` : ""}` : NOT_RECORDED;
}

export function rowTokensText(row: LeaderboardRow): string {
  const n = amount(row.avg_output_tokens);
  // The server sends the sum when every finished scene has its tokens. Some may not be finished.
  const whole = amount(row.total_output_tokens) !== null && (row.scenes_completed ?? row.scenes_total) >= row.scenes_total;
  return n === null ? NOT_RECORDED : join(formatTokens(n), !whole && "not recorded for every scene");
}

export function rowSpeedText(row: LeaderboardRow): string {
  const n = amount(row.effective_tok_per_s);
  // The mean rests on the stored tokens, also where a correction replaced them.
  if (n === null || row.scene_scores?.some((s) => usageCorrected(s.corrections))) return "";
  return join(n.toFixed(1), some(having(row, (s) => amount(s.effective_tok_per_s)), row.scenes_total));
}

/* Helpers */

/**
 * The API leaves a zero out. A log that was read names its source, so there no helpers means none;
 * without one, or with only the files counted ("workspace"), nobody knows.
 */
export function helpersText(o?: OrchestrationInfo | null): string {
  const started = amount(o?.subagents_spawned);
  const atOnce = amount(o?.max_parallel_subagents);
  if (started || atOnce) return join(started && `${started} started`, atOnce && `${started ? "" : "up to "}${atOnce} at once`);
  const logged = Boolean(o?.source) && o?.source !== "workspace";
  return logged || o?.subagents_spawned === 0 ? "Worked alone" : NOT_RECORDED;
}

export function rowHelpersText(row: LeaderboardRow): string {
  const atOnce = amount(row.max_parallel_subagents);
  if (atOnce) return `up to ${atOnce}`;
  return having(row, (s) => amount(s.subagents_spawned)) ? "Some, but not how many at once" : NOT_RECORDED;
}

/** The server counts a scene without a number as zero, so the mean stands only when all have one. */
export function rowFilesText(row: LeaderboardRow): string {
  const n = amount(row.avg_modular_files);
  return n !== null && having(row, (s) => amount(s.modular_files)) === row.scenes_total ? String(Math.round(n)) : "";
}

/* Judges */

export function runJudge({ score, judge }: RunBundle): number | null {
  if (!isSuite2Scoring(score?.scoring_version)) return mark(judge?.overall);
  return score?.judge_valid ? mark(score.judge_score) : null;
}

export function sceneJudge(s?: SceneScore | null): number | null {
  return s && s.judge_valid !== false ? mark(s.judge_score) : null;
}

export function rowJudge(row: LeaderboardRow): { mean: number; have: number; cover: string } | null {
  const mean = mark(row.avg_judge_score);
  const have = row.scene_scores?.length ? having(row, sceneJudge) : row.judge_count ?? 0;
  return mean === null ? null : { mean, have, cover: some(have, row.scenes_total) };
}

/* Frame rate */

export function fpsText(fps: Maybe, none = NOT_MEASURED): string {
  const n = amount(fps);
  return n === null ? none : `${Math.round(n)} fps`;
}

export function rowFpsText(row: LeaderboardRow): string {
  if (amount(row.avg_fps) === null) return NOT_MEASURED;
  const passed = row.scenes_passed ?? row.scenes_total;
  const realTime = row.is_realtime && (passed < row.scenes_total ? "real time in every scene that passed" : "real time in every scene");
  return join(fpsText(row.avg_fps), some(having(row, (s) => amount(s.avg_fps)), row.scenes_total), realTime);
}

/* People */

interface Rated {
  tier_votes?: number;
  avg_realism_tier?: number;
  fooled_count?: number;
  fooling_total?: number;
  fooling_rate?: number;
  fooling_ci_low?: number;
  fooling_ci_high?: number;
}

export function ratingsText(r?: Rated | null): string {
  const votes = amount(r?.tier_votes);
  const mean = amount(r?.avg_realism_tier);
  return votes && mean ? `${mean.toFixed(1)} of 5, ${votes} ${votes === 1 ? "rating" : "ratings"}` : "None verified";
}

/** The rating from side-by-side votes. A margin of zero means that the server has none. */
export function pairsText(row: LeaderboardRow): string {
  if (!amount(row.votes)) return "None";
  const margin = amount(row.ci_half_width);
  return join(
    amount(row.rating) && `rating ${Math.round(row.rating)}${margin ? ` ± ${Math.round(margin)}` : ""}`,
    `${row.wins ?? 0} won`,
    `${row.losses ?? 0} lost`,
    amount(row.arena_opponents) && `${row.arena_opponents} opponents`,
  );
}

/* The models that answered */

export interface Served {
  /** Tokens for each name in the log, largest first. */
  models: [name: string, tokens: number][];
  /** Tokens for which the log gives no name. */
  unnamed: number;
}

export function runServed(run: RunBundle): Served {
  const all = Object.entries(usageOf(run)?.models_served ?? {}).filter(([, n]) => amount(n) !== null);
  return {
    models: all.filter(([name]) => name !== "unknown").sort((a, b) => b[1] - a[1]),
    unnamed: all.find(([name]) => name === "unknown")?.[1] ?? 0,
  };
}

/* Attempts */

/** Empty when the server does not count attempts, as in v2.2. That says nothing about failures. */
function passedText(row: LeaderboardRow): string {
  const [passed, all] = [mark(row.attempts_passed), amount(row.attempts)];
  return passed === null || all === null ? "" : `${passed} of ${all} known attempts passed`;
}

export function hasFailures(row: LeaderboardRow): boolean {
  return passedText(row) !== "" && (row.attempts ?? 0) - (row.unevaluated_attempts ?? 0) > (row.attempts_passed ?? 0);
}

function uncheckedText(row: LeaderboardRow): string {
  return row.unevaluated_attempts ? `${row.unevaluated_attempts} not checked yet` : "";
}

/** How many attempts passed, only for a setup with one that did not. */
export function failuresText(row: LeaderboardRow): string {
  return (row.attempts ?? 0) > (row.attempts_passed ?? 0) ? join(passedText(row), uncheckedText(row)) : "";
}

export function attemptsText(row: LeaderboardRow): string {
  const [lost, open] = [amount(row.infrastructure_failures), amount(row.unclassified_failures)];
  const passed = passedText(row);
  return join(
    passed,
    uncheckedText(row),
    lost && `${passed ? `${lost} more` : lost === 1 ? "1 attempt" : `${lost} attempts`} never reached the model and ${lost === 1 ? "does" : "do"} not count`,
    open && `${open} ${open === 1 ? "failure is" : "failures are"} not classified yet`,
  );
}

/** How far a visitor is: "3 of 40 films rated". Empty when the server did not say how many are done. */
export function progressText(judged: Maybe, total: Maybe, justNow: boolean, what: string): string {
  const before = mark(judged);
  if (before === null) return "";
  const all = amount(total);
  const now = before + (justNow ? 1 : 0);
  return all ? `${points(Math.min(now, all))} of ${points(all)} ${what}` : `${points(now)} ${what}`;
}

export function takenForRealText(r?: Rated | null): string {
  const votes = amount(r?.fooling_total);
  const rate = mark(r?.fooling_rate);
  if (!votes || rate === null) return "";
  const [count, low, high] = [mark(r?.fooled_count), mark(r?.fooling_ci_low), mark(r?.fooling_ci_high)];
  const percent = `${rate.toFixed(0)}%`;
  const range = low !== null && high !== null ? ` (95% interval ${low.toFixed(0)}% to ${high.toFixed(0)}%)` : "";
  return `${count === null ? `${percent} of ${votes}` : `${count} of ${votes}, ${percent}`}${range}`;
}
