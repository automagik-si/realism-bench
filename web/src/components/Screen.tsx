import { useCallback, useEffect, useRef, useState } from "react";
import { frameAt, sceneOf, timecode } from "../scenes.ts";
import type { LeaderboardRow } from "../types";
import { attemptLinkText, effortText, judgeWord, missingPicture, modelName, points } from "../plain.ts";
import { Link, runLink } from "../nav";
import { mark, sceneJudge } from "../values.ts";
import { Frame } from "./Frame";
import { MomentPicker, type Moment } from "./MomentPicker";

interface Props {
  rows: LeaderboardRow[];
  index: number;
  moment: Moment;
  shown: Moment;
  cutoff: string;
  /** Also gets the models whose pictures fill the screen, to load them first. */
  onMoment: (m: Moment, large: LeaderboardRow[]) => void;
  onIndex: (i: number) => void;
  onClose: () => void;
}

/** One frame as large as the window allows, with a second model behind a movable edge. */
export function Screen({ rows, index, moment, shown, cutoff, onMoment, onIndex, onClose }: Props) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [other, setOther] = useState(-1);
  const [edge, setEdge] = useState(50);
  const [playing, setPlaying] = useState(false);

  useEffect(() => {
    const el = dialog.current;
    if (el && !el.open) el.showModal();
  }, []);

  const row = rows[index];
  const against = other >= 0 && other !== index ? rows[other] : null;
  const change = useCallback((m: Moment) => onMoment(m, against ? [row, against] : [row]), [onMoment, row, against]);
  const scene = sceneOf(row, shown.scene.id);
  const judged = sceneJudge(scene);
  const at = timecode(shown.scene.stops[shown.stop]);
  const step = (by: number) => onIndex((index + by + rows.length) % rows.length);

  function onKey(e: React.KeyboardEvent) {
    if (e.target instanceof HTMLInputElement || e.target instanceof HTMLSelectElement) return;
    if (e.key === "ArrowRight") step(1);
    else if (e.key === "ArrowLeft") step(-1);
    else return;
    e.preventDefault();
  }

  const picture = (r: LeaderboardRow) => (
    <Frame
      src={frameAt(sceneOf(r, shown.scene.id)?.screenshot_url, shown.stop)}
      alt={`${shown.scene.name} at ${at}, made by ${modelName(r)}`}
      sizes="100vw"
      eager
      missing={missingPicture(sceneOf(r, shown.scene.id))}
    />
  );

  return (
    <dialog ref={dialog} className="room screen" aria-label={`${modelName(row)}, ${shown.scene.name}`} onClose={onClose} onKeyDown={onKey}>
      <div className="screen-in">
        <div className="screen-top">
          <MomentPicker moment={moment} shown={shown} onChange={change} playing={playing} onPlaying={setPlaying} />
          <button type="button" className="button quiet" onClick={() => dialog.current?.close()}>
            Close
          </button>
        </div>

        <div className="screen-stage">
          <div className="screen-picture">
            {picture(row)}
            {against && (
              <>
                <div className="screen-over" style={{ clipPath: `inset(0 0 0 ${edge}%)` }}>
                  {picture(against)}
                </div>
                <span className="screen-edge" style={{ left: `${edge}%` }} aria-hidden="true" />
                <input
                  type="range"
                  className="screen-range"
                  min={0}
                  max={100}
                  value={edge}
                  aria-label={`Edge between ${modelName(row)} on the left and ${modelName(against)} on the right`}
                  onChange={(e) => setEdge(Number(e.target.value))}
                />
              </>
            )}
          </div>
        </div>

        <div className="screen-foot">
          <div className="screen-who">
            <button type="button" className="round" aria-label="Previous model" onClick={() => step(-1)}>
              <Arrow />
            </button>
            <button type="button" className="round flip" aria-label="Next model" onClick={() => step(1)}>
              <Arrow />
            </button>
            <div aria-live="polite">
              <strong className="screen-name">{modelName(row)}</strong>
              <span className="screen-facts">
                {[
                  effortText(row.effort),
                  judged === null ? "" : `${judgeWord({ judge_panel: scene?.judge_panel })}: ${Math.round(judged)} of 100 for this scene`,
                  mark(row.score) === null ? "" : `overall score ${points(row.score)}`,
                ]
                  .filter(Boolean)
                  .join(" · ")}
              </span>
            </div>
          </div>
          <div className="screen-tools">
            <label className="field">
              <span>Compare with</span>
              <select value={against ? other : -1} onChange={(e) => setOther(Number(e.target.value))}>
                <option value={-1}>No one</option>
                {rows.map((r, i) =>
                  i === index ? null : (
                    <option key={r.system_key} value={i}>
                      {modelName(r)}
                    </option>
                  ),
                )}
              </select>
            </label>
            {scene?.run_id && (
              <Link className="button" {...runLink(scene.run_id, cutoff)}>
                {attemptLinkText(scene)}
              </Link>
            )}
          </div>
        </div>
      </div>
    </dialog>
  );
}

function Arrow() {
  return (
    <svg viewBox="0 0 16 16" width="16" height="16" fill="none" stroke="currentColor" strokeWidth="2" aria-hidden="true">
      <path d="M10 3 5 8l5 5" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}
