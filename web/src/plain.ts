// Turns the API's codes and raw numbers into plain English. Nothing here changes a value.
import { formatTokens, friendlyModelName } from "./types.ts";
import type { CorrectionNote, LeaderboardResponse, LeaderboardRow, RunBundle, SceneScore } from "./types.ts";
import type { Failure, Served } from "./values.ts";

type Named = { model: string; effort?: string; recipe?: { model?: string } | null };

/** The model name without its reasoning effort, which is shown next to it. */
export function modelName(m: Named): string {
  const full = friendlyModelName(m.model, m.effort, m.recipe?.model);
  const tail = m.effort ? ` (${m.effort})` : "";
  return tail && full.endsWith(tail) ? full.slice(0, -tail.length) : full;
}

export function effortText(effort?: string): string {
  return effort ? `${effort} effort` : "";
}

const number = new Intl.NumberFormat("en-US");

export function points(n?: number | null): string {
  return n === undefined || n === null ? "–" : number.format(n);
}

/** Every score of Suite 2.0, from v2.2 on, has the same six parts. */
export function isSuite2Scoring(version?: string): boolean {
  return /^v2\./.test(version ?? "");
}

export function plainTime(seconds?: number | null): string {
  if (!seconds || !Number.isFinite(seconds) || seconds <= 0) return "Not measured";
  if (seconds < 60) return "under 1 min";
  const minutes = Math.round(seconds / 60);
  if (minutes < 60) return `${minutes} min`;
  const rest = minutes % 60;
  return rest ? `${Math.floor(minutes / 60)} h ${rest} min` : `${minutes / 60} h`;
}

export function plainCost(usd?: number | null): string {
  if (!usd || !Number.isFinite(usd) || usd <= 0) return "Not measured";
  // Always dollars, with cents and at least two digits that are not leading zeros. Local runs cost
  // fractions of a cent, and the two digits keep them apart when the list is ordered by cost.
  const digits = 1 - Math.floor(Math.log10(Number(usd.toPrecision(2))));
  return `$${usd.toFixed(Math.max(2, digits))}`;
}

export function costKind(basis?: string): string {
  switch (basis) {
    case "billed":
      return "API price";
    case "electricity":
      return "electricity only";
    case "hybrid":
      return "API and electricity";
    case "partial":
      return "some scenes missing";
    case "provisional_proxy":
      return "source not recorded";
    case "unverified":
      return "not verified";
    default:
      return "";
  }
}

export function rankText(row: LeaderboardRow): string {
  if (!row.rank || row.rank <= 0) return "";
  return (row.rank_worst ?? row.rank) > (row.rank_best ?? row.rank) ? `=${row.rank}` : String(row.rank);
}

const REASONS: Record<string, string> = {
  incomplete_passes: "not every scene passed the checks",
  not_all_scenes: "a rank needs all five scenes",
  incomplete_judging: "not every scene has a valid result from the judges",
  incomplete_wall: "build time is missing for some scenes",
  incomplete_cost: "cost is missing for some scenes",
  mixed_row_judges: "its scenes were scored by different judges",
  mixed_models: "the log does not show that this model did all of the work",
  pending_eval: "some scenes have not been checked yet",
  wrong_gate: "some scenes passed another version of the checks than their start time asks for",
  unclassified_failure: "nobody has decided yet why one of its attempts failed",
  missing_started_at: "the start time is missing for some scenes",
  unverified_cost_provenance: "the source of the cost is not documented",
  exploratory_selection: "the list was asked for a different choice of runs",
  non_canonical_only: "it only has changed versions of the scenes",
  non_canonical_task: "one of the scenes is not part of the five",
};

export function reasonText(code: string): string {
  return REASONS[code] ?? code.replace(/_/g, " ");
}

const NOT_COUNTED: Record<string, string> = {
  own_family: "Not counted: this judge is from the same company as the model.",
  not_on_panel: "Not counted: this judge is not on the panel.",
  not_blind: "Not counted: the judge was told which model made the scene.",
  invalid: "Not counted: the report is not valid.",
  duplicate: "Not counted: this judge already gave a score.",
};

