import type { LeaderboardResponse, OutlierCategoryWinner } from "../types";
import { formatContextSlots, localHardwareComparePerSceneUSD } from "../types";
import { effortText, modelName, points } from "../plain.ts";
import { Link, runLink } from "../nav";
import { useWrongRuns, WRONG_CHIP, WRONG_CHIP_ENERGY } from "../power.ts";
import { costText, energyText, mark, timeText, winnerCost, winnerEnergy } from "../values.ts";

const nothing: ReadonlySet<string> = new Set();
/** A value with the words around it, or a dash alone. */
const said = (value: string, after: string) => (value ? `${value} ${after}` : "–");
const outOf = (n: number | null | undefined, all: string) => said(mark(n) === null ? "" : points(n), `of ${all}`);
const each = (w: OutlierCategoryWinner) => said(costText(winnerCost(w, nothing), ""), "per scene");

// One line per category of the API, in plain words. The server decides who is named.
const LINES: [string, string, (w: OutlierCategoryWinner) => string][] = [
  ["overall", "Highest score", (w) => outOf(w.score, "10,000")],
  ["visual_craft", "Most realistic picture, by AI judging", (w) => said(mark(w.avg_judge_score)?.toFixed(1) ?? "", "of 100")],
  ["value_75", "Cheapest with a picture score of 75 or more", each],
  ["value_55", "Cheapest with a picture score of 55 or more", each],
  ["value_40", "Cheapest with a picture score of 40 or more", each],
  ["lowest_spend", "Cheapest", each],
  ["lowest_spend_billed", "Cheapest through an API", each],
  ["lowest_spend_electricity", "Cheapest run locally, electricity only", each],
  ["lowest_spend_hybrid", "Cheapest with API and electricity together", each],
  ["fastest_scene", "Fastest to build a scene", (w) => said(timeText(w.avg_wall_s, ""), "on average")],
  ["fastest_suite", "Fastest to build all five at once", (w) => said(timeText(w.suite_wall_s, ""), "for five scenes")],
  ["best_local", "Highest score run locally", (w) => outOf(w.score, "10,000")],
  ["best_open_weights", "Highest score with open weights", (w) => outOf(w.score, "10,000")],
];

/** The winners of each category, and the setups that no other one beats on both price and picture. */
export function BestAt({ data, hardwareRate, cutoff }: { data: LeaderboardResponse; hardwareRate: number; cutoff: string }) {
  const wrong = useWrongRuns();
  const tooLow = (w: OutlierCategoryWinner) => winnerCost(w, wrong)?.low;
  const lines = LINES.flatMap(([id, label, result]) => {
    const found = data.categories?.find((c) => c.id === id);
    return found?.winners.length ? [{ id, label, result, found }] : [];
  });
  const frontier = data.pareto_frontier_configs ?? [];
  if (!lines.length && !frontier.length) return null;
  const costLow = [...frontier, ...lines.filter((l) => l.result === each).flatMap((l) => l.found.winners)].some(tooLow);
  const energyLow = frontier.some((w) => winnerEnergy(w, data.rows, wrong)?.low);

  const who = (w: OutlierCategoryWinner) => {
    const setup = [effortText(w.effort), w.recipe_badge, w.hardware_gpu, formatContextSlots(w.context_window, w.parallel_slots).replace("—", "")].filter(Boolean).join(" · ");
    return (
      <>
        {w.latest_run_id ? <Link {...runLink(w.latest_run_id, cutoff)}>{modelName(w)}</Link> : modelName(w)}
        <small>{setup}</small>
      </>
    );
  };

  return (
    <details className="more">
      <summary>Best at one thing</summary>
      <p>
        Among all setups that passed all five scenes, including the ones the list above leaves out. These add no points.
        {data.provisional ? " They are as provisional as the scores." : ""}
      </p>
      {costLow ? <p><strong>Where a cost{energyLow ? " or the energy" : ""} is marked too low:</strong> {WRONG_CHIP} With the real cost, another setup could be the cheapest.</p>
        : energyLow && <p><strong>Where the energy is marked too low:</strong> {WRONG_CHIP_ENERGY}</p>}
      <div className="scroll" tabIndex={0} role="region" aria-label="Best at one thing, scrolls sideways">
        <table className="grid text">
          <tbody>
            {lines.map(({ id, label, result, found }) =>
              found.winners.map((w, i) => (
                <tr key={`${id}-${w.system_key}`}>
                  <th scope="row">{i === 0 ? label : "Tied with"}</th>
                  <td>{who(w)}</td>
                  <td>{result(w)}{result === each && tooLow(w) && <small>{winnerCost(w, wrong)?.note}</small>}</td>
                </tr>
              )),
            )}
          </tbody>
        </table>
      </div>
      {frontier.length > 0 && (
        <>
          <h4>No other setup is both cheaper and more realistic</h4>
          <div className="scroll" tabIndex={0} role="region" aria-label="Price and picture, scrolls sideways">
            <table className="grid text">
              <thead>
                <tr>
                  {["Setup", "Five scenes", "One scene", "Picture points", "AI judging", "Energy"].map((h) => <th key={h} scope="col">{h}</th>)}
                </tr>
              </thead>
              <tbody>
                {frontier.map((w) => {
                  const cost = winnerCost(w, wrong);
                  const energy = winnerEnergy(w, data.rows, wrong);
                  const judged = mark(w.avg_judge_score);
                  const estimate = cost ? localHardwareComparePerSceneUSD(w.is_local, hardwareRate, cost.usd, w.avg_wall_s, w.suite_wall_verified, w.suite_wall_s, w.amortized_s) : 0;
                  return (
                    <tr key={w.system_key}>
                      <th scope="row">{who(w)}</th>
                      <td>{costText(cost && cost.total, "–")}{cost?.total && <small>{cost.note}</small>}</td>
                      <td>{costText(cost, "–")}{estimate > 0 && <small>{costText(estimate)} with hardware</small>}</td>
                      <td>
                        {points(w.score_craft)}
                        {w.score_craft_cold !== undefined && w.score_craft_cold !== w.score_craft && <small>{points(w.score_craft_cold)} without votes</small>}
                      </td>
                      <td>{judged === null ? "–" : judged.toFixed(1)}</td>
                      <td>{energyText(energy, "–")}{energy?.low && <small>too low</small>}</td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        </>
      )}
    </details>
  );
}
