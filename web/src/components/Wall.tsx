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
  /** The variants that wait until all is true, by system_key. Phones also wait with whatever comes after PHONE_TILES. */
  folded?: ReadonlySet<string>;
  all: boolean;
  onAll: () => void;
  onOpen: (index: number) => void;
  /** The mouse rests on the pictures, or has left them. */
  onHover?: (on: boolean) => void;
}

const NONE: ReadonlySet<string> = new Set();

/** How many pictures a phone shows before it is asked for the others. The same number is in room.css. */
export const PHONE_TILES = 8;
export const PHONE = "(max-width: 639px)";

/** The same second of the same scene, from every model, in the order of the list. */
export function Wall({ rows, shown, folded = NONE, all, onAll, onOpen, onHover }: Props) {
  const list = useRef<HTMLUListElement>(null);
  useEffect(() => {
    // The button that was pressed is gone, so the first new picture takes the focus.
    if (!all) return;
    const variant = rows?.findIndex((r) => folded.has(r.system_key)) ?? -1;
    const first = variant < 0 ? PHONE_TILES : window.matchMedia(PHONE).matches ? Math.min(variant, PHONE_TILES) : variant;
    list.current?.children[first]?.querySelector("button")?.focus({ preventScroll: true });
    // Only the press of the button moves the focus.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [all]);

  if (!rows) {
    return (
      <>
        {/* As long as the real text, so that nothing moves when it comes. */}
        <p className="wall-note waiting" aria-hidden="true">Ranked models first, then the others, each by overall score. The number is the AI judges&apos; mean score for this scene, out of 100.</p>
        <ul className="wall" aria-busy="true" aria-label="Loading the pictures">
          {Array.from({ length: PHONE_TILES }, (_, i) => (
            <li key={i} className="tile" aria-hidden="true">
              <span className="frame" />
              <span className="tile-foot">&nbsp;</span>
            </li>
          ))}
        </ul>
        <div className="wall-more folded" aria-hidden="true"><span className="button quiet waiting">Show all</span></div>
      </>
    );
  }
  const twice = needsEffort(rows);
  const panel = { judge_panel: rows[0]?.judge_panel };
  return (
    <>
    <p className="wall-note">
      {orderText(rows)} The number is {severalJudges(panel) ? "the AI judges' mean score" : "an AI judge's score"} for this scene, out of 100.
      {onHover && <span className="hover-hint"> Rest the mouse on a picture to play them all.</span>}
    </p>
    <ul
      className={all ? "wall all" : "wall"}
      ref={list}
      onPointerEnter={(e) => e.pointerType === "mouse" && onHover?.(true)}
      onPointerLeave={(e) => e.pointerType === "mouse" && onHover?.(false)}
    >
      {rows.map((row, i) => {
        if (!all && folded.has(row.system_key)) return null;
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
    {!all && (folded.size > 0 || rows.length > PHONE_TILES) && (
      <div className={folded.size > 0 ? "wall-more folded" : "wall-more"}>
        <button type="button" className="button quiet" onClick={onAll}>Show all {rows.length} models and variants</button>
      </div>
    )}
    </>
  );
}
