import type { Moment } from "./MomentPicker";
import { frameAt, sceneOf, timecode } from "../scenes.ts";
import type { LeaderboardRow } from "../types";
import { effortText, modelName, points } from "../plain.ts";
import { Frame } from "./Frame";

export const WALL_SIZES = "(max-width: 639px) 50vw, (max-width: 999px) 33vw, (max-width: 1699px) 25vw, 20vw";

/** Two rows can show the same model at two reasoning efforts; only then is the effort needed. */
function needsEffort(rows: LeaderboardRow[]): Set<string> {
  const seen = new Set<string>();
  const twice = new Set<string>();
  for (const r of rows) {
    const n = modelName(r);
    if (seen.has(n)) twice.add(n);
    seen.add(n);
  }
  return twice;
}

interface Props {
  rows: LeaderboardRow[] | null;
  shown: Moment;
  onOpen: (index: number) => void;
}

/** The same second of the same scene, from every model, in the order of the list. */
export function Wall({ rows, shown, onOpen }: Props) {
  if (!rows) {
    return (
      <ul className="wall" aria-busy="true" aria-label="Loading the pictures">
        {Array.from({ length: 20 }, (_, i) => (
          <li key={i} className="tile" aria-hidden="true">
            <span className="frame" />
            <span className="tile-foot">&nbsp;</span>
          </li>
        ))}
      </ul>
    );
  }
  const twice = needsEffort(rows);
  return (
    <ul className="wall">
      {rows.map((row, i) => {
        const scene = sceneOf(row, shown.scene.id);
        const name = modelName(row);
        return (
          <li key={row.system_key} className="tile">
            <button type="button" onClick={() => onOpen(i)}>
              <Frame
                src={frameAt(scene?.screenshot_url, shown.stop)}
                alt={`${shown.scene.name} at ${timecode(shown.scene.stops[shown.stop])}, made by ${name}`}
                sizes={WALL_SIZES}
                eager={i < 8}
                missing={scene?.completed ? "Failed the checks" : "Not finished"}
              />
              <span className="tile-foot">
                <span className="tile-name">
                  {name}
                  {twice.has(name) && row.effort ? `, ${effortText(row.effort)}` : ""}
                </span>
                <span className="tile-score">
                  <span className="sr">Score </span>
                  {points(row.score)}
                </span>
              </span>
            </button>
          </li>
        );
      })}
    </ul>
  );
}
