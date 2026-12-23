// Three answers to "which model should I choose?". Each is the first of the ranked models by one
// stated rule, so that nothing here is an opinion of this site.
//
//   picks(board.rows, useWrongChipRuns(board)).map((p) => <Card title={p.title} row={p.row} why={p.why} />)
//
// No page state and no markup in here, so any page can use it.
import { judgeWord } from "./plain.ts";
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
  // As it is shown: $0.996 stands on the page as $1.00.
  return !row.is_local && row.cost_basis === "billed" && cost !== null && !cost.low && Number(cost.usd.toFixed(2)) < LOW_PRICE_USD;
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
  const ranked = rows.filter((r) => !r.is_reality && r.rank > 0);
  const judged = ranked.filter((r) => rowJudge(r));
  const best = (of: LeaderboardRow[]) => top(of, (r) => rowJudge(r)!.mean);
  const cheap = judged.filter((r) => underLowPrice(r, wrong));
  const all = `all ${judged.length} ranked models${judged.length < ranked.length ? " with a picture score" : ""}`;
  const found: [Pick["key"], string, LeaderboardRow | undefined, (judges: string) => string][] = [
    ["picture", "The most realistic picture", best(judged), (judges) => (judged.length === 1 ? "The only ranked model with a picture score." : `The highest mean score from the ${judges} of ${all}.`)],
    ["price", `Under $${LOW_PRICE_USD} a scene by API`, best(cheap), (judges) => `The highest score from the ${judges} among ranked models with an API price below $${LOW_PRICE_USD} a scene.`],
    ["local", "On your own computer", best(judged.filter((r) => r.is_local)), (judges) => `The highest score from the ${judges} among ranked models that run locally.`],
  ];
  return found.flatMap(([key, title, row, why]) => (row ? [{ key, title, row, why: why(judgeWord(row)) }] : []));
}

/** Whether every other model with a rank was slower to build. With no other, or one of unknown time, nobody can say. */
export function isFastest(row: LeaderboardRow, rows: LeaderboardRow[]): boolean {
  const mine = rowTime(row);
  const others = rows.filter((r) => !r.is_reality && r.rank > 0 && r !== row).map(rowTime);
  return mine !== null && !mine.cover && others.length > 0 && others.every((t) => t !== null && !t.cover && t.s > mine.s);
}
