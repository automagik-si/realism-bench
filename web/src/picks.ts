// Three answers to "which model should I choose?". Each is the first of the ranked models by one
// stated rule, so that nothing here is an opinion of this site.
import type { LeaderboardRow } from "./types";
import { rowCost, rowJudge, rowTime } from "./values.ts";

export const LOW_PRICE_USD = 1;

export interface Pick {
  key: "picture" | "price" | "local";
  title: string;
  row: LeaderboardRow;
  /** The rule that chose it. */
  why: string;
}

/** The first of the largest. The list is in the server's order, which decides between equals. */
function top(rows: LeaderboardRow[], value: (r: LeaderboardRow) => number): LeaderboardRow | undefined {
  return rows.reduce<LeaderboardRow | undefined>((best, r) => (best && value(best) >= value(r) ? best : r), undefined);
}

/** Empty when the list has no ranks. A model can be the answer to two questions. */
export function picks(rows: LeaderboardRow[], wrong: ReadonlySet<string>): Pick[] {
  const ranked = rows.filter((r) => !r.is_reality && r.rank > 0 && rowJudge(r));
  const judged = (r: LeaderboardRow) => rowJudge(r)!.mean;
  const cheap = ranked.filter((r) => {
    const cost = rowCost(r, wrong);
    return !r.is_local && r.cost_basis === "billed" && cost && !cost.low && cost.usd < LOW_PRICE_USD;
  });
  const found: [Pick["key"], string, string, LeaderboardRow | undefined][] = [
    ["picture", "The most realistic picture", `The AI judges gave it the highest mean score of all ${ranked.length} ranked models.`, top(ranked, judged)],
    ["price", `Under $${LOW_PRICE_USD} a scene by API`, `The highest score from the AI judges among ranked models with an API price below $${LOW_PRICE_USD} a scene.`, top(cheap, judged)],
    ["local", "On your own computer", "The highest score from the AI judges among ranked models that run locally.", top(ranked.filter((r) => r.is_local), judged)],
  ];
  return found.flatMap(([key, title, why, row]) => (row ? [{ key, title, why, row }] : []));
}

/** Whether nothing with a rank was faster to build. */
export function isFastest(row: LeaderboardRow, rows: LeaderboardRow[]): boolean {
  const mine = rowTime(row);
  return mine !== null && !mine.cover && rows.every((r) => r.is_reality || !(r.rank > 0) || r === row || (rowTime(r)?.s ?? Infinity) > mine.s);
}
