// Turns the API's codes and raw numbers into plain English. Nothing here changes a value.
import { friendlyModelName } from "./types.ts";
import type { LeaderboardResponse, LeaderboardRow, RunBundle } from "./types.ts";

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
  // Local runs cost fractions of a cent. Two digits keep them apart when the list is ordered by cost.
  return usd < 0.01 ? `${Number((usd * 100).toPrecision(2))}¢` : `$${usd.toFixed(2)}`;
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
  incomplete_judging: "not every scene has been judged",
  incomplete_wall: "build time is missing for some scenes",
  incomplete_cost: "cost is missing for some scenes",
  mixed_row_judges: "its scenes were scored by different judges",
  mixed_models: "more than one model worked on it",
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

export function criterionText(id: string): string {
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
    { key: "craft", label: "Picture", note: "how real the AI judges say it looks", value: s.score_craft ?? 0, max: 6200 },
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
