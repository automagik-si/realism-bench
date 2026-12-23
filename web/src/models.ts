// The models on the site as a visitor chooses between them: every version of a model counts as it.
import type { Vote } from "./memory.ts";
import { modelName } from "./plain.ts";
import { baseModels, chancesToBeFirst, plainName, profile, type Game, type Profile } from "./taste.ts";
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
  /** The models that a visitor can meet in a blind pair, or has met. One without a film would stay unseen for ever. */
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

  // A pair needs films of two models in the same scene.
  const shown = new Map<string, Set<string>>();
  for (const [r, s] of films.values()) if (s.film) shown.set(s.id, (shown.get(s.id) ?? new Set()).add(baseOf(r.model)));
  const meet = [...shown.values()].flatMap((ids) => (ids.size > 1 ? [...ids] : []));
  const met = votes.map((v) => [baseOf(v.ma), baseOf(v.mb)]).filter(([a, b]) => a !== b);

  const judges: Record<string, number> = {};
  for (const [id, rs] of byBase) {
    const scores = rs.map((r) => mark(r.avg_judge_score)).filter((s) => s !== null);
    if (scores.length) judges[id] = scores.reduce((a, b) => a + b, 0) / scores.length;
  }
  return {
    ids: [...new Set([...meet, ...met.flat()])].sort(),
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

/** What the votes say about the visitor's taste in all these models. */
export const tasteOf = (votes: Vote[], models: Models): Profile => profile(models.ids, gamesOf(votes, models), models.judges);

export interface Choice {
  id: string;
  /** The setup of this model that the site scored best among those that fit. */
  row: LeaderboardRow;
  /** How likely it is the visitor's first among those that fit. */
  first: number;
  /** The visitor's votes on this model. */
  met: number;
}

/** The models with a setup that fits, in the order of the profile. The card and /your-model both use it. */
export function choices(p: Profile, models: Models, fits: (row: LeaderboardRow) => boolean): Choice[] {
  const list = p.places.flatMap(({ model, met }) => {
    const row = models.rows(model).find(fits);
    return row ? [{ id: model, row, met }] : [];
  });
  const firsts = chancesToBeFirst(p.taste, list.map((c) => p.taste.models.indexOf(c.id)));
  return list.map((c, i) => ({ ...c, first: firsts[i] }));
}

/** "A", "A and B", "A, B and C", "A, B and 4 more". */
export function named(names: string[]): string {
  const some = names.length > 3 ? [...names.slice(0, 2), `${names.length - 2} more`] : names;
  return some.length < 2 ? some.join("") : `${some.slice(0, -1).join(", ")} and ${some.at(-1)}`;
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

/** "3", "1.6", "520": two digits at most, because more would not be true. */
export function ratioText(ratio: number): string {
  return ratio < 9.95 ? String(Number(ratio.toFixed(1))) : Number(ratio.toPrecision(2)).toLocaleString("en-US");
}

/** What a provider charged for a film. Electricity is no such price: it leaves out the computer. */
export function apiPrice(f: Film | null): number | null {
  return f?.cost && !f.cost.low && !f.row.is_local && f.scene.cost_basis === "billed" ? f.cost.usd : null;
}

export interface Difference {
  /** Null when both are about the same. */
  ratio: number | null;
  words: string;
}

/** The one difference between two films that is worth a line: price if both have one, else time. It is told in the same way whichever film was chosen. */
export function difference(pick: Film | null, other: Film | null): Difference | null {
  if (!pick || !other) return null;
  const [c, d] = [apiPrice(pick), apiPrice(other)];
  if (c && d) {
    if (d / c >= 1.5) return { ratio: d / c, words: "cheaper" };
    if (c / d >= 1.5) return { ratio: c / d, words: "more expensive" };
  }
  const [s, o] = [pick.seconds, other.seconds];
  if (s && o) {
    if (o / s >= 1.5) return { ratio: o / s, words: "faster" };
    if (s / o >= 1.5) return { ratio: s / o, words: "slower" };
  }
  if (c && d) return { ratio: null, words: "about the same price" };
  if (s && o) return { ratio: null, words: "about the same time" };
  return null;
}