export function notCountedText(code?: string): string {
  return NOT_COUNTED[code ?? ""] ?? `Not counted${code ? `: ${code.replace(/_/g, " ")}` : ""}.`;
}

type Judged = { judge_panel?: string; judge_models?: string[] } | null | undefined;

/** In v2.2 one judge scores a scene. A panel, or a row whose scenes had different judges, is plural. */
export function severalJudges(x: Judged): boolean {
  return Boolean(x?.judge_panel) || (x?.judge_models?.length ?? 0) > 1;
}

export function judgeWord(x: Judged): string {
  return severalJudges(x) ? "AI judges" : "AI judge";
}

/** Why there is no judges' score, for a scene or a whole row. Empty when nothing is wrong. */
export function judgingProblem(status?: string): string {
  if (status === "error") return "The judges' reports cannot be read";
  if (status === "partial" || status === "pending") return "Judging not finished";
  return "";
}

export function countText(n: number, one: string, many = `${one}s`): string {
  return `${n} ${n === 1 ? one : many}`;
}

/** The versions of the checks behind the scenes that a row passed. */
function gatesOf(row: LeaderboardRow): number[] {
  return row.gate_versions?.length ? row.gate_versions : !row.is_reality && row.scenes_passed ? [1] : [];
}

/** The latest version of the checks behind any row of a list. */
export function newestGate(rows: LeaderboardRow[]): number {
  return Math.max(1, ...rows.flatMap(gatesOf));
}

/** What a reader must know before comparing this row with another one. newest is the newestGate of the list. */
export function rowTags(row: LeaderboardRow, newest = 1): string[] {
  const tags: string[] = [];
  const older = gatesOf(row).filter((g) => g < newest).length;
  if (older > 0) tags.push(older < gatesOf(row).length ? "Some scenes passed only the older checks" : "Passed only the older checks");
  if (row.mixed_models || row.exclusion_reasons?.includes("mixed_models")) tags.push("No rank: the log does not show that this model did all of the work");
  if (!row.is_reality && row.scenes_total > 0 && (row.scenes_passed ?? row.scenes_total) < row.scenes_total) {
    tags.push(`${row.scenes_passed ?? 0} of ${row.scenes_total} scenes passed`);
  }
  if (judgingProblem(row.judge_status)) tags.push(judgingProblem(row.judge_status));
  return tags;
}

/** What stands in the place of a picture. Only the server's answer may call a scene failed. */
export function missingPicture(s?: SceneScore): string {
  if (!s?.completed) return "Not finished";
  return s.evaluated && !s.passed ? "Failed the checks" : "No picture";
}

/** The words of a link to the attempt at a scene. A failed one has no film. */
export function attemptLinkText(s: SceneScore): string {
  if (s.passed) return "Watch the film";
  return s.completed && s.evaluated ? "See the failed attempt" : "See the attempt";
}

/** What stands under the name of a scene in the table of a row. newest is the newestGate of the list. */
export function sceneNotes(s: SceneScore, newest = 1): string[] {
  const notes: string[] = [];
  if (!s.completed) notes.push("Not finished");
  else if (!s.evaluated) notes.push("Not checked yet");
  else if (!s.passed) notes.push(`Failed${s.failure_reason ? `: ${s.failure_reason}` : ""}`);
  if (s.passed && (s.gate_version ?? 1) < newest) notes.push("Passed only the older checks");
  if (s.mixed_models) notes.push("The log does not show that this model did all of the work");
  if (s.passed && judgingProblem(s.judge_status)) notes.push(judgingProblem(s.judge_status));
  for (const c of s.corrections ?? []) notes.push(`Corrected: ${correctedText(c)} (${c.reason.replace(/\.$/, "")})`);
  return notes;
}

const CORRECTED: Record<string, string> = { usage: "tokens and cost", energy: "energy", failure: "the kind of failure" };

function correctedText(c: CorrectionNote): string {
  return (c.fields ?? []).map((f) => CORRECTED[f] ?? f).join(" and ") || "its data";
}

/** "2026-12-20", or a time on that day, as "20 December 2026". Go sends the year 1 for no time. */
function plainDate(day = ""): string {
  if (day.startsWith("0001-")) return "";
  const date = new Date(`${day.slice(0, 10)}T00:00:00Z`);
  return Number.isNaN(date.getTime()) ? day : date.toLocaleDateString("en-GB", { dateStyle: "long", timeZone: "UTC" });
}

