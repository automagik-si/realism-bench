// The models on the site as a visitor chooses between them: every version of a model counts as it.
import type { Vote } from "./memory.ts";
import { modelName } from "./plain.ts";
import { baseModels, plainName, type Game } from "./taste.ts";
import type { LeaderboardResponse, LeaderboardRow, SceneScore } from "./types.ts";
import { friendlyModelName } from "./types.ts";
import { amount, mark, sceneCost, sceneJudge, type Cost } from "./values.ts";

const nothing: ReadonlySet<string> = new Set();

/** What the list says about one film. */
export interface Film {
  row: LeaderboardRow;
  scene: SceneScore;
  cost: Cost | null;
  seconds: number | null;
  judges: number | null;
}

export interface Models {
  ids: string[];
  name: (id: string) => string;
  baseOf: (model: string) => string;
  rows: (id: string) => LeaderboardRow[];
  /** The AI judges' score of each model: the mean of its versions. */
  judges: Record<string, number>;
  film: (runID: string) => Film | null;
}

export function modelsOf(board: Pick<LeaderboardResponse, "rows"> | null, votes: Vote[] = []): Models {
  const rows = (board?.rows ?? []).filter((r) => !r.is_reality && r.scene_scores?.some((s) => s.run_id));
  const names = [...new Set([...rows.map((r) => r.model), ...votes.flatMap((v) => [v.ma, v.mb])])];
  const bases = baseModels(names);
  const baseOf = (m: string) => bases.get(m) ?? plainName(m);
  const byBase = new Map<string, LeaderboardRow[]>();
  for (const r of rows) byBase.set(baseOf(r.model), [...(byBase.get(baseOf(r.model)) ?? []), r]);
  const films = new Map<string, [LeaderboardRow, SceneScore]>();
  for (const r of rows) for (const s of r.scene_scores ?? []) if (s.run_id) films.set(s.run_id, [r, s]);

  const judges: Record<string, number> = {};
  for (const [id, rs] of byBase) {
    const scores = rs.map((r) => mark(r.avg_judge_score)).filter((s) => s !== null);
    if (scores.length) judges[id] = scores.reduce((a, b) => a + b, 0) / scores.length;
  }
  return {
    ids: [...new Set([...byBase.keys(), ...votes.flatMap((v) => [baseOf(v.ma), baseOf(v.mb)])])].sort(),
    name(id) {
      // The name as its makers write it, where a run has it.
      const same = names.filter((n) => plainName(n) === id).sort((a, b) => a.length - b.length)[0];
      const words = id.split("-");
      const kept = same?.split("/").pop()!.split(/[-_]+/).filter((w) => words.includes(w.toLowerCase()));
      return friendlyModelName(kept?.length === words.length ? kept.join("-") : id);
    },
    baseOf,
    rows: (id) => byBase.get(id) ?? [],
    judges,
    film(runID) {
      const found = films.get(runID);
      if (!found) return null;
      const [row, scene] = found;
      return { row, scene, cost: sceneCost(row, scene, nothing), seconds: amount(scene.wall_s), judges: sceneJudge(scene) };
    },
  };
}

/** The votes that say something about a taste in models. Two versions of one model do not. */
export function gamesOf(votes: Vote[], models: Models): Game[] {
  return votes.flatMap((v) => {
    const [a, b] = [models.baseOf(v.ma), models.baseOf(v.mb)];
    return a === b ? [] : [{ a, b, won: v.o === "A" ? 1 : v.o === "B" ? 0 : 0.5 } as Game];
  });
}

/** How often the AI judges put the same film first, among the pairs where both have an opinion. */
export function sameAsJudges(votes: Vote[], models: Models): { same: number; of: number } {
  let same = 0;
  let of = 0;
  for (const v of votes) {
    const [a, b] = [models.film(v.a)?.judges ?? null, models.film(v.b)?.judges ?? null];
    if (v.o === "tie" || a === null || b === null || a === b) continue;
    of++;
    if (v.o === "A" === a > b) same++;
  }
  return { same, of };
}

/** "3 times", "1.6 times", "520 times": two digits at most, because more would not be true. */
export function times(ratio: number): string {
  return `${ratio < 9.95 ? Number(ratio.toFixed(1)) : Number(ratio.toPrecision(2)).toLocaleString("en-US")} times`;
}

/** What a provider charged for a film. Electricity is no such price: it leaves out the computer. */
export function apiPrice(f: Film | null): number | null {
  return f?.cost && !f.cost.low && !f.row.is_local && f.scene.cost_basis === "billed" ? f.cost.usd : null;
}

/** The one difference between two films that is worth a line. It says the same whichever one was chosen. */
export function difference(pick: Film | null, other: Film | null, chosen: boolean): string {
  if (!pick || !other) return "";
  const who = chosen ? "Your pick" : "The first one";
  const [c, d] = [apiPrice(pick), apiPrice(other)];
  if (c && d) {
    if (d / c >= 1.5) return `${who} cost ${times(d / c)} less`;
    if (c / d >= 1.5) return `${who} cost ${times(c / d)} more`;
  }
  const [s, o] = [pick.seconds, other.seconds];
  if (s && o) {
    if (o / s >= 1.5) return `${who} was made ${times(o / s)} faster`;
    if (s / o >= 1.5) return `${who} took ${times(s / o)} as long`;
  }
  if (c && d) return "Both cost about the same";
  if (s && o) return "Both took about the same time";
  return "";
}

export { modelName };
