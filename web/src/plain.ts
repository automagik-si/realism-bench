// Turns the API's codes and raw numbers into plain English. Nothing here changes a value.
import { formatTokens, friendlyModelName } from "./types.ts";
import type { CorrectionNote, LeaderboardResponse, LeaderboardRow, RunBundle, SceneScore } from "./types.ts";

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

/** tooLow: the power was read from the wrong chip, see power.ts. */
export function costKind(basis?: string, tooLow = false): string {
  if (tooLow) return basis === "electricity" ? "electricity, too low" : `${costKind(basis)}, too low`;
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
  incomplete_judging: "not every scene has been judged",
  incomplete_wall: "build time is missing for some scenes",
  incomplete_cost: "cost is missing for some scenes",
  mixed_row_judges: "its scenes were scored by different judges",
  mixed_models: "more than one AI model worked on it",
  pending_eval: "some scenes have not been checked yet",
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

/** What a reader must know before comparing this row with another one. */
export function rowTags(row: LeaderboardRow): string[] {
  const tags: string[] = [];
  if (row.mixed_models || row.exclusion_reasons?.includes("mixed_models")) tags.push("More than one AI model worked on it");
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

/** What stands under the name of a scene in the table of a row. */
export function sceneNotes(s: SceneScore): string[] {
  const notes: string[] = [];
  if (!s.completed) notes.push("Not finished");
  else if (!s.evaluated) notes.push("Not checked yet");
  else if (!s.passed) notes.push(`Failed${s.failure_reason ? `: ${s.failure_reason}` : ""}`);
  if (s.mixed_models) notes.push("More than one AI model worked on it");
  if (s.passed && judgingProblem(s.judge_status)) notes.push(judgingProblem(s.judge_status));
  for (const c of s.corrections ?? []) notes.push(`Corrected: ${correctedText(c)} (${c.reason.replace(/\.$/, "")})`);
  return notes;
}

const CORRECTED: Record<string, string> = { usage: "tokens and cost", energy: "energy" };

function correctedText(c: CorrectionNote): string {
  return (c.fields ?? []).map((f) => CORRECTED[f] ?? f).join(" and ") || "its data";
}

/** "2026-12-20" as "20 December 2026". */
function plainDate(day: string): string {
  const date = new Date(`${day}T00:00:00Z`);
  return Number.isNaN(date.getTime()) ? day : date.toLocaleDateString("en-GB", { dateStyle: "long", timeZone: "UTC" });
}

/** The number before a correction, if a correction changed it. */
export function numberBefore({ meta, score }: RunBundle, name: "total_tokens" | "cost_usd"): number | undefined {
  const before = meta.usage?.[name];
  const changed = score?.corrections?.some((c) => c.fields?.includes("usage")) && before !== score?.usage?.[name];
  return changed ? before : undefined;
}

const FAILURES: Record<string, string> = {
  model_failure: "The scene broke a rule or did not work.",
  leftover_files: "Only files that the agent left behind failed the check.",
  infrastructure: "The attempt never reached the model, so it does not count.",
  unclassified: "Nobody has decided yet why it failed.",
};

/** What a reader must know before looking at the numbers of a run. */
export function runNotes({ meta, score, eval: ev }: RunBundle): string[] {
  const notes: string[] = [];
  const because = (reason?: string) => (reason ? `: ${reason.replace(/\.$/, "")}` : "");
  if (meta.failure) notes.push(`This attempt failed${because(meta.failure.reason)}. ${FAILURES[meta.failure.category] ?? ""}`.trim());
  else if (ev && !ev.passed) notes.push(`This scene failed the checks${because(ev.failure_reason)}. It scores zero.`);
  if (score?.mixed_models) {
    notes.push("More than one AI model worked on this scene. The score stays, but the model gets no rank and no award.");
  }
  if (score?.energy_status === "not_measured") {
    notes.push("Energy counts as not measured, because the stored reading cannot be trusted.");
  }
  for (const c of score?.corrections ?? []) {
    notes.push(`Corrected on ${plainDate(c.date)}: ${correctedText(c)}. Reason: ${c.reason.replace(/\.$/, "")}. Source: ${c.source.replace(/\.$/, "")}.`);
  }
  return notes;
}

/** The AI models that answered, with their tokens, largest first. Empty when nobody recorded it. */
export function servedText({ meta, score }: RunBundle): string {
  return Object.entries((score?.usage ?? meta.usage)?.models_served ?? {})
    .sort((a, b) => b[1] - a[1])
    .map(([m, n]) => `${m === "unknown" ? "Name not recorded" : friendlyModelName(m)}, ${formatTokens(n)} tokens`)
    .join("; ");
}

/** The pictures keep the server's order, which puts models with a rank before those without. */
export function orderText(rows: LeaderboardRow[]): string {
  const byScore = rows.every((r, i) => i === 0 || r.score <= rows[i - 1].score);
  return byScore ? "In order of overall score." : "Ranked models first, then the others, each by overall score.";
}

export function judgeNames(models?: string[]): string {
  const names = (models ?? []).map((m) => friendlyModelName(m));
  return names.length < 2 ? names.join("") : `${names.slice(0, -1).join(", ")} and ${names[names.length - 1]}`;
}

/** Says whether the order is a ranking, and why not when it is not. */
export function standingText(data: LeaderboardResponse): { title: string; body: string } | null {
  const ranked = data.rows.some((r) => r.rank > 0);
  const several = (data.judge_models?.length ?? 0) > 1 && !data.judge_panel;
  if (!data.provisional) {
    return ranked ? null : { title: "No official ranks yet.", body: "The models are listed by score." };
  }
  const why = several
    ? "The models were not all scored by the same AI judge, so a small gap between two scores may mean nothing."
    : "Some of the judging is not finished.";
  return {
    title: "These scores are provisional.",
    body: `${why} ${ranked ? "Ranks can still change." : "That is why there are no rank numbers yet."}`,
  };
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

// Judges cite source files and pictures in brackets. Readers want the sentence first.
const REFERENCE = /\s*\((?=[^()]*(?:workspace\/|\.js\b|\.glsl\b|\.json\b|\.png\b|\blines? \d))[^()]*\)/g;

export function withoutReferences(text: string): string {
  return text.replace(REFERENCE, "").replace(/\s+([.,;:])/g, "$1").trim();
}

export function judgeScore(bundle: RunBundle): number | null {
  const { score, judge } = bundle;
  if (isSuite2Scoring(score?.scoring_version)) {
    return score?.judge_valid && typeof score.judge_score === "number" ? score.judge_score : null;
  }
  return typeof judge?.overall === "number" && Number.isFinite(judge.overall) ? judge.overall : null;
}

export interface Part {
  key: string;
  label: string;
  note: string;
  value: number;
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

/** The parts of a score with their maximum, largest first. */
export function scoreParts(s: PartSource, version?: string): Part[] {
  if (!isSuite2Scoring(version)) {
    return [
      { key: "craft", label: "Picture", note: "human ratings", value: s.score_craft ?? 0, max: 3000 },
      { key: "turing", label: "Taken for real", note: "human votes", value: s.score_turing ?? 0, max: 3000 },
      { key: "gate", label: "Rules", note: "passed the checks", value: s.score_gate ?? 0, max: 2500 },
      { key: "perf", label: "Smooth playback", note: "frame rate", value: s.score_perf ?? 0, max: 1500 },
    ];
  }
  return [
    { key: "craft", label: "Picture", note: version === "v2.2" ? "how real an AI judge says it looks" : "how real the AI judges say it looks", value: s.score_craft ?? 0, max: 6200 },
    { key: "gate", label: "Rules", note: "passed every check", value: s.score_gate ?? 0, max: 1600 },
    { key: "efficiency", label: "Cost", note: "cheaper earns more", value: s.score_efficiency ?? 0, max: 800 },
    { key: "speed", label: "Speed", note: "faster to build earns more", value: s.score_speed ?? 0, max: 600 },
    { key: "perf", label: "Smooth playback", note: "frame rate", value: s.score_perf ?? 0, max: 400 },
    { key: "turing", label: "Taken for real", note: "verified human votes", value: s.score_turing ?? 0, max: 400 },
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

const COMPANIES: [RegExp, string][] = [[/^gpt-/, "openai"], [/^claude-/, "anthropic"], [/^(gemini|gemma)-/, "google"], [/^qwen/, "alibaba"]];

/**
 * True when the served list itself shows that no judge scored a model from its own company. A judge
 * or a company that is not known here makes it false, so the site never claims it by mistake.
 */
export function judgedByOthers(rows: Pick<LeaderboardRow, "is_reality" | "provider" | "judge_models">[]): boolean {
  const models = rows.filter((r) => !r.is_reality);
  return models.length > 0 && models.every((r) => {
    const maker = r.provider?.trim().toLowerCase();
    const judges = (r.judge_models ?? []).map((j) => COMPANIES.find(([name]) => name.test(j.split("/").pop()!.toLowerCase()))?.[1]);
    return Boolean(maker) && judges.length > 0 && judges.every((company) => company && company !== maker);
  });
}