/** True before and after Season 1 opens. From then on a first attempt that fails costs its scene. */
export const FAILURES_AND_SCORES = "Failures from before Season 1 do not change any score. Later ones can.";

/** Also true before the season opens, when nothing is held back. */
const UNDECIDED = "Once Season 1 is open, such a failure can keep the model out of the ranking until somebody decides.";

const FAILURES: Record<string, string> = {
  model_failure: "The scene broke a rule or did not work.",
  leftover_files: "Only files that the agent left behind failed the check.",
  infrastructure: "The attempt never reached the model.",
  unclassified: "Nobody has decided yet why it failed.",
};

/** What a published failure says about itself. counts is what failureCounts says. */
export function failureFacts({ meta, score }: RunBundle, { category, reason }: Failure, counts: boolean | null): [string, string][] {
  const effect =
    counts ? "Yes, as 0 for this scene."
    : category === "infrastructure" ? "No."
    : score?.scoring_version === "v2.2" ? `No, scoring v2.2 does not count attempts. ${FAILURES_AND_SCORES}`
    : counts === null ? "Yes, as an attempt. The list of scores could not be loaded, so we do not know whether it also costs points."
    : `Only as an attempt, not in the score. ${FAILURES_AND_SCORES}${category === "unclassified" ? ` ${UNDECIDED}` : ""}`;
  return [
    ["Reported reason", reason || "Not recorded"],
    ["Kind of failure", FAILURES[category] ?? "Not recorded"],
    ["Does it count?", effect],
    ["Started", plainDate(meta.started_at)],
    ["Published", plainDate(meta.failure?.received_at)],
  ];
}

function correctionNotes(score: RunBundle["score"]): string[] {
  return (score?.corrections ?? []).map((c) => `Corrected on ${plainDate(c.date)}: ${correctedText(c)}. Reason: ${c.reason.replace(/\.$/, "")}. Source: ${c.source.replace(/\.$/, "")}.`);
}

/** Why a failure is listed under this kind, if somebody changed it. */
export function failureNotes({ score }: RunBundle): string[] {
  return correctionNotes(score && { ...score, corrections: score.corrections?.filter((c) => c.fields?.includes("failure")) });
}

/** Why an attempt failed, and what that does to the score. counts is what failureCounts says. */
function failureNote({ category, reason }: Failure, counts?: boolean | null): string {
  return [
    `This attempt failed${category ? "" : " the checks"}${reason ? `: ${reason.replace(/\.$/, "")}` : ""}.`,
    FAILURES[category],
    counts === true && "It counts as 0 for this scene.",
    counts === false && (category === "infrastructure" ? "It does not count." : "It has no score, and it does not change the score of the model."),
    category === "unclassified" && counts !== true && UNDECIDED,
  ].filter(Boolean).join(" ");
}

/** What a reader must know before looking at the numbers of a run. */
export function runNotes({ meta, score }: RunBundle, failure: Failure | null, served: Served, counts?: boolean | null): string[] {
  const notes = failure ? [failureNote(failure, counts)] : [];
  if (score?.mixed_models) notes.push(`${mixedNote(served, meta)} The score stays, but the model gets no rank and no award.`);
  if (score?.exclusion_reasons?.includes("wrong_gate")) {
    notes.push("No rank: the start time of this run asks for other checks than those that it passed.");
  }
  if (score?.energy_status === "not_measured") {
    notes.push("Energy counts as not measured, because the stored reading cannot be trusted.");
  }
  return [...notes, ...correctionNotes(score)];
}

// The server puts these in the place of a name that could hold a path, a user or a private host. All
// such names of one company become one.
const HIDDEN: Record<string, string> = {
  "hidden-anthropic": "one or more Claude models",
  "hidden-google": "one or more Google models",
  "hidden-openai": "one or more OpenAI models",
  "hidden-name": "one or more models of unknown companies",
};

/**
 * The words for each name, in the same order. Which name is the run's own is decided by the server.
 * Two names that would read the same, such as "qwen4" and "openai/qwen4", stay as they are in the log.
 */
