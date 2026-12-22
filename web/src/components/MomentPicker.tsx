import { useEffect, useId, useState } from "react";
import { SCENES, timecode, type Scene } from "../scenes.ts";

export interface Moment {
  scene: Scene;
  stop: number;
}

interface Props {
  moment: Moment;
  onChange: (next: Moment) => void;
}

/** The two controls of the wall: which scene, and which second of it. */
export function MomentPicker({ moment, onChange }: Props) {
  const name = useId();
  const { scene, stop } = moment;
  const [playing, setPlaying] = useState(false);

  useEffect(() => {
    if (!playing) return;
    const timer = window.setTimeout(() => onChange({ scene, stop: (stop + 1) % scene.stops.length }), 1600);
    return () => window.clearTimeout(timer);
  }, [playing, scene, stop, onChange]);

  return (
    <div className="moment">
      <fieldset className="scenes">
        <legend className="sr">Scene</legend>
        {SCENES.map((s) => (
          <label key={s.id} className="scene-choice">
            <input
              type="radio"
              name={`${name}-scene`}
              checked={s.id === scene.id}
              onChange={() => {
                setPlaying(false);
                onChange({ scene: s, stop: Math.floor(s.stops.length / 2) });
              }}
            />
            <span className="scene-long">{s.name}</span>
            <span className="scene-short" aria-hidden="true">{s.short}</span>
          </label>
        ))}
      </fieldset>

      <div className="transport">
        <button
          type="button"
          className="play"
          aria-pressed={playing}
          aria-label={playing ? "Stop" : "Step through the moments"}
          onClick={() => setPlaying((p) => !p)}
        >
          <svg viewBox="0 0 16 16" width="16" height="16" aria-hidden="true">
            {playing ? <path d="M4 3h3v10H4zM9 3h3v10H9z" /> : <path d="M4.5 2.5v11l9-5.5z" />}
          </svg>
        </button>
        <fieldset className="timeline">
          <legend className="sr">Moment in the film, {timecode(scene.length)} long</legend>
          <span className="track" aria-hidden="true" />
          {scene.stops.map((t, i) => (
            <label key={t} className="stop" style={{ left: `${(t / scene.length) * 100}%` }}>
              <input
                type="radio"
                name={`${name}-stop`}
                checked={i === stop}
                onChange={() => {
                  setPlaying(false);
                  onChange({ scene, stop: i });
                }}
              />
              <span className="stop-mark" aria-hidden="true" />
              <span className="stop-time">{timecode(t)}</span>
            </label>
          ))}
        </fieldset>
      </div>
    </div>
  );
}
