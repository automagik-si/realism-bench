import { useEffect, useRef } from "react";
import type { Moment } from "./MomentPicker";
import { frameAt, sceneOf, timecode } from "../scenes.ts";
import type { LeaderboardRow } from "../types";
import { effortText, judgeWord, missingPicture, modelName, orderText, severalJudges } from "../plain.ts";
import { sceneJudge } from "../values.ts";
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
  /** Phones show PHONE_TILES pictures until this is true. Wider windows always show all. */
  all: boolean;
  onAll: () => void;
  onOpen: (index: number) => void;
}

/** How many pictures a phone shows before it is asked for the others. The same number is in room.css. */
export const PHONE_TILES = 8;
export const PHONE = "(max-width: 639px)";

/** The same second of the same scene, from every model, in the order of the list. */
export function Wall({ rows, shown, all, onAll, onOpen }: Props) {
  const list = useRef<HTMLUListElement>(null);
  useEffect(() => {
    // The button that was pressed is gone, so the first new picture takes the focus.
    if (all) list.current?.children[PHONE_TILES]?.querySelector("button")?.focus({ preventScroll: true });
  }, [all]);

  if (!rows) {
    return (
      <>
        <p className="wall-note">&nbsp;</p>
        <ul className="wall" aria-busy="true" aria-label="Loading the pictures">
          {Array.from({ length: 20 }, (_, i) => (
            <li key={i} className="tile" aria-hidden="true">
              <span className="frame" />
              <span className="tile-foot">&nbsp;</span>
            </li>
          ))}
        </ul>
        <div className="wall-more" />
      </>
    );
  }
  const twice = needsEffort(rows);
  const panel = { judge_panel: rows[0]?.judge_panel };
  return (
    <>
    <p className="wall-note">
      {orderText(rows)} The number is {severalJudges(panel) ? "the AI judges' mean score" : "an AI judge's score"} for this scene, out of 100.
    </p>
    <ul className={all ? "wall all" : "wall"} ref={list}>
      {rows.map((row, i) => {
        const scene = sceneOf(row, shown.scene.id);
        const name = modelName(row);
        const judged = sceneJudge(scene);
        return (
          <li key={row.system_key} className="tile">
            <button type="button" onClick={() => onOpen(i)}>
              <Frame
                src={frameAt(scene?.screenshot_url, shown.stop)}
                alt={`${shown.scene.name} at ${timecode(shown.scene.stops[shown.stop])}, made by ${name}`}
                sizes={WALL_SIZES}
                eager={i < 8}
                missing={missingPicture(scene)}
              />
              <span className="tile-foot">
                <span className="tile-name">
                  {name}
                  {twice.has(name) && row.effort ? `, ${effortText(row.effort)}` : ""}
                </span>
                <span className="tile-score">
                  <span className="sr">{judgeWord(panel)}: </span>
                  {judged === null ? <span className="none">Not judged</span> : Math.round(judged)}
                </span>
              </span>
            </button>
          </li>
        );
      })}
    </ul>
    <div className="wall-more">
      {!all && rows.length > PHONE_TILES && (
        <button type="button" className="button quiet" onClick={onAll}>Show all {rows.length}</button>
      )}
    </div>
    </>
  );
}
