// Some published runs measured the power of the wrong chip. The scores stay as they are until the
// data is corrected; until then the site marks every cost that rests on such a reading.
import { createContext, useContext, useEffect, useState } from "react";
import { isSuite2Scoring } from "./plain.ts";
import type { LeaderboardResponse, LeaderboardRow, OutlierCategoryWinner, RunBundle, RunMeta } from "./types";

const READING = "The power was read from the wrong chip, not from the graphics card that did the work.";
export const WRONG_CHIP = `${READING} The real cost is higher, so the points for cost are too high.`;
/** For the energy alone: an API bill does not rest on it. */
export const WRONG_CHIP_ENERGY = `${READING} The real use of energy is higher.`;

/**
 * hwmon and rapl read the processor and the graphics built into it, never an NVIDIA card. Where the
 * run does not name its card nobody can tell, and nothing is said.
 */
export function wrongChip(meta: Pick<RunMeta, "energy" | "recipe">): boolean {
  return ["hwmon", "rapl"].includes(meta.energy?.source?.trim() ?? "") && /nvidia|geforce|\brtx\b/i.test(meta.recipe?.hardware_gpus ?? "");
}

const fromPower = (basis?: string) => basis === "electricity" || basis === "hybrid";

/** From v2.3 on the server itself withdraws such a reading, and the page says "Not measured". */
export function runCostTooLow({ meta, score }: Pick<RunBundle, "meta" | "score">): boolean {
  const withdrawn = Boolean(score?.energy_status) && score?.energy_status !== "measured";
  return !withdrawn && fromPower(score?.cost_basis) && wrongChip(meta);
}

type Setup = Pick<LeaderboardRow, "scene_scores">;

/** Each scene has its own kind of cost, so a setup is judged by its scenes. */
export function costTooLow(setup: Setup, wrong: ReadonlySet<string>): boolean {
  return (setup.scene_scores ?? []).some((s) => fromPower(s.cost_basis) && wrong.has(s.run_id ?? ""));
}

export function energyTooLow(setup: Setup, wrong: ReadonlySet<string>): boolean {
  return (setup.scene_scores ?? []).some((s) => (s.energy_wh ?? 0) > 0 && wrong.has(s.run_id ?? ""));
}

/** The best at one thing come without their scenes. All of theirs have a cost. */
export function winnerTooLow(w: Pick<OutlierCategoryWinner, "cost_basis" | "selected_run_ids">, wrong: ReadonlySet<string>): boolean {
  return fromPower(w.cost_basis) && winnerWrongChip(w, wrong);
}

export function winnerWrongChip(w: Pick<OutlierCategoryWinner, "selected_run_ids">, wrong: ReadonlySet<string>): boolean {
  return (w.selected_run_ids ?? []).some((id) => wrong.has(id));
}

/** The ids of the runs whose power was read from the wrong chip. */
export const WrongChipRuns = createContext<ReadonlySet<string>>(new Set());

export const useWrongRuns = () => useContext(WrongChipRuns);

let asked: Promise<ReadonlySet<string>> | null = null;

/**
 * The list does not say where a reading came from, only the runs do. They are a large answer, so the
 * site asks for them only when the list has energy, or costs that rest on it. From v2.3 on the server has
 * already withdrawn the wrong readings, and there is nothing to ask.
 */
export function needsRuns(data: LeaderboardResponse | null): boolean {
  if (!data || (isSuite2Scoring(data.scoring_version) && data.scoring_version !== "v2.2")) return false;
  const winners = (data.categories ?? []).flatMap((c) => c.winners);
  return data.rows.some((r) => r.scene_scores?.some((s) => fromPower(s.cost_basis) || (s.energy_wh ?? 0) > 0)) || winners.some((w) => fromPower(w.cost_basis));
}

export function useWrongChipRuns(data: LeaderboardResponse | null): ReadonlySet<string> {
  const [wrong, setWrong] = useState<ReadonlySet<string>>(new Set());
  const needed = needsRuns(data);
  useEffect(() => {
    if (!needed) return;
    let stale = false;
    asked ??= fetch("/api/v1/runs?suite=2.0", { priority: "low" })
      .then(async (r) => {
        if (!r.ok) throw new Error(String(r.status));
        const { runs } = (await r.json()) as { runs: RunBundle[] };
        return new Set(runs.filter((b) => wrongChip(b.meta)).map((b) => b.meta.id));
      });
    asked.then(
      (ids) => !stale && setWrong(ids),
      () => (asked = null), // asked again with the next list
    );
    return () => {
      stale = true;
    };
  }, [needed, data]);
  return wrong;
}