function servedNames({ models }: Served, meta: Named): string[] {
  const words = models.map(([name]) => (Object.hasOwn(HIDDEN, name) ? `${HIDDEN[name]} (names hidden because they could contain private details)` : friendlyModelName(name)));
  const same = (word: string, i: number) => words.some((w, j) => w === word && j !== i) || (models[i][0] !== meta.model && word === modelName(meta));
  return words.map((word, i) => (same(word, i) ? models[i][0] : word));
}

export function listed(names: string[]): string {
  return names.length < 2 ? names.join("") : `${names.slice(0, -1).join(", ")} and ${names[names.length - 1]}`;
}

/**
 * What the log says about a mixed run. It must be true for every answer of the server: a name can be
 * hidden, one hidden name can stand for several, and most of the tokens can have no name at all.
 * A single name is never the run's own, or the server would not call the run mixed.
 */
function mixedNote(served: Served, meta: Named): string {
  const { unnamed } = served;
  const names = servedNames(served, meta);
  const part = unnamed > 0 ? "the part of the work that has a model name" : "";
  const done = names.length === 1 ? `${names[0]} did ${part || "all of the work"}` : `${part || "the work"} was done under several model names: ${listed(names)}`;
  return [
    names.length > 0 && `According to the log, ${done}.`,
    unnamed > 0 && `For ${formatTokens(unnamed)} tokens the log gives no name.`,
    `The log does not show that the model this run is named after did ${names.length === 1 ? "any" : "all"} of the work.`,
  ].filter(Boolean).join(" ");
}

/**
 * Every name in the log, with its tokens. Empty when nobody recorded them. In a run that is not mixed
 * they are all the run's own; one that is not its model's name was declared by the run.
 */
export function servedText(served: Served, { meta, score }: RunBundle): string {
  const { models, unnamed } = served;
  const text = servedNames(served, meta).map((name, i) => {
    const declared = score?.mixed_models === false && models[i][0] !== meta.model;
    return `${name}${declared ? " (the name this run gives for its own model)" : ""}, ${formatTokens(models[i][1])} tokens`;
  });
  if (unnamed > 0) text.push(`${text.length ? "name" : "Name"} not recorded for ${formatTokens(unnamed)} tokens`);
  const all = text.join("; ");
  return models.length > 0 && Object.hasOwn(HIDDEN, models[0][0]) ? all.charAt(0).toUpperCase() + all.slice(1) : all;
}

/** The programs of the judges whose score counts. Only v2.3 has a panel, and its "judge" is the old single one. */
export function judgePrograms({ judge, judges }: RunBundle): string {
  if (!judges) return judge?.judge_harness ?? "";
  return listed([...new Set(judges.filter((j) => j.counted && j.judge_harness).map((j) => j.judge_harness as string))]);
}

/** The pictures keep the server's order, which puts models with a rank before those without. */
export function orderText(rows: LeaderboardRow[]): string {
  const byScore = rows.every((r, i) => i === 0 || r.score <= rows[i - 1].score);
  return byScore ? "In order of overall score." : "Ranked models first, then the others, each by overall score.";
}

export function judgeNames(models?: string[]): string {
  return listed((models ?? []).map((m) => friendlyModelName(m)));
}

/**
 * Why a row has no rank, as codes. The server also names what only follows from a scene that did not
 * pass, and says that scenes did not pass when the list was asked for one scene only.
 */
export function exclusions(row: LeaderboardRow): string[] {
  const reasons = row.exclusion_reasons ?? [];
  if (!reasons.includes("incomplete_passes")) return reasons;
  if ((row.scenes_passed ?? 0) >= row.scenes_total) return reasons.map((r) => (r === "incomplete_passes" ? "not_all_scenes" : r));
  return reasons.filter((r) => !["incomplete_judging", "incomplete_wall", "incomplete_cost", "unverified_cost_provenance"].includes(r));
}

