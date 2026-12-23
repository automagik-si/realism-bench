import { useEffect, useId } from "react";
import { SCENES, timecode, type Scene } from "../scenes.ts";

export interface Moment {
  scene: Scene;
  stop: number;
}

interface Props {
  moment: Moment;
  onChange: (next: Moment) => void;
  /** What the pictures show. They follow the moment once they have loaded. */
  shown: Moment;
  /** The pictures step through the moments by themselves. */
  playing: boolean;
  onPlaying: (on: boolean) => void;
  /** The stop that the pictures are near, if it is not the chosen one. It only looks different: a choice moves by nobody but the visitor. */
  near?: number;
  /** Nobody knows yet what the button will do. */
  unknown?: boolean;
  /** The button plays films: busy while they load, waiting if only a tap can start them. Without it, it steps through stills, and must not look like a film's. */
  films?: { busy: boolean; waiting: boolean; playhead: React.Ref<HTMLSpanElement> };
}

export function nextMoment({ scene, stop }: Moment): Moment {
  return { scene, stop: (stop + 1) % scene.stops.length };
}

/** The two controls of the wall: which scene, and which second of it. */
export function MomentPicker({ moment, shown, onChange, playing, onPlaying: setPlaying, films, near = moment.stop, unknown = false }: Props) {
  const name = useId();
  const { scene, stop } = moment;
  const hasFilms = Boolean(films);

  useEffect(() => {
    // The next step waits for the pictures of this one, or on a slow line none would ever show.
    if (hasFilms || !playing || shown !== moment) return;
    const timer = window.setTimeout(() => onChange(nextMoment(moment)), 1200);
    return () => window.clearTimeout(timer);
  }, [hasFilms, playing, moment, shown, onChange]);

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
                if (!films) setPlaying(false);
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
          className={`play${films?.busy ? " busy" : ""}${films?.waiting ? " call" : ""}`}
          disabled={unknown}
          aria-label={unknown ? "Play" : films ? (playing ? "Pause the films" : "Play the films") : playing ? "Stop" : "Step through the stills"}
          onClick={() => setPlaying(!playing)}
        >
          <svg viewBox="0 0 16 16" width="16" height="16" aria-hidden="true">
            {unknown ? null : playing ? <path d="M4 3h3v10H4zM9 3h3v10H9z" /> : films ? <path d="M4.5 2.5v11l9-5.5z" /> : <path d="M1 4h8v8H1zM10.5 4H12v8h-1.5zM13.5 4H15v8h-1.5z" />}
          </svg>
        </button>
        <fieldset className={films ? "timeline films" : "timeline"}>
          <legend className="sr">Moment in the film, {timecode(scene.length)} long</legend>
          <span className="track" aria-hidden="true" />
          {films && <span className="playhead" ref={films.playhead} aria-hidden="true" />}
          {scene.stops.map((t, i) => (
            <label key={t} className={i === near ? "stop near" : "stop"} style={{ left: `${(t / scene.length) * 100}%` }}>
              <input
                type="radio"
                name={`${name}-stop`}
                checked={i === stop}
                onChange={() => {
                  if (!films) setPlaying(false);
                  onChange({ scene, stop: i });
                }}
                // Films near this moment can jump back to it, although it is chosen already.
                onClick={() => films && i === stop && onChange({ scene, stop })}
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
