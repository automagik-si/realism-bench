import "../styles/vote.css";
import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import type { Ballot } from "../ballot.ts";
import { watchedEnough } from "../ballot.ts";
import type { TogetherState } from "../together.ts";
import { useTogether } from "../useTogether.ts";
import { modelName, effortText } from "../plain.ts";
import { timeText } from "../values.ts";
import { SCENES, sceneName } from "../scenes.ts";
import type { RealTake, RunBundle } from "../types";
import { Link, runLink } from "../nav";

export interface VotingFilm {
  src: string;
  label: string;
  /** What stands under the film. */
  under?: ReactNode;
}

interface Props {
  title: string;
  note: ReactNode;
  /** Beside the title: progress, a choice of scenes. */
  tools?: ReactNode;
  /** Names what is put to the vote. Empty while the next one is loading. */
  round: string;
  /** One film, or two that play together. Voting opens when every one has been watched. */
  films: VotingFilm[];
  /** All of them are light clips. */
  light: boolean;
  /** Called once every film of a round is there: time to load the next ones. Not with data saver. */
  onLoaded: () => void;
  /** Offered when a film does not load. */
  onSkip: () => void;
  onKey: (key: string, open: boolean) => void;
  /** Said to screen readers when it changes. */
  status: string;
  /** The answers, then the result. "open" says whether voting is possible. */
  children: (open: boolean) => ReactNode;
}

function savesData(): boolean {
  return Boolean((navigator as { connection?: { saveData?: boolean } }).connection?.saveData);
}
function wantsCalm(): boolean {
  return savesData() || window.matchMedia("(prefers-reduced-motion: reduce)").matches;
}

/**
 * The page for everything a visitor judges with their own eyes: a question, one or two films as
 * large as the window allows, and the answers below them. It knows nothing about the vote itself.
 */
export function VotingRoom({ title, note, tools, round, films, light, onLoaded, onSkip, onKey, status, children }: Props) {
  const heading = useRef<HTMLHeadingElement>(null);
  const stage = useRef<HTMLDivElement>(null);
  const [calm] = useState(wantsCalm);
  const [watched, setWatched] = useState(false);
  const show = useTogether(films.map((f) => f.src), {
    whole: light,
    autoplay: !calm,
    onTime: (at, length) => watchedEnough(at, length) && setWatched(true),
  });
  const { state, failed, play, toggle } = show;
  const playing = state === "playing" || state === "waiting";
  const several = films.length > 1;
  const open = watched && failed.length === 0 && films.every((f) => f.src);

  const there = state !== "loading" && state !== "failed";
  useEffect(() => {
    if (there && !savesData()) onLoaded();
  }, [there, round, onLoaded]);

  const last = useRef(round);
  useEffect(() => {
    setWatched(false);
    // The round before this one may be followed by "" or, when the next one was there already, by it.
    if (last.current && last.current !== round) {
      // The button that was pressed is gone.
      if (document.activeElement === document.body) heading.current?.focus({ preventScroll: true });
      if ((stage.current?.getBoundingClientRect().top ?? 0) < 0) stage.current?.scrollIntoView();
    }
    last.current = round;
  }, [round]);

  useEffect(() => {
    function press(e: KeyboardEvent) {
      if (e.defaultPrevented || e.repeat || e.ctrlKey || e.metaKey || e.altKey) return;
      if (document.documentElement.classList.contains("is-family-open")) return;
      const at = e.target instanceof Element ? e.target : null;
      const typing = at?.closest("select, textarea, input:not([type=checkbox])");
      // A button, link or box that has the focus answers to Enter and space itself.
      const control = at?.closest("a, button, summary, input");
      if (typing || (control && (e.key === " " || e.key === "Enter"))) return;
      if (e.key === " ") {
        e.preventDefault();
        toggle();
      } else {
        onKey(e.key.toLowerCase(), open);
      }
    }
    window.addEventListener("keydown", press);
    return () => window.removeEventListener("keydown", press);
  }, [onKey, open, toggle]);

  return (
    <div className="room vote">
      <header className="vote-head">
        <div>
          <h1 ref={heading} tabIndex={-1}>{title}</h1>
          <p>{note}</p>
        </div>
        {tools && <div className="vote-tools">{tools}</div>}
      </header>

      <div ref={stage} className={several ? "vote-films two" : "vote-films"}>
        {films.map((film, i) => (
          <figure key={i}>
            <div className="film">
              <video ref={show.hold(i)} aria-label={`${film.label}. It has no sound.`} muted playsInline onClick={toggle} />
              {failed.includes(i) ? (
                <div className="film-note vote-broken" role="alert">
                  <p>{several ? `${film.label} did not load.` : "The film did not load."}</p>
                  <div className="buttons">
                    <button type="button" className="button" onClick={show.retry}>Try again</button>
                    <button type="button" className="button quiet" onClick={onSkip}>{several ? "Show other films" : "Show another film"}</button>
                  </div>
                </div>
              ) : (
                <FilmNote state={state} loaded={show.loaded} several={several} first={i === 0} />
              )}
            </div>
            {film.under && <figcaption>{film.under}</figcaption>}
          </figure>
        ))}
      </div>

      <div className="vote-foot">
        <div className="vote-transport">
          <button type="button" className="play" onClick={toggle} aria-label={playing ? "Pause" : "Play"}>
            <svg viewBox="0 0 20 20" width="18" height="18" aria-hidden="true">
              <path d={playing ? "M5 4h3.5v12H5zM11.5 4H15v12h-3.5z" : "M6 3.5v13l10.5-6.5z"} />
            </svg>
          </button>
          <button type="button" className="linklike" onClick={() => play(0)}>Play from the start</button>
        </div>
        <div className="vote-bar">{children(open)}</div>
      </div>
      <p className="sr" aria-live="polite">{status || (state === "blocked" ? BLOCKED[several ? "two" : "one"] : open ? "You can answer now." : "")}</p>
    </div>
  );
}