// In the order in which they are told. A reason that is not here is not explained.
const PROVISIONAL: [string[], string][] = [
  [["unclassified_failure"], "Nobody has decided yet why some attempts failed."],
  [["mixed_models"], "For some models, the log does not show that they did all of the work."],
  [["not_all_scenes"], "A rank needs all five scenes, and this list does not have them all."],
  [["pending_eval"], "Some scenes have not been checked yet."],
  [["wrong_gate"], "Some scenes passed another version of the checks than their start time asks for."],
  [["incomplete_passes"], "Some models did not pass every scene."],
  [["incomplete_judging"], "Some scenes have no valid result from the judges yet."],
  [["incomplete_wall"], "The build time of some scenes is missing."],
  [["incomplete_cost", "unverified_cost_provenance"], "The cost of some scenes is missing, or its source is not known."],
  [["missing_started_at"], "The start time of some attempts is missing."],
];

/** The judges of the rows that are shown. The server's own list also has those of setups that are not. */
export function listJudges(rows: LeaderboardRow[]): string[] {
  return [...new Set(rows.filter((r) => !r.is_reality).flatMap((r) => r.judge_models ?? []))].sort();
}

/** Says whether the order is a ranking, and why not when it is not. Names only reasons that the list itself shows. */
export function standingText(data: LeaderboardResponse): { title: string; body: string } | null {
  const ranked = data.rows.some((r) => r.rank > 0);
  if (!data.provisional) {
    return ranked ? null : { title: "No official ranks yet.", body: "The models are listed by score." };
  }
  const models = data.rows.filter((r) => !r.is_reality);
  const reasons = new Set(models.flatMap(exclusions));
  // This cost counts for the score, so the server gives no reason for it.
  if (models.some((r) => r.cost_basis === "provisional_proxy")) reasons.add("unverified_cost_provenance");
  // The server's own note also names a setup that this list leaves out.
  if (data.provisional_reason?.includes("unclassified failure")) reasons.add("unclassified_failure");
  const why = PROVISIONAL.filter(([codes]) => codes.some((c) => reasons.has(c))).map(([, text]) => text);
  if (!data.judge_panel && listJudges(models).length > 1) {
    why.unshift("Not every scene was scored by the same AI judge, so a small gap between two scores may mean nothing.");
  }
  return { title: "These scores are provisional.", body: [...why, ranked ? "Ranks can still change." : "There are no rank numbers yet."].join(" ") };
}

/** "season-1" becomes "Season 1". */
export function idText(id?: string): string {
  const words = (id ?? "").replace(/[-_]+/g, " ").trim();
  return words.charAt(0).toUpperCase() + words.slice(1);
}

// Our words for what the judges are asked to score, by the ids in tasks/*/rubric.md.
const CRITERIA: Record<string, string> = {
  "3d_integrity_and_offrail": "Solid from every side",
  // Wet parking lot
  wet_asphalt_and_oil_puddles: "Wet ground and puddles",
  procedural_sedan_craft: "The car",
  volumetric_rain_and_beams: "Rain and headlight beams",
  // Whiskey glass
  glass_liquid_ice_optics: "Glass, whiskey and ice",
  anisotropic_metal_and_imperfection: "The steel counter",
  steam_and_napkin_microdetail: "Steam and napkin",
  // Rainy window
  optical_refraction_and_reflection: "Reflections and views through the glass",
  droplet_and_trail_physics: "Drops and their trails",
  rack_focus_and_bokeh: "The change of focus",
  // Sunset sailboat
  ocean_and_foam_realism: "Sea and foam",
  atmosphere_and_squall_arc: "Sky and the coming storm",
  sloop_craftsmanship: "The boat",
  cinematography_and_3d_integrity: "Camera work, and solid from every side",
  // Midnight diner
  act1_macro_optics_and_imperfection: "The counter, close up",
  act2_glass_rack_focus_and_neon: "The wet window and the neon sign",
  act3_exterior_fluids_and_sedan: "The car and the wet ground",
  bicycle_pelican_and_3d_integrity: "Pelican and bicycle, solid from every side",
};

export function criterionText(id: string): string {
  return Object.hasOwn(CRITERIA, id) ? CRITERIA[id] : criterionName(id);
}

/** The name the judge was given. */
export function criterionName(id: string): string {
  return idText(id).replace(/\b3d\b/i, "3D");
}

