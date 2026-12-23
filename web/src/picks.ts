// Three answers to "which model should I choose?". Each is the first of the ranked models by one
// stated rule, so that nothing here is an opinion of this site.
//
//   picks(board.rows, useWrongChipRuns(board)).map((p) => <Card title={p.title} row={p.row} why={p.why} />)
//
// No page state and no markup in here, so any page can use it.
import type { LeaderboardRow } from "./types";
import { rowCost, rowJudge, rowTime } from "./values.ts";

/** What "Under $1 a scene" means. The title and the rule take the number from here. */
export const LOW_PRICE_USD = 1;

export interface Pick {
  /** Stable, for a React key or to look for one answer. */
  key: "picture" | "price" | "local";
  /** The need, as a heading. */
  title: string;
  /** The model that answers it, unchanged from the list. */
  row: LeaderboardRow;
  /** The rule that chose it, as a sentence. Show it with the answer. */
  why: string;
}

/** An API model that costs less than LOW_PRICE_USD a scene, by a number that is known to be right. */
export function underLowPrice(row: LeaderboardRow, wrong: ReadonlySet<string>): boolean {
  const cost = rowCost(row, wrong);
  return !row.is_local && row.cost_basis === "billed" && cost !== null && !cost.low && cost.usd < LOW_PRICE_USD;
}

/** The first of the largest. The list is in the server's order, which decides between equals. */
function top(rows: LeaderboardRow[], value: (r: LeaderboardRow) => number): LeaderboardRow | undefined {
  return rows.reduce<LeaderboardRow | undefined>((best, r) => (best && value(best) >= value(r) ? best : r), undefined);
}

/**
 * The answers in the order to show them: picture, price, local. One without a model is left out, and
 * without any ranks the list is empty. A model can be the answer to two questions.
 *
 * rows: the whole list in the server's order. The sentences speak of "all ranked models", so a list
 * that a visitor has filtered would make them untrue.
 * wrong: the runs whose power was measured on the wrong chip, from useWrongChipRuns. Their cost is too low.
 */
export function picks(rows: LeaderboardRow[], wrong: ReadonlySet<string>): Pick[] {
  const ranked = rows.filter((r) => !r.is_reality && r.rank > 0 && rowJudge(r));
  const judged = (r: LeaderboardRow) => rowJudge(r)!.mean;
  const cheap = ranked.filter((r) => underLowPrice(r, wrong));
  const found: [Pick["key"], string, string, LeaderboardRow | undefined][] = [
    ["picture", "The most realistic picture", `The AI judges gave it the highest mean score of all ${ranked.length} ranked models.`, top(ranked, judged)],
    ["price", `Under $${LOW_PRICE_USD} a scene by API`, `The highest score from the AI judges among ranked models with an API price below $${LOW_PRICE_USD} a scene.`, top(cheap, judged)],
    ["local", "On your own computer", "The highest score from the AI judges among ranked models that run locally.", top(ranked.filter((r) => r.is_local), judged)],
  ];
  return found.flatMap(([key, title, why, row]) => (row ? [{ key, title, why, row }] : []));
}

/** Whether no other model with a rank was as fast to build. rows is the whole list, as for picks. */
export function isFastest(row: LeaderboardRow, rows: LeaderboardRow[]): boolean {
  const mine = rowTime(row);
  return mine !== null && !mine.cover && rows.every((r) => r.is_reality || !(r.rank > 0) || r === row || (rowTime(r)?.s ?? Infinity) > mine.s);
}
