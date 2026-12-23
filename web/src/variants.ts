// Local models come in many builds of the same weights. This finds them by name, so that a page can
// show the best one first and the others on request. The order of the list never changes.
import type { LeaderboardRow } from "./types";

type Named = Pick<LeaderboardRow, "system_key" | "model" | "rank" | "is_local" | "is_reality">;

const words = (model: string) => model.slice(model.lastIndexOf("/") + 1).toLowerCase().split("-").filter(Boolean);

/** Whether one name holds all words of the other, in one piece: "Swift-Qwen4-35B-A3B-FP8" holds "Qwen4-35B-A3B". */
function holds(long: string[], short: string[]): boolean {
  return long.some((_, i) => short.every((w, j) => long[i + j] === w));
}

export interface Fold<T> {
  /** The rows that wait behind the button, by system_key. */
  hidden: ReadonlySet<string>;
  /** For each group the row with the shortest name, which names the group. It can be hidden itself. */
  bases: T[];
}

/**
 * Hides a local model without a rank when a better one of the same name stands above it. Models with a
 * rank always show, and so does everything used through an API: there, a longer name is another model.
 * In a list without ranks nothing is hidden.
 */
export function foldVariants<T extends Named>(rows: T[]): Fold<T> {
  if (!rows.some((r) => r.rank > 0)) return { hidden: new Set(), bases: [] };
  const local = rows.filter((r) => r.is_local && !r.is_reality).map((row) => ({ row, name: words(row.model) }));
  const seen = new Set<T>();
  const hidden = new Set<string>();
  const bases = new Set<T>();
  for (const { row, name } of local) {
    const base = local.filter((b) => holds(name, b.name)).reduce((a, b) => (b.name.length < a.name.length ? b : a)).row;
    if (!(row.rank > 0) && seen.has(base)) {
      hidden.add(row.system_key);
      bases.add(base);
    }
    seen.add(base);
  }
  return { hidden, bases: [...bases] };
}