// Judges cite source files and pictures, in brackets or after "in". Readers want the sentence first.
const FILE = String.raw`(?!(?:three|Three|THREE)\.js)(?:[\w.-]+/)*[\w-]+\.(?:js|glsl)\b(?::\d+(?:[-–]\d+)?(?:, ?\d+(?:[-–]\d+)?)*)?`;
const IN_FILE = new RegExp(String.raw`(?<![:;,])\s+(?:in|at) ${FILE}(?:(?:,| and|, and) ${FILE})*(?=[\s.,;:]|$)`, "g");
const REFERENCE = /\s*\((?=[^()]*(?:workspace\/|\.js\b|\.glsl\b|\.json\b|\.png\b|\blines? \d))[^()]*\)/g;

export function withoutReferences(text: string): string {
  return text.replace(REFERENCE, "").replace(IN_FILE, "").replace(/\s+([.,;:])/g, "$1").trim();
}

export interface Part {
  key: string;
  label: string;
  note: string;
  /** null: the server sent no points for it, or nothing has been judged yet. */
  value: number | null;
  max: number;
}

interface PartSource {
  score_gate?: number;
  score_perf?: number;
  score_craft?: number;
  score_turing?: number;
  score_speed?: number;
  score_efficiency?: number;
}

/** What a part of the score rests on, where it is missing. */
export type Missing = Partial<Record<"judging" | "cost" | "time" | "frames", boolean>>;

/** The parts of a score with their maximum, largest first. No points because nothing was measured are not the same as a bad result. */
export function scoreParts(s: PartSource, version?: string, missing: Missing = {}): Part[] {
  const value = (n?: number | null) => n ?? null;
  if (!isSuite2Scoring(version)) {
    return [
      { key: "craft", label: "Picture", note: "human ratings", value: value(s.score_craft), max: 3000 },
      { key: "turing", label: "Taken for real", note: "human votes", value: value(s.score_turing), max: 3000 },
      { key: "gate", label: "Rules", note: "passed the checks", value: value(s.score_gate), max: 2500 },
      { key: "perf", label: "Smooth playback", note: "frame rate", value: value(s.score_perf), max: 1500 },
    ];
  }
  const zero = "not measured, so no points";
  return [
    { key: "craft", label: "Picture", note: version === "v2.2" ? "how real an AI judge says it looks" : "how real the AI judges say it looks", value: missing.judging && !s.score_craft ? null : value(s.score_craft), max: 6200 },
    { key: "gate", label: "Rules", note: "passed every check", value: value(s.score_gate), max: 1600 },
    { key: "efficiency", label: "Cost", note: missing.cost ? zero : "cheaper earns more", value: value(s.score_efficiency), max: 800 },
    { key: "speed", label: "Speed", note: missing.time ? zero : "faster to build earns more", value: value(s.score_speed), max: 600 },
    { key: "perf", label: "Smooth playback", note: missing.frames ? zero : "frame rate", value: value(s.score_perf), max: 400 },
    { key: "turing", label: "Taken for real", note: "verified human votes", value: value(s.score_turing), max: 400 },
  ];
}

const BADGES: Record<string, string> = {
  overall: "highest score",
  visual_craft: "most realistic picture, by AI judging",
  value_40: "cheapest with a picture score of 40 or more",
  value_55: "cheapest with a picture score of 55 or more",
  value_75: "cheapest with a picture score of 75 or more",
  lowest_spend: "cheapest",
  lowest_spend_electricity: "cheapest run locally",
  lowest_spend_billed: "cheapest through an API",
  lowest_spend_hybrid: "cheapest with API and electricity together",
  fastest_scene: "fastest to build a scene",
  fastest_suite: "fastest to build all five at once",
  best_local: "highest score run locally",
  best_open_weights: "highest score with open weights",
  pareto_frontier: "no other setup is both cheaper and more realistic",
};

export function badgeText(badge: string): string {
  return BADGES[badge] ?? badge.replace(/_/g, " ");
}

/** "codex" and "codex-cli 0.177.3" become "codex-cli 0.177.3". */
export function programText(harness?: string, version?: string): string {
  if (!version) return harness ?? "";
  return !harness || version.startsWith(harness) ? version : `${harness} ${version}`;
}
