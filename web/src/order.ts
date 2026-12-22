import type { LeaderboardRow } from "./types";

export type OrderKey = "score" | "automation" | "rubric" | "craft" | "speed" | "efficiency" | "energy" | "fps" | "arena";

export const ORDERS: { key: OrderKey; label: string }[] = [
  { key: "score", label: "Score" },
  { key: "rubric", label: "Picture, AI judges only" },
  { key: "craft", label: "Picture points in the score" },
  { key: "speed", label: "Fastest to build" },
  { key: "efficiency", label: "Lowest cost" },
  { key: "energy", label: "Least energy" },
  { key: "fps", label: "Highest frame rate" },
  { key: "automation", label: "Score without human votes" },
  { key: "arena", label: "Side-by-side votes" },
];

/** The score of a row, or null where the server did not send the one that was asked for. */
export function rowScore(r: LeaderboardRow, withoutVotes: boolean): number | null {
  return (withoutVotes ? r.score_automation : r.score) ?? null;
}

const orLast = (v: number | null | undefined, has: boolean | undefined = true) =>
  has && v && v > 0 ? v : Number.POSITIVE_INFINITY;

/** Orders the rows. "score" keeps the order of the server, which also decides ties. */
export function orderRows(rows: LeaderboardRow[], key: OrderKey, withoutVotes: boolean): LeaderboardRow[] {
  const by: OrderKey = withoutVotes && key === "score" ? "automation" : key;
  if (by === "score") return rows;
  const compare: Record<Exclude<OrderKey, "score">, (a: LeaderboardRow, b: LeaderboardRow) => number> = {
    automation: (a, b) => (rowScore(b, true) ?? -1) - (rowScore(a, true) ?? -1),
    rubric: (a, b) => (b.avg_judge_score ?? -1) - (a.avg_judge_score ?? -1),
    craft: (a, b) => craft(b, withoutVotes) - craft(a, withoutVotes),
    speed: (a, b) => less(orLast(a.avg_wall_s), orLast(b.avg_wall_s)),
    efficiency: (a, b) => less(orLast(a.avg_cost_usd, a.has_cost), orLast(b.avg_cost_usd, b.has_cost)),
    energy: (a, b) => less(orLast(a.avg_energy_wh, a.has_energy), orLast(b.avg_energy_wh, b.has_energy)),
    fps: (a, b) => (b.avg_fps ?? -1) - (a.avg_fps ?? -1),
    arena: (a, b) => {
      const voted = Number((b.votes ?? 0) > 0) - Number((a.votes ?? 0) > 0);
      return voted || b.rating - a.rating || (b.votes ?? 0) - (a.votes ?? 0);
    },
  };
  return [...rows].sort((a, b) => {
    if (Boolean(a.is_reality) !== Boolean(b.is_reality)) return a.is_reality ? -1 : 1;
    return compare[by](a, b) || b.score - a.score || a.system_key.localeCompare(b.system_key);
  });
}

function craft(r: LeaderboardRow, withoutVotes: boolean): number {
  return (withoutVotes ? r.score_craft_cold : r.score_craft) ?? -1;
}

// Infinity minus Infinity is not a number, so two missing values are compared by hand.
function less(a: number, b: number): number {
  return a === b ? 0 : a < b ? -1 : 1;
}

export function matches(row: LeaderboardRow, text: string): boolean {
  const q = text.trim().toLowerCase();
  if (!q) return true;
  const c = row.recipe;
  return [
    row.model, row.model.replace(/-/g, " "), row.effort, row.provider, row.harness, row.hardware_gpu,
    c?.badge, c?.engine, c?.weights_quant, c?.kv_quant, c?.hardware_gpus,
  ].some((v) => v?.toLowerCase().includes(q));
}