/** For screen readers, in place of the words on the film. */
const BLOCKED = {
  one: "Your browser did not start the film. Press Play to start it.",
  two: "Your browser did not start the films. Press Play to start them.",
};

/** What is said in the place of a film while there is no picture to see, or no movement. */
function FilmNote({ state, loaded, several, first }: { state: TogetherState; loaded: number; several: boolean; first: boolean }) {
  const words = {
    loading: several ? "Loading both films" : "Loading the film",
    waiting: "Waiting for the connection",
    ready: several ? "Play both films" : "Play the film",
    blocked: several ? "Tap to play both films" : "Tap to play",
  }[state as string];
  if (!words) return null;
  return (
    <div className={`film-note ${state}`} aria-hidden={!first || state === "ready" || state === "blocked"}>
      <span>{words}</span>
      {state === "loading" && <progress aria-label={words} max={1} value={loaded} />}
    </div>
  );
}

/** The name of the scene. It keeps its place while the next film is loading. */
export function SceneOf({ task }: { task?: string }) {
  return <span className={task ? undefined : "waiting"}>{sceneName(task ?? SCENES[0].id)}.</span>;
}

/** Instead of films: nothing left, or no connection. */
export function VotingNotice({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="room vote vote-notice">
      <div role="status">
        <h1>{title}</h1>
        {children}
      </div>
    </div>
  );
}

/** Why a vote has no result, and what the visitor can do. */
export function VoteProblem({ ballot, next }: { ballot: Pick<Ballot<unknown, unknown>, "problem" | "retry">; next: ReactNode }) {
  const words = {
    failed: "Your answer was not saved. Check your connection and send it again.",
    already: "Your answer was already saved, so it is not counted twice. The result cannot be shown again.",
    gone: "This was open for too long, so your answer could not be saved.",
    signin: "This server accepts answers only from people who are signed in. Your answer was not saved.",
  }[ballot.problem ?? "failed"];
  return (
    <div className="vote-problem" role="alert">
      <p>{words}</p>
      <div className="buttons">
        {ballot.problem === "failed" && <button type="button" className="button" onClick={ballot.retry}>Send again</button>}
        {next}
      </div>
    </div>
  );
}

/** Who made the film, once the vote is saved. */
export function Maker({ isReal, run, take }: { isReal?: boolean; run?: RunBundle | null; take?: RealTake | null }) {
  if (isReal) return <div className="maker"><strong>Real camera footage</strong><span>{take?.camera_info}</span></div>;
  if (!run) return null;
  const time = timeText(run.meta.wall_s, "");
  const facts = [effortText(run.meta.effort), time && `built in ${time}`, run.meta.recipe?.badge];
  return (
    <div className="maker">
      <strong>{modelName(run.meta)}</strong>
      <span>{facts.filter(Boolean).join(" · ")}</span>
      <Link {...runLink(run.meta.id)}>See how it was made</Link>
    </div>
  );
}
